package jfrog

// 0.8.2 backend batch tests: the 0-byte rule, the
// §1.3 per-item failure detail, and the §4 ghost-folder refusal
// + history flag. All remote behaviour is the stub CLI double —
// never a real Artifactory.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// ----------: the 0-byte rule ----------

func TestZB1V082ZeroByteTripleEqual(t *testing.T) {
	emptyLocal := fileCheck{Size: 0, SHA1: emptySHA1, MD5: emptyMD5}
	// Group 1: 0-byte file, remote size not reported, both remote
	// checksums are the empty-content standard values → consistent.
	if !tripleEqual(emptyLocal, remoteEntry{Size: -1, SHA1: emptySHA1, MD5: emptyMD5}) {
		t.Fatal("group 1: 0-byte file with missing remote size and empty-content checksums must be consistent")
	}
	// Group 2: non-empty file, remote size not reported → still
	// inconsistent (the size is genuinely unknown, not zero).
	nonEmptyLocal := fileCheck{Size: 13, SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MD5: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	if tripleEqual(nonEmptyLocal, remoteEntry{Size: -1, SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MD5: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}) {
		t.Fatal("group 2: non-empty file with missing remote size must be inconsistent")
	}
	// Group 3: size missing and only ONE checksum is the
	// empty-content value → inconsistent.
	if tripleEqual(emptyLocal, remoteEntry{Size: -1, SHA1: emptySHA1, MD5: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}) {
		t.Fatal("group 3a: missing size with only SHA-1 at the empty value must be inconsistent")
	}
	if tripleEqual(emptyLocal, remoteEntry{Size: -1, SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MD5: emptyMD5}) {
		t.Fatal("group 3b: missing size with only MD5 at the empty value must be inconsistent")
	}
	// The mirror case: the remote file IS 0-byte (size derived 0)
	// but the local file is not → the size genuinely differs.
	if tripleEqual(nonEmptyLocal, remoteEntry{Size: -1, SHA1: emptySHA1, MD5: emptyMD5}) {
		t.Fatal("mirror: local non-empty file vs remote 0-byte file must be inconsistent")
	}
	// A reported remote size of 0 is a real 0, not "missing": it
	// compares literally, exactly as before.
	if !tripleEqual(emptyLocal, remoteEntry{Size: 0, SHA1: emptySHA1, MD5: emptyMD5}) {
		t.Fatal("reported remote size 0 must compare literally (consistent for a 0-byte file)")
	}
}

func TestZB4V082GoldenZeroByteSearchOutput(t *testing.T) {
	// Golden: the shape of the real CLI 1.39.7 `rt search` answer
	// for a 0-byte artifact as recorded in the field (2026-11-26),
	// desensitized to a fictional repo/path. The entry carries
	// path/type/created/modified/sha1/md5 and NO size field.
	files, n, err := ParseSearchOutput(readGolden(t, "rt-search-zero-byte.golden.json"), "vrtest")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || n != 2 {
		t.Fatalf("files=%d items=%d, want 2/2", len(files), n)
	}
	empty := files[0]
	if empty.Path != "vrtest/V1.0/empty.txt" {
		t.Fatalf("first golden file path %q, want vrtest/V1.0/empty.txt", empty.Path)
	}
	if empty.Size != -1 {
		t.Fatalf("0-byte golden entry size = %d, want -1 (not reported)", empty.Size)
	}
	if empty.SHA1 != emptySHA1 || empty.MD5 != emptyMD5 {
		t.Fatalf("0-byte golden entry checksums = %q/%q, want the empty-content values", empty.SHA1, empty.MD5)
	}
	normal := files[1]
	if normal.Size != 11 {
		t.Fatalf("normal golden entry size = %d, want 11", normal.Size)
	}
	// End to end of the rule: the parsed -1 size plus the
	// empty-content checksums classifies a local 0-byte file as
	// consistent.
	local := fileCheck{Size: 0, SHA1: emptySHA1, MD5: emptyMD5}
	cls := classifyFolder(
		map[string]fileCheck{"empty.txt": local},
		map[string]remoteEntry{"empty.txt": {Size: empty.Size, SHA1: empty.SHA1, MD5: empty.MD5}},
	)
	if cls.State != ClassConsistent {
		t.Fatalf("golden 0-byte file classified %q, want %q", cls.State, ClassConsistent)
	}
}

// ----------: per-item failure detail ----------

func TestK1V082MismatchDetail(t *testing.T) {
	manifest := map[string]fileCheck{
		"a.txt": {Size: 10, SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MD5: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		"b.txt": {Size: 0, SHA1: emptySHA1, MD5: emptyMD5},
		"c.txt": {Size: 5, SHA1: "cccccccccccccccccccccccccccccccccccccccc", MD5: "dddddddddddddddddddddddddddddddd"},
	}
	remote := map[string]remoteEntry{
		"a.txt":     {Size: 12, SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MD5: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
		"b.txt":     {Size: -1, SHA1: emptySHA1, MD5: emptyMD5},
		"extra.txt": {Size: 3, SHA1: "ffffffffffffffffffffffffffffffffffffffff", MD5: "gggggggggggggggggggggggggggggggg"},
	}
	cls := classifyFolder(manifest, remote)
	if cls.State != ClassBlocked {
		t.Fatalf("state = %q, want %q", cls.State, ClassBlocked)
	}
	rows := cls.mismatches("V1.2.0A")
	byRel := map[string]Mismatch{}
	for _, m := range rows {
		byRel[m.Rel] = m
	}
	if len(rows) != 3 {
		t.Fatalf("mismatches = %d rows %v, want 3 (a.txt different, c.txt missing, extra.txt extra; b.txt consistent)", len(rows), rows)
	}
	// a.txt: the detail names the exact differing items.
	a, ok := byRel["V1.2.0A/a.txt"]
	if !ok || a.Kind != "different" {
		t.Fatalf("a.txt row missing or wrong kind: %+v", a)
	}
	if !strings.Contains(a.Detail, "大小不同：本地 10 / 远端 12") {
		t.Fatalf("a.txt detail %q must name the size difference", a.Detail)
	}
	if !strings.Contains(a.Detail, "MD5 不同：本地 bbbbbbbbbbbb… / 远端 eeeeeeeeeeee…") {
		t.Fatalf("a.txt detail %q must name the MD5 difference (12-char prefix)", a.Detail)
	}
	if strings.Contains(a.Detail, "SHA-1") {
		t.Fatalf("a.txt detail %q must NOT list SHA-1 (it matches)", a.Detail)
	}
	if a.LocalSize != 10 || a.RemoteSize != 12 || a.LocalMD5 != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" || a.RemoteMD5 != "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" {
		t.Fatalf("a.txt row must carry the compared triples: %+v", a)
	}
	// c.txt: missing, with the local size in the detail.
	c, ok := byRel["V1.2.0A/c.txt"]
	if !ok || c.Kind != "missing" {
		t.Fatalf("c.txt row missing or wrong kind: %+v", c)
	}
	if !strings.Contains(c.Detail, "远端缺失") || !strings.Contains(c.Detail, "5") {
		t.Fatalf("c.txt detail %q must say the remote is missing and give the local size", c.Detail)
	}
	// extra.txt: extra, remote triple carried.
	e, ok := byRel["V1.2.0A/extra.txt"]
	if !ok || e.Kind != "extra" {
		t.Fatalf("extra.txt row missing or wrong kind: %+v", e)
	}
	if e.RemoteSize != 3 {
		t.Fatalf("extra.txt row must carry the remote size: %+v", e)
	}
}

// A remote size of -1 with genuinely different checksums renders
// 「远端未返回」 in the size slot, not -1.
func TestV082MismatchDetailMissingSize(t *testing.T) {
	manifest := map[string]fileCheck{
		"f.bin": {Size: 7, SHA1: "1111111111111111111111111111111111111111", MD5: "22222222222222222222222222222222"},
	}
	remote := map[string]remoteEntry{
		"f.bin": {Size: -1, SHA1: "3333333333333333333333333333333333333333", MD5: "44444444444444444444444444444444"},
	}
	rows := classifyFolder(manifest, remote).mismatches("V1.2.0A")
	if len(rows) != 1 {
		t.Fatalf("rows = %v, want 1", rows)
	}
	if !strings.Contains(rows[0].Detail, "大小不同：本地 7 / 远端 未返回") {
		t.Fatalf("detail %q must render the unreported size as 未返回", rows[0].Detail)
	}
	if !rows[0].RemoteSizeMissing {
		t.Fatal("row must flag RemoteSizeMissing for an unreported remote size")
	}
}

// Hand-built classes without comparison data keep the generic
// wording (a safety net; the PUT-403 re-query path fills its
// comparison maps since the CI fix).
func TestV082MismatchDetailFallback(t *testing.T) {
	cls := remoteClass{State: ClassBlocked, Different: []string{"x.bin"}}
	rows := cls.mismatches("V1.2.0A")
	if len(rows) != 1 || rows[0].Detail != "目标已存在但不一致" {
		t.Fatalf("fallback detail = %v, want the generic wording", rows)
	}
}

// ----------: ghost folders ----------

func TestK5V082GhostRefusedBySelectAndRecheck(t *testing.T) {
	fx := newFixture(t)
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	// A folder that exists nowhere — not in the manifest, not on
	// disk — must be refused by the upload entry point.
	if _, err := selectFolders(plan, &[]string{"V9.9.9Z"}); err == nil || !strings.Contains(err.Error(), "不在当前封版清单中") {
		t.Fatalf("selectFolders ghost error = %v, want a 不在当前封版清单中 refusal", err)
	}
	// …and by the recheck entry point (the retry path reuses the
	// same selectFolders check through StartLayer).
	if _, err := fx.mgr.Recheck("alice", testLayerRel, "V9.9.9Z"); err == nil || !strings.Contains(err.Error(), "不在当前封版清单中") {
		t.Fatalf("Recheck ghost error = %v, want a 不在当前封版清单中 refusal", err)
	}
}

// ---------- walkthrough, B1: PUT-403 recheck of a 0-byte file ----------

// The 403 re-query in uploadOne must judge a 0-byte file by the
// SAME tripleEqual as the precheck classification — including the
// derivation (search reports no size for a 0-byte
// artifact; both checksums at the empty-content values derive
// size 0). A separate "missing size = inconsistent" shortcut on
// this path would fail every 0-byte file whose PUT is refused.
func TestV082Upload403ZeroByteRecheck(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.2.0C/core.so":   "fake-core-lib\n",
		"V1.2.0C/empty.txt": "",
	})
	// The 0-byte file's PUT is refused (403) but the write lands;
	// the recheck search answers in the real 1.39.7 shape for a
	// 0-byte artifact: sha1/md5 present, size field absent.
	t.Setenv("JFROG_STUB_UPLOAD_403", "empty.txt")
	t.Setenv("JFROG_STUB_UPLOAD_403_STORE", "1")
	t.Setenv("JFROG_STUB_OMIT_SIZE", "empty.txt")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	fr := folderResult(t, done, "V1.2.0C")
	if fr.Outcome != OutcomeUploaded {
		t.Fatalf("folder outcome = %+v, want uploaded (0-byte file judged consistent on the 403 recheck)", fr)
	}
	for _, fe := range done.Files {
		if fe.Rel == "V1.2.0C/empty.txt" && fe.State != FileSkipped {
			t.Fatalf("0-byte file state = %q, want %q (already present after the 403 recheck)", fe.State, FileSkipped)
		}
	}
}

// ---------- CI: PUT-403 misdetection on a "403" temp path ----------

// The detection half of the CI fix: digits inside a local
// path (or anywhere else) must never pose as an HTTP status —
// only the explicit "403 Forbidden" phrase counts, and local
// absolute paths are scrubbed before the check.
func TestV082Upload403Detection(t *testing.T) {
	fx := newFixture(t)
	src := filepath.Join(fx.root, "V1.2.0C", "core.so")
	// The CI shape: an ordinary injected failure whose error
	// text carries the source's absolute path under a temp root
	// whose random suffix contains "403".
	pathy := errors.New("jfrog rt upload 执行失败: exit status 1（输出: [Info] [Thread 2] Uploading artifact: " +
		filepath.Join(os.TempDir(), "TestX403403", "001", "core.so") +
		"\nstub: upload failed (injected) for vr-test-repo/V1.2.0C/core.so）")
	if fx.mgr.uploadRejected403("", pathy, src) {
		t.Fatal("error text whose only 403 sits in a local temp path must NOT be judged a PUT 403")
	}
	// A bare 403 anywhere else (a byte count, a file name) is not
	// a status signal either.
	if fx.mgr.uploadRejected403("", errors.New("upload failed after 403 bytes for file403.bin"), src) {
		t.Fatal("a bare 403 substring must NOT be judged a PUT 403")
	}
	// The explicit phrase — the stub's genuine-rejection shape —
	// counts, in stdout or in the error, in any case.
	if !fx.mgr.uploadRejected403("", errors.New("stub: upload rejected: 403 Forbidden (injected)"), src) {
		t.Fatal("an explicit 403 Forbidden in the error must be judged a PUT 403")
	}
	if !fx.mgr.uploadRejected403("403 forbidden", errors.New("exit status 1"), src) {
		t.Fatal("an explicit 403 Forbidden in stdout must be judged a PUT 403")
	}
}

// End to end: an ordinary upload failure for a file whose NAME
// carries "403" (so the digits ride in both the source path and
// the target in the stub's failure line) is a plain, retryable
// failure — never a blocked interception. Deterministic version
// of the TMPDIR reproduction in the CI diagnosis.
func TestV082UploadFailWith403InNameNotBlocked(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.2.0C/rel403.txt": "payload\n",
	})
	t.Setenv("JFROG_STUB_FAIL_UPLOAD", "rel403.txt")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateFailed)
	if fr := folderResult(t, done, "V1.2.0C"); fr.Outcome != OutcomeFailed {
		t.Fatalf("folder outcome = %+v, want failed (ordinary failure with 403 in the file name must not be blocked)", fr)
	}
	for _, fe := range done.Files {
		if fe.Rel == "V1.2.0C/rel403.txt" && fe.State != FileFailed {
			t.Fatalf("file state = %q, want %q", fe.State, FileFailed)
		}
	}
}

// The class the 403 branch now builds for an existing-but-
// different remote file carries the comparison maps, so its
// mismatch row names the differing items with local/remote
// values instead of the generic wording (walkthrough
// non-blocking note, closed together with the CI fix).
// Asserted at the class level: seeding a differing remote file
// before the task starts is intercepted by the execution
// precheck, so uploadOne's differing branch (a file placed in
// the race window after the precheck) has no end-to-end stub
// shape; the branch's other two outcomes — landed equal, and
// not landed at all — are covered end to end by
// TestM2Upload403Recheck.
func TestV082Upload403BlockedClassDetail(t *testing.T) {
	cls := remoteClass{State: ClassBlocked, Different: []string{"core.so"},
		local:  map[string]fileCheck{"core.so": {Size: 14, SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MD5: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},
		remote: map[string]remoteEntry{"core.so": {Size: 9, SHA1: "cccccccccccccccccccccccccccccccccccccccc", MD5: "dddddddddddddddddddddddddddddddd"}}}
	rows := cls.mismatches("V1.2.0C")
	if len(rows) != 1 {
		t.Fatalf("rows = %v, want 1", rows)
	}
	if !strings.Contains(rows[0].Detail, "大小不同：本地 14 / 远端 9") ||
		!strings.Contains(rows[0].Detail, "SHA-1 不同") ||
		rows[0].LocalSHA1 == "" || rows[0].RemoteSHA1 == "" {
		t.Fatalf("403-branch mismatch detail = %+v, want per-item local/remote values", rows[0])
	}
}

// ---------- walkthrough, B3: "继续上传" after a reseal ----------

// There is no task-ID resume path: every upload entry (first
// upload, 继续上传 of an interrupted task, single-folder retry)
// re-enters through StartLayer, which rebuilds the plan from the
// CURRENT seal and refuses any folder the current manifest no
// longer holds. Scenario: stop a task mid-flight → unseal →
// delete the folder → reseal → "继续上传" naming the deleted
// folder must be refused, while surviving folders still start.
func TestV082InterruptedResealGhostContinueRefused(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "400")
	sel := []string{"V1.2.0C"}
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{Folders: &sel})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	stopped := waitTaskTerminal(t, fx.mgr, task.ID)
	if stopped.State != StateStopped {
		t.Fatalf("interrupted task state = %q, want %q", stopped.State, StateStopped)
	}
	// Unseal, delete the folder, reseal without it.
	if err := fx.seals.UnsealLayerMode(testLayerRel, users.Operator{Login: "tester"}, seal.UnsealDelete, "V1.2.0C"); err != nil {
		t.Fatalf("unseal: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(fx.layerAbs, "V1.2.0C")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatalf("reseal: %v", err)
	}
	// "继续上传" naming the ghost folder: refused against the
	// current manifest.
	if _, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{Folders: &sel}); err == nil ||
		!strings.Contains(err.Error(), "不在当前封版清单中") {
		t.Fatalf("continue-upload of the deleted folder = %v, want a 不在当前封版清单中 refusal", err)
	}
	// The surviving folders still start and finish normally.
	rest := []string{"V1.2.0A"}
	task2, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{Folders: &rest})
	if err != nil {
		t.Fatalf("start for a surviving folder: %v", err)
	}
	waitTask(t, fx.mgr, task2.ID, StateDone)
}

func TestK4V082GhostFolderHistoryFlag(t *testing.T) {
	fx := newFixture(t)
	// A folder that only survives through task history: inject a
	// finished task row for a folder that is neither in the
	// current seal manifest nor on disk.
	fx.mgr.mu.Lock()
	fx.mgr.tasks["ghost-task"] = &Task{
		ID:       "ghost-task",
		LayerRel: testLayerRel,
		State:    StateDone,
		Folders: []FolderResult{{
			Name:      "V9.9.9Z",
			Outcome:   OutcomeUploaded,
			CheckedAt: time.Now(),
		}},
	}
	fx.mgr.mu.Unlock()
	statuses, _ := fx.mgr.FolderStatuses(testLayerRel)
	var ghost *FolderStatus
	for i := range statuses {
		if statuses[i].Name == "V9.9.9Z" {
			ghost = &statuses[i]
		}
		if statuses[i].Name == "V1.2.0A" && statuses[i].History {
			t.Fatal("V1.2.0A (in the manifest) must not be flagged history")
		}
	}
	if ghost == nil {
		t.Fatalf("no status row for the ghost folder in %v", statuses)
	}
	if !ghost.History {
		t.Fatalf("ghost folder status %+v must carry History=true", *ghost)
	}
}
