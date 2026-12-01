//go:build linux

// 真实故障套件（task-169）的公共夹具：环境门控、skip 原文打印、真实执行面调用、
// python 子进程定位与回收取证、本地 wheel 构建。
//
// 四类真实注入——真实 python 子进程 SIGKILL（venv.create / pip.install 两条执行路径，
// 含 pip 被杀后同 venv 重试恢复）、真实内核 ENOSPC（64 KiB tmpfs 打写）、
// 真实 cgroup OOM（systemd 用户瞬时 scope MemoryMax=32M）、真实慢子进程由生产预算
// 终止——全部由 KORE_REAL_FAULT=1 门控：未开启时 `go test ./tests/fault/...` 只跑
// 既有进程内用例，真实用例打印 skip 原因（含复现命令）后跳过。skip 不是通过；
// 真实注入由 `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
//
// 真实执行面约定：pyop.Call 一律 exec 传 nil（生产 NewExecutor + realVenvManager），
// 断言的是生产代码对真实内核/子进程事实的结构化映射；注入故障靠物理手段（kill -9 /
// tmpfs 打满 / cgroup 限额 / 慢子进程），不靠进程内的错误构造器。
package fault

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realCallBudget 是注入故障后等待方法收敛的上限：故障方法必须返回，不能挂住。
	realCallBudget = 30 * time.Second

	// realChildFindTimeout 是按 /proc 扫描定位 python 子进程的上限：
	// python3 -m venv / pip 启动后存活数百毫秒以上，2ms 步进的扫描必然命中。
	realChildFindTimeout = 10 * time.Second
)

// requireRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实 python 子进程与生产超时预算/内核 ENOSPC/cgroup OOM）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原始输出）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeExecutable 写一个 0755 的可执行脚本文件，返回其绝对路径。
func writeExecutable(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入可执行脚本 %s 失败：%v", path, err)
	}
	return path
}

// pyopOutcome 是一次 pyop.Call 的返回：协议结果与错误二选一。
type pyopOutcome struct {
	raw  json.RawMessage
	perr *pluginapi.Error
}

// callPyopAsync 在 goroutine 里跑一次 pyop.Call（exec 传 nil → 生产真实执行面）。
// 调用方负责先把真实 python 子进程跑起来、注入故障，再收结果。
func callPyopAsync(method, params, stateRoot string) <-chan pyopOutcome {
	out := make(chan pyopOutcome, 1)
	go func() {
		raw, perr := pyop.Call(method, json.RawMessage(params), stateRoot, nil)
		out <- pyopOutcome{raw: raw, perr: perr}
	}()
	return out
}

// awaitOutcome 在预算内收结果；超时即失败（真实故障注入后方法必须收敛）。
func awaitOutcome(t *testing.T, out <-chan pyopOutcome) pyopOutcome {
	t.Helper()
	select {
	case outcome := <-out:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实故障注入后方法 %s 内未返回（挂住）", realCallBudget)
		return pyopOutcome{}
	}
}

// requireReadableFailure 断言「失败但可读、绝不静默成功」：
// 不得返回结果体、必须有协议错误码、message 非空且含指定片段。
func requireReadableFailure(t *testing.T, outcome pyopOutcome, wantCode string, wantMessage ...string) {
	t.Helper()
	if outcome.perr == nil {
		t.Fatalf("真实故障注入后方法返回成功（静默成功），结果体：%s", outcome.raw)
	}
	if outcome.raw != nil {
		t.Fatalf("失败时不得返回结果体：%s", outcome.raw)
	}
	if outcome.perr.Code != wantCode {
		t.Fatalf("错误码 = %q，期望 %q（message=%q）", outcome.perr.Code, wantCode, outcome.perr.Message)
	}
	if strings.TrimSpace(outcome.perr.Message) == "" {
		t.Fatalf("错误码 %q 带空 message：错误不可读", outcome.perr.Code)
	}
	for _, want := range wantMessage {
		if !strings.Contains(outcome.perr.Message, want) {
			t.Fatalf("错误信息 %q 未含 %q", outcome.perr.Message, want)
		}
	}
}

// requireProcessReaped 断言进程已被生产 runner 的 Wait 回收：kill(pid, 0) 必须是 ESRCH。
func requireProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("真实子进程 pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", pid, err)
	}
}

// findDirectChildPid 按 /proc 扫描定位本进程刚拉起且仍存活的直接子进程：
// ppid 必须等于当前测试进程，argv 由调用方给定的谓词判定（venv 目标路径是唯一标记）。
// python3 -m venv / pip 子进程存活数百毫秒以上，2ms 步进扫描必然在死亡前命中。
func findDirectChildPid(t *testing.T, match func(args []string) bool) (int, error) {
	t.Helper()
	self := os.Getpid()
	deadline := time.Now().Add(realChildFindTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir("/proc")
		if err == nil {
			for _, entry := range entries {
				pid, ok := pidName(entry.Name())
				if !ok {
					continue
				}
				statData, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
				if err != nil {
					continue // 进程刚退出属正常竞争，跳过
				}
				ppid, ok := parsePPid(string(statData))
				if !ok || ppid != self {
					continue
				}
				cmdData, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
				if err != nil {
					continue
				}
				args := argsOf(string(cmdData))
				if match(args) {
					return pid, nil
				}
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("扫描窗口 %s 内未发现匹配的直接子进程", realChildFindTimeout)
	}
	return 0, lastErr
}

// killDirectChild 找到并从外部 kill -9 命中的 python 子进程；先证真再杀，返回 PID。
func killDirectChild(t *testing.T, match func(args []string) bool, what string) int {
	t.Helper()
	pid, err := findDirectChildPid(t, match)
	if err != nil {
		t.Fatalf("定位%s子进程失败：%v", what, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("%s子进程 pid=%d 在注入前已不存在（%v）", what, pid, err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实%s子进程 pid=%d 失败：%v", what, pid, err)
	}
	return pid
}

// pidName 判断 /proc 目录项是否为纯数字 PID。
func pidName(name string) (int, bool) {
	if name == "" {
		return 0, false
	}
	for _, r := range name {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	pid, err := strconv.Atoi(name)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// parsePPid 从 /proc/<pid>/stat 提取父进程 PID（comm 可能含空格，按最后一个 ')' 切）。
func parsePPid(stat string) (int, bool) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 || end+1 >= len(stat) {
		return 0, false
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

// argsOf 把 /proc/<pid>/cmdline 的 NUL 分隔字节流拆成 argv（去掉结尾空 NUL）。
func argsOf(cmdline string) []string {
	return strings.Split(strings.TrimRight(cmdline, "\x00"), "\x00")
}

// buildLocalWheel 构建一个规范的最小 wheel（korefaultpkg-1.0-py3-none-any.whl），
// 让真实 pip 经 PIP_NO_INDEX=1 + PIP_FIND_LINKS 离线安装：pip 子进程、venv、
// 解包落盘全部真实，只有"包内容"是测试自建的（等价于生产从 PyPI 装一个纯 Python 包）。
// 返回 wheel 所在目录与 pip 参数 spec。
func buildLocalWheel(t *testing.T) (string, string) {
	t.Helper()
	const (
		name    = "korefaultpkg"
		version = "1.0"
	)
	dir := t.TempDir()
	spec := name + "==" + version
	entries := map[string]string{
		name + "/__init__.py":                        "VERSION = \"1.0\"\n",
		name + "-" + version + ".dist-info/METADATA": "Metadata-Version: 2.1\nName: " + name + "\nVersion: " + version + "\nSummary: kore runtime-python 真实故障注入本地包\n",
		name + "-" + version + ".dist-info/WHEEL":    "Wheel-Version: 1.0\nGenerator: kore-fault-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
	}
	recordLines := make([]string, 0, len(entries)+1)
	for path, body := range entries {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("建 wheel 目录 %s 失败：%v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("写 wheel 文件 %s 失败：%v", full, err)
		}
		sum := sha256.Sum256([]byte(body))
		digest := base64.RawURLEncoding.EncodeToString(sum[:])
		recordLines = append(recordLines, fmt.Sprintf("%s,sha256=%s,%d", path, digest, len(body)))
	}
	recordPath := name + "-" + version + ".dist-info/RECORD"
	recordLines = append(recordLines, recordPath+",,")
	record := strings.Join(recordLines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(recordPath)), []byte(record), 0o644); err != nil {
		t.Fatalf("写 RECORD 失败：%v", err)
	}
	wheelPath := filepath.Join(dir, name+"-"+version+"-py3-none-any.whl")
	wheel, err := os.Create(wheelPath)
	if err != nil {
		t.Fatalf("创建 wheel 文件失败：%v", err)
	}
	zipWriter := zip.NewWriter(wheel)
	for _, path := range []string{
		name + "/__init__.py",
		name + "-" + version + ".dist-info/METADATA",
		name + "-" + version + ".dist-info/WHEEL",
		recordPath,
	} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
		if err != nil {
			t.Fatalf("读 wheel 源文件 %s 失败：%v", path, err)
		}
		entry, err := zipWriter.Create(path)
		if err != nil {
			t.Fatalf("创建 zip 条目 %s 失败：%v", path, err)
		}
		if _, err := entry.Write(data); err != nil {
			t.Fatalf("写 zip 条目 %s 失败：%v", path, err)
		}
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatalf("收尾 zip 失败：%v", err)
	}
	if err := wheel.Close(); err != nil {
		t.Fatalf("收尾 wheel 文件失败：%v", err)
	}
	return dir, spec
}

// requireStateRootClean 断言状态根零临时残留：root 下只有 venvs/，venvs 下只有指定 venv。
func requireStateRootClean(t *testing.T, root, venvName string) {
	t.Helper()
	rootEntries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("读状态根失败：%v", err)
	}
	if len(rootEntries) != 1 || rootEntries[0].Name() != "venvs" || !rootEntries[0].IsDir() {
		t.Fatalf("状态根出现多余临时目录：%s", namesOfEntries(rootEntries))
	}
	venvEntries, err := os.ReadDir(filepath.Join(root, "venvs"))
	if err != nil {
		t.Fatalf("读 venvs 失败：%v", err)
	}
	if len(venvEntries) != 1 || venvEntries[0].Name() != venvName || !venvEntries[0].IsDir() {
		t.Fatalf("venvs 下出现多余临时目录：%s", namesOfEntries(venvEntries))
	}
}

// namesOfEntries 提取目录项名称，便于失败信息可读。
func namesOfEntries(entries []os.DirEntry) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	return out
}

// lastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// errText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// quoteJSON 把字符串编码成 JSON 字符串字面量（路径含特殊字符时也不拼错）。
func quoteJSON(value string) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic("编码 JSON 字符串失败: " + err.Error())
	}
	return string(data)
}
