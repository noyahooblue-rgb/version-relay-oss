package jfrog

// Stage 1d tests (plan-0.7.0 §8): T4 (per-kind overrides), T5
// (template validation table), T29 (cross-process settings writes).
// T6/T10/T11 live in the web package; the CLI half of T10/T29 in
// the main package.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
)

// ---------- T5 ----------

func TestT5ValidateTemplateTable(t *testing.T) {
	reject := []struct {
		name    string
		tmpl    string
		wantSub string
	}{
		{"版本号占位符", "repo/{版本号}/", "版本文件夹名会自动追加为目标路径的最后一层"},
		{"版本号在中间", "repo/{批次}/{版本号}", "路径里不能再写 {版本号}"},
		{"未知占位符", "repo/{版本}/", "可用占位符只有 {批次}、{类型}"},
		{"未知占位符2", "repo/{batch}/", "可用占位符只有 {批次}、{类型}"},
		{"空占位符", "repo/{}/", "可用占位符只有 {批次}、{类型}"},
		{"未闭合花括号", "repo/{批次/", "未闭合"},
		{"未配对右花括号", "repo/abc}/", "}"},
		{"点点段", "repo/../x/", ".."},
		{"点段", "repo/./x/", "不允许的路径段"},
		{"反斜杠", `repo\x/`, "反斜杠"},
		{"空段", "repo//x/", "空路径段"},
		{"双尾斜杠空段", "repo//", "空路径段"},
		{"开头斜杠", "/repo/", "不能以 / 开头"},
		{"空模板", "", "不能为空"},
		{"只有斜杠", "/", "不能以 / 开头"},
		{"控制字符", "repo/a\x01b/", "控制字符"},
		{"控制字符DEL", "repo/a\x7fb/", "控制字符"},
		{"保留名段", "repo/CON/", "保留名"},
		{"尾点段", "repo/abc./", "不合法"},
		{"尾空格段", "repo/abc /", "不合法"},
	}
	for _, tc := range reject {
		if err := ValidateTemplate(tc.tmpl); err == nil {
			t.Errorf("%s: ValidateTemplate(%q) = nil, want rejection", tc.name, tc.tmpl)
		} else if !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%s: ValidateTemplate(%q) error = %q, want substring %q", tc.name, tc.tmpl, err.Error(), tc.wantSub)
		}
		if _, err := Expand(tc.tmpl, "B1", "正式版本"); err == nil {
			t.Errorf("%s: Expand(%q) = nil, want rejection", tc.name, tc.tmpl)
		}
	}
	// §2.3 rule 7: every JFrog-forbidden character in a literal
	// segment is rejected one by one (; % # { } ( ) [ ] and space).
	for _, ch := range []string{";", "%", "#", "{", "}", "(", ")", "[", "]", " "} {
		tmpl := "repo/a" + ch + "b/"
		if err := ValidateTemplate(tmpl); err == nil {
			t.Errorf("JFrog 字符 %q: ValidateTemplate(%q) = nil, want rejection", ch, tmpl)
		}
	}
	accept := []struct {
		tmpl string
		want string // Expand(tmpl, "B20251125", "正式版本")
	}{
		{"repo/", "repo/"},
		{"repo", "repo/"}, // missing trailing slash is normalized in
		{"中文仓库/{批次}/", "中文仓库/B20251125/"},
		{"repo/{批次}/{类型}/", "repo/B20251125/正式版本/"},
		{"repo/batch-{批次}/", "repo/batch-B20251125/"},
		{"demo-g-app_generic/", "demo-g-app_generic/"},
	}
	for _, tc := range accept {
		if err := ValidateTemplate(tc.tmpl); err != nil {
			t.Errorf("ValidateTemplate(%q) = %v, want pass", tc.tmpl, err)
			continue
		}
		got, err := Expand(tc.tmpl, "B20251125", "正式版本")
		if err != nil {
			t.Errorf("Expand(%q) = %v, want pass", tc.tmpl, err)
		} else if got != tc.want {
			t.Errorf("Expand(%q) = %q, want %q (normalized)", tc.tmpl, got, tc.want)
		}
	}
	// Expanded values are re-validated (§2.3 rule 8): a batch value
	// carrying a JFrog-forbidden character fails at Expand time.
	if _, err := Expand("repo/{批次}/", "B 1", "正式版本"); err == nil {
		t.Error("Expand with space in batch value = nil, want rejection")
	}
}

// ---------- T4 ----------

const (
	t4FormalRel = "DEMO-演示项目/B-T4/正式版本"
	t4FuncRel   = "DEMO-演示项目/B-T4/功能版本"
)

// buildLayerCustomFixture is buildCustomFixture's 0.8.0 sibling:
// the given rels are TYPE LAYERS sealed with SealLayer, and their
// file maps are "<folder>/<rel>" → content.
func buildLayerCustomFixture(t *testing.T, layers map[string]map[string]string) *customFixture {
	t.Helper()
	stateFile := stubEnv(t)
	root := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	for rel, files := range layers {
		layerAbs := filepath.Join(root, filepath.FromSlash(rel))
		for frel, content := range files {
			p := filepath.Join(layerAbs, filepath.FromSlash(frel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := seals.SealLayer(rel, "tester"); err != nil {
			t.Fatalf("seal layer %s: %v", rel, err)
		}
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), cli, seals, st, "vr-test-repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.UploadBackoff = time.Millisecond
	if chk := mgr.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("stub self-check not available: %+v", chk)
	}
	return &customFixture{mgr: mgr, seals: seals, st: st, root: root, dataDir: dataDir, stateEnv: stateFile, repo: "vr-test-repo"}
}

func saveTargetsViaStore(t *testing.T, fx *customFixture, mutate func(next *Targets)) Targets {
	t.Helper()
	ts := fx.mgr.Targets()
	cur, err := ts.Get()
	if err != nil {
		t.Fatal(err)
	}
	next := cur
	mutate(&next)
	saved, _, err := ts.Save(next, cur.Revision, "tester", "test")
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func startAndTarget(t *testing.T, fx *customFixture, rel string) string {
	t.Helper()
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", rel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return waitTask(t, fx.mgr, task.ID, StateDone).Target
}

func TestT4KindOverrides(t *testing.T) {
	files := map[string]string{"V1.2.0A/app.bin": "fake-app-binary\n"}
	fx := buildLayerCustomFixture(t, map[string]map[string]string{
		t4FormalRel: files, t4FuncRel: files,
	})

	// Baseline: both kinds use the factory default.
	if got := startAndTarget(t, fx, t4FormalRel); got != "vr-test-repo/" {
		t.Fatalf("formal baseline target = %q", got)
	}
	if got := startAndTarget(t, fx, t4FuncRel); got != "vr-test-repo/" {
		t.Fatalf("func baseline target = %q", got)
	}

	// Formal override set: formal uses it, func stays on default.
	saveTargetsViaStore(t, fx, func(next *Targets) {
		next.FormalOverride = "vr-test-repo/formal-{批次}/"
	})
	if got := startAndTarget(t, fx, t4FormalRel); got != "vr-test-repo/formal-B-T4/" {
		t.Fatalf("formal with override target = %q", got)
	}
	if got := startAndTarget(t, fx, t4FuncRel); got != "vr-test-repo/" {
		t.Fatalf("func with formal-only override target = %q", got)
	}

	// Reverse: func override set, formal override cleared.
	saveTargetsViaStore(t, fx, func(next *Targets) {
		next.FormalOverride = ""
		next.FuncOverride = "vr-test-repo/func-{批次}/"
	})
	if got := startAndTarget(t, fx, t4FormalRel); got != "vr-test-repo/" {
		t.Fatalf("formal after clear target = %q", got)
	}
	if got := startAndTarget(t, fx, t4FuncRel); got != "vr-test-repo/func-B-T4/" {
		t.Fatalf("func with override target = %q", got)
	}

	// Clear the func override too: both back to default.
	saveTargetsViaStore(t, fx, func(next *Targets) {
		next.FuncOverride = ""
	})
	if got := startAndTarget(t, fx, t4FuncRel); got != "vr-test-repo/" {
		t.Fatalf("func after clear target = %q", got)
	}
}

// ---------- T29 ----------

func TestT29TargetStoreConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	// Two independent store handles = two processes' views: their
	// in-process mutexes are distinct, only the cross-process file
	// lock + revision check can coordinate them.
	s1 := NewTargetStore(dir, "vr-test-repo")
	s2 := NewTargetStore(dir, "vr-test-repo")
	base, err := s1.Get()
	if err != nil {
		t.Fatal(err)
	}
	if base.Revision != 0 {
		t.Fatalf("factory revision = %d, want 0", base.Revision)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	defaults := []string{"vr-test-repo/alpha/", "vr-test-repo/beta/"}
	stores := []*TargetStore{s1, s2}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			next := Targets{Default: defaults[i]}
			_, _, errs[i] = stores[i].Save(next, base.Revision, "writer", "test")
		}(i)
	}
	wg.Wait()
	succeeded := 0
	for i, err := range errs {
		if err == nil {
			succeeded++
		} else if !strings.Contains(err.Error(), "已被他人修改") {
			t.Fatalf("writer %d error = %v, want revision conflict", i, err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("concurrent saves succeeded = %d, want exactly 1 (no lost update, loser told)", succeeded)
	}
	final, err := s1.Get()
	if err != nil {
		t.Fatal(err)
	}
	if final.Revision != 1 {
		t.Fatalf("final revision = %d, want 1 (continuous)", final.Revision)
	}
	if final.Default != defaults[0] && final.Default != defaults[1] {
		t.Fatalf("final default = %q, want one writer's complete value", final.Default)
	}

	// A follow-up writer that re-reads first serializes cleanly in
	// the lock: revision advances continuously to 2.
	cur, err := s2.Get()
	if err != nil {
		t.Fatal(err)
	}
	next := cur
	next.Default = "vr-test-repo/gamma/"
	saved, _, err := s2.Save(next, cur.Revision, "writer2", "test")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Revision != 2 {
		t.Fatalf("serial follow-up revision = %d, want 2", saved.Revision)
	}

	// schema_version newer than this program knows: writes refused.
	future := `{"schema_version": 99, "revision": 7, "default": "vr-test-repo/"}`
	if err := os.WriteFile(filepath.Join(dir, "jfrog-targets.json"), []byte(future), 0o600); err != nil {
		t.Fatal(err)
	}
	cur2, err := s1.Get()
	if err != nil {
		t.Fatal(err)
	}
	next2 := cur2
	next2.Default = "vr-test-repo/delta/"
	if _, _, err := s1.Save(next2, cur2.Revision, "writer", "test"); err == nil ||
		!strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("save over schema_version=99 = %v, want refusal naming schema_version", err)
	}
}
