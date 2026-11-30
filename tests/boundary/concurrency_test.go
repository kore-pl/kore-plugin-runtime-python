//go:build linux

// 并发边界：全部是“同一状态根上的真并发调用”，不是顺序调用伪装成并发。
//   - 并发版本探测：多个 goroutine 同时跑真实子进程（假宿主 python3），结果必须逐字节一致；
//   - 并发项目扫描：同一 fixture 上并发只读扫描，结果完整且顺序稳定；
//   - 并发 guard.add：12 个 goroutine 同时注册应用，注册表落盘不丢更新、最终 12 条齐全；
//   - 并发 pip.install：多个真实子进程同时输出洪泛，各自的截断结果互不串扰。
//
// 数据竞争由 make race（CGO_ENABLED=1 go test -race ./tests/boundary/...）插桩守护：
// 这些用例是在 -race 下真跑的，不是“写了 go func 就算并发证据”。
package boundary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-python/internal/pyop"
)

// TestConcurrentVersionsProbeStable 并发版本探测：6 goroutine × 4 轮同时跑真实
// `<python3> --version` 子进程；断言每轮都能发现假宿主 3.98.0，且全部结果逐字节一致。
func TestConcurrentVersionsProbeStable(t *testing.T) {
	binDir := t.TempDir()
	writeScript(t, filepath.Join(binDir, "python3"), "printf 'Python 3.98.0\\n'\n")
	writeScript(t, filepath.Join(binDir, "python"), "printf 'Python 3.98.0\\n'\n")
	t.Setenv("PATH", binDir)
	state := t.TempDir()

	const workers, rounds = 6, 4
	results := make([]string, workers*rounds)
	errs := runConcurrently(workers, func(worker int) error {
		for round := 0; round < rounds; round++ {
			raw, perr := call("runtime-python.versions", `{}`, state, nil)
			if perr != nil {
				return fmt.Errorf("worker %d round %d: code=%s message=%s", worker, round, perr.Code, perr.Message)
			}
			results[worker*rounds+round] = string(raw)
		}
		return nil
	})
	for _, err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	for i := 1; i < len(results); i++ {
		if results[i] != results[0] {
			t.Fatalf("并发探测结果不一致:\n#0 %s\n#%d %s", results[0], i, results[i])
		}
	}
	var result pyop.VersionsResult
	if err := json.Unmarshal([]byte(results[0]), &result); err != nil {
		t.Fatalf("解析并发结果失败: %v（%s）", err, results[0])
	}
	found := false
	for _, item := range result.Versions {
		if item.Version == "3.98.0" && item.Source == pyop.SourcePath {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("并发探测未发现假宿主 3.98.0: %+v", result.Versions)
	}
}

// TestConcurrentProjectScanStable 并发只读扫描：8 goroutine × 6 轮扫描同一 fixture，
// 断言每轮都能返回全部 3 个项目、零告警、结果逐字节一致（排序稳定）。
func TestConcurrentProjectScanStable(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	names := []string{"app-a", "app-b", "app-c"}
	for _, name := range names {
		writeProject(t, filepath.Join(state, name), "acme/"+name)
	}
	params := `{"root":` + jsonString(t, state) + `}`

	const workers, rounds = 8, 6
	results := make([]string, workers*rounds)
	errs := runConcurrently(workers, func(worker int) error {
		for round := 0; round < rounds; round++ {
			raw, perr := call("runtime-python.projects", params, state, nil)
			if perr != nil {
				return fmt.Errorf("worker %d round %d: code=%s message=%s", worker, round, perr.Code, perr.Message)
			}
			results[worker*rounds+round] = string(raw)
		}
		return nil
	})
	for _, err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	for i := 1; i < len(results); i++ {
		if results[i] != results[0] {
			t.Fatalf("并发扫描结果不一致:\n#0 %s\n#%d %s", results[0], i, results[i])
		}
	}
	var result pyop.ProjectsResult
	if err := json.Unmarshal([]byte(results[0]), &result); err != nil {
		t.Fatalf("解析并发扫描结果失败: %v（%s）", err, results[0])
	}
	if result.Count != len(names) || len(result.Projects) != len(names) {
		t.Fatalf("并发扫描结果不完整: count=%d projects=%+v", result.Count, result.Projects)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("只读 fixture 并发扫描不应产生告警: %v", result.Warnings)
	}
	for i := 1; i < len(result.Projects); i++ {
		if result.Projects[i-1].Path >= result.Projects[i].Path {
			t.Fatalf("项目未按路径升序返回: %+v", result.Projects)
		}
	}
}

// TestConcurrentGuardAddNoLostUpdate 并发注册 12 个守护应用：guard.add 内部互斥 +
// apps.json 原子写必须保证没有丢更新（读-改-写竞态会让最终条数 < 12）。
func TestConcurrentGuardAddNoLostUpdate(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	const workers = 12
	dirs := make([]string, workers)
	for i := range dirs {
		dir := filepath.Join(state, fmt.Sprintf("app-%02d", i))
		writeFile(t, filepath.Join(dir, "app.py"), "print('ok')\n", 0o644)
		dirs[i] = dir
	}

	errs := runConcurrently(workers, func(worker int) error {
		wantDir := dirs[worker]
		raw, perr := call("runtime-python.guard.add", jsonObject(t, struct {
			Name   string `json:"name"`
			Dir    string `json:"dir"`
			Script string `json:"script"`
		}{Name: fmt.Sprintf("app-%02d", worker), Dir: wantDir, Script: "app.py"}), state, nil)
		if perr != nil {
			return fmt.Errorf("worker %d: code=%s message=%s", worker, perr.Code, perr.Message)
		}
		var spec struct {
			Name string `json:"name"`
			Dir  string `json:"dir"`
		}
		if err := json.Unmarshal(raw, &spec); err != nil {
			return fmt.Errorf("worker %d 解析结果失败: %v（%s）", worker, err, raw)
		}
		if spec.Name != fmt.Sprintf("app-%02d", worker) || spec.Dir != wantDir {
			return fmt.Errorf("worker %d 回显不对: %+v", worker, spec)
		}
		return nil
	})
	for _, err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	listed := mustCall[pyop.GuardListResult](t, "runtime-python.guard.list", `{}`, state, nil)
	if listed.Count != workers || len(listed.Apps) != workers {
		t.Fatalf("并发注册丢更新: count=%d apps=%d，期望 %d（走同一 state 根）",
			listed.Count, len(listed.Apps), workers)
	}
	got := make([]string, 0, workers)
	for _, app := range listed.Apps {
		got = append(got, app.Name)
	}
	if !sort.StringsAreSorted(got) {
		t.Fatalf("守护列表未按名称排序: %v", got)
	}
	for i := 0; i < workers; i++ {
		want := fmt.Sprintf("app-%02d", i)
		if !containsString(got, want) {
			t.Fatalf("缺少应用 %s: %v", want, got)
		}
	}

	// 落盘证据：apps.json 必须真的含 12 条，而不是只在某次响应里“看起来成功”。
	payload, err := os.ReadFile(filepath.Join(state, pyop.GuardStateDir, pyop.GuardAppsFile))
	if err != nil {
		t.Fatalf("读取守护注册表失败: %v", err)
	}
	var file struct {
		Apps []struct {
			Name string `json:"name"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(payload, &file); err != nil {
		t.Fatalf("守护注册表不是合法 JSON: %v（%s）", err, payload)
	}
	if len(file.Apps) != workers {
		t.Fatalf("apps.json 条数=%d，期望 %d", len(file.Apps), workers)
	}
}

// containsString 判断切片是否包含目标字符串。
func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

// TestConcurrentPipInstallFloodIsolated 4 goroutine × 2 轮同时跑真实 pip 子进程输出洪泛：
// 每次调用都必须独立截断（首尾标记完整、长度受限），不能出现互相追加/串扰。
func TestConcurrentPipInstallFloodIsolated(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	venvDir := makeFakeVenv(t, state, "flood", floodPip)
	params := jsonObject(t, struct {
		VenvPath string   `json:"venv_path"`
		Packages []string `json:"packages"`
	}{VenvPath: venvDir, Packages: []string{"requests"}})

	const workers, rounds = 4, 2
	errs := runConcurrently(workers, func(worker int) error {
		for round := 0; round < rounds; round++ {
			raw, perr := call("runtime-python.pip.install", params, state, nil)
			if perr != nil {
				return fmt.Errorf("worker %d round %d: code=%s message=%s", worker, round, perr.Code, perr.Message)
			}
			var result pyop.PipInstallResult
			if err := json.Unmarshal(raw, &result); err != nil {
				return fmt.Errorf("worker %d round %d 解析失败: %v（%s）", worker, round, err, raw)
			}
			if !result.Truncated {
				return fmt.Errorf("worker %d round %d: 300 KB 输出未标记 truncated", worker, round)
			}
			if len(result.Output) > pyop.MaxPipOutputBytes+128 {
				return fmt.Errorf("worker %d round %d: 截断长度 %d 超上限", worker, round, len(result.Output))
			}
			if !strings.HasPrefix(result.Output, "HEAD-MARK-") || !strings.HasSuffix(result.Output, "-TAIL-MARK") {
				return fmt.Errorf("worker %d round %d: 截断结果首尾标记缺失（输出互相串扰）", worker, round)
			}
		}
		return nil
	})
	for _, err := range errs {
		t.Error(err)
	}
}
