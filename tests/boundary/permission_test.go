//go:build linux

// 权限不足边界：真实 chmod 000 注入（非 root 下 EACCES 生效），断言两种正确行为：
//  1. 前置校验读不到 → 明确 E_INVALID（不把“读不到”当成“空结果”）；
//  2. 扫描中的局部不可读 → 跳过 + 明确告警，其余结果照常返回（只读降级契约）。
//
// root 身份会绕过 DAC 权限位，用例显式跳过，避免“root 下永远通过”的假绿。
package boundary

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// requireNonRoot 跳过 root 身份：chmod 000 对 root 无效，用例会假通过。
func requireNonRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root 绕过 DAC 权限位，权限用例在 root 身份下不成立")
	}
}

// TestPermissionDeniedRootRejected root 的父目录不可搜索时，projects / doctor / guard.add
// 都必须在参数校验阶段明确失败（E_INVALID），且错误信息指向 root 字段与权限原因。
func TestPermissionDeniedRootRejected(t *testing.T) {
	t.Parallel()
	requireNonRoot(t)
	state := t.TempDir()
	locked := filepath.Join(state, "locked")
	writeProject(t, filepath.Join(locked, "app"), "acme/locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatalf("chmod 000 %s 失败: %v", locked, err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	root := filepath.Join(locked, "app")
	for _, method := range []string{"runtime-python.projects", "runtime-python.doctor"} {
		_, perr := call(method, `{"root":`+jsonString(t, root)+`}`, state, nil)
		if perr == nil {
			t.Fatalf("%s 在 root 不可访问时应报错，实际成功", method)
		}
		if perr.Code != pluginapi.E_INVALID {
			t.Fatalf("%s 错误码=%q，期望 %q（message=%q）", method, perr.Code, pluginapi.E_INVALID, perr.Message)
		}
		if !strings.Contains(perr.Message, "root") {
			t.Fatalf("%s 错误信息未指明 root 字段: %q", method, perr.Message)
		}
		if lower := strings.ToLower(perr.Message); !strings.Contains(lower, "permission denied") {
			t.Fatalf("%s 错误信息未体现权限拒绝: %q", method, perr.Message)
		}
	}

	// 写路径同样受 root 白名单约束：目录不可用必须在落盘前拒绝。
	_, perr := call("runtime-python.guard.add", jsonObject(t, struct {
		Name   string `json:"name"`
		Dir    string `json:"dir"`
		Script string `json:"script"`
	}{Name: "locked-app", Dir: root, Script: "app.py"}), state, nil)
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("guard.add 对不可访问目录应返回 E_INVALID，实际: %+v", perr)
	}
	if !strings.Contains(perr.Message, "目录不可用") {
		t.Fatalf("guard.add 错误信息未指明目录不可用: %q", perr.Message)
	}
}

// TestPermissionDeniedDirectoryDegraded 扫描过程中目录不可读时：
// 跳过该目录并写明确告警，其余可读项目照常返回——不能把权限错误吞成“没有项目”。
func TestPermissionDeniedDirectoryDegraded(t *testing.T) {
	t.Parallel()
	requireNonRoot(t)
	state := t.TempDir()
	writeProject(t, filepath.Join(state, "readable"), "acme/readable")
	unreadable := filepath.Join(state, "unreadable")
	writeProject(t, unreadable, "acme/unreadable")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatalf("chmod 000 %s 失败: %v", unreadable, err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })

	result := mustCall[pyop.ProjectsResult](t, "runtime-python.projects",
		`{"root":`+jsonString(t, state)+`}`, state, nil)
	if result.Count != 1 || len(result.Projects) != 1 || result.Projects[0].Name != "acme/readable" {
		t.Fatalf("不可读目录应被跳过、只返回可读项目: count=%d projects=%+v", result.Count, result.Projects)
	}
	joined := strings.Join(result.Warnings, " | ")
	if !strings.Contains(joined, "目录不可读") {
		t.Fatalf("缺少「目录不可读」告警: %v", result.Warnings)
	}
	for _, project := range result.Projects {
		if strings.Contains(project.Path, "unreadable") {
			t.Fatalf("不可读目录下的项目被错误收录: %+v", project)
		}
	}
}

// TestPermissionDeniedManifestDegraded 清单文件不可读时跳过该项目并告警，
// 不能把读取失败误判为“不是 Python 项目”。
func TestPermissionDeniedManifestDegraded(t *testing.T) {
	t.Parallel()
	requireNonRoot(t)
	state := t.TempDir()
	dir := filepath.Join(state, "app")
	writeProject(t, dir, "acme/app")
	manifest := filepath.Join(dir, "pyproject.toml")
	if err := os.Chmod(manifest, 0); err != nil {
		t.Fatalf("chmod 000 %s 失败: %v", manifest, err)
	}
	t.Cleanup(func() { _ = os.Chmod(manifest, 0o644) })

	result := mustCall[pyop.ProjectsResult](t, "runtime-python.projects",
		`{"root":`+jsonString(t, state)+`}`, state, nil)
	if result.Count != 0 || len(result.Projects) != 0 {
		t.Fatalf("不可读清单不应产生项目: %+v", result.Projects)
	}
	joined := strings.Join(result.Warnings, " | ")
	if !strings.Contains(joined, "读取 pyproject.toml 失败") {
		t.Fatalf("缺少「读取清单失败」告警: %v", result.Warnings)
	}
	if !strings.Contains(joined, manifest) {
		t.Fatalf("告警未指明具体清单路径 %s: %v", manifest, result.Warnings)
	}
}

// TestPermissionDeniedVenvDirNotSilentEmpty venv 根目录不可读时必须报 E_INTERNAL，
// 而不是返回空列表——空列表会让用户以为环境凭空消失。
func TestPermissionDeniedVenvDirNotSilentEmpty(t *testing.T) {
	t.Parallel()
	requireNonRoot(t)
	state := t.TempDir()
	venvs := filepath.Join(state, pyop.DefaultVenvSubdir)
	writeFile(t, filepath.Join(venvs, "demo", "pyvenv.cfg"), "version = 3.12.9\n", 0o644)
	if err := os.Chmod(venvs, 0); err != nil {
		t.Fatalf("chmod 000 %s 失败: %v", venvs, err)
	}
	t.Cleanup(func() { _ = os.Chmod(venvs, 0o755) })

	raw, perr := call("runtime-python.venv.list", `{}`, state, nil)
	if perr == nil {
		t.Fatalf("venv 根目录不可读时应报错，实际返回: %s", raw)
	}
	if perr.Code != pluginapi.E_INTERNAL {
		t.Fatalf("错误码=%q，期望 %q（message=%q）", perr.Code, pluginapi.E_INTERNAL, perr.Message)
	}
	if !strings.Contains(perr.Message, "执行面失败") {
		t.Fatalf("错误信息未体现执行面失败: %q", perr.Message)
	}
	if lower := strings.ToLower(perr.Message); !strings.Contains(lower, "permission denied") {
		t.Fatalf("错误信息未体现权限拒绝: %q", perr.Message)
	}
}

// TestPermissionDeniedSocketDir UDS 所在目录不可搜索时，插件进程必须按退出码契约失败（1），
// 错误信息指向连接主壳 socket；不允许 panic 或静默挂起。
func TestPermissionDeniedSocketDir(t *testing.T) {
	requireNonRoot(t)
	binary := pluginBinary(t)
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatalf("创建 socket 目录失败: %v", err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatalf("chmod 000 %s 失败: %v", locked, err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	cmd := exec.Command(binary)
	cmd.Env = []string{
		"KORE_PLUGIN_SOCK=" + filepath.Join(locked, "plugin.sock"),
		"KORE_PLUGIN_ID=runtime-python",
		"KORE_PLUGIN_TOKEN=boundary-test",
		"KORE_LOG_LEVEL=error",
		"KORE_PYTHON_ROOT=" + t.TempDir(),
		"HOME=" + t.TempDir(),
		"PATH=/nonexistent",
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("socket 目录无权限时应退出 1，实际 err=%v\nstderr=%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "连接主壳 socket") {
		t.Fatalf("stderr 未指明连接主壳 socket 失败: %s", stderr.String())
	}
}
