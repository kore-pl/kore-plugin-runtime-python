//go:build linux

// 真实 cgroup 内存软限用例（task-169 重写）：资源红线是目标，不是斩杀线。
//
// 旧实现用 systemd 瞬时 scope 施加 MemoryMax=32M + MemorySwapMax=0，让 ensurepip
// 撞上硬限触发内核 memcg OOM（python 被 SIGKILL），并断言 137 / oom_kill≥1。这与
// 「被动被杀在任何情况下都不允许」冲突。
//
// 新实现只施加 memory.high 软限（公共基础设施见 cgroup_softlimit_test.go）：
//  1. 在当前进程所属 cgroup 的可写祖先上直接建委派子树（不经 systemd-run），
//     memory.max / memory.swap.max 显式钉在 max——内核没有可执行的斩杀线；
//  2. PATH 缝注入的 python3 包装器先把自己登记进子树，再把软限设为
//     「当前用量 + 4 MiB」后 exec 真实解释器，保证 venv 子进程从启动起就在软限内；
//  3. 观测到高水位事件后把软限升到 64 MiB（仍无硬限），让 venv 正常完成；
//  4. 生产 venv.create 照常执行，断言 high ≥ 1、oom / oom_kill 恒为 0；结果要么
//     成功且 venv 可用，要么返回可读错误，绝不静默成功、也绝不靠内核杀进程造故障。
//
// 依赖 cgroup v2 + 已委派 memory 控制器的祖先；环境不具备时 skip 并打印原因。
// 真实注入仍由 KORE_REAL_FAULT=1 门控，单独验收命令：
// `KORE_REAL_FAULT=1 go test -count=1 -run TestRealCgroup ./tests/fault/`
package fault

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// cgroupSoftHeadroom 是软限余量：python 解释器启动就会越过它，必然触发高水位节流，
	// 但 memory.high 不会杀进程。
	cgroupSoftHeadroom = 4 << 20
	// cgroupRelaxedHigh 是观测到高水位后放开到的软限：给 venv 足够空间完成，
	// 同时保持「非 max」让后续 python3 包装器不再重复收紧。
	cgroupRelaxedHigh = 64 << 20
)

// relaxMemoryHigh 把软限升到指定值（仍无硬限），让被节流的分配继续推进。
func relaxMemoryHigh(t *testing.T, dir string, value int64) {
	t.Helper()
	want := strconv.FormatInt(value, 10)
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte(want), 0); err != nil {
		t.Fatalf("写 memory.high=%s 失败: %v", want, err)
	}
}

// waitHighThenOutcome 轮询内核高水位事件：一旦观测到就把软限升到 64 MiB（仍无硬限），
// 再在预算内收取方法结果。这样节流只持续到事件被观测到为止，不会把生产调用长时间
// 卡在回收窗口里；同时用例仍拿到「软限真的触发」的内核证据。
func waitHighThenOutcome(t *testing.T, dir string, out <-chan pyopOutcome) pyopOutcome {
	t.Helper()
	deadline := time.Now().Add(realCallBudget)
	released := false
	for {
		if !released && readCgroupEvents(t, dir).High >= 1 {
			relaxMemoryHigh(t, dir, cgroupRelaxedHigh)
			released = true
		}
		select {
		case outcome := <-out:
			if !released {
				t.Fatalf("venv.create 在软限触发前结束：memory.events high=0，用例未验证到节流")
			}
			return outcome
		case <-time.After(20 * time.Millisecond):
			if time.Now().After(deadline) {
				relaxMemoryHigh(t, dir, cgroupRelaxedHigh)
				t.Fatalf("venv.create 在 %s 内未返回（挂住；高水位已观测=%v）", realCallBudget, released)
			}
		}
	}
}

// writePythonWrapper 把 python3 包成「先进子树、再设软限、最后 exec 真解释器」的入口。
// 生产 realVenvManager 经 PATH 解析 python3，因此不需要改任何生产 argv。
func writePythonWrapper(t *testing.T, dir, cgroupDir, python3 string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$$" > %s
if [ "$(cat %s)" = "max" ]; then
  cur=$(cat %s)
  echo $((cur + %d)) > %s
fi
exec %s "$@"
`, quoteShellArg(filepath.Join(cgroupDir, "cgroup.procs")),
		quoteShellArg(filepath.Join(cgroupDir, "memory.high")),
		quoteShellArg(filepath.Join(cgroupDir, "memory.current")),
		cgroupSoftHeadroom,
		quoteShellArg(filepath.Join(cgroupDir, "memory.high")),
		quoteShellArg(python3))
	return writeExecutable(t, filepath.Join(dir, "python3"), body)
}

// TestRealCgroupMemoryHighVenvCreate 真实 cgroup 内存软限（venv.create 路径）：
// 委派子树内先收紧 memory.high，观测到节流后放开；生产 venv.create 照常执行。
// 断言内核高水位节流真的发生、oom/oom_kill 恒为 0，且生产结果要么成功可用、
// 要么返回可读错误。
func TestRealCgroupMemoryHighVenvCreate(t *testing.T) {
	requireRealFault(t)
	python3 := requireBin(t, "python3", "复现命令 `python3 -m venv <dir>`")
	cgroupDir := createFaultCgroup(t, "runtime-python")

	root := t.TempDir()
	target := filepath.Join(root, "venvs", "soft-limit")
	wrapperDir := t.TempDir()
	writePythonWrapper(t, wrapperDir, cgroupDir, python3)
	// PATH 缝注入：生产 realVenvManager 解析 python3 时命中包装器 → 进入委派子树。
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	params := fmt.Sprintf(`{"path":%s}`, quoteJSON(target))
	outcome := waitHighThenOutcome(t, cgroupDir, callPyopAsync("runtime-python.venv.create", params, root))

	// 内核事实：软限真的触发（节流 / 回收），但没有任何 OOM 斩杀。
	events := readCgroupEvents(t, cgroupDir)
	if events.High < 1 {
		t.Fatalf("memory.events high=%d，期望 ≥1（软限未触发，用例没有验证到节流）\n%s",
			events.High, events.raw)
	}
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}

	if outcome.perr != nil {
		// 失败必须可读：不得返回结果体、message 不得为空。
		if outcome.raw != nil {
			t.Fatalf("失败时不得返回结果体：%s", outcome.raw)
		}
		if strings.TrimSpace(outcome.perr.Message) == "" {
			t.Fatalf("错误码 %q 带空 message：错误不可读", outcome.perr.Code)
		}
		t.Logf("软限下 venv.create 返回可读失败 %s：%s", outcome.perr.Code, outcome.perr.Message)
	} else {
		// 成功必须真实可用，杜绝「静默成功」。
		if _, err := os.Stat(filepath.Join(target, "bin", "python")); err != nil {
			t.Fatalf("venv.create 报成功但目标不可用（静默成功）：%v；raw=%s", err, outcome.raw)
		}
		t.Logf("软限下 venv.create 成功且 venv 可用：%s", target)
	}

	if pids := cgroupPids(cgroupDir); len(pids) != 0 {
		t.Fatalf("venv.create 结束后子树仍有残留进程：%v", pids)
	}
	// 生产实现不制造临时目录：venvs/ 下若有目录，只能是本用例目标。
	if entries, err := os.ReadDir(filepath.Join(root, "venvs")); err == nil {
		for _, entry := range entries {
			if entry.Name() != "soft-limit" {
				t.Fatalf("venvs 下出现多余目录：%v", namesOfEntries(entries))
			}
		}
	}
	t.Logf("软限事实：memory.high=%s high=%d（节流次数）oom=%d oom_kill=%d；venv 路径 %s 无残留进程",
		readTrimmed(t, filepath.Join(cgroupDir, "memory.high")), events.High, events.OOM, events.OOMKill, target)
}

// readTrimmed 读取小文本文件并去空白（失败返回空串，仅用于日志）。
func readTrimmed(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// quoteShellArg 把路径单引号转义，嵌入 sh 命令时保持字面量。
func quoteShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
