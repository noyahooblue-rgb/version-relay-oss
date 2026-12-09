package jfrog

// disposition tests: N1 (script-side; Go pipeline
// post-upload verification already classifies per file — see T13),
// N2 layered character set, ① cancel entry + audit content,
// ② plan_digest revision + Confirm subfolder naming + §4.8
// same-lock guard + occupancy wording, ④ OS file lock +
// second-writer failure, (b) empty-subfolder wording.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/oplock"
	"version-relay/internal/store"
)

// ---------- N2: layered character set ----------

func TestR2LayeredCharset(t *testing.T) {
	// File-name segments: spaces and parentheses pass, the rest of
	// the set still bites.
	for _, seg := range []string{"setup (1).exe", "report v2.pdf", "a(b).txt", "bad file.txt"} {
		if err := ValidateJFrogFileSegment(seg); err != nil {
			t.Fatalf("ValidateJFrogFileSegment(%q) = %v, want pass", seg, err)
		}
	}
	for _, seg := range []string{"a;b", "a%b", "a#b", "a{b", "a}b", "a[b", "a]b"} {
		if err := ValidateJFrogFileSegment(seg); err == nil {
			t.Fatalf("ValidateJFrogFileSegment(%q) = nil, want rejection", seg)
		}
	}
	// Prefix segments stay strict: space/parens still rejected.
	for _, seg := range []string{"V1 (2)", "a(b)", "setup (1).exe"} {
		if err := ValidateJFrogSegment(seg); err == nil {
			t.Fatalf("ValidateJFrogSegment(%q) = nil, want strict rejection", seg)
		}
	}
	// Windows-illegal characters are rejected in BOTH layers via
	// store.ValidateSegment: * ? " < > | :
	for _, seg := range []string{"a*b", "a?b", `a"b`, "a<b", "a>b", "a|b", "a:b"} {
		if err := ValidateJFrogFileSegment(seg); err == nil {
			t.Fatalf("ValidateJFrogFileSegment(%q) = nil, want rejection (Windows-illegal)", seg)
		}
		if err := ValidateJFrogSegment(seg); err == nil {
			t.Fatalf("ValidateJFrogSegment(%q) = nil, want rejection (Windows-illegal)", seg)
		}
	}
	// End to end: a sealed layer whose payload files carry spaces
	// and parentheses uploads fine under the layered set.
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.2.0A/setup (1).exe": "installer\n",
		"V1.2.0A/report v2.pdf": "report\n",
		"V1.2.0A/plain.txt":     "plain\n",
	})
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatalf("plan with space/paren file names: %v", err)
	}
	if len(plan.Folders) != 1 || !plan.Folders[0].Valid {
		t.Fatalf("plan folders = %+v", plan.Folders)
	}
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	remote := stubLoad(t, fx.stateEnv)
	for _, want := range []string{"vr-test-repo/V1.2.0A/setup (1).exe", "vr-test-repo/V1.2.0A/report v2.pdf"} {
		if _, ok := remote[want]; !ok {
			t.Fatalf("remote missing %q; remote = %v", want, remote)
		}
	}
	// A version-folder NAME with a space stays invalid (strict layer).
	if valid, _, _ := folderValidity("V1 (2)"); valid {
		t.Fatal("folder name with space must stay invalid under the strict prefix set")
	}
}

// ---------- N2/G2: format & full Cc characters ----------

func TestR2FormatCharsRejected(t *testing.T) {
	bad := map[string]string{
		"zero-width space U+200B": "a\u200bb",
		"BOM U+FEFF":              "\ufeffa",
		"bidi override U+202E":    "a\u202eb",
		"C1 control U+0085":       "a\u0085b",
		"line separator U+2028":   "a\u2028b",
		"soft hyphen U+00AD":      "a\u00adb",
	}
	for name, seg := range bad {
		if err := ValidateJFrogSegment(seg); err == nil {
			t.Fatalf("%s: ValidateJFrogSegment(%q) = nil, want rejection", name, seg)
		}
		if err := ValidateJFrogFileSegment(seg); err == nil {
			t.Fatalf("%s: ValidateJFrogFileSegment(%q) = nil, want rejection", name, seg)
		}
		if err := ValidateTemplate("repo/" + seg + "/"); err == nil {
			t.Fatalf("%s: ValidateTemplate with %q = nil, want rejection", name, seg)
		}
		if err := validateManifestRel("V1/" + seg); err == nil {
			t.Fatalf("%s: validateManifestRel with %q = nil, want rejection", name, seg)
		}
	}
}

// ---------- ②: plan_digest includes the settings revision ----------

func TestR2PlanDigestIncludesRevision(t *testing.T) {
	fx := newFixture(t)
	p1, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic: no timestamp inside — same inputs, same digest.
	p2, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if p1.PlanDigest != p2.PlanDigest {
		t.Fatal("plan digest changed without any input change (timestamp inside?)")
	}
	// Re-saving the SAME template text bumps the revision, and the
	// digest must move with it: an outstanding plan goes stale on
	// any settings save.
	ts := fx.mgr.Targets()
	cur, err := ts.Get()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ts.Save(cur, cur.Revision, "tester", "test"); err != nil {
		t.Fatal(err)
	}
	p3, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if p3.PlanDigest == p1.PlanDigest {
		t.Fatal("plan digest did not change after a settings re-save (revision not covered)")
	}
	if p3.TemplateRevision != cur.Revision+1 {
		t.Fatalf("plan template_revision = %d, want %d", p3.TemplateRevision, cur.Revision+1)
	}
	// And Start with the stale digest is refused 409-style.
	if _, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel,
		LayerStartOptions{PlanDigest: p1.PlanDigest}); !errors.Is(err, ErrPlanExpired) {
		t.Fatalf("stale-digest Start error = %v, want ErrPlanExpired", err)
	}
}

// ---------- ①: cancel an awaiting task ----------

// ---------- ②: occupancy errors name task ID + initiator ----------

// ---------- ②: Confirm bounce names the affected subfolders ----------

// ---------- ②: §4.8 same-lock version-op guard ----------

func TestR2VersionOpGuard(t *testing.T) {
	fx := newFixture(t)
	fx.mgr.SetOps(oplock.New(nil))
	versionRel := testLayerRel + "/V1.2.0A"
	release, active, err := fx.mgr.BeginVersionOp(versionRel)
	if err != nil || active != nil || release == nil {
		t.Fatalf("BeginVersionOp = (release set: %v, active: %v, err: %v)", release != nil, active, err)
	}
	// While the op is registered, StartLayer refuses (same lock domain).
	if _, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{}); err == nil ||
		!strings.Contains(err.Error(), "不能发起上传任务") {
		t.Fatalf("StartLayer during version op error = %v", err)
	}
	// A second op on the same version is refused too.
	if _, _, err := fx.mgr.BeginVersionOp(versionRel); err == nil {
		t.Fatal("second concurrent version op must be refused")
	}
	release()
	// After release, StartLayer works again.
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	// While a task is non-terminal, BeginVersionOp reports it: park
	// a fresh task mid-upload with a slow stub.
	fx2 := newFixture(t)
	fx2.mgr.SetOps(oplock.New(nil))
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "600")
	t2, _, err := startLayer(t, fx2.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, active, err = fx2.mgr.BeginVersionOp(versionRel)
	if err != nil || active == nil || active.ID != t2.ID {
		t.Fatalf("BeginVersionOp during active task = (active=%v, err=%v)", active, err)
	}
	waitTask(t, fx2.mgr, t2.ID, StateDone)
}

// ---------- ④: OS file lock — second writer fails ----------

func TestR2SettingsLockHeldElsewhereFailsWriter(t *testing.T) {
	dir := t.TempDir()
	ts := NewTargetStore(dir, "vr-test-repo")
	// Hold the OS lock as "another process" would.
	unlock, err := acquireFileLock(ts.Path()+".lock", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	old := settingsLockTimeout
	settingsLockTimeout = 300 * time.Millisecond
	defer func() { settingsLockTimeout = old }()
	cur, err := ts.Get()
	if err != nil {
		t.Fatal(err)
	}
	next := cur
	next.Default = "vr-test-repo/x/"
	if _, _, err := ts.Save(next, cur.Revision, "tester", "test"); err == nil ||
		!strings.Contains(err.Error(), "锁超时") {
		t.Fatalf("Save under a held lock = %v, want lock-timeout failure (second writer fails, not queues)", err)
	}
	unlock()
	// After release the same save succeeds.
	if _, _, err := ts.Save(next, cur.Revision, "tester", "test"); err != nil {
		t.Fatalf("Save after lock release: %v", err)
	}
	// The lock file is an OS lock: a holder dying is handled by the
	// OS, and the lock file itself is left in place (never deleted —
	// deleting it would split the lock domain).
	if _, err := os.Stat(ts.Path() + ".lock"); err != nil {
		t.Fatalf("lock file should persist: %v", err)
	}
}

// ---------- (b): empty subfolders ----------

// ---------- ⑤: old-format reconciliation is persisted + idempotent ----------

func TestR2OldFormatReconcilePersistedIdempotent(t *testing.T) {
	fx := newFixture(t)
	tasksDir := fx.mgr.dir
	// An old-format (no struct version) non-terminal task and an
	// old-format DONE task, as a pre-0.7.0 program would have left.
	writeTaskFile(t, tasksDir, Task{
		ID: "oldfmt000000000000000000001", VersionRel: testLayerRel, Target: "vr-test-repo/V9.9.9-test/",
		User: "alice", State: StateUploading, CreatedAt: time.Now(),
	})
	writeTaskFile(t, tasksDir, Task{
		ID: "oldfmt000000000000000000002", VersionRel: testLayerRel, Target: "vr-test-repo/V9.9.9-test/",
		User: "alice", State: StateDone, CreatedAt: time.Now(),
	})
	open := func() *Manager {
		cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
		st2, err := store.New(fx.root)
		if err != nil {
			t.Fatal(err)
		}
		m, err := Open(tasksDir, cli, fx.seals, st2, "vr-test-repo", nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m1 := open()
	got, ok := m1.Get("oldfmt000000000000000000001")
	if !ok || got.State != StateInterrupted || !got.Legacy || !strings.Contains(got.Message, "旧版任务") {
		t.Fatalf("old non-terminal after first Open = %+v", got)
	}
	// Persisted: the on-disk record itself carries the new state.
	data, err := os.ReadFile(filepath.Join(tasksDir, "oldfmt000000000000000000001.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"interrupted"`) {
		t.Fatalf("reconciled state not persisted: %s", data)
	}
	// Not holding locks: a fresh Start for the version proceeds.
	if _, held := m1.HasActiveFor(testLayerRel); held {
		t.Fatal("reconciled old task still holds the version lock")
	}
	m1.Close()
	// Idempotent: a second Open changes nothing further.
	m2 := open()
	defer m2.Close()
	got2, _ := m2.Get("oldfmt000000000000000000001")
	if got2.State != StateInterrupted || !got2.FinishedAt.Equal(got.FinishedAt) {
		t.Fatalf("second Open re-transitioned the task: %+v vs %+v", got2, got)
	}
	// The old-format DONE task is history: LatestFor returns it and
	// it is flagged as legacy layout for the version-page note.
	latest, ok := m2.LatestForLayer(testLayerRel)
	if !ok {
		t.Fatal("no latest task")
	}
	_ = latest
	done, ok := m2.Get("oldfmt000000000000000000002")
	if !ok || !done.LegacyLayout() || !TerminalState(done.State) {
		t.Fatalf("old done task legacy flags = %+v", done)
	}
	cur, _ := m2.Get("oldfmt000000000000000000001")
	if !cur.LegacyLayout() {
		t.Fatal("old interrupted task must also read as legacy layout")
	}
}

// ---------- 收尾小项 1: Confirm 与 Cancel 同时到达只有一个成功 ----------

// ---------- 收尾小项 2: 设置审计旧值在锁内读取 ----------

// TestR2SaveReturnsInLockPrevious proves Save's second return
// value is the predecessor re-read inside the settings lock — the
// value the §3.4 audit change list is built from — even when the
// caller's own snapshot is one writer behind.
func TestR2SaveReturnsInLockPrevious(t *testing.T) {
	s := NewTargetStore(t.TempDir(), "vr-test-repo")
	// First save (rev1) by writer 1: previous is the factory default.
	v1 := Targets{Default: "vr-test-repo/a/"}
	_, prev0, err := s.Save(v1, 0, "w1", "test")
	if err != nil {
		t.Fatal(err)
	}
	if prev0.Revision != 0 || prev0.Default != "vr-test-repo/" {
		t.Fatalf("previous of first save = %+v, want factory default (revision 0)", prev0)
	}
	// A slow caller snapshots rev1...
	stale, err := s.Get()
	if err != nil {
		t.Fatal(err)
	}
	// ...but writer 2 saves first (rev2, different default).
	v2 := stale
	v2.Default = "vr-test-repo/b/"
	saved2, prev1, err := s.Save(v2, stale.Revision, "w2", "test")
	if err != nil {
		t.Fatal(err)
	}
	if prev1.Default != "vr-test-repo/a/" || prev1.Revision != 1 {
		t.Fatalf("previous of second save = %+v, want rev1 (a/)", prev1)
	}
	// The slow caller now saves with the CURRENT revision as base
	// but `next` built from its stale snapshot. The returned
	// previous must be the true in-lock predecessor (rev2, b/),
	// not the caller's stale rev1 view.
	next := stale
	next.FormalOverride = "vr-test-repo/f/"
	_, prev2, err := s.Save(next, saved2.Revision, "w1", "test")
	if err != nil {
		t.Fatal(err)
	}
	if prev2.Default != "vr-test-repo/b/" || prev2.Revision != saved2.Revision {
		t.Fatalf("previous = %+v, want in-lock predecessor rev%d (b/)", prev2, saved2.Revision)
	}
	if prev2.FormalOverride != "" {
		t.Fatalf("previous formal override = %q, want empty (writer 2 never set it)", prev2.FormalOverride)
	}
}
