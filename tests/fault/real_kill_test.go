//go:build linux

// 真实 SIGKILL 用例：真实 python 子进程（生产 realVenvManager 经 exec.CommandContext
// 拉起的 python3 -m venv / <venv>/bin/pip）在执行中途被测试从外部 kill -9（等价于
// 内核 OOM killer / 运维强杀），断言：
//  1. 生产方法返回可读错误、绝不静默成功；错误信息带 exec 侧的信号死亡事实
//     "signal: killed"（Go os/exec 对被信号终止进程的唯一表述）；
//  2. 生产 runner 已 Wait 回收该 PID（kill(pid,0)=ESRCH）；
//  3. pip 路径：venv 本体（bin/pip、pyvenv.cfg）完好，同一 venv 立即重试可安装成功，
//     pip.list 能读到包——即 pip_kill_recovery 场景的真实版。
//
// 子进程定位：/proc 扫描 ppid==测试进程 且 argv 含唯一 venv 路径，2ms 步进，
// python 子进程存活数百毫秒以上，必然在死亡前命中。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestRealKill9VenvCreateReadableFailure 真实 SIGKILL（venv.create 路径）：
// python3 -m venv 执行中途被 kill -9 → 生产 venv.create 返回可读错误 + 进程被回收。
func TestRealKill9VenvCreateReadableFailure(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "python3", "复现命令 `python3 -m venv <dir>` + `kill -9 <python pid>`")

	root := t.TempDir()
	target := filepath.Join(root, "venvs", "kill9-target")
	params := fmt.Sprintf(`{"path":%s}`, quoteJSON(target))
	out := callPyopAsync("runtime-python.venv.create", params, root)

	// venv.create 的真实子进程 argv = [python3, -m, venv, <target>]，目标路径是唯一标记。
	pid := killDirectChild(t, func(args []string) bool {
		return argsContain(args, target) && argsContain(args, "-m") && argsContain(args, "venv")
	}, "venv.create 的 python")

	outcome := awaitOutcome(t, out)
	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "python3", "signal: killed")
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("错误落到超时分支，说明子进程不是被 SIGKILL 终止的：%q", outcome.perr.Message)
	}
	requireProcessReaped(t, pid)

	// kill 发生在 ensurepip 完成之前：目标目录即便已建出，也不可能有可用的 bin/pip。
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		if _, err := os.Stat(filepath.Join(target, "bin", "pip")); err == nil {
			t.Fatalf("中途被 kill -9 的 venv.create 不应产出可用 bin/pip（venv 已完整，说明 kill 晚于完成）")
		}
	}
	// 生产实现不制造临时目录：venvs/ 下若有目录，只能是本用例目标
	//（kill 早于 os.makedirs 时 venvs/ 为空，同样是合法真实形态）。
	venvEntries, err := os.ReadDir(filepath.Join(root, "venvs"))
	if err != nil {
		t.Fatalf("读 venvs 失败：%v", err)
	}
	for _, entry := range venvEntries {
		if entry.Name() != "kill9-target" {
			t.Fatalf("venvs 下出现多余目录：%v", namesOfEntries(venvEntries))
		}
	}

	t.Logf("真实 SIGKILL 证据（venv.create）：真实 python 子进程 pid=%d 被 kill -9；"+
		"venv.create 返回 %s（%q）；结果体为空；kill(pid,0)=ESRCH；venvs/ 零多余目录",
		pid, outcome.perr.Code, outcome.perr.Message)
}

// TestRealKill9PipInstallVenvIntactAndRetry 真实 SIGKILL（pip.install 路径 + 恢复）：
// 真实 venv + 真实 pip 子进程（本地 wheel 离线安装）执行中途被 kill -9 → 可读错误、
// venv 本体完好、同一 venv 立即重试安装成功且 pip.list 可读。
func TestRealKill9PipInstallVenvIntactAndRetry(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "python3", "复现命令 `python3 -m venv <dir>` + `<venv>/bin/pip install …` + `kill -9 <pip pid>`")

	root := t.TempDir()
	venv := filepath.Join(root, "venvs", "fault")

	// 前置：真实 venv 由生产路径创建（exec=nil），并确认 bin/pip 存在。
	raw, perr := pyop.Call("runtime-python.venv.create", json.RawMessage(`{"path":`+quoteJSON(venv)+`}`), root, nil)
	if perr != nil {
		t.Fatalf("创建真实 venv 失败：%+v", perr)
	}
	var created pyop.VenvCreateResult
	if err := json.Unmarshal(raw, &created); err != nil || !created.Created {
		t.Fatalf("venv.create 应返回 created=true：%s（err=%v）", raw, err)
	}
	if _, err := os.Stat(filepath.Join(venv, "bin", "pip")); err != nil {
		t.Fatalf("真实 venv 缺少 bin/pip：%v", err)
	}

	// 离线安装通道：PIP_NO_INDEX=1 + PIP_FIND_LINKS 指向本地 wheel（pip 子进程经
	// envWithPath 继承），pip/venv/解包全部真实，只是包源从 PyPI 换成本地文件。
	wheelDir, spec := buildLocalWheel(t)
	t.Setenv("PIP_NO_INDEX", "1")
	t.Setenv("PIP_FIND_LINKS", wheelDir)

	params := fmt.Sprintf(`{"venv_path":%s,"packages":[%s]}`, quoteJSON(venv), quoteJSON(spec))
	out := callPyopAsync("runtime-python.pip.install", params, root)

	// pip 子进程 argv 含 venv 路径与 install 子命令（venv.create 的 argv 无 install）。
	pid := killDirectChild(t, func(args []string) bool {
		return argsContain(args, venv) && argsContain(args, "install")
	}, "pip.install 的 pip")

	outcome := awaitOutcome(t, out)
	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "pip", "signal: killed")
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("错误落到超时分支，说明子进程不是被 SIGKILL 终止的：%q", outcome.perr.Message)
	}
	requireProcessReaped(t, pid)

	// venv 本体未被杀坏：bin/pip 与 pyvenv.cfg 都在，未被删除或改写。
	for _, path := range []string{filepath.Join(venv, "bin", "pip"), filepath.Join(venv, "pyvenv.cfg")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("kill 后 venv 本体丢失 %s: %v", path, err)
		}
	}

	// 恢复路径：同一 venv 立即重试，不重建、不报错、真实装上包。
	rawRetry, perrRetry := pyop.Call("runtime-python.pip.install", json.RawMessage(params), root, nil)
	if perrRetry != nil {
		t.Fatalf("kill 后重试失败：%+v", perrRetry)
	}
	var retried pyop.PipInstallResult
	if err := json.Unmarshal(rawRetry, &retried); err != nil {
		t.Fatalf("解析重试结果：%v", err)
	}
	if retried.VenvPath != venv || len(retried.Packages) != 1 {
		t.Fatalf("重试结果不对：%+v", retried)
	}
	if !strings.Contains(retried.Output, "Successfully installed") {
		t.Fatalf("重试输出未含安装成功事实：%q", retried.Output)
	}

	// pip.list 走真实 pip 读回：包确实装进了同一个 venv。
	rawList, perrList := pyop.Call("runtime-python.pip.list", json.RawMessage(`{"venv_path":`+quoteJSON(venv)+`}`), root, nil)
	if perrList != nil {
		t.Fatalf("kill 后 pip.list 失败：%+v", perrList)
	}
	var listed pyop.PipListResult
	if err := json.Unmarshal(rawList, &listed); err != nil {
		t.Fatalf("解析 pip.list 结果：%v", err)
	}
	found := false
	for _, pkg := range listed.Packages {
		if pkg.Name == "korefaultpkg" && pkg.Version == "1.0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pip.list 未读到 korefaultpkg 1.0：%+v", listed.Packages)
	}

	// 不泄漏临时目录：root 下只有 venvs，venvs 下只有 fault。
	requireStateRootClean(t, root, "fault")

	t.Logf("真实 SIGKILL 证据（pip.install）：真实 venv=%s；pip 子进程 pid=%d 被 kill -9；"+
		"pip.install 返回 %s（%q）；bin/pip 与 pyvenv.cfg 完好；同一 venv 重试成功（output 含 Successfully installed）；"+
		"pip.list 读回 korefaultpkg 1.0；kill(pid,0)=ESRCH；状态根零临时目录",
		venv, pid, outcome.perr.Code, outcome.perr.Message)
}

// argsContain 判断 argv 里是否含有给定参数（精确或包含语义由调用处选择）。
func argsContain(args []string, want string) bool {
	for _, arg := range args {
		if arg == want || strings.Contains(arg, want) {
			return true
		}
	}
	return false
}
