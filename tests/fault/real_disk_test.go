//go:build linux

// 真实 ENOSPC 用例：在 `unshare -rm`（user+mount 命名空间）内挂 64 KiB tmpfs 作为
// 插件状态根，生产 venv.create 的真实 python3 -m venv 在写 venv 时撞上内核 ENOSPC。
// 断言：
//  1. 控制组：同一 tmpfs 上直接写 512 KiB 必须得到 syscall.ENOSPC（证明限额生效）；
//  2. 生产 venv.create 返回可读的 E_INTERNAL（"命令执行失败（python3）: exit status 1"
//     ——生产 runVenvCommand 对非零退出的真实映射），且目标目录里没有 bin/pip；
//  3. 佐证：同一 argv 的 python3 -m venv 直接复跑，stderr 含内核 errno 原文
//     "No space left on device"（生产路径丢弃子进程 stderr，这里用同 argv 取证）。
//
// 挂 tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行本用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。tmpfs 只存在于子命名空间，宿主零残留。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的状态根目录。
	realENOSPCChildEnv = "KORE_PY_REAL_ENOSPC_DIR"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与 python3 -m venv 的前置小写入
	//（目录/符号链接/pyvenv.cfg 共数 KB），远小于 ensurepip 装 pip 需要的 MB 级空间。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodBytes 是控制组写入的字节数（512 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodBytes = 512 << 10

	// realENOSPCFillBytes 是留给生产路径的填充量：写 16 KiB 后仍剩 ~48 KiB，
	// 足够 venv 前置写入、必然在 ensurepip 阶段撞上 ENOSPC。
	realENOSPCFillBytes = 16 << 10
)

// TestRealENOSPCTmpfsVenvCreate 真实 ENOSPC（方法级）：64 KiB tmpfs 状态根上，
// 生产 venv.create 的真实 python3 -m venv 写满文件系统 → 内核 ENOSPC → 可读错误。
// 无命名空间环境变量时是父用例（探测 + 复跑子用例）；有则直接跑子断言。
func TestRealENOSPCTmpfsVenvCreate(t *testing.T) {
	requireRealFault(t)
	if mountDir := os.Getenv(realENOSPCChildEnv); mountDir != "" {
		requireENOSPCVenvCreate(t, mountDir)
		return
	}

	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	sh := requireBin(t, "sh", "复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 512 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=512
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			errText(probeErr)+"；原文："+lastLine(string(probeOut))+"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产 venv.create 路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, "^TestRealENOSPCTmpfsVenvCreate$")
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	// 退出码 0 不足以证明实跑：必须带证据标记（skip 不等于通过）。
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastLine(string(childOut)))
}

// requireENOSPCVenvCreate 是命名空间内的子断言：在挂了 64 KiB tmpfs 的状态根上走
// 生产 venv.create 真实路径，断言内核 ENOSPC 被读成可读错误、无可用半成品。
func requireENOSPCVenvCreate(t *testing.T, mountDir string) {
	t.Helper()

	// 证据 0：目录容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(mountDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", mountDir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("状态根容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 证据 1：控制组——内核对本目录的 512 KiB 写入真的返回 ENOSPC。
	probePath := filepath.Join(mountDir, "kernel-probe.bin")
	writeErr := os.WriteFile(probePath, make([]byte, realENOSPCFloodBytes), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(writeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：写 %d 字节未返回 ENOSPC，而是 %v", realENOSPCFloodBytes, writeErr)
	}

	// 留出 16 KiB 填充：venv 前置写入（目录/符号链接/pyvenv.cfg，数 KB）能成功，
	// ensurepip 装 pip 需要 MB 级空间，必然在这里撞上内核 ENOSPC。
	filler := filepath.Join(mountDir, "filler.bin")
	if err := os.WriteFile(filler, make([]byte, realENOSPCFillBytes), 0o600); err != nil {
		t.Fatalf("写 %d 字节填充失败（期望能成功）：%v", realENOSPCFillBytes, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filler) })

	// 证据 2：生产 venv.create 路径（exec=nil → 生产真实执行面）。
	// python3 -m venv 的前置写入成功，ensurepip 阶段 ENOSPC → python 非零退出 →
	// runVenvCommand 映射为「命令执行失败（python3）: exit status 1」→ E_INTERNAL。
	target := filepath.Join(mountDir, "state", "venvs", "real")
	params := fmt.Sprintf(`{"path":%s}`, quoteJSON(target))
	raw, perr := pyop.Call("runtime-python.venv.create", json.RawMessage(params), mountDir, nil)
	outcome := pyopOutcome{raw: raw, perr: perr}
	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "python3", "命令执行失败", "exit status 1")
	if strings.Contains(perr.Message, "超时") {
		t.Fatalf("ENOSPC 场景落到超时分支（写失败应当立即返回）：%q", perr.Message)
	}
	// 无可用半成品：目标目录即便建出，bin/pip 也绝不存在（ensurepip 从未成功）。
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		if _, err := os.Stat(filepath.Join(target, "bin", "pip")); err == nil {
			t.Fatalf("ENOSPC 失败后目标目录仍有可用 bin/pip（ensurepip 不可能成功）")
		}
	}
	// 清掉部分建的目录，把空间还给佐证步骤。
	_ = os.RemoveAll(filepath.Join(mountDir, "state"))

	// 证据 3：佐证 A——真实 python 进程直接写 tmpfs 撞内核 ENOSPC，errno 原文出现在
	// python 自己的 traceback 里（venv 路径里 python3.14 的 ensurepip 会捕获 pip 的
	// stderr，"No space left on device" 原文不可靠，故用 python 直写取证内核 errno）。
	python3, lookErr := exec.LookPath("python3")
	if lookErr != nil {
		t.Fatalf("命名空间内找不到 python3：%v", lookErr)
	}
	writeProbe := fmt.Sprintf("open(%s, 'wb').write(b'x'*(512<<10))", quoteJSON(probePath))
	probeOut, probeErr2 := exec.Command(python3, "-c", writeProbe).CombinedOutput()
	_ = os.Remove(probePath)
	if probeErr2 == nil {
		t.Fatalf("佐证 A：python 直写竟成功退出（tmpfs 应仍然接近打满）")
	}
	if !strings.Contains(string(probeOut), "No space left on device") {
		t.Fatalf("佐证 A：python 直写输出未含内核 ENOSPC 原文：\n%s", probeOut)
	}

	// 证据 3：佐证 B——同 argv 的 python3 -m venv 直接复跑，失败点落在 ensurepip
	//（生产 runVenvCommand 丢弃子进程 stderr，这里用同 argv 取证失败形状）。
	corroOut, corroErr := exec.Command(python3, "-m", "venv", filepath.Join(mountDir, "state2", "venvs", "corro")).CombinedOutput()
	if corroErr == nil {
		t.Fatalf("佐证 B：同 argv 复跑竟成功退出（tmpfs 应仍然接近打满）")
	}
	if !strings.Contains(string(corroOut), "ensurepip") {
		t.Fatalf("佐证 B：同 argv 复跑失败点不在 ensurepip（形状不符）：\n%s", corroOut)
	}

	// 清理命名空间内的全部落盘（命名空间本身随子进程退出，宿主零残留）。
	_ = os.RemoveAll(filepath.Join(mountDir, "state2"))

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组 %d 字节写入 → ENOSPC；"+
		"venv.create 返回 %s（%q）且目标目录无 bin/pip；佐证 A：python 直写 → OSError Errno 28 No space left on device；"+
		"佐证 B：同 argv python3 -m venv 复跑失败点在 ensurepip",
		totalBytes, realENOSPCFloodBytes, perr.Code, perr.Message)
}
