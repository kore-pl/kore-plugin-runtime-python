//go:build linux

// 真实超时用例：生产 realVenvManager.InstallPackages 的真实 pip 子进程（本地解析 +
// 代理黑洞：https_proxy 指向测试持有的、只连接不响应的本地 TCP 监听，pip 的任何
// 解析请求都会挂起 ≥15s，远超预算）被生产 runVenvCommand 的 exec.CommandContext
// 以生产超时预算终止并回收。
//
// 生产硬超时 VenvCommandTimeout 是 120 秒常量，直接等不可行；本用例用
// `go test -overlay` 只在**测试构建**里把该常量覆盖为生产契约允许的最小预算 1s，
// 仓库文件不动、断言不放宽：
//  1. 1s 到点后 os/exec 终止真实 pip 子进程，生产 Wait 回收（kill(pid,0)=ESRCH）；
//  2. pip.install 返回 E_UPSTREAM「venv/pip 命令超时（上限 1s）」（ErrVenvTimeout
//     分支），不是「命令执行失败」/「退出码」分支，也不是静默成功；
//  3. 调用耗时落在 [预算, 4s) 区间内：早于 pip 自身的 15s 代理超时，证明是生产
//     预算到点终止，而不是 pip 自己放弃。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realTimeoutChildEnv 标记「当前进程是父用例用 -overlay 最小预算拉起的子进程」。
	// 只有父用例设置它，避免父/子用例互相递归。
	realTimeoutChildEnv = "KORE_PY_REAL_TIMEOUT_CHILD"

	// realTimeoutMinBudget 是测试构建里注入的生产最小超时预算（1s）。
	// 生产 runVenvCommand 的硬超时是 120 秒常量，本用例仅在测试构建里覆盖为该值。
	realTimeoutMinBudget = time.Second

	// realTimeoutElapsedLimit 是「预算已生效」的耗时上界（1s 预算 + 进程启动余量，
	// 远小于 pip 面对黑洞代理 ≥15s 的自然放弃时间）。
	realTimeoutElapsedLimit = 4 * time.Second
)

// venvTimeoutLine 匹配生产硬超时常量赋值行（只用于测试构建的预算覆盖）。
var venvTimeoutLine = regexp.MustCompile(`(?m)^([ \t]*VenvCommandTimeout = )[^\n]+$`)

// TestRealTimeoutPipInstallMinimalBudget 是真实超时的父用例：把生产超时常量在测试
// 构建里覆盖为最小预算，再拉起子进程跑生产 pip.install，断言超时/回收。
func TestRealTimeoutPipInstallMinimalBudget(t *testing.T) {
	requireRealFault(t)
	if os.Getenv(realTimeoutChildEnv) == "1" {
		skipRealFault(t, "当前进程是父用例拉起的 -overlay 最小预算子进程，父用例负责断言")
	}
	goBin := requireBin(t, "go", "复现命令：用 -overlay 把 internal/pyop/venv.go 的 "+
		"VenvCommandTimeout 覆盖为 1s 后，`KORE_REAL_FAULT=1 KORE_PY_REAL_TIMEOUT_CHILD=1 "+
		"go test -run '^TestRealTimeoutPipInstallMinimalBudgetChild$' ./tests/fault/`")

	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取测试工作目录失败：%v", err)
	}
	repoRoot := filepath.Dir(filepath.Dir(packageDir)) // <repo>/tests/fault → <repo>
	sourcePath := filepath.Join(repoRoot, "internal", "pyop", "venv.go")
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("读取生产超时源文件 %s 失败：%v", sourcePath, err)
	}
	patched, err := withMinimalVenvTimeout(source, realTimeoutMinBudget)
	if err != nil {
		t.Fatalf("覆盖生产超时预算失败：%v", err)
	}

	workDir := t.TempDir()
	patchedPath := filepath.Join(workDir, "venv.go")
	if err := os.WriteFile(patchedPath, patched, 0o644); err != nil {
		t.Fatalf("写入最小预算源文件失败：%v", err)
	}
	overlayPath := filepath.Join(workDir, "overlay.json")
	overlayJSON, err := json.Marshal(map[string]map[string]string{
		"Replace": {sourcePath: patchedPath},
	})
	if err != nil {
		t.Fatalf("编码 -overlay 配置失败：%v", err)
	}
	if err := os.WriteFile(overlayPath, overlayJSON, 0o644); err != nil {
		t.Fatalf("写入 -overlay 配置失败：%v", err)
	}

	cmd := exec.Command(goBin, "test", "-overlay="+overlayPath, "-count=1", "-v", "-timeout=120s",
		"-run", "^TestRealTimeoutPipInstallMinimalBudgetChild$", "./tests/fault/")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), realTimeoutChildEnv+"=1")
	output, runErr := cmd.CombinedOutput()
	text := string(output)
	if runErr != nil {
		t.Fatalf("最小预算真实超时子进程失败：%v\n%s", runErr, text)
	}
	// 退出码 0 不足以证明实跑：必须命中子用例且没被 skip（-run 未命中也是 exit 0）。
	if strings.Contains(text, "--- SKIP") ||
		!strings.Contains(text, "--- PASS: TestRealTimeoutPipInstallMinimalBudgetChild") ||
		!strings.Contains(text, "真实超时证据") {
		t.Fatalf("子进程未真实执行超时用例（skip 或未命中）：\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "真实超时证据") {
			t.Log(strings.TrimSpace(line))
		}
	}
}

// TestRealTimeoutPipInstallMinimalBudgetChild 在 -overlay 最小预算的测试构建里跑生产
// pip.install：真实 pip 子进程必须被 1s 生产预算终止并回收，失败可读。
func TestRealTimeoutPipInstallMinimalBudgetChild(t *testing.T) {
	requireRealFault(t)
	if os.Getenv(realTimeoutChildEnv) != "1" {
		skipRealFault(t, "该子用例只由父用例 TestRealTimeoutPipInstallMinimalBudget 以 "+
			"-overlay 最小预算拉起；直接验收请运行 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...")
	}
	requireBin(t, "python3", "复现命令 `python3 -m venv <dir>` + 黑洞代理 https_proxy + 1s 生产预算")

	root := t.TempDir()
	venv := filepath.Join(root, "venvs", "fault")

	// 真实 venv 由测试直接创建（同款 argv）：-overlay 构建里生产 venv.create 的
	// 预算同样是 1s，venv 创建耗时可能超预算，所以前置步骤不经生产路径。
	python3 := requireBin(t, "python3", "")
	if out, err := exec.Command(python3, "-m", "venv", venv).CombinedOutput(); err != nil {
		t.Fatalf("创建真实 venv 失败：%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(venv, "bin", "pip")); err != nil {
		t.Fatalf("真实 venv 缺少 bin/pip：%v", err)
	}

	// 黑洞代理：本地 TCP 监听，只接受连接、永不响应。pip 的所有解析请求都会挂起
	// ≥15s（pip 自身的 socket 超时），远超 1s 生产预算 → 生产 context 必然先到点。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("开黑洞代理监听失败：%v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	proxyURL := "http://" + listener.Addr().String()
	for _, key := range []string{"https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY"} {
		t.Setenv(key, proxyURL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	// 禁掉 pip 的 HTTP 缓存与本地索引旁路：解析必须走黑洞代理，绝不提前收敛。
	t.Setenv("PIP_NO_CACHE_DIR", "1")
	t.Setenv("PIP_NO_INDEX", "0")

	params := fmt.Sprintf(`{"venv_path":%s,"packages":["six"]}`, quoteJSON(venv))
	started := time.Now()
	out := callPyopAsync("runtime-python.pip.install", params, root)
	pid := killOrTimeoutChild(t, func(args []string) bool {
		return argsContain(args, venv) && argsContain(args, "install")
	}, "pip.install 的 pip")

	outcome := awaitOutcome(t, out)
	elapsed := time.Since(started)
	// pip 进程被预算终止并回收：pid 必须已经消失（kill(pid,0)=ESRCH）。
	requireProcessReaped(t, pid)

	wantMessage := "venv/pip 命令超时（上限 " + realTimeoutMinBudget.String() + "）"
	requireReadableFailure(t, outcome, pluginapi.E_UPSTREAM, wantMessage)
	if strings.Contains(outcome.perr.Message, "命令执行失败") || strings.Contains(outcome.perr.Message, "退出码") {
		t.Fatalf("超时被归因成命令失败分支（不是生产 context 超时）：%q", outcome.perr.Message)
	}
	if elapsed < realTimeoutMinBudget {
		t.Fatalf("调用耗时 %s 短于生产最小预算 %s：超时不是预算到点触发的", elapsed, realTimeoutMinBudget)
	}
	if elapsed >= realTimeoutElapsedLimit {
		t.Fatalf("调用耗时 %s ≥ %s：真实子进程未被预算终止（可能等到了 pip 自己的 15s 超时）",
			elapsed, realTimeoutElapsedLimit)
	}

	t.Logf("真实超时证据：生产 realVenvManager 拉起真实 pip 子进程 pid=%d（黑洞代理下解析必挂），"+
		"生产预算 %s 到点后由 os/exec 终止并由生产 Wait 回收；pip.install 返回 %s（%q）；"+
		"耗时 %s（≥ %s 且 < %s）；kill(pid,0)=ESRCH",
		pid, realTimeoutMinBudget, outcome.perr.Code, outcome.perr.Message,
		elapsed.Round(time.Millisecond), realTimeoutMinBudget, realTimeoutElapsedLimit)
}

// killOrTimeoutChild 找到命中的 pip 子进程并登记其 PID；进程最终由生产预算终止，
// 这里只负责定位（返回的 PID 供回收断言使用）。
func killOrTimeoutChild(t *testing.T, match func(args []string) bool, what string) int {
	t.Helper()
	pid, err := findDirectChildPid(t, match)
	if err != nil {
		t.Fatalf("定位%s子进程失败：%v", what, err)
	}
	return pid
}

// withMinimalVenvTimeout 把生产源文件里的硬超时常量替换成给定预算；用于 -overlay
// 测试构建。匹配不到或匹配多处都直接失败，避免生产常量变化后用例悄悄失去约束。
func withMinimalVenvTimeout(source []byte, budget time.Duration) ([]byte, error) {
	matches := venvTimeoutLine.FindAllSubmatchIndex(source, -1)
	if len(matches) != 1 {
		return nil, fmt.Errorf("生产超时常量 VenvCommandTimeout 命中 %d 处，期望 1 处"+
			"（internal/pyop/venv.go 的常量形状变化时需同步更新本用例）", len(matches))
	}
	replacement := []byte(fmt.Sprintf("${1}time.Duration(%d)", int64(budget)))
	return venvTimeoutLine.ReplaceAll(source, replacement), nil
}
