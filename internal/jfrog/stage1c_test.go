package jfrog

// Stage 1c tests (plan-0.7.0 §8): T1, T2, T3, T7, T8, T9, T12, T13,
// T14, T23, T24, T25, T26, T28, T30. T4/T5/T6/T10/T11/T29 belong to
// stage 1d and are not covered here.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
)

// ---------- custom fixture ----------

type customFixture struct {
	mgr      *Manager
	seals    *seal.Store
	st       *store.Store
	root     string
	dataDir  string
	stateEnv string
	repo     string
}

// buildCustomFixture seals every given version rel with the given
// files, optionally pre-writing a targets file through a TargetStore
// (the stage-1d settings write path is not built yet, so tests write
// settings through the store directly, per the stage brief).
func buildCustomFixture(t *testing.T, versions map[string]map[string]string, targets *Targets) *customFixture {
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
	for rel, files := range versions {
		verAbs := filepath.Join(root, filepath.FromSlash(rel))
		for frel, content := range files {
			p := filepath.Join(verAbs, filepath.FromSlash(frel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := seals.Seal(rel, "tester"); err != nil {
			t.Fatalf("seal %s: %v", rel, err)
		}
	}
	if targets != nil {
		ts := NewTargetStore(dataDir, "vr-test-repo")
		cur, err := ts.Get()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := ts.Save(*targets, cur.Revision, "tester", "test"); err != nil {
			t.Fatalf("save targets: %v", err)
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

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---------- T1 ----------

// ---------- T2 ----------

// ---------- T3 ----------

// ---------- T7 (grouped collision + per-group skip counting) ----------

// ---------- T8 ----------

// ---------- T9 ----------

// ---------- T12 ----------

// ---------- T13 ----------

// ---------- T14 ----------

func writeTaskFile(t *testing.T, dir string, task Task) {
	t.Helper()
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, task.ID+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// ---------- T23 ----------

func TestT23LockNormalizationAndContainment(t *testing.T) {
	a := NormalizeTargetPrefix("Repo/V1")
	b := NormalizeTargetPrefix("repo/v1/")
	c := NormalizeTargetPrefix("REPO/V1//")
	if a != b || b != c {
		t.Fatalf("case/trailing-slash variants differ: %q %q %q", a, b, c)
	}
	composed := NormalizeTargetPrefix("repo/café/")
	decomposed := NormalizeTargetPrefix("repo/cafe\u0301/")
	if composed != decomposed {
		t.Fatalf("NFC variants differ: %q vs %q", composed, decomposed)
	}
	if !prefixesConflict(NormalizeTargetPrefix("X/V1/"), NormalizeTargetPrefix("x/v1/sub/")) {
		t.Fatal("prefix containment not detected")
	}
	if prefixesConflict(NormalizeTargetPrefix("X/V1.2.0A/"), NormalizeTargetPrefix("X/V1.2.0A-ext/")) {
		t.Fatal("segment-boundary lookalikes wrongly conflict")
	}
	if !prefixesConflict(NormalizeTargetPrefix("X/V1/"), NormalizeTargetPrefix("X/V1/")) {
		t.Fatal("equal prefixes do not conflict")
	}
}

// ---------- T24 ----------

func TestT24StartupReconciliationReleasesLocks(t *testing.T) {
	fx := newFixture(t)
	tasksDir := fx.mgr.dir
	// Current-format (struct 2) tasks left in the running state by
	// a dead process: reconciliation must mark them interrupted and
	// release their layer + target locks.
	for i := range 2 {
		writeTaskFile(t, tasksDir, Task{
			ID: "recon000000000000000000000" + string(rune('1'+i)), LayerRel: testLayerRel,
			StructVersion: TaskStructVersion,
			Folders:       []FolderResult{{Name: "V1.2.0A", TargetPrefix: "vr-test-repo/V1.2.0A/", Outcome: ""}},
			Files:         []FileEntry{{Rel: "V1.2.0A/app.bin", Sub: "V1.2.0A", State: FilePending}},
			User:          "alice", State: StateRunning, CreatedAt: time.Now(),
		})
	}
	var auditLines []string
	audit := func(user, ip, action, path, result string) {
		auditLines = append(auditLines, action+" "+result)
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	st2, err := store.New(fx.root)
	if err != nil {
		t.Fatal(err)
	}
	mgr2, err := Open(tasksDir, cli, fx.seals, st2, "vr-test-repo", audit)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr2.Close()
	joined := strings.Join(auditLines, "\n")
	if !strings.Contains(joined, "JFrog 启动对账") || !strings.Contains(joined, "vr-test-repo/V1.2.0A/") ||
		!strings.Contains(joined, "recon0000000000000000000001") {
		t.Fatalf("reconciliation audit lines = %v", auditLines)
	}
	entries, _ := os.ReadDir(tasksDir)
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "recon") && strings.HasSuffix(e.Name(), ".json") {
			data, _ := os.ReadFile(filepath.Join(tasksDir, e.Name()))
			var tk Task
			_ = json.Unmarshal(data, &tk)
			if tk.State != StateInterrupted {
				t.Fatalf("leftover task %s state = %s", tk.ID, tk.State)
			}
			n++
		}
	}
	if n != 2 {
		t.Fatalf("reconciled tasks = %d", n)
	}
	// Locks released: the same layer can be started again.
	mgr2.UploadBackoff = time.Millisecond
	if chk := mgr2.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("mgr2 check: %+v", chk)
	}
	task, _, err := startLayer(t, mgr2, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatalf("start after reconciliation: %v", err)
	}
	waitTask(t, mgr2, task.ID, StateDone)
}

// ---------- T28 ----------

func TestT28ManifestPathValidationRejectsWhole(t *testing.T) {
	// Unit-level: the §4.2 gate itself.
	for _, rel := range []string{"../evil.txt", "a/../../evil.txt", "a\\b.txt", "/abs.txt", "a//b.txt",
		"V1/bad%file.txt", "V1/bad;file.txt"} {
		err := validateManifestRel(rel)
		// The entry is named in the error (possibly %q-escaped).
		if err == nil || (!strings.Contains(err.Error(), rel) && !strings.Contains(err.Error(), strconv.Quote(rel))) {
			t.Fatalf("validateManifestRel(%q) = %v, want naming rejection", rel, err)
		}
	}
	// N2 (layered character set): spaces and
	// parentheses in FILE-NAME segments (below the subfolder name)
	// are legal payload names now — they must NOT be rejected.
	// (They were rejected when this test was written, under the
	// single strict set; the first segment stays strict, see the
	// tests.)
	for _, rel := range []string{"V1/bad file.txt", "V1/a(b).txt", "V1/setup (1).exe", "V1/report v2.pdf"} {
		if err := validateManifestRel(rel); err != nil {
			t.Fatalf("validateManifestRel(%q) = %v, want acceptance under the layered file-name set", rel, err)
		}
	}
	// End-to-end: a sealed layer whose manifest contains a
	// JFrog-forbidden segment (% is legal on disk and for
	// ValidateSegment, so sealing succeeds) is refused by both
	// PlanLayer and StartLayer, naming the entry, with zero uploads.
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.2.0A/bad%file.txt": "x\n", "V1.2.0A/ok.txt": "y\n",
	})
	if _, err := fx.mgr.PlanLayer(testLayerRel); err == nil || !strings.Contains(err.Error(), "bad%file.txt") {
		t.Fatalf("plan error = %v", err)
	}
	if _, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{}); err == nil || !strings.Contains(err.Error(), "bad%file.txt") {
		t.Fatalf("start error = %v", err)
	}
	if got := stubUploads(t, fx.stateEnv); got != 0 {
		t.Fatalf("uploads = %d, want 0", got)
	}
}

// ---------- T30 ----------
