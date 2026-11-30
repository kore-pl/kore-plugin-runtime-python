//go:build linux

// 资源耗尽 / 上限边界：
//   - 真实 300 KiB pip 输出洪泛：调用层必须按 64 KiB 上限首尾截断并标记 truncated；
//   - 真实 5s 外部命令超时：慢解释器被跳过、快解释器照常返回（CommandTimeout 真生效）；
//   - venv/pip 的 120s 超时：不真等 120s（会击穿门禁 120s 预算），只断言哨兵错误映射与常量上界；
//   - 扫描条目 200 上限、清单 64 KiB 上限：超限必须显式告警，不静默返回半份结果；
//   - 路径逃逸：白名单外路径、符号链接指向白名单外，全部 E_INVALID（词法层 + 真实层双重校验）。
package boundary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// floodPip 模拟一次“输出洪泛”的 pip install：300000 字节正文，首尾各带唯一标记。
// 用它验证真实子进程输出 → strings.Builder → 64 KiB 首尾截断的整条链路。
const floodPip = `printf 'HEAD-MARK-'
head -c 300000 /dev/zero | tr '\0' 'x'
printf -- '-TAIL-MARK'
exit 0
`

// TestPipOutputFloodTruncated 真实子进程输出 300 KB，断言结果被截断到上限附近、
// 首尾内容保留、truncated=true，且不是被“清空成空串”的假截断。
func TestPipOutputFloodTruncated(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	venvDir := makeFakeVenv(t, state, "flood", floodPip)
	realVenv, err := filepath.EvalSymlinks(venvDir)
	if err != nil {
		t.Fatalf("解析 venv 真实路径失败: %v", err)
	}

	raw, perr := call("runtime-python.pip.install", jsonObject(t, struct {
		VenvPath string   `json:"venv_path"`
		Packages []string `json:"packages"`
	}{VenvPath: venvDir, Packages: []string{"requests==2.31.0"}}), state, nil)
	if perr != nil {
		t.Fatalf("pip.install 输出洪泛时不应报错: code=%s message=%s", perr.Code, perr.Message)
	}
	var result pyop.PipInstallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析 pip.install 结果失败: %v（%s）", err, raw)
	}

	if !result.Truncated {
		t.Fatalf("300000 字节输出必须标记 truncated=true: %+v", result)
	}
	if limit := pyop.MaxPipOutputBytes + 128; len(result.Output) > limit {
		t.Fatalf("截断后长度 %d 超过上限 %d（64 KiB + 标记余量）", len(result.Output), limit)
	}
	if len(result.Output) < pyop.MaxPipOutputBytes/2 {
		t.Fatalf("截断后仅剩 %d 字节，首尾保留策略失效", len(result.Output))
	}
	if !strings.HasPrefix(result.Output, "HEAD-MARK-") {
		t.Fatalf("截断丢掉了头部内容: %q", result.Output[:min(40, len(result.Output))])
	}
	if !strings.HasSuffix(result.Output, "-TAIL-MARK") {
		t.Fatalf("截断丢掉了尾部内容: %q", result.Output[max(0, len(result.Output)-40):])
	}
	if !strings.Contains(result.Output, "输出截断") {
		t.Fatalf("截断标记缺失，用户无法知道输出不完整")
	}
	if result.VenvPath != realVenv {
		t.Fatalf("结果 venv_path=%q，期望真实路径 %q", result.VenvPath, realVenv)
	}
	if !result.NetworkUsed || len(result.Packages) != 1 || result.Packages[0] != "requests==2.31.0" {
		t.Fatalf("结果未回显包列表 / 联网标记: %+v", result)
	}
}

// TestProbeTimeoutSkipsSlowInterpreter 真实 CommandTimeout（5s）生效：
// PATH 上的慢解释器（sleep 6）必须在 5s 超时后跳过，快解释器照常进入结果。
// 如果超时被忽略，慢解释器会在 ~6s 后返回并出现在结果里；两个断言互为对照。
func TestProbeTimeoutSkipsSlowInterpreter(t *testing.T) {
	if testing.Short() {
		t.Skip("-short 下跳过需要真实等待 5s 超时的用例")
	}
	binDir := t.TempDir()
	writeScript(t, filepath.Join(binDir, "python3"), "printf 'Python 3.98.0\\n'\n")
	// 绝对路径：本用例把 PATH 收敛成只有假宿主的目录，PATH 上没有 sleep/head 等外部命令。
	writeScript(t, filepath.Join(binDir, "python"), "exec /bin/sleep 6\n")
	t.Setenv("PATH", binDir)

	started := time.Now()
	result := mustCall[pyop.VersionsResult](t, "runtime-python.versions", `{}`, t.TempDir(), nil)
	elapsed := time.Since(started)

	var fast, slow bool
	for _, item := range result.Versions {
		switch item.Version {
		case "3.98.0":
			fast = true
			if item.Source != pyop.SourcePath || item.Path != filepath.Join(binDir, "python3") {
				t.Fatalf("快解释器来源/路径不对: %+v", item)
			}
		case "3.97.0":
			slow = true
		}
	}
	if !fast {
		t.Fatalf("PATH 上的快解释器未被发现: %+v", result.Versions)
	}
	if slow {
		t.Fatalf("超时解释器仍被收录（超时未生效或未等待超时）: %+v", result.Versions)
	}
	if minimum := pyop.CommandTimeout - time.Second; elapsed < minimum {
		t.Fatalf("探测耗时 %s < %s，慢解释器没有被真正等待到超时（超时判定可能被跳过）",
			elapsed, minimum)
	}
	if elapsed > 30*time.Second {
		t.Fatalf("探测耗时 %s 过长，超时上限未收敛", elapsed)
	}
}

// TestScanEntryLimitTruncates 目录扫描条目超过 MaxScanEntries 时必须返回已收集结果
// 并附「结果可能不完整」告警，不能静默截断。
func TestScanEntryLimitTruncates(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	writeProject(t, state, "acme/root-app")
	for i := 0; i < pyop.MaxScanEntries+40; i++ {
		if err := os.MkdirAll(filepath.Join(state, fmt.Sprintf("d%03d", i)), 0o755); err != nil {
			t.Fatalf("创建扫描目录失败: %v", err)
		}
	}

	result := mustCall[pyop.ProjectsResult](t, "runtime-python.projects",
		`{"root":`+jsonString(t, state)+`}`, state, nil)
	if result.Count != 1 || len(result.Projects) != 1 || result.Projects[0].Name != "acme/root-app" {
		t.Fatalf("超限时应返回已收集的 root 项目: count=%d projects=%+v", result.Count, result.Projects)
	}
	joined := strings.Join(result.Warnings, " | ")
	if !strings.Contains(joined, fmt.Sprintf("扫描条目达到上限 %d", pyop.MaxScanEntries)) {
		t.Fatalf("缺少扫描条目上限告警: %v", result.Warnings)
	}
}

// TestOversizedManifestSkipped 单个清单超过 64 KiB 时跳过并告警（只读上限，防巨大文件）。
func TestOversizedManifestSkipped(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	dir := filepath.Join(state, "big-app")
	payload := "[project]\nname = \"big-app\"\n" + strings.Repeat("# padding padding padding\n", pyop.MaxConfigBytes/20)
	writeFile(t, filepath.Join(dir, "pyproject.toml"), payload, 0o644)

	result := mustCall[pyop.ProjectsResult](t, "runtime-python.projects",
		`{"root":`+jsonString(t, state)+`}`, state, nil)
	if result.Count != 0 || len(result.Projects) != 0 {
		t.Fatalf("超限清单不应产生项目: %+v", result.Projects)
	}
	joined := strings.Join(result.Warnings, " | ")
	if !strings.Contains(joined, fmt.Sprintf("超过 %d 字节", pyop.MaxConfigBytes)) {
		t.Fatalf("缺少清单超限告警: %v", result.Warnings)
	}
}

// TestPathEscapeRejected 路径逃逸（词法越界 + 软链真实越界）必须全部 E_INVALID：
// venv 创建 / 已存在 venv / 隔离扩展前缀 / 守护应用目录。
func TestPathEscapeRejected(t *testing.T) {
	t.Parallel()

	t.Run("venv-create-outside-whitelist", func(t *testing.T) {
		t.Parallel()
		state := t.TempDir()
		escapePath := "/etc/kore-runtime-python-venv"
		raw, perr := call("runtime-python.venv.create",
			`{"path":`+jsonString(t, escapePath)+`}`, state, nil)
		if perr == nil {
			t.Fatalf("白名单外路径应被拒绝，实际返回 %s", raw)
		}
		if perr.Code != pluginapi.E_INVALID || !strings.Contains(perr.Message, "越界") {
			t.Fatalf("期望 E_INVALID + 越界，实际 code=%s message=%q", perr.Code, perr.Message)
		}
		var detail struct {
			Hint          string `json:"hint"`
			RequestedPath string `json:"requested_path"`
		}
		if len(perr.Detail) == 0 {
			t.Fatal("路径越界错误必须带可操作 detail（允许根清单 + 请求路径）")
		}
		if err := json.Unmarshal(perr.Detail, &detail); err != nil {
			t.Fatalf("解析 detail 失败: %v（%s）", err, perr.Detail)
		}
		if detail.RequestedPath != escapePath {
			t.Fatalf("detail.requested_path=%q，期望 %q", detail.RequestedPath, escapePath)
		}
		if !strings.Contains(detail.Hint, "允许根") {
			t.Fatalf("detail.hint 未说明允许根: %q", detail.Hint)
		}
	})

	t.Run("venv-create-symlink-escape", func(t *testing.T) {
		t.Parallel()
		state := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(state, pyop.DefaultVenvSubdir)); err != nil {
			t.Skipf("当前文件系统不支持符号链接: %v", err)
		}
		_, perr := call("runtime-python.venv.create", `{}`, state, nil)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("venvs 软链指向白名单外时应 E_INVALID，实际: %+v", perr)
		}
		if !strings.Contains(perr.Message, "越界") {
			t.Fatalf("错误信息未指明越界: %q", perr.Message)
		}
	})

	t.Run("ext-prefix-symlink-escape", func(t *testing.T) {
		t.Parallel()
		state := t.TempDir()
		global := filepath.Join(state, pyop.DefaultGlobalSubdir)
		if err := os.MkdirAll(global, 0o755); err != nil {
			t.Fatalf("创建 global 目录失败: %v", err)
		}
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(global, "py_ext")); err != nil {
			t.Skipf("当前文件系统不支持符号链接: %v", err)
		}
		_, perr := call("runtime-python.ext.install", `{"packages":["requests"]}`, state, nil)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("扩展前缀软链越界时应 E_INVALID，实际: %+v", perr)
		}
		if !strings.Contains(perr.Message, "状态目录之外") {
			t.Fatalf("错误信息未指明软链逃逸: %q", perr.Message)
		}
	})

	t.Run("pip-install-outside-whitelist", func(t *testing.T) {
		t.Parallel()
		state := t.TempDir()
		outside := t.TempDir()
		writeScript(t, filepath.Join(outside, "bin", "pip"), "exit 0\n")
		_, perr := call("runtime-python.pip.install", jsonObject(t, struct {
			VenvPath string   `json:"venv_path"`
			Packages []string `json:"packages"`
		}{VenvPath: outside, Packages: []string{"requests"}}), state, nil)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("白名单外 venv_path 应 E_INVALID，实际: %+v", perr)
		}
		if !strings.Contains(perr.Message, "越界") {
			t.Fatalf("错误信息未指明越界: %q", perr.Message)
		}
	})

	t.Run("guard-dir-symlink-escape", func(t *testing.T) {
		t.Parallel()
		state := t.TempDir()
		outside := t.TempDir()
		writeFile(t, filepath.Join(outside, "app.py"), "print('ok')\n", 0o644)
		link := filepath.Join(state, "linked-app")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("当前文件系统不支持符号链接: %v", err)
		}
		_, perr := call("runtime-python.guard.add", jsonObject(t, struct {
			Name   string `json:"name"`
			Dir    string `json:"dir"`
			Script string `json:"script"`
		}{Name: "linked-app", Dir: link, Script: "app.py"}), state, nil)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("守护目录软链越界时应 E_INVALID，实际: %+v", perr)
		}
		if !strings.Contains(perr.Message, "越出允许目录") {
			t.Fatalf("错误信息未指明软链越界: %q", perr.Message)
		}
	})
}

// TestTimeoutMappingAndBudgets venv/pip 与扩展命令的 120s 超时不真等（会击穿门禁预算），
// 但哨兵错误必须映射为 E_UPSTREAM 且带上限文案；同时钉住本包依赖的资源常量上界。
func TestTimeoutMappingAndBudgets(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	venvDir := makeFakeVenv(t, state, "slow", "exit 0\n")

	_, perr := call("runtime-python.pip.install", jsonObject(t, struct {
		VenvPath string   `json:"venv_path"`
		Packages []string `json:"packages"`
	}{VenvPath: venvDir, Packages: []string{"requests"}}), state, &fakeRuntime{installErr: pyop.ErrVenvTimeout})
	if perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("pip 超时应映射 E_UPSTREAM，实际: %+v", perr)
	}
	if !strings.Contains(perr.Message, "超时") || !strings.Contains(perr.Message, pyop.VenvCommandTimeout.String()) {
		t.Fatalf("pip 超时文案缺失上限（%s）: %q", pyop.VenvCommandTimeout, perr.Message)
	}

	_, perr = call("runtime-python.ext.install", `{"packages":["requests"]}`, state,
		&fakeExt{installErr: pyop.ErrExtTimeout})
	if perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("扩展安装超时应映射 E_UPSTREAM，实际: %+v", perr)
	}
	if !strings.Contains(perr.Message, "扩展命令超时") || !strings.Contains(perr.Message, pyop.VenvCommandTimeout.String()) {
		t.Fatalf("扩展超时文案缺失上限（%s）: %q", pyop.VenvCommandTimeout, perr.Message)
	}

	// 资源常量上界：改这些值等于放宽本文件的边界断言，必须同步 CHANGELOG / README 与本用例。
	if pyop.MaxPipOutputBytes != 64*1024 {
		t.Fatalf("MaxPipOutputBytes=%d，期望 64 KiB", pyop.MaxPipOutputBytes)
	}
	if pyop.MaxVenvPackages != 50 {
		t.Fatalf("MaxVenvPackages=%d，期望 50", pyop.MaxVenvPackages)
	}
	if pyop.MaxScanEntries != 200 || pyop.MaxConfigBytes != 64*1024 {
		t.Fatalf("扫描/清单上限被改动: MaxScanEntries=%d MaxConfigBytes=%d",
			pyop.MaxScanEntries, pyop.MaxConfigBytes)
	}
	if pyop.CommandTimeout <= 0 || pyop.CommandTimeout > 10*time.Second {
		t.Fatalf("CommandTimeout=%s 不在 (0, 10s] 内", pyop.CommandTimeout)
	}
	if pyop.VenvCommandTimeout <= 0 || pyop.VenvCommandTimeout > 5*time.Minute {
		t.Fatalf("VenvCommandTimeout=%s 不在 (0, 5m] 内", pyop.VenvCommandTimeout)
	}
}
