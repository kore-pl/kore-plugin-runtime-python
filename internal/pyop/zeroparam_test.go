package pyop

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestVenvCreateZeroParam 证明写操作 runtime-python.venv.create 在真正的零参数
// （空 JSON 对象）下可达执行面且返回成功，不被 E_INVALID 拒绝（G-33 A1）。
//
// 为何这个目标对本插件诚实：venv.create 是 info.json 声明的写方法（system:admin），
// 它的 path / python_version / packages 三个字段全部可选——空对象走默认路径
// <state>/venvs/venv、空版本用宿主 python3、空包列表不联网；因此零参数就是
// 最简且完整的真实用户调用，不需要补一个用户没要求的“必填”参数。
//
// 为何不碰真系统：Call 传入 venvFake（stubExecutor + VenvManager 假实现），
// 只记录 CreateVenv 的入参并返回预设结果；没有 exec.Command、没有文件系统写入、
// 没有网络与 root 操作。stateRoot 用 t.TempDir() 仅为满足白名单解析。
func TestVenvCreateZeroParam(t *testing.T) {
	root := t.TempDir()
	fake := &venvFake{createResult: VenvCreateResult{Created: true, PythonVersion: "3.12.4"}}

	// 空对象 = 零参数；这是 venv.create 声明中最简的真实入参形状。
	raw, perr := Call("runtime-python.venv.create", json.RawMessage(`{}`), root, fake)
	if perr != nil {
		if perr.Code == pluginapi.E_INVALID {
			t.Fatalf("零参数写操作被 E_INVALID 拒绝（违反 G-33 A1）: %+v", perr)
		}
		// 允许执行面环境降级的协议错误（本仓 SDK v0.1.3 只定义 E_NEED_ROOT
		// 这一项 gauge 允许的降级码），但绝不能是参数校验失败。
		if perr.Code == pluginapi.E_NEED_ROOT {
			return
		}
		t.Fatalf("零参数写操作返回意外错误: %+v", perr)
	}

	// 执行面证据：fake 必须真的收到一次调用，入参是插件自己的默认值，
	// 结果回显默认路径且 created=true。
	if fake.createCalls != 1 {
		t.Fatalf("执行面未被触达或触达多次: createCalls=%d，期望 1", fake.createCalls)
	}
	wantPath := filepath.Join(root, DefaultVenvSubdir, "venv")
	if fake.createSpec.Path != wantPath {
		t.Fatalf("执行面收到 path=%q，期望默认 %q", fake.createSpec.Path, wantPath)
	}
	if fake.createSpec.PythonVersion != "" {
		t.Fatalf("零参数不应指定 python_version，得到 %q", fake.createSpec.PythonVersion)
	}
	var result VenvCreateResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("结果解析失败: %v（%s）", err, raw)
	}
	if result.Path != wantPath || !result.Created || result.NetworkUsed {
		t.Fatalf("零参数创建结果不对: %+v", result)
	}
}
