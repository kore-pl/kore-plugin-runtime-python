// Package boundary 是 runtime-python 的边界用例集（G-20 production 判据①）。
//
// 四类覆盖，全部真实执行，不用“永远为真”的断言充数：
//   - 异常输入（invalid_input_test.go）：非对象载荷 / 未知字段 / 必填字段缺失 / 注入式包名 /
//     越权与穿越 root；断言明确协议错误码，且出错时必须返回 nil 结果。
//   - 权限（permission_test.go，linux）：真实 chmod 000 的 root 目录 / 项目目录 / 清单文件 /
//     venv 目录 / UDS 目录；断言「明确报错」或「明确降级告警」，不静默吞成空结果。
//   - 资源耗尽（resource_test.go，linux）：真实 300 KiB pip 输出洪泛触发 64 KiB 截断、
//     真实 5s 命令超时（慢解释器被跳过）、扫描条目 200 上限、64 KiB 清单上限、软链路径逃逸。
//   - 并发（concurrency_test.go，linux）：并发版本探测（真实子进程）/ 并发项目扫描 /
//     并发 guard.add 注册（原子落盘、不丢更新）/ 并发 pip.install 输出隔离；-race 由 make race 守护。
//
// 与 tests/fault 的分工：fault 注入四类故障错误（kill/timeout/disk/cgroup）验证错误码映射；
// boundary 只认真实文件系统与真实子进程的行为边界，并显式标注无法在门禁预算内真跑的项：
// venv/pip 的 120s 超时不 sleep 真等，只断言错误映射与常量上界（见 resource_test.go）。
package boundary

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 全包复用一次真实插件二进制：权限用例（UDS 目录不可搜索）必须在进程边界验证退出码契约。
var (
	pluginBuildOnce sync.Once
	pluginBuildDir  string
	pluginBuildPath string
	pluginBuildErr  error
)

// TestMain 在包级用例结束后清理临时构建目录，不在工作区留临时产物。
func TestMain(m *testing.M) {
	code := m.Run()
	if pluginBuildDir != "" {
		_ = os.RemoveAll(pluginBuildDir)
	}
	os.Exit(code)
}

// repoRoot 返回仓库根（含 go.mod），供读 info.json 与构建插件二进制。
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("解析仓库根失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("仓库根 %s 缺少 go.mod: %v", root, err)
	}
	return root
}

// pluginBinary 构建与 make build 同参（CGO_ENABLED=0 + GOWORK=off + trimpath）的真实插件二进制。
// 每次测试进程只构建一次，避免权限用例把整套门禁拖慢。
func pluginBinary(t *testing.T) string {
	t.Helper()
	pluginBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "kore-runtime-python-boundary-")
		if err != nil {
			pluginBuildErr = fmt.Errorf("创建临时构建目录失败: %w", err)
			return
		}
		pluginBuildDir = dir
		bin := filepath.Join(dir, "runtime-python")
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", bin, ".")
		cmd.Dir = filepath.Join("..", "..")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
		if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
			pluginBuildErr = fmt.Errorf("构建插件二进制失败: %v\n%s", buildErr, out)
			return
		}
		pluginBuildPath = bin
	})
	if pluginBuildErr != nil {
		t.Fatal(pluginBuildErr)
	}
	return pluginBuildPath
}

// call 是 pyop.Call 的薄封装：params 为原始 JSON 字面量，exec 为 nil 时使用真实执行面。
func call(method, params, stateRoot string, exec pyop.Executor) (json.RawMessage, *pluginapi.Error) {
	return pyop.Call(method, json.RawMessage(params), stateRoot, exec)
}

// mustCall 要求调用成功并把结果解码为 T；失败即终止用例（用于成功路径的前置动作）。
func mustCall[T any](t *testing.T, method, params, stateRoot string, exec pyop.Executor) T {
	t.Helper()
	raw, perr := call(method, params, stateRoot, exec)
	if perr != nil {
		t.Fatalf("%s 失败: code=%s message=%s", method, perr.Code, perr.Message)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s 结果解析失败: %v（%s）", method, err, raw)
	}
	return out
}

// jsonString 把路径等字符串编码为 JSON 字符串字面量（含正确转义）。
func jsonString(t *testing.T, value string) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("编码 JSON 字符串失败: %v", err)
	}
	return string(data)
}

// jsonObject 把结构体编码为 JSON 对象字面量，避免手拼长参数时出错。
func jsonObject(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("编码 JSON 对象失败: %v", err)
	}
	return string(data)
}

// writeFile 写一个 fixture 文件（自动建父目录）。
func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录 %s 失败: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("写入 %s 失败: %v", path, err)
	}
}

// writeScript 写一个可执行的 /bin/sh 脚本（用于假宿主 python3 / pip，不联网、不装包）。
func writeScript(t *testing.T, path, body string) {
	t.Helper()
	writeFile(t, path, "#!/bin/sh\nset -eu\n"+body, 0o755)
}

// writeProject 在 dir 下造一个最小 pyproject.toml（2 条依赖 + requires-python）。
func writeProject(t *testing.T, dir, name string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "pyproject.toml"), `[project]
name = "`+name+`"
requires-python = ">=3.10"
dependencies = [
  "requests>=2.31",
  "click>=8.1",
]
`, 0o644)
}

// makeFakeVenv 造一个结构完整的假 venv：目录 + pyvenv.cfg + 可执行的 bin/pip。
//
// pip.install / pip.list 的前置校验只要求 bin/pip 存在；真实安装动作由 pipScript 代替，
// 因此可以在不联网、不装任何包的前提下验证参数边界、输出上限与并发隔离。
func makeFakeVenv(t *testing.T, stateRoot, name, pipScript string) string {
	t.Helper()
	dir := filepath.Join(stateRoot, pyop.DefaultVenvSubdir, name)
	writeFile(t, filepath.Join(dir, "pyvenv.cfg"), "home = /usr/bin\nversion = 3.12.9\n", 0o644)
	writeScript(t, filepath.Join(dir, "bin", "pip"), pipScript)
	return dir
}

// runConcurrently 同时起 workers 个 goroutine 执行 fn（同一 start 闸门放开），返回全部错误。
// 并发用例共用这一入口，保证“同时起跑”不是靠时间差的假并发。
func runConcurrently(workers int, fn func(worker int) error) []error {
	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			if err := fn(worker); err != nil {
				errCh <- err
			}
		}(worker)
	}
	close(start)
	wg.Wait()
	close(errCh)
	errs := make([]error, 0, workers)
	for err := range errCh {
		errs = append(errs, err)
	}
	return errs
}

// stubMethods 是 Executor 的最小假实现：只返回零值，供“参数校验先于执行面”的用例使用。
// 真实文件系统 / 子进程行为不在这里伪造，由各分类用例自己造。
type stubMethods struct{}

func (stubMethods) Versions() (pyop.VersionsResult, error) { return pyop.VersionsResult{}, nil }
func (stubMethods) Info(string) (pyop.InfoResult, error)   { return pyop.InfoResult{}, nil }
func (stubMethods) Projects(string) (pyop.ProjectsResult, error) {
	return pyop.ProjectsResult{}, nil
}
func (stubMethods) Doctor(string) (pyop.DoctorResult, error) { return pyop.DoctorResult{}, nil }
func (stubMethods) Paths() (pyop.PathsResult, error)         { return pyop.PathsResult{}, nil }

// fakeRuntime 在 stubMethods 之上实现 VenvManager，用于验证 venv/pip 的协议边界与错误映射。
type fakeRuntime struct {
	stubMethods

	venvCreate    pyop.VenvCreateResult
	venvCreateErr error
	venvCalls     int

	installResult pyop.PipInstallResult
	installErr    error
	installCalls  int

	venvs       pyop.VenvListResult
	venvsErr    error
	packages    pyop.PipListResult
	packagesErr error
}

func (f *fakeRuntime) CreateVenv(_ string, _ pyop.VenvSpec) (pyop.VenvCreateResult, error) {
	f.venvCalls++
	return f.venvCreate, f.venvCreateErr
}

func (f *fakeRuntime) InstallPackages(_ pyop.PipInstallSpec) (pyop.PipInstallResult, error) {
	f.installCalls++
	return f.installResult, f.installErr
}

func (f *fakeRuntime) ListVenvs(string) (pyop.VenvListResult, error) { return f.venvs, f.venvsErr }

func (f *fakeRuntime) ListPackages(string) (pyop.PipListResult, error) {
	return f.packages, f.packagesErr
}

// fakeExt 在 stubMethods 之上实现 ExtManager（方法与 VenvManager 同名冲突，故单独成型）。
type fakeExt struct {
	stubMethods

	installResult pyop.ExtInstallResult
	installErr    error
	installCalls  int

	removeResult pyop.ExtRemoveResult
	removeErr    error

	listResult pyop.ExtListResult
	listErr    error
}

func (f *fakeExt) InstallPackages(string, []string) (pyop.ExtInstallResult, error) {
	f.installCalls++
	return f.installResult, f.installErr
}

func (f *fakeExt) ListPackages(string) (pyop.ExtListResult, error) { return f.listResult, f.listErr }

func (f *fakeExt) RemovePackages(string, []string) (pyop.ExtRemoveResult, error) {
	return f.removeResult, f.removeErr
}
