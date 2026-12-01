//go:build linux

// 真实 cgroup OOM 用例：生产 venv.create 的 python3 子进程被送进 systemd 用户会话的
// 瞬时 scope（PATH 缝注入 wrapper：python3 → systemd-run --scope），scope 上施加
// MemoryMax=32M + MemorySwapMax=0 + OOMPolicy=continue；venv.ensurepip 的真实 pip
// 子进程在 scope 内分配内存撞上内核 memcg 上限，被 OOM killer 以 SIGKILL 终止。
// 断言：
//  1. 生产方法返回可读的 E_INTERNAL（命令失败分支），不是静默成功、不是超时；
//  2. 内核事实可查：scope 内 memory.max=33554432、memory.swap.max=0、
//     memory.events oom/oom_kill ≥1、python 退出状态 137（128+SIGKILL）或 1
//     （ensurepip 子进程被 OOM 杀死后 python 以错误退出，本机实测为 1）；
//  3. 瞬时 scope 无残留（单元 not-found、cgroup 目录消失）。
//
// OOMPolicy=continue 是必须的：systemd 在 scope 发生 OOM 后默认会把单元置为 failed
// 并向剩余进程发 SIGTERM，continue 让单元留在运行态，wrapper 里的 shell 才能把
// memory.events 与 python 退出状态落盘。
//
// 依赖 systemd 用户管理器（systemd-run --user）与 python3；环境不具备时
// skip 并打印复现命令与原文——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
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

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realCgroupMemoryMax 是瞬时 scope 的内存上限（与任务口径一致）。
	realCgroupMemoryMax = "32M"
	// realCgroupMemoryBytes 是 32M 的字节数，用于核对 scope 内 memory.max 实际生效值。
	realCgroupMemoryBytes = 32 << 20
	// realCgroupKilledStatus 是 shell 观察到的「子进程被 SIGKILL 终止」退出状态（128+9）。
	realCgroupKilledStatus = 137
	// realCgroupSettleBudget 是等待瞬时 scope 回收的上限。
	realCgroupSettleBudget = 5 * time.Second
)

// cgroupSupport 是 cgroup 用例依赖的两个用户态命令绝对路径。
type cgroupSupport struct {
	systemdRun string
	systemctl  string
}

// cgroupEvidence 是 wrapper 在 scope 内写下的取证：全部来自 /proc 与 /sys/fs/cgroup。
type cgroupEvidence struct {
	unit          string
	cgroup        string
	memoryMax     string
	memorySwapMax string
	pyStatus      int
	oom           int
	oomKill       int
	raw           string
}

// requireCgroupSupport 做真实注入前的环境探测：门控、命令、用户会话变量、cgroup v2，
// 并在一个一次性 scope 上核对 MemoryMax=32M / MemorySwapMax=0 确实生效。
// 任何一项不满足都 skip 并打印原因与复现命令，不把环境缺失伪装成通过。
func requireCgroupSupport(t *testing.T) cgroupSupport {
	t.Helper()
	requireRealFault(t)
	support := cgroupSupport{
		systemdRun: requireBin(t, "systemd-run",
			"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- python3 -m venv <dir>`"),
		systemctl: requireBin(t, "systemctl",
			"复现命令 `systemctl --user show <unit>.scope -p LoadState`"),
	}
	requireBin(t, "python3", "复现命令 `python3 -m venv <dir>`")

	xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	dbus := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if xdg == "" || dbus == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`",
			xdg, dbus))
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 cgroup v2 的 memory.max 与 memory.events",
			err, stat.Type))
	}

	// 预检：用户管理器可达，且 scope 上两个内存属性真的落进 cgroup。
	probeUnit := realCgroupUnitName("probe")
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+probeUnit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue",
		"--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（退出 %v；原文：%s）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			err, lastLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(realCgroupMemoryBytes) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 的 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, realCgroupMemoryBytes, lastLine(string(out))))
	}
	return support
}

// realCgroupUnitName 生成唯一的瞬时 scope 名（scope 结束后 systemd 自动卸载）。
func realCgroupUnitName(kind string) string {
	return fmt.Sprintf("kore-fault-runtime-python-%s-%d-%d", kind, os.Getpid(), time.Now().UnixNano())
}

// writeCgroupWrapper 把 systemd-run 包成 python3 入口：生产 realVenvManager 经 PATH
// 解析 python3，wrapper 负责把执行环境带进 systemd-run 用户 scope（XDG/DBUS 显式透传）。
func writeCgroupWrapper(t *testing.T, dir, unit, standIn string, support cgroupSupport) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
export XDG_RUNTIME_DIR='%s'
export DBUS_SESSION_BUS_ADDRESS='%s'
exec '%s' --user --quiet --collect --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- '%s'
`, os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("DBUS_SESSION_BUS_ADDRESS"),
		support.systemdRun, unit, realCgroupMemoryMax, standIn)
	return writeExecutable(t, filepath.Join(dir, "python3"), body)
}

// writeCgroupStandIn 写出 scope 内的真实工作负载脚本：先记录自身 cgroup 与限额
// （证明它在 scope 内），再以生产同款 argv 跑真实 python3 -m venv，最后把退出状态
// 与 memory.events 落盘，并以该状态退出——生产执行路径看到的必须是一次命令失败。
func writeCgroupStandIn(t *testing.T, dir, unit, target, evidence, python3 string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup)
{
  echo "unit=%s"
  echo "cgroup=$cgroup_path"
  echo "memory.max=$(cat "/sys/fs/cgroup$cgroup_path/memory.max" 2>/dev/null)"
  echo "memory.swap.max=$(cat "/sys/fs/cgroup$cgroup_path/memory.swap.max" 2>/dev/null)"
} >> '%s'
%s -m venv '%s'
status=$?
echo "py_status=$status" >> '%s'
while IFS= read -r evline; do printf '%%s\n' "$evline"; done < "/sys/fs/cgroup$cgroup_path/memory.events" 2>/dev/null >> '%s'
exit $status
`, unit, evidence, python3, target, evidence, evidence)
	return writeExecutable(t, filepath.Join(dir, "venv-oom-standin.sh"), body)
}

// readCgroupEvidence 解析 wrapper 落盘的取证文件；缺字段保留零值，由断言报出。
func readCgroupEvidence(t *testing.T, path string) cgroupEvidence {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 cgroup 取证文件失败（wrapper 未在 scope 内启动？）：%v", err)
	}
	evidence := cgroupEvidence{raw: string(data)}
	for _, line := range strings.Split(evidence.raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			switch key {
			case "unit":
				evidence.unit = value
			case "cgroup":
				evidence.cgroup = value
			case "memory.max":
				evidence.memoryMax = value
			case "memory.swap.max":
				evidence.memorySwapMax = value
			case "py_status":
				evidence.pyStatus = atoiOrZero(value)
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "oom":
			evidence.oom = atoiOrZero(fields[1])
		case "oom_kill":
			evidence.oomKill = atoiOrZero(fields[1])
		}
	}
	return evidence
}

// atoiOrZero 解析失败时返回 0，让断言给出原始取证而不是解析崩溃。
func atoiOrZero(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return value
}

// assertCgroupOOM 断言内核事实，而不是只看 Go 侧错误文案：
// scope 限额生效、python 子进程确实被内核 OOM 终止、memory.events 记录了 OOM。
func assertCgroupOOM(t *testing.T, evidence cgroupEvidence, unit string) {
	t.Helper()
	if evidence.unit != unit {
		t.Fatalf("取证 unit=%q，期望 %q（wrapper 跑在了别的 scope）；取证：\n%s", evidence.unit, unit, evidence.raw)
	}
	if !strings.Contains(evidence.cgroup, unit) {
		t.Fatalf("wrapper cgroup=%q 不含 unit %q（不在目标 scope 内）；取证：\n%s", evidence.cgroup, unit, evidence.raw)
	}
	if want := strconv.Itoa(realCgroupMemoryBytes); evidence.memoryMax != want {
		t.Fatalf("scope 内 memory.max=%q，期望 %q（限额未生效，OOM 断言不成立）；取证：\n%s",
			evidence.memoryMax, want, evidence.raw)
	}
	if evidence.memorySwapMax != "0" {
		t.Fatalf("scope 内 memory.swap.max=%q，期望 \"0\"（swap 未禁用时匿名内存被换出，不会 OOM）；取证：\n%s",
			evidence.memorySwapMax, evidence.raw)
	}
	if evidence.pyStatus != realCgroupKilledStatus && evidence.pyStatus != 1 {
		t.Fatalf("scope 内 python 退出状态=%d，期望 %d（128+SIGKILL=9，python 本体被杀）或 1（ensurepip 子进程被 OOM 杀死后 python 以错误退出，本机实测形态）；取证：\n%s",
			evidence.pyStatus, realCgroupKilledStatus, evidence.raw)
	}
	if evidence.oom < 1 || evidence.oomKill < 1 {
		t.Fatalf("memory.events oom=%d oom_kill=%d，期望均 ≥1（内核 OOM 未发生）；取证：\n%s",
			evidence.oom, evidence.oomKill, evidence.raw)
	}
}

// assertCgroupScopeGone 断言瞬时 scope 无残留：单元 LoadState=not-found、不在
// list-units --all 里、cgroup 目录已消失；三者任一不满足都算残留。
func assertCgroupScopeGone(t *testing.T, systemctl, unit, cgroupPath string) {
	t.Helper()
	deadline := time.Now().Add(realCgroupSettleBudget)
	var (
		loadState  string
		cgroupStat string
	)
	for {
		loadState = systemctlValue(t, systemctl, unit+".scope", "LoadState")
		_, statErr := os.Stat("/sys/fs/cgroup" + cgroupPath)
		cgroupStat = fmt.Sprint(statErr)
		if loadState == "not-found" && errors.Is(statErr, os.ErrNotExist) {
			out, err := exec.Command(systemctl, "--user", "--no-pager", "--no-legend",
				"list-units", "--all", "--type=scope").CombinedOutput()
			if err != nil {
				t.Fatalf("枚举用户 scope 失败：%v（原文：%s）", err, lastLine(string(out)))
			}
			if !strings.Contains(string(out), unit) {
				return
			}
			loadState = "listed"
		}
		if time.Now().After(deadline) {
			t.Fatalf("瞬时 scope 残留：%s.scope LoadState=%s，cgroup 目录 %s stat=%s（期望 not-found 且目录不存在）",
				unit, loadState, "/sys/fs/cgroup"+cgroupPath, cgroupStat)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// systemctlValue 读取 systemd 单元属性（单元不存在时返回 not-found，不报错）。
func systemctlValue(t *testing.T, systemctl, unit, property string) string {
	t.Helper()
	out, err := exec.Command(systemctl, "--user", "show", unit,
		"--property", property, "--value").Output()
	if err != nil {
		t.Fatalf("systemctl --user show %s --property %s 失败：%v", unit, property, err)
	}
	return strings.TrimSpace(string(out))
}

// resetFailedScope 是失败路径的兜底清理：--collect 正常会卸载单元，
// 这里只处理断言中途失败等异常路径，避免给宿主留下 failed 记录。
func resetFailedScope(t *testing.T, systemctl, unit string) {
	t.Helper()
	_ = exec.Command(systemctl, "--user", "reset-failed", unit+".scope").Run()
}

// TestRealCgroupOOMVenvCreate 真实 cgroup OOM（venv.create 路径）：生产 venv.create
// 经 PATH 缝把 python3 子进程送进 32M 瞬时 scope，ensurepip 的真实 pip 在 scope 内
// 被内核 OOM killer SIGKILL → venv.create 返回可读的 E_INTERNAL，scope 无残留。
func TestRealCgroupOOMVenvCreate(t *testing.T) {
	support := requireCgroupSupport(t)

	root := t.TempDir()
	target := filepath.Join(root, "venvs", "cgroup-oom")
	unit := realCgroupUnitName("venv")
	evidencePath := filepath.Join(root, "evidence-oom.txt")
	python3 := requireBin(t, "python3", "")
	standIn := writeCgroupStandIn(t, root, unit, target, evidencePath, python3)
	wrapperDir := t.TempDir()
	writeCgroupWrapper(t, wrapperDir, unit, standIn, support)
	t.Cleanup(func() { resetFailedScope(t, support.systemctl, unit) })

	// PATH 缝注入：生产 realVenvManager 解析 python3 时命中 wrapper → systemd scope。
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	params := fmt.Sprintf(`{"path":%s}`, quoteJSON(target))
	outcome := awaitOutcome(t, callPyopAsync("runtime-python.venv.create", params, root))

	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "python3", "命令执行失败")
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("cgroup OOM 落到超时分支（内核 OOM 应当立即返回）：%q", outcome.perr.Message)
	}

	// 无可用半成品：被 OOM 的 venv.create 不可能产出 bin/pip。
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		if _, err := os.Stat(filepath.Join(target, "bin", "pip")); err == nil {
			t.Fatalf("OOM 后目标目录仍有可用 bin/pip（ensurepip 不可能成功）")
		}
	}
	// 生产实现不制造临时目录：venvs/ 下若有目录，只能是本用例目标
	//（OOM 早于 os.makedirs 时 venvs/ 为空，同样是合法真实形态）。
	venvEntries, err := os.ReadDir(filepath.Join(root, "venvs"))
	if err != nil {
		t.Fatalf("读 venvs 失败：%v", err)
	}
	for _, entry := range venvEntries {
		if entry.Name() != "cgroup-oom" {
			t.Fatalf("venvs 下出现多余目录：%v", namesOfEntries(venvEntries))
		}
	}

	evidence := readCgroupEvidence(t, evidencePath)
	assertCgroupOOM(t, evidence, unit)
	assertCgroupScopeGone(t, support.systemctl, unit, evidence.cgroup)

	t.Logf("真实 cgroup OOM 证据（venv.create）：scope=%s memory.max=%s memory.swap.max=%s；"+
		"python 退出状态 %d（137=SIGKILL / 1=ensurepip 子进程被 OOM 杀死后 python 以错误退出），memory.events oom=%d oom_kill=%d；"+
		"venv.create 返回 %s（%q）；目标目录无 bin/pip；venvs/ 零多余目录；scope 无残留",
		evidence.cgroup, evidence.memoryMax, evidence.memorySwapMax,
		evidence.pyStatus, evidence.oom, evidence.oomKill,
		outcome.perr.Code, outcome.perr.Message)
}
