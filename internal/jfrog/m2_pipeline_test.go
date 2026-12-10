package jfrog

// M2 tests (plan-0.8.0 §10): layer tasks, whole-folder upload,
// §4 status derivation (incl. R1 recheck observations), §5 two
// prechecks + pagination + post-upload verify, §6 mutex/timeouts.
// All remote behaviour is the stub CLI double — never a real
// Artifactory.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/users"
)

// newLayerFixtureCustom builds a sealed layer at testLayerRel from
// "<folder>/<rel>" → content entries.
func newLayerFixtureCustom(t *testing.T, files map[string]string) *fixture {
	t.Helper()
	stateFile := stubEnv(t)
	root := t.TempDir()
	layerAbs := filepath.Join(root, filepath.FromSlash(testLayerRel))
	for rel, content := range files {
		p := filepath.Join(layerAbs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatalf("seal layer fixture: %v", err)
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
	return &fixture{mgr: mgr, seals: seals, root: root, layerAbs: layerAbs, stateEnv: stateFile}
}

func statusOf(t *testing.T, mgr *Manager, layer, folder string) FolderStatus {
	t.Helper()
	statuses, _ := mgr.FolderStatuses(layer)
	for _, fs := range statuses {
		if fs.Name == folder {
			return fs
		}
	}
	t.Fatalf("no status for folder %q in %v", folder, statuses)
	return FolderStatus{}
}

// ---------- full chain + zero-transfer second run ----------

func TestM2FullChainAndZeroTransfer(t *testing.T) {
	fx := newFixture(t)
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Folders) != 3 || plan.BasePrefix != "vr-test-repo/" {
		t.Fatalf("plan = %+v", plan)
	}
	for _, f := range plan.Folders {
		if f.TargetPrefix != "vr-test-repo/"+f.Name+"/" || f.Digest == "" {
			t.Fatalf("folder plan = %+v", f)
		}
		// Empty remote: display precheck says uploadable.
		if f.Precheck != "empty" {
			t.Fatalf("folder %s precheck = %q", f.Name, f.Precheck)
		}
	}
	task, existing, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{PlanDigest: plan.PlanDigest})
	if err != nil || existing {
		t.Fatalf("start: existing=%v err=%v", existing, err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	if done.UploadedCount != folderFileCount {
		t.Fatalf("counts: %+v", done)
	}
	hashes := layerManifestHashes(t, fx)
	remote := stubLoad(t, fx.stateEnv)
	if len(remote) != folderFileCount {
		t.Fatalf("remote = %v", remote)
	}
	for rel, h := range hashes {
		if !strings.Contains(rel, "/") {
			continue // layer-root file: in the manifest, never uploaded
		}
		if remote["vr-test-repo/"+rel] != h {
			t.Fatalf("remote hash mismatch for %s", rel)
		}
	}
	for k := range remote {
		if strings.HasSuffix(k, "SHA256SUMS.txt") || strings.Contains(k, "层根文件") {
			t.Fatalf("unexpected remote file: %s", k)
		}
	}
	statuses, summary := fx.mgr.FolderStatuses(testLayerRel)
	for _, fs := range statuses {
		if fs.Status != StatusUploaded {
			t.Fatalf("status after upload = %+v", fs)
		}
		if fs.LastCheckedAt.IsZero() {
			t.Fatalf("folder %s has no LastCheckedAt after verify", fs.Name)
		}
	}
	if summary != "全部已上传" {
		t.Fatalf("summary = %q", summary)
	}
	// Second run: everything identical → zero transfers, still done.
	before := stubUploads(t, fx.stateEnv)
	task2, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done2 := waitTask(t, fx.mgr, task2.ID, StateDone)
	if done2.UploadedCount != 0 || done2.SkippedCount != folderFileCount {
		t.Fatalf("second run counts: %+v", done2)
	}
	if got := stubUploads(t, fx.stateEnv); got != before {
		t.Fatalf("second run performed %d uploads, want 0", got-before)
	}
	// Display precheck now reports consistent for every folder.
	plan2, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan2.Folders {
		if f.Precheck != "consistent" {
			t.Fatalf("folder %s precheck after upload = %q", f.Name, f.Precheck)
		}
	}
}

// ---------- unsealed layer cannot upload (§2) ----------

func TestM2UnsealedLayerRefused(t *testing.T) {
	fx := newFixtureBare(t)
	if chk := fx.mgr.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("stub self-check not available: %+v", chk)
	}
	if _, err := fx.mgr.PlanLayer(testLayerRel); err == nil || !strings.Contains(err.Error(), "未封版") {
		t.Fatalf("plan on unsealed layer = %v", err)
	}
	if _, _, err := startLayer(t, fx.mgr, "u", "127.0.0.1", testLayerRel, LayerStartOptions{}); err == nil ||
		!strings.Contains(err.Error(), "未封版") {
		t.Fatalf("start on unsealed layer = %v", err)
	}
}

// ---------- pre-task re-verify blocks everything (§5) ----------

func TestM2PreTaskReverifyBlocksTampered(t *testing.T) {
	fx := newFixture(t)
	p := filepath.Join(fx.layerAbs, "V1.2.0A", "app.bin")
	_ = os.Chmod(p, 0o644)
	if err := os.WriteFile(p, []byte("tampered-binary\n"), 0o644); err != nil { // same size
		t.Fatal(err)
	}
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateFailed)
	if !strings.Contains(done.Message, "重验不通过") {
		t.Fatalf("message = %q", done.Message)
	}
	if stubUploads(t, fx.stateEnv) != 0 {
		t.Fatal("files were uploaded despite failed re-verification")
	}
	// §3: the failed re-verify also flips the whole layer to
	// 封版异常 (the seal store marks it inside VerifyFoldersRecheck).
	if info := fx.seals.LayerStatus(testLayerRel); info.State != seal.StateAbnormal {
		t.Fatalf("layer state after failed re-verify = %q, want %q （封版异常）", info.State, seal.StateAbnormal)
	}
}

// ---------- blocked folder, partial completion, recheck, retry ----------

func TestM2BlockedPartialRecheckRetry(t *testing.T) {
	fx := newFixture(t)
	hashes := layerManifestHashes(t, fx)
	metas := map[string]stubMeta{}
	// A: fully consistent remotely (zero-transfer upload) — object
	// seeds with the files' real comparison triples.
	for rel := range hashes {
		if strings.HasPrefix(rel, "V1.2.0A/") {
			metas["vr-test-repo/"+rel] = fx.metaOf(t, rel)
		}
	}
	// B: one file with different content → interception.
	stubSeedMixed(t, fx.stateEnv, metas, map[string]string{
		"vr-test-repo/V1.2.0B/说明.txt": strings.Repeat("f", 64),
	})

	// Display precheck flags B before anything starts.
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Folders {
		if f.Name == "V1.2.0B" && f.Precheck != "blocked" {
			t.Fatalf("B display precheck = %q", f.Precheck)
		}
	}

	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if done.Message != "部分完成：2 个已上传，1 个需先清理远端" {
		t.Fatalf("message = %q", done.Message)
	}
	frA := folderResult(t, done, "V1.2.0A")
	if frA.Outcome != OutcomeUploaded || frA.Uploaded != 0 || frA.Skipped != 2 {
		t.Fatalf("A result = %+v (want zero-transfer uploaded)", frA)
	}
	frB := folderResult(t, done, "V1.2.0B")
	if frB.Outcome != OutcomeBlocked || len(frB.Mismatches) != 1 || frB.Mismatches[0].Kind != "different" {
		t.Fatalf("B result = %+v", frB)
	}
	if frB.Source != "非本站上传" {
		t.Fatalf("B block source = %q, want 非本站上传 (no history)", frB.Source)
	}
	if !strings.Contains(frB.Message, "请联系 JFrog 版本管理员在 JFrog 上删除以上路径后，点击『重新检查』") {
		t.Fatalf("B message lacks the fixed guidance: %q", frB.Message)
	}
	// Derivation: B needs cleanup; the layer summary flags 需处理.
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0B"); fs.Status != StatusBlocked {
		t.Fatalf("B status = %+v", fs)
	}
	_, summary := fx.mgr.FolderStatuses(testLayerRel)
	if summary != "需处理" {
		t.Fatalf("summary = %q, want 需处理", summary)
	}

	// A failing recheck (search down) must NOT clear the block (R2).
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "V1.2.0B")
	if _, err := fx.mgr.Recheck("alice", testLayerRel, "V1.2.0B"); err == nil {
		t.Fatal("recheck succeeded despite search failure")
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0B"); fs.Status != StatusBlocked {
		t.Fatalf("B status after failed recheck = %+v", fs)
	}
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "")

	// The JFrog admin cleans the remote folder; recheck passes and
	// records the R1 observation; the card flips to 可上传. The
	// state surgery goes through the RAW map so A's object seeds
	// keep their comparison triples.
	raw := stubFilesRaw(t, fx.stateEnv)
	delete(raw, "vr-test-repo/V1.2.0B/说明.txt")
	stubWriteFilesRaw(t, fx.stateEnv, raw)
	rec, err := fx.mgr.Recheck("alice", testLayerRel, "V1.2.0B")
	if err != nil || !rec.Passed {
		t.Fatalf("recheck = %+v err=%v", rec, err)
	}
	fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0B")
	if fs.Status != StatusRecheckOK {
		t.Fatalf("B status after passed recheck = %+v (observation must invalidate the block, not mark uploaded)", fs)
	}

	// Retry = a NEW task with only B; the old task is untouched.
	one := []string{"V1.2.0B"}
	task2, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{Folders: &one})
	if err != nil {
		t.Fatal(err)
	}
	done2 := waitTask(t, fx.mgr, task2.ID, StateDone)
	if len(done2.Folders) != 1 || done2.Folders[0].Name != "V1.2.0B" {
		t.Fatalf("retry task folders = %+v", done2.Folders)
	}
	old, _ := fx.mgr.Get(task.ID)
	if old.State != StatePartial || folderResult(t, old, "V1.2.0B").Outcome != OutcomeBlocked {
		t.Fatalf("old task changed by retry: %+v", old)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0B"); fs.Status != StatusUploaded {
		t.Fatalf("B status after retry = %+v", fs)
	}
}

// ---------- extras after upload (§5 verify) ----------

func TestM2ExtrasReported(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_EXTRA_FILE", "vr-test-repo/V1.2.0A/多余.tmp")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	frB := folderResult(t, done, "V1.2.0A")
	if frB.Outcome != OutcomeHasExtras || len(frB.Mismatches) != 1 || frB.Mismatches[0].Kind != "extra" {
		t.Fatalf("B result = %+v", frB)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusHasExtras {
		t.Fatalf("A status = %+v", fs)
	}
}

// ---------- search failure → undetermined, zero uploads for it ----------

func TestM2SearchFailureUndetermined(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "V1.2.0B")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	frB := folderResult(t, done, "V1.2.0B")
	if frB.Outcome != OutcomeUndetermined {
		t.Fatalf("B outcome = %+v (query failure must never pass as verified)", frB)
	}
	if got := stubUploads(t, fx.stateEnv); got != 3 {
		t.Fatalf("uploads = %d, want 3 (A's 2 + C's 1; B untouched)", got)
	}
}

// ---------- pagination: a >1000-file folder uploads fully ----------

func TestM2PaginationLargeFolder(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 1205; i++ {
		files[fmt.Sprintf("VBIG/f%04d.txt", i)] = fmt.Sprintf("payload-%d\n", i)
	}
	fx := newLayerFixtureCustom(t, files)
	// Disable per-call wall-clock timeouts so heavy parallel CPU contention
	// cannot cause spurious flakes (0.9.1 hardening item 1).
	fx.mgr.SearchTimeout = 0
	fx.mgr.UploadTimeout = 0
	// Pre-seed 1180 of 1205 files remotely (identical): the resume decision
	// still requires the FULL 7-page snapshot (>1000 files at SearchPageSize=200),
	// while avoiding hundreds of redundant stub subprocess spawns per run.
	hashes := layerManifestHashes(t, fx)
	seed := map[string]stubMeta{}
	for rel := range hashes {
		seed["vr-test-repo/"+rel] = fx.metaOf(t, rel)
		if len(seed) >= 1180 {
			break
		}
	}
	stubSeedMeta(t, fx.stateEnv, seed)
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	fr := folderResult(t, done, "VBIG")
	if fr.Skipped != 1180 || fr.Uploaded != 25 {
		t.Fatalf("VBIG result = %+v (paged snapshot must see all 1205)", fr)
	}
	if got := len(stubLoad(t, fx.stateEnv)); got != 1205 {
		t.Fatalf("remote files = %d, want 1205", got)
	}
}

// ---------- prefix-sibling folders do not cross-talk (§5) ----------

func TestM2PrefixSiblingFolders(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.2.0A/x.txt":  "one\n",
		"V1.2.0AB/y.txt": "two\n",
	})
	// Junk under the AB target must not block or taint A.
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/V1.2.0AB/y.txt": strings.Repeat("f", 64),
	})
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("A outcome = %+v (AB's dirt must not leak into A)", fr)
	}
	if fr := folderResult(t, done, "V1.2.0AB"); fr.Outcome != OutcomeBlocked {
		t.Fatalf("AB outcome = %+v", fr)
	}
}

// ---------- §4 derivation: reseal / template change / failure ----------

func TestM2DerivationLifecycle(t *testing.T) {
	fx := newFixture(t)
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)

	// Change only B's content and reseal: A/C stay 已上传, B 待重传.
	if err := fx.seals.UnsealLayerMode(testLayerRel, users.Operator{Login: "tester"}, seal.UnsealDelete, "V1.2.0B"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(fx.layerAbs, "V1.2.0B", "说明.txt")
	_ = os.Chmod(p, 0o644)
	if err := os.WriteFile(p, []byte("改版后的说明\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatal(err)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploaded {
		t.Fatalf("A after reseal = %+v", fs)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0B"); fs.Status != StatusStale {
		t.Fatalf("B after content change + reseal = %+v, want 待重传", fs)
	}
	// Unsealed layer: statuses degrade to 未上传 with last-result note.
	if err := fx.seals.UnsealLayer(testLayerRel, "tester"); err != nil {
		t.Fatal(err)
	}
	fsA := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A")
	if fsA.Status != StatusNotUploadable || !strings.Contains(fsA.LastResult, "上次结果：已上传") {
		t.Fatalf("A while unsealed = %+v (want 不可上传 + 上次结果 as history, plan §4 row 2)", fsA)
	}
	if _, _, err := fx.seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatal(err)
	}
	// Template change: successful folders now point at an old path.
	ts := fx.mgr.Targets()
	cur, err := ts.Get()
	if err != nil {
		t.Fatal(err)
	}
	next := cur
	next.Default = "vr-test-repo/{批次}/"
	if _, _, err := ts.Save(next, cur.Revision, "tester", "test"); err != nil {
		t.Fatal(err)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploadedOld {
		t.Fatalf("A after template change = %+v, want 已上传到旧路径", fs)
	}
}

func TestM2FailedFolderKeepsFailedStatus(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_FAIL_UPLOAD", "core.so")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if fr := folderResult(t, done, "V1.2.0C"); fr.Outcome != OutcomeFailed {
		t.Fatalf("C outcome = %+v", fr)
	}
	// §4 row 10: a folder that failed and never succeeded shows
	// 失败（可重试）, NOT 未上传.
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0C"); fs.Status != StatusFailedRetry {
		t.Fatalf("C status = %+v", fs)
	}
	t.Setenv("JFROG_STUB_FAIL_UPLOAD", "")
	one := []string{"V1.2.0C"}
	task2, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{Folders: &one})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task2.ID, StateDone)
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0C"); fs.Status != StatusUploaded {
		t.Fatalf("C status after retry = %+v", fs)
	}
}

// ---------- §6: layer mutex, target lock across layers ----------

func TestM2LayerMutexReturnsExisting(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "300")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	again, existing, err := startLayer(t, fx.mgr, "bob", "127.0.0.2", testLayerRel, LayerStartOptions{})
	if err != nil || !existing || again.ID != task.ID {
		t.Fatalf("mutex: existing=%v again=%+v err=%v", existing, again, err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
}

func TestM2TargetLockAcrossLayers(t *testing.T) {
	// Two layers (formal + functional) whose templates resolve to
	// the SAME base and which carry a same-named folder: the second
	// layer's start must be refused with the lock holder named.
	files := map[string]string{"V1.2.0A/app.bin": "fake-app-binary\n"}
	fx := newLayerFixtureCustom(t, files)
	funcRel := "DEMO-演示项目/DEMO-BATCH-001/功能版本"
	funcAbs := filepath.Join(fx.root, filepath.FromSlash(funcRel), "V1.2.0A")
	if err := os.MkdirAll(funcAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(funcAbs, "app.bin"), []byte("fake-app-binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.seals.SealLayer(funcRel, "tester"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "800")
	task, _, err := startLayerBy(t, fx.mgr, users.Operator{Login: "alice", Name: "爱丽丝", IP: "127.0.0.1"}, testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = startLayer(t, fx.mgr, "bob", "127.0.0.2", funcRel, LayerStartOptions{})
	if !errors.Is(err, ErrTargetLocked) {
		t.Fatalf("cross-layer start error = %v, want ErrTargetLocked", err)
	}
	if !strings.Contains(err.Error(), task.ID) {
		t.Fatalf("lock error must name holder task: %v", err)
	}
	// §13.9 N-06 （组装批，代码侧补法）: the occupancy
	// notice names the initiator by DISPLAY name (the frozen
	// §13.4 name), not by login name.
	if !strings.Contains(err.Error(), "爱丽丝") || strings.Contains(err.Error(), "发起人 alice") {
		t.Fatalf("lock error must name holder by display name (§13.9 N-06): %v", err)
	}
	// §13.9 N-06 (traceability closure): the notice also names the
	// contested folder and the holder's start time. The time
	// follows the #15 caliber (0.8.3 batch 3): YYYY-MM-DD HH:mm,
	// never seconds.
	if !strings.Contains(err.Error(), "V1.2.0A") || !strings.Contains(err.Error(), "开始于 ") ||
		!regexp.MustCompile(`开始于 \d{4}-\d{2}-\d{2} \d{2}:\d{2}(^|[^:\d])`).MatchString(err.Error()) {
		t.Fatalf("lock error must name the folder + start time (§13.9 N-06): %v", err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	// After the first task ends, the functional layer may proceed.
	task2, _, err := startLayer(t, fx.mgr, "bob", "127.0.0.2", funcRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task2.ID, StateDone)
}

// ---------- §6: per-call timeout → folder failed, locks released ----------

func TestM2UploadTimeoutFailsAndReleases(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "400")
	fx.mgr.UploadTimeout = 30 * time.Millisecond
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateFailed)
	if done.FailedCount != 3 {
		t.Fatalf("timeout task = %+v, want all folders failed", done)
	}
	// Locks released: a fresh task with a sane timeout completes.
	fx.mgr.UploadTimeout = 30 * time.Second
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "")
	task2, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatalf("start after timeout task: %v", err)
	}
	waitTask(t, fx.mgr, task2.ID, StateDone)
}

// ---------- B4: PUT 403 → recheck the file ----------

func TestM2Upload403Recheck(t *testing.T) {
	// (a) 403 and the file did NOT land: the remote holds nothing
	// for this file, so there is nothing conflicting to intercept
	// — an ordinary upload failure (CI fix; the pre-fix code
	// blocked here, which also made a merely-misdetected 403
	// unrecoverable as a plain retryable failure).
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_UPLOAD_403", "core.so")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if fr := folderResult(t, done, "V1.2.0C"); fr.Outcome != OutcomeFailed {
		t.Fatalf("C outcome on 403-without-landing = %+v, want failed", fr)
	} else {
		// walkthrough: the plain-language reason
		// for this ordinary failure must name the permission
		// cause, not the generic retry wording.
		wantReason := "JFrog 拒绝写入（403），远端没有这个文件，可能是专用账号没有部署权限，请联系系统管理员"
		if fr.Reason != wantReason {
			t.Fatalf("C reason on 403-without-landing = %q, want %q", fr.Reason, wantReason)
		}
		if !strings.Contains(fr.Message, "拒绝写入（403）") {
			t.Fatalf("C message on 403-without-landing = %q, want the marked 403 message", fr.Message)
		}
	}
	// (b) 403 but the write actually landed with the right hash:
	// counts as success.
	fx2 := newFixture(t)
	t.Setenv("JFROG_STUB_UPLOAD_403", "core.so")
	t.Setenv("JFROG_STUB_UPLOAD_403_STORE", "1")
	task2, _, err := startLayer(t, fx2.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done2 := waitTask(t, fx2.mgr, task2.ID, StateDone)
	if fr := folderResult(t, done2, "V1.2.0C"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("C outcome on 403-but-landed = %+v, want uploaded", fr)
	}
}

// ---------- plan details: empty folders, collision note ----------

func TestM2PlanEmptyFoldersAndCollisionNote(t *testing.T) {
	fx := newFixture(t)
	emptyDir := filepath.Join(fx.layerAbs, "空夹")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range plan.EmptyFolders {
		if n == "空夹" {
			found = true
		}
	}
	if !found {
		t.Fatalf("empty folders = %v", plan.EmptyFolders)
	}
	// Upload the formal layer; a same-named folder in the functional
	// layer with the same target must then carry the §5 collision
	// note in ITS plan.
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	funcRel := "DEMO-演示项目/DEMO-BATCH-001/功能版本"
	funcAbs := filepath.Join(fx.root, filepath.FromSlash(funcRel), "V1.2.0A")
	if err := os.MkdirAll(funcAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(funcAbs, "app.bin"), []byte("fake-app-binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.seals.SealLayer(funcRel, "tester"); err != nil {
		t.Fatal(err)
	}
	plan2, err := fx.mgr.PlanLayer(funcRel)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan2.Folders) != 1 || !strings.Contains(plan2.Folders[0].CollisionNote, "曾由") {
		t.Fatalf("collision note missing on folder row: %+v", plan2.Folders)
	}
}

// ---------- restart: running layer task becomes interrupted ----------

func TestM2RestartMarksInterrupted(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "800")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, _ := fx.mgr.Get(task.ID)
		uploading := false
		if cur != nil {
			for _, fr := range cur.Folders {
				if fr.Phase == PhaseUpload {
					uploading = true
				}
			}
		}
		if uploading {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task never reached uploading phase: %+v", cur)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	st2, err := store.New(fx.root)
	if err != nil {
		t.Fatal(err)
	}
	mgr2, err := Open(fx.mgr.dir, cli, fx.seals, st2, "vr-test-repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr2.Close()
	got, ok := mgr2.Get(task.ID)
	if !ok || got.State != StateInterrupted {
		t.Fatalf("after restart: %+v", got)
	}
	mgr2.UploadBackoff = time.Millisecond
	if chk := mgr2.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("mgr2 self-check: %+v", chk)
	}
	task2, _, err := startLayer(t, mgr2, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, mgr2, task2.ID, StateDone)
}
