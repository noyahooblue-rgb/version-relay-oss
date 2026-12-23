package jfrog

// 0.8.3 batch 1: the classifyFolder resume
// constant pinned by a direct unit test （第四条.2), and the #18
// precheck-first pipeline order — every selected folder's
// execution precheck verdict lands before the first folder's
// upload finishes (indeed before it starts consuming time).

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 第四条.2: a folder whose remote is missing SOME files while
// every present file is triple-equal classifies as ClassResume
// （可续传）, never ClassBlocked — missing files are refilled by
// the upload, they are not a reason to demand a remote cleanup.
// Before this test the resume branch was covered only end-to-end
// (TestM2ZeroTransferMissingFileResumes); the decision asks for the
// constant asserted directly.
func TestClassifyFolderOnlyMissingIsResume(t *testing.T) {
	manifest := map[string]fileCheck{
		"a.bin": {SHA1: strings.Repeat("a", 40), MD5: strings.Repeat("1", 32), Size: 10},
		"b.bin": {SHA1: strings.Repeat("b", 40), MD5: strings.Repeat("2", 32), Size: 20},
		"c.bin": {SHA1: strings.Repeat("c", 40), MD5: strings.Repeat("3", 32), Size: 30},
	}
	remote := map[string]remoteEntry{
		"a.bin": {SHA1: strings.Repeat("a", 40), MD5: strings.Repeat("1", 32), Size: 10},
		"c.bin": {SHA1: strings.Repeat("c", 40), MD5: strings.Repeat("3", 32), Size: 30},
	}
	cls := classifyFolder(manifest, remote)
	if cls.State != ClassResume {
		t.Fatalf("state = %q, want %q (only-missing must resume, not block)", cls.State, ClassResume)
	}
	if len(cls.Missing) != 1 || cls.Missing[0] != "b.bin" {
		t.Fatalf("missing = %v, want [b.bin]", cls.Missing)
	}
	if len(cls.Different) != 0 || len(cls.Extras) != 0 {
		t.Fatalf("different = %v, extras = %v, want both empty", cls.Different, cls.Extras)
	}
}

// #18 预检先行： with A uploading slowly (2 files × 1200 ms stub
// delay), B's and C's interception verdicts must already be
// recorded while A is still mid-upload — under the pre-#18
// serial pipeline they could only appear after A finished.
func TestV083PrecheckAllFoldersBeforeUploads(t *testing.T) {
	fx := newFixture(t)
	// B and C are remotely poisoned (a same-named file with alien
	// content): the execution precheck must intercept both.
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/V1.2.0B/说明.txt":  strings.Repeat("f", 64),
		"vr-test-repo/V1.2.0C/core.so": strings.Repeat("e", 64),
	})
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1200")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Poll until BOTH interceptions are visible, then check the
	// clock: A (2 files, ≥2.4 s of transfers) cannot be done yet,
	// and the task must still be running. The wall-clock deadline
	// is generous (20 s — 0.8.3 fix batch: the 2 s bound raced
	// slow CI disks); the ORDER assertions below are what pin
	// the pipeline, not the deadline.
	deadline := time.Now().Add(20 * time.Second)
	var snap *Task
	var uploadsAtVerdict int
	for time.Now().Before(deadline) {
		cp, ok := fx.mgr.Get(task.ID)
		if !ok {
			t.Fatalf("task %s vanished", task.ID)
		}
		snap = cp
		var b, c *FolderResult
		for i := range snap.Folders {
			switch snap.Folders[i].Name {
			case "V1.2.0B":
				b = &snap.Folders[i]
			case "V1.2.0C":
				c = &snap.Folders[i]
			}
		}
		if b != nil && c != nil && b.Outcome == OutcomeBlocked && c.Outcome == OutcomeBlocked {
			uploadsAtVerdict = stubUploads(t, fx.stateEnv)
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	frB := folderResult(t, snap, "V1.2.0B")
	frC := folderResult(t, snap, "V1.2.0C")
	if frB.Outcome != OutcomeBlocked || frC.Outcome != OutcomeBlocked {
		t.Fatalf("B/C outcomes at deadline = %q / %q, want both blocked during A's upload (snap = %+v)",
			frB.Outcome, frC.Outcome, snap.Folders)
	}
	if snap.State != StateRunning {
		t.Fatalf("task state when B/C verdicts landed = %q, want running (A still uploading)", snap.State)
	}
	if frA := folderResult(t, snap, "V1.2.0A"); frA.Outcome == OutcomeUploaded {
		t.Fatalf("A already uploaded when B/C verdicts landed — precheck is not running first: %+v", frA)
	}
	// At the FIRST moment both interceptions were visible, A's
	// transfer cannot have completed even one full round of its
	// two files: the verdicts land in phase 2, before phase 3
	// starts moving bytes (a stray in-flight first file is the
	// only slack — hence < 2, never == 2).
	if uploadsAtVerdict >= 2 {
		t.Fatalf("stub uploads when B/C verdicts first visible = %d, want < 2 (verdicts precede A's transfer)", uploadsAtVerdict)
	}
	// Final state: A uploaded, B/C blocked, only A's 2 files PUT.
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("A outcome = %+v, want uploaded", fr)
	}
	if got := stubUploads(t, fx.stateEnv); got != 2 {
		t.Fatalf("uploads = %d, want 2 (only A's two files)", got)
	}
	// Search budget for the whole run, pinned (0.8.3 fix batch,
	// 传前复核 design): five SNAPSHOTS — phase-2 prechecks 3
	// (A/B/C) + A's pre-transfer re-check 1 + A's post-upload
	// verification 1. In stub CALLS that is 8, because
	// SearchPrefix pages until an empty page terminates the
	// listing: an empty snapshot costs 1 call, a non-empty one
	// costs 2 (content page + terminating empty page). Here:
	// A precheck 1 (empty) + B precheck 2 + C precheck 2 + A
	// re-check 1 (still empty) + A verification 2 (its two
	// files now present) = 8. Blocked folders never reach
	// phase 3, and neither the plan fetch nor Start searches
	// the remote (buildLayerPlan runs withRemote=false), so
	// nothing else may appear here.
	if got := stubSearches(t, fx.stateEnv); got != 8 {
		t.Fatalf("searches = %d, want 8 (5 snapshots: 3 prechecks + 1 pre-transfer re-check + 1 post-upload verification, paged)", got)
	}
}

// #18 传前复核 (0.8.3 fix batch): a same-named DIFFERENT file
// placed on the remote AFTER A's phase-2 precheck passed (remote
// empty then) but BEFORE A's serial turn must intercept A — the
// phase-2 classification is never reused blindly, so nothing is
// uploaded and nothing remote is overwritten. The stub's search
// delay (1.2 s, slept BEFORE it reads its state) is the timing
// rail: phase 2 reads A/B/C at ~1.2/2.4/3.6 s, B/C's verdicts
// become visible at ~3.6 s, and A's pre-transfer re-check only
// reads the remote at ~4.8 s — the test poisons A's prefix in
// between, with over a second of margin.
func TestV083PreTransferRecheckInterceptsLatePoison(t *testing.T) {
	fx := newFixture(t)
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/V1.2.0B/说明.txt":  strings.Repeat("f", 64),
		"vr-test-repo/V1.2.0C/core.so": strings.Repeat("e", 64),
	})
	t.Setenv("JFROG_STUB_SEARCH_DELAY_MS", "1200")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for phase 2 to complete (B/C blocked ⇒ A's own
	// precheck already read the still-clean remote), then poison
	// A's prefix before its pre-transfer re-check reads state.
	deadline := time.Now().Add(30 * time.Second)
	poisoned := false
	for time.Now().Before(deadline) {
		cp, ok := fx.mgr.Get(task.ID)
		if !ok {
			t.Fatalf("task %s vanished", task.ID)
		}
		var b, c *FolderResult
		for i := range cp.Folders {
			switch cp.Folders[i].Name {
			case "V1.2.0B":
				b = &cp.Folders[i]
			case "V1.2.0C":
				c = &cp.Folders[i]
			}
		}
		if b != nil && c != nil && b.Outcome == OutcomeBlocked && c.Outcome == OutcomeBlocked {
			files := stubFilesRaw(t, fx.stateEnv)
			raw, _ := json.Marshal(strings.Repeat("d", 64))
			files["vr-test-repo/V1.2.0A/app.bin"] = raw
			stubWriteFilesRaw(t, fx.stateEnv, files)
			poisoned = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !poisoned {
		t.Fatal("B/C phase-2 verdicts never landed; cannot stage the late poison")
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeBlocked {
		t.Fatalf("A outcome = %q, want blocked by the pre-transfer re-check (late poison must intercept, never overwrite)", fr.Outcome)
	}
	if got := stubUploads(t, fx.stateEnv); got != 0 {
		t.Fatalf("uploads = %d, want 0 (no folder may transfer in this scenario)", got)
	}
}

// #18 stop case (0.8.3 fix batch): stopping while A is
// mid-transfer finalizes the task as stopped, PRESERVES B/C's
// phase-2 interceptions verbatim (finishStopped never rewrites
// a landed verdict), marks A stopped-resumable (its in-flight
// file finishes first, §6), and releases every target lock and
// the layer's active slot.
func TestV083StopDuringUploadKeepsBlockedAndReleasesLocks(t *testing.T) {
	fx := newFixture(t)
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/V1.2.0B/说明.txt":  strings.Repeat("f", 64),
		"vr-test-repo/V1.2.0C/core.so": strings.Repeat("e", 64),
	})
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1200")
	startFile := filepath.Join(t.TempDir(), "upload-starts.log")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", startFile)
	task, _, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Stop only once B/C's interceptions have landed AND A's
	// first transfer is actually in flight.
	deadline := time.Now().Add(30 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		cp, ok := fx.mgr.Get(task.ID)
		if !ok {
			t.Fatalf("task %s vanished", task.ID)
		}
		var b, c *FolderResult
		for i := range cp.Folders {
			switch cp.Folders[i].Name {
			case "V1.2.0B":
				b = &cp.Folders[i]
			case "V1.2.0C":
				c = &cp.Folders[i]
			}
		}
		if b != nil && c != nil && b.Outcome == OutcomeBlocked && c.Outcome == OutcomeBlocked &&
			stubUploadStarts(t, startFile) >= 1 {
			ready = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatal("never reached the stop point (B/C blocked + A transferring)")
	}
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateStopped)
	if fr := folderResult(t, done, "V1.2.0B"); fr.Outcome != OutcomeBlocked {
		t.Fatalf("B outcome after stop = %q, want blocked (verdict preserved)", fr.Outcome)
	}
	if fr := folderResult(t, done, "V1.2.0C"); fr.Outcome != OutcomeBlocked {
		t.Fatalf("C outcome after stop = %q, want blocked (verdict preserved)", fr.Outcome)
	}
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeStopped {
		t.Fatalf("A outcome after stop = %q, want stopped (resumable)", fr.Outcome)
	}
	fx.mgr.mu.Lock()
	locks, activeHeld := 0, false
	for _, holder := range fx.mgr.targetLocks {
		if holder == task.ID {
			locks++
		}
	}
	if id, ok := fx.mgr.active[testLayerRel]; ok && id == task.ID {
		activeHeld = true
	}
	fx.mgr.mu.Unlock()
	if locks != 0 || activeHeld {
		t.Fatalf("locks after stop: targetLocks held = %d, active slot held = %v, want all released", locks, activeHeld)
	}
}

// 403 定性句: a same-named DIFFERENT
// file lands on the remote inside the residual window — after A's
// pre-transfer re-check read a clean remote, while app.bin (first
// in the sorted missing list) is still transferring — and the
// account's no-overwrite permission makes the PUT of 散装.txt fail
// with 403. The post-403 re-query finds the alien file triple-
// different: the folder is BLOCKED, and its conclusion sentence
// must carry the qualitative wording 「远端已存在同名文件，已拒绝
// 覆盖」 and name the file — the generic precheck-blocked sentence
// does not satisfy this (the two interceptions read differently
// on purpose: one is a stale remote found up front, the other a
// refused overwrite).
func TestV083Upload403DifferentBlockedWithRefusalWording(t *testing.T) {
	fx := newFixture(t)
	// The window below is A's own only when A goes alone.
	fx.mgr.ParallelFolders = ParallelOff
	stubSeed(t, fx.stateEnv, map[string]string{})
	t.Setenv("JFROG_STUB_UPLOAD_403", "散装.txt")
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1200")
	startFile := filepath.Join(t.TempDir(), "upload-starts.log")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", startFile)
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Poison A's second file only once app.bin's transfer is in
	// flight: the pre-transfer re-check has read the remote by
	// then (it precedes the upload loop), so the alien file can
	// only be discovered by uploadOne's post-403 re-query. The
	// read-modify-write of the stub state lands ~1 s before
	// app.bin's own state save (the stub sleeps 1.2 s before
	// storing), so the two writes cannot clobber each other.
	deadline := time.Now().Add(30 * time.Second)
	poisoned := false
	for time.Now().Before(deadline) {
		if stubUploadStarts(t, startFile) >= 1 {
			files := stubFilesRaw(t, fx.stateEnv)
			raw, _ := json.Marshal(strings.Repeat("d", 64))
			files["vr-test-repo/V1.2.0A/散装.txt"] = raw
			stubWriteFilesRaw(t, fx.stateEnv, files)
			poisoned = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !poisoned {
		t.Fatal("app.bin transfer never started; cannot stage the in-window poison")
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	fr := folderResult(t, done, "V1.2.0A")
	if fr.Outcome != OutcomeBlocked {
		t.Fatalf("A outcome = %q, want blocked (PUT 403 + remote same-named different file)", fr.Outcome)
	}
	if !strings.Contains(fr.Message, "远端已存在同名文件，已拒绝覆盖") {
		t.Fatalf("A conclusion = %q, want it to contain 「远端已存在同名文件，已拒绝覆盖」", fr.Message)
	}
	if !strings.Contains(fr.Message, "V1.2.0A/散装.txt") {
		t.Fatalf("A conclusion = %q, want it to name the file V1.2.0A/散装.txt", fr.Message)
	}
	found := false
	for _, mm := range fr.Mismatches {
		if mm.Rel == "V1.2.0A/散装.txt" && mm.Kind == "different" {
			found = true
		}
	}
	if !found {
		t.Fatalf("A mismatches = %+v, want a different row naming V1.2.0A/散装.txt", fr.Mismatches)
	}
	// The refused PUT stored nothing: A's target still holds the
	// alien entry verbatim, and the task's landed uploads are
	// exactly app.bin + B's and C's single files.
	if got := stubLoad(t, fx.stateEnv)["vr-test-repo/V1.2.0A/散装.txt"]; got != strings.Repeat("d", 64) {
		t.Fatalf("remote 散装.txt sha = %q, want the alien seed unchanged (the refused PUT stored nothing)", got)
	}
	if got := stubUploads(t, fx.stateEnv); got != 3 {
		t.Fatalf("uploads = %d, want 3 (app.bin + B + C; the refused PUT is not counted)", got)
	}
}
