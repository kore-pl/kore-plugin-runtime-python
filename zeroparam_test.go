package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// zeroParamWriteMethod 是本用例选中的 G-33 A1 写操作：info.json 声明为 system:admin，
// 它的 path / python_version / packages 三个字段全部可选，零参数就是最简真实调用。
const zeroParamWriteMethod = "runtime-python.venv.create"

// zeroParamFake 是方法层的 in-process 替身，沿用本仓 venvFake 的模式：
// 同时满足 pyop.Executor 与 pyop.VenvManager，只记录 CreateVenv 的入参并返回预设结果。
// 没有 exec.Command、不联网、不写宿主文件，因此不需要 root 与提权通道。
type zeroParamFake struct {
	createCalls int
	createRoot  string
	createSpec  pyop.VenvSpec
}

func (f *zeroParamFake) Versions() (pyop.VersionsResult, error) { return pyop.VersionsResult{}, nil }

func (f *zeroParamFake) Info(string) (pyop.InfoResult, error) { return pyop.InfoResult{}, nil }

func (f *zeroParamFake) Projects(string) (pyop.ProjectsResult, error) {
	return pyop.ProjectsResult{}, nil
}

func (f *zeroParamFake) Doctor(string) (pyop.DoctorResult, error) { return pyop.DoctorResult{}, nil }

func (f *zeroParamFake) Paths() (pyop.PathsResult, error) { return pyop.PathsResult{}, nil }

func (f *zeroParamFake) CreateVenv(root string, spec pyop.VenvSpec) (pyop.VenvCreateResult, error) {
	f.createCalls++
	f.createRoot = root
	f.createSpec = spec
	return pyop.VenvCreateResult{Path: spec.Path, PythonVersion: spec.PythonVersion, Created: true}, nil
}

func (f *zeroParamFake) InstallPackages(pyop.PipInstallSpec) (pyop.PipInstallResult, error) {
	return pyop.PipInstallResult{}, nil
}

func (f *zeroParamFake) ListVenvs(string) (pyop.VenvListResult, error) {
	return pyop.VenvListResult{}, nil
}

func (f *zeroParamFake) ListPackages(string) (pyop.PipListResult, error) {
	return pyop.PipListResult{}, nil
}

// TestDispatchVenvCreateZeroParam 证明 system:admin 写操作 runtime-python.venv.create
// 在真正的零参数（空 JSON 对象）下可达执行面且返回成功，不被 E_INVALID 拒绝（G-33 A1）。
//
// pyop.Call 是本仓 dispatch（methods.go）实际调用的方法分发入口；这里直接注入
// in-process 替身，避免 dispatch 的 nil exec 走到真实 os/exec（那会写宿主文件、联网）。
//
// 清单先行：只测 info.json 真声明为 system:admin 的写方法，不猜必填目标。
func TestDispatchVenvCreateZeroParam(t *testing.T) {
	info, err := os.ReadFile("info.json")
	if err != nil {
		t.Fatalf("读 info.json 失败: %v", err)
	}
	var declared struct {
		MethodCapabilities map[string]string `json:"method_capabilities"`
	}
	if err := json.Unmarshal(info, &declared); err != nil {
		t.Fatalf("解析 info.json 失败: %v", err)
	}
	if got := declared.MethodCapabilities[zeroParamWriteMethod]; got != "system:admin" {
		t.Fatalf("%s 的 method_capabilities=%q，期望 system:admin", zeroParamWriteMethod, got)
	}

	root := t.TempDir()
	fake := &zeroParamFake{}

	// 空对象 = 零可选参数；这是该方法声明里最简且完整的真实入参形状，
	// 不补任何用户没要求的必填目标。
	raw, perr := pyop.Call(zeroParamWriteMethod, json.RawMessage(`{}`), root, fake)
	if perr != nil {
		// 明确排除参数校验挡回——那不是零参数可达执行面的证据。
		if perr.Code == pluginapi.E_INVALID {
			t.Fatalf("零参数写操作被 E_INVALID 拒绝（违反 G-33 A1）: %s", perr.Error())
		}
		// 环境性允许结局：记录协议原文，不把它们伪装成成功。
		// SDK v0.1.3 未给后两项定义常量，按协议字符串比对即可。
		switch perr.Code {
		case pluginapi.E_NEED_ROOT, "E_UNAVAILABLE", "E_CONFIRM_REQUIRED":
			t.Logf("环境性允许结局（原文）: %s", perr.Error())
			return
		}
		t.Fatalf("零参数写操作返回意外协议错误（原文）: %s", perr.Error())
	}

	// 执行面证据：替身必须恰好被调用一次，且收到的是插件自己的默认值。
	// 参数校验若挡回，createCalls 会停在 0，下面任一断言都会失败。
	if fake.createCalls != 1 {
		t.Fatalf("执行面未被触达或被触达多次: createCalls=%d，期望 1", fake.createCalls)
	}
	if fake.createRoot != root {
		t.Fatalf("执行面收到 state root=%q，期望 %q", fake.createRoot, root)
	}
	wantPath := filepath.Join(root, pyop.DefaultVenvSubdir, "venv")
	if fake.createSpec.Path != wantPath {
		t.Fatalf("执行面收到 path=%q，期望默认 %q", fake.createSpec.Path, wantPath)
	}
	if fake.createSpec.PythonVersion != "" {
		t.Fatalf("零参数不应猜 python_version，得到 %q", fake.createSpec.PythonVersion)
	}

	var result pyop.VenvCreateResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("结果解析失败: %v（%s）", err, raw)
	}
	if result.Path != wantPath || !result.Created || result.NetworkUsed || len(result.Packages) != 0 {
		t.Fatalf("零参数创建结果不对: %+v", result)
	}
}
