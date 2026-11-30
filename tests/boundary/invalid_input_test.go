// 异常输入边界：载荷形状 / 未知字段 / 必填字段 / 注入式包名 / 越权与穿越路径 / 未声明方法。
//
// 断言口径：非法输入必须返回明确协议错误码 + nil 结果 + 可读文案（≥8 字，G-33 A3），
// 不允许“静默取零值继续执行”——那会把配置错误变成生产事故。
package boundary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestInvalidInputRejectsMalformedPayloads 覆盖异常输入的四类来源：
// 载荷形状（数组 / null / 空 / 标量 / 尾随内容）、未知字段、必填字段缺失、注入式参数与越权路径。
func TestInvalidInputRejectsMalformedPayloads(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	venvDir := makeFakeVenv(t, state, "demo", "exit 0\n")
	writeFile(t, filepath.Join(state, "app.py"), "print('ok')\n", 0o644)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("创建白名单外目录失败: %v", err)
	}

	pipParams := func(venvPath string, packages []string) string {
		return jsonObject(t, struct {
			VenvPath string   `json:"venv_path"`
			Packages []string `json:"packages"`
		}{VenvPath: venvPath, Packages: packages})
	}
	tooManyPackages := make([]string, pyop.MaxVenvPackages+1)
	for i := range tooManyPackages {
		tooManyPackages[i] = fmt.Sprintf("pkg-%d", i)
	}
	tooManyArgs := make([]string, pyop.GuardMaxArgs+1)
	for i := range tooManyArgs {
		tooManyArgs[i] = fmt.Sprintf("--flag-%d", i)
	}
	guardAdd := func(name, dir, script string) string {
		return jsonObject(t, struct {
			Name   string `json:"name"`
			Dir    string `json:"dir"`
			Script string `json:"script"`
		}{Name: name, Dir: dir, Script: script})
	}
	guardAddArgs := jsonObject(t, struct {
		Name   string   `json:"name"`
		Dir    string   `json:"dir"`
		Script string   `json:"script"`
		Args   []string `json:"args"`
	}{Name: "my-app", Dir: state, Script: "app.py", Args: tooManyArgs})

	cases := []struct {
		name   string
		method string
		params string
		code   string
	}{
		// 载荷形状：非 JSON 对象一律拒绝，不能把 null / 数组 / 标量当成零值入参放行。
		{"versions-array", "runtime-python.versions", `[]`, pluginapi.E_INVALID},
		{"versions-null", "runtime-python.versions", `null`, pluginapi.E_INVALID},
		{"versions-empty", "runtime-python.versions", ``, pluginapi.E_INVALID},
		{"versions-scalar", "runtime-python.versions", `"3.12"`, pluginapi.E_INVALID},
		{"versions-boolean", "runtime-python.versions", `true`, pluginapi.E_INVALID},
		{"versions-trailing-content", "runtime-python.versions", `{} {}`, pluginapi.E_INVALID},
		{"versions-unknown-field", "runtime-python.versions", `{"detail":true}`, pluginapi.E_INVALID},
		{"paths-unknown-field", "runtime-python.paths", `{"verbose":true}`, pluginapi.E_INVALID},
		// info.version 只接受 X.Y / X.Y.Z（允许 v 前缀归一），其余形状与类型都拒绝。
		{"info-version-alpha", "runtime-python.info", `{"version":"abc"}`, pluginapi.E_INVALID},
		{"info-version-four-parts", "runtime-python.info", `{"version":"3.12.3.1"}`, pluginapi.E_INVALID},
		{"info-version-number", "runtime-python.info", `{"version":3.12}`, pluginapi.E_INVALID},
		{"info-unknown-field", "runtime-python.info", `{"extra":1}`, pluginapi.E_INVALID},
		// root：必填、必须绝对、必须在白名单内、禁止 .. / 反斜杠 / 不存在目录。
		{"projects-missing-root", "runtime-python.projects", `{}`, pluginapi.E_INVALID},
		{"projects-outside-whitelist", "runtime-python.projects", `{"root":"/etc"}`, pluginapi.E_INVALID},
		{"projects-relative-root", "runtime-python.projects", `{"root":"relative/app"}`, pluginapi.E_INVALID},
		{"projects-traversal-root", "runtime-python.projects",
			`{"root":` + jsonString(t, filepath.Join(state, "..", "escape")) + `}`, pluginapi.E_INVALID},
		{"projects-backslash-root", "runtime-python.projects",
			`{"root":` + jsonString(t, state+`\app`) + `}`, pluginapi.E_INVALID},
		{"projects-missing-dir", "runtime-python.projects",
			`{"root":` + jsonString(t, filepath.Join(state, "missing")) + `}`, pluginapi.E_INVALID},
		{"doctor-outside-whitelist", "runtime-python.doctor", `{"root":"/etc"}`, pluginapi.E_INVALID},
		{"doctor-unknown-field", "runtime-python.doctor", `{"root":"","verbose":true}`, pluginapi.E_INVALID},
		// venv.create：未知字段 / 相对路径 / 穿越 / 非法版本 / 选项注入 / 包数量上限。
		{"venv-create-unknown-field", "runtime-python.venv.create", `{"path":"","clean":true}`, pluginapi.E_INVALID},
		{"venv-create-relative", "runtime-python.venv.create", `{"path":"venvs/x"}`, pluginapi.E_INVALID},
		{"venv-create-traversal", "runtime-python.venv.create", `{"path":"/home/../etc/venv"}`, pluginapi.E_INVALID},
		{"venv-create-bad-version", "runtime-python.venv.create", `{"python_version":"3.x"}`, pluginapi.E_INVALID},
		{"venv-create-bad-package", "runtime-python.venv.create",
			`{"packages":["--index-url=http://evil.invalid/simple"]}`, pluginapi.E_INVALID},
		{"venv-create-too-many-packages", "runtime-python.venv.create",
			jsonObject(t, struct {
				Packages []string `json:"packages"`
			}{tooManyPackages}), pluginapi.E_INVALID},
		{"venv-list-unknown-field", "runtime-python.venv.list", `{"root":"x"}`, pluginapi.E_INVALID},
		// pip.install / pip.list：必填 venv_path、包列表必填、包名白名单（拒绝空格/分号/选项）。
		{"pip-install-missing-venv", "runtime-python.pip.install", `{"packages":["requests"]}`, pluginapi.E_INVALID},
		{"pip-install-missing-packages", "runtime-python.pip.install", pipParams(venvDir, nil), pluginapi.E_INVALID},
		{"pip-install-outside-whitelist", "runtime-python.pip.install",
			pipParams(outside, []string{"requests"}), pluginapi.E_INVALID},
		{"pip-install-injection", "runtime-python.pip.install",
			pipParams(venvDir, []string{"requests; rm -rf /"}), pluginapi.E_INVALID},
		{"pip-install-option-injection", "runtime-python.pip.install",
			pipParams(venvDir, []string{"--user"}), pluginapi.E_INVALID},
		{"pip-install-too-many-packages", "runtime-python.pip.install",
			pipParams(venvDir, tooManyPackages), pluginapi.E_INVALID},
		{"pip-list-missing-venv", "runtime-python.pip.list", `{}`, pluginapi.E_INVALID},
		{"pip-list-relative-venv", "runtime-python.pip.list", `{"venv_path":"venvs/demo"}`, pluginapi.E_INVALID},
		// ext.*：包列表必填、包名白名单、未知字段。
		{"ext-install-missing-packages", "runtime-python.ext.install", `{}`, pluginapi.E_INVALID},
		{"ext-install-injection", "runtime-python.ext.install",
			`{"packages":["requests -e evil"]}`, pluginapi.E_INVALID},
		{"ext-remove-missing-packages", "runtime-python.ext.remove", `{}`, pluginapi.E_INVALID},
		{"ext-remove-unknown-field", "runtime-python.ext.remove",
			`{"packages":[],"force":true}`, pluginapi.E_INVALID},
		// guard.add：应用名白名单、入口脚本必须位于目录内、参数数量上限。
		{"guard-add-missing-name", "runtime-python.guard.add", `{}`, pluginapi.E_INVALID},
		{"guard-add-bad-name", "runtime-python.guard.add",
			guardAdd("Bad_Name", state, "app.py"), pluginapi.E_INVALID},
		{"guard-add-script-traversal", "runtime-python.guard.add",
			guardAdd("my-app", state, "../app.py"), pluginapi.E_INVALID},
		{"guard-add-script-absolute-outside", "runtime-python.guard.add",
			guardAdd("my-app", state, "/etc/passwd"), pluginapi.E_INVALID},
		{"guard-add-args-too-many", "runtime-python.guard.add", guardAddArgs, pluginapi.E_INVALID},
		{"guard-start-unknown-field", "runtime-python.guard.start", `{"names":[],"force":true}`, pluginapi.E_INVALID},
		// 未声明方法 / 跨域方法：必须是 E_NOTFOUND，不能误派发到业务动词。
		{"unknown-exec", "runtime-python.exec", `{}`, pluginapi.E_NOTFOUND},
		{"unknown-install", "runtime-python.install", `{}`, pluginapi.E_NOTFOUND},
		{"foreign-domain", "python.versions", `{}`, pluginapi.E_NOTFOUND},
		{"bare-prefix", "runtime-python", `{}`, pluginapi.E_NOTFOUND},
		{"kore-ping-is-not-business", "kore.ping", `{}`, pluginapi.E_NOTFOUND},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			raw, perr := call(c.method, c.params, state, &fakeRuntime{})
			if perr == nil {
				t.Fatalf("%s 接受非法输入 %q，返回结果=%s", c.method, c.params, raw)
			}
			if perr.Code != c.code {
				t.Fatalf("%s 错误码=%q，期望 %q（message=%q）", c.method, perr.Code, c.code, perr.Message)
			}
			if raw != nil {
				t.Fatalf("%s 出错时必须返回 nil 结果，实际=%s", c.method, raw)
			}
			if runes := []rune(perr.Message); len(runes) < 8 {
				t.Fatalf("%s 错误文案过短（G-33 A3 要求 ≥8 字）: %q", c.method, perr.Message)
			}
		})
	}
}

// TestDeclaredMethodSurfaceRecognized 断言“对外声明的方法面”与实现一致：
// info.json.method_capabilities 里的每个方法都必须能被分发（不是 E_NOTFOUND），
// 而任何未声明的方法名必须明确 E_NOTFOUND。
func TestDeclaredMethodSurfaceRecognized(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	payload, err := os.ReadFile(filepath.Join(root, "info.json"))
	if err != nil {
		t.Fatalf("读取 info.json 失败: %v", err)
	}
	var info struct {
		ID                 string            `json:"id"`
		MethodCapabilities map[string]string `json:"method_capabilities"`
	}
	if err := json.Unmarshal(payload, &info); err != nil {
		t.Fatalf("解析 info.json 失败: %v", err)
	}
	if info.ID != "runtime-python" {
		t.Fatalf("info.json.id=%q，期望 runtime-python", info.ID)
	}
	if len(info.MethodCapabilities) != 20 {
		t.Fatalf("method_capabilities 数量=%d，期望 20（新增/删除方法必须同步本用例与边界断言）",
			len(info.MethodCapabilities))
	}

	state := t.TempDir()
	for method := range info.MethodCapabilities {
		method := method
		if !strings.HasPrefix(method, info.ID+".") {
			t.Errorf("方法 %q 不以 %s. 开头（协议要求 <plugin-id>.<action>）", method, info.ID)
			continue
		}
		raw, perr := call(method, `{}`, state, &fakeRuntime{})
		if perr == nil {
			if raw == nil {
				t.Errorf("%s 成功返回但结果为 nil", method)
			}
			continue
		}
		if perr.Code == pluginapi.E_NOTFOUND {
			t.Errorf("info.json 声明了 %s，但分发层不认识（E_NOTFOUND）", method)
		}
		if perr.Message == "" {
			t.Errorf("%s 返回空错误信息（code=%s）", method, perr.Code)
		}
	}
}

// TestZeroParamReadMethodsReturnShapes 零参数读方法必须可达执行面并返回稳定形状：
// 空状态不是错误——空数组 + count=0 + 「下一步做什么」的 hint，而不是 E_INVALID。
func TestZeroParamReadMethodsReturnShapes(t *testing.T) {
	t.Parallel()
	state := t.TempDir()

	versions := mustCall[pyop.VersionsResult](t, "runtime-python.versions", `{}`, state, &fakeRuntime{})
	if versions.Versions == nil || versions.Count != 0 || versions.Hint == "" {
		t.Fatalf("versions 空状态形状不对: %+v", versions)
	}

	paths := mustCall[pyop.PathsResult](t, "runtime-python.paths", `{}`, state, &fakeRuntime{})
	if paths.Executables == nil || paths.SearchOrder == nil || paths.Hint == "" {
		t.Fatalf("paths 空状态形状不对: %+v", paths)
	}

	venvs := mustCall[pyop.VenvListResult](t, "runtime-python.venv.list", `{}`, state, &fakeRuntime{})
	if venvs.Venvs == nil || venvs.Count != 0 || venvs.Root != state || venvs.Hint == "" {
		t.Fatalf("venv.list 空状态形状不对: %+v", venvs)
	}

	exts := mustCall[pyop.ExtListResult](t, "runtime-python.ext.list", `{}`, state, &fakeExt{})
	wantPrefix := filepath.Join(state, pyop.DefaultGlobalSubdir, "py_ext")
	if exts.Packages == nil || exts.Count != 0 || exts.Prefix != wantPrefix || exts.Hint == "" {
		t.Fatalf("ext.list 空状态形状不对: %+v", exts)
	}

	// guard.list 走真实 Guard（空注册表）：零参数写操作（start/stop 全部）也不得被拒绝。
	guarded := mustCall[pyop.GuardListResult](t, "runtime-python.guard.list", `{}`, state, &fakeRuntime{})
	if guarded.Apps == nil || guarded.Count != 0 || guarded.Hint != pyop.GuardEmptyHint {
		t.Fatalf("guard.list 空状态形状不对: %+v", guarded)
	}
	started := mustCall[pyop.GuardActionResult](t, "runtime-python.guard.start", `{}`, state, &fakeRuntime{})
	if started.Apps == nil || started.Count != 0 || started.Failed != 0 {
		t.Fatalf("guard.start 零参数（全部）在空注册表下应成功: %+v", started)
	}
	stopped := mustCall[pyop.GuardActionResult](t, "runtime-python.guard.stop", `{}`, state, &fakeRuntime{})
	if stopped.Apps == nil || stopped.Count != 0 || stopped.Failed != 0 {
		t.Fatalf("guard.stop 零参数（全部）在空注册表下应成功: %+v", stopped)
	}
}

// TestMetadataPromisesProduction 断言元数据与证据一致（G-20）：
// depth_level=production 必须有 tests/fault 与 tests/boundary；version 必须三处一致
// （info.json / manifest.json / CHANGELOG 同一版本条目），防止“只改一个文件”的假发版。
func TestMetadataPromisesProduction(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	read := func(name string) []byte {
		t.Helper()
		payload, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", name, err)
		}
		return payload
	}

	var info struct {
		ID         string `json:"id"`
		Version    string `json:"version"`
		DepthLevel string `json:"depth_level"`
	}
	if err := json.Unmarshal(read("info.json"), &info); err != nil {
		t.Fatalf("解析 info.json 失败: %v", err)
	}
	if info.DepthLevel != "production" {
		t.Fatalf("info.json.depth_level=%q，本仓已补齐 tests/boundary 四类用例，应声明 production",
			info.DepthLevel)
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(info.Version) {
		t.Fatalf("info.json.version=%q 不是三段版本号", info.Version)
	}

	var manifest struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(read("manifest.json"), &manifest); err != nil {
		t.Fatalf("解析 manifest.json 失败: %v", err)
	}
	if manifest.Version != info.Version {
		t.Fatalf("manifest.json.version=%q 与 info.json.version=%q 不一致", manifest.Version, info.Version)
	}
	if manifest.ID != info.ID {
		t.Fatalf("manifest.json.id=%q 与 info.json.id=%q 不一致", manifest.ID, info.ID)
	}

	changelog := string(read("CHANGELOG.md"))
	if !strings.Contains(changelog, "## ["+info.Version+"]") {
		t.Fatalf("CHANGELOG.md 缺少当前版本 %s 的条目", info.Version)
	}

	for _, dir := range []string{"tests/fault", "tests/boundary"} {
		entry, err := os.Stat(filepath.Join(root, dir))
		if err != nil || !entry.IsDir() {
			t.Fatalf("production 声明缺少证据目录 %s: %v", dir, err)
		}
	}
}
