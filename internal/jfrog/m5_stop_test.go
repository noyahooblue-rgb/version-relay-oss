package jfrog

// M5 (§6 stop): the stop action's pipeline
// semantics — read-only phases stop at once, the transfer phase
// finishes the file in flight, sub-results follow the ruled
// shape (verified folders keep 已上传， the in-flight folder with
// progress becomes 已停止（可续传）, untouched folders carry NO
// sub-result), the task ends 已停止 and every lock is released
// immediately (a follow-up task can start and resume to done).

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/users"
)

var stopInitiator = users.Operator{UserID: "u-init", Login: "initiator", Name: "发起人", IP: "192.0.2.1"}

func waitTaskTerminal(t *testing.T, mgr *Manager, id string) *Task {
	t.Helper()
	for i := 0; i < 2400; i++ { // up to a minute: slow CI disks
		task, ok := mgr.Get(id)
		if ok && terminal(task.State) {
			return task
		}
		time.Sleep(25 * time.Millisecond)
	}
	task, _ := mgr.Get(id)
	t.Fatalf("task %s did not reach a terminal state (now %+v)", id, task)
	return nil
}

func TestM5StopDuringPrecheck(t *testing.T) {
	// Big files make the §3 execution pre-verify (full re-hash)
	// take long enough that the stop deterministically lands
	// while the task is still in its read-only opening phase.
	big := string(bytes.Repeat([]byte("0123456789abcdef"), 1<<20)) // 16 MiB
	files := map[string]string{}
	for _, folder := range []string{"V1.0.0-demo", "V2.0.0-demo"} {
		for i := 0; i < 3; i++ {
			files[fmt.Sprintf("%s/f%d.bin", folder, i)] = big
		}
	}
	fx := newLayerFixtureCustom(t, files)
	task, existing, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil || existing {
		t.Fatalf("start: existing=%v err=%v", existing, err)
	}
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	done := waitTaskTerminal(t, fx.mgr, task.ID)
	if done.State != StateStopped {
		t.Fatalf("state = %q, want stopped (%s)", done.State, done.Message)
	}
	if got := stubUploads(t, fx.stateEnv); got != 0 {
		t.Fatalf("stub uploads = %d, want 0 (stop landed before any transfer)", got)
	}
	for _, fr := range done.Folders {
		if fr.Outcome != "" {
			t.Fatalf("folder %s outcome = %q, want no sub-result for unstarted folders", fr.Name, fr.Outcome)
		}
	}
	if !strings.HasPrefix(done.Message, "已停止：0 个已上传，0 个可续传，2 个未开始") {
		t.Fatalf("message = %q", done.Message)
	}
	if done.StoppedBy == nil || done.StoppedBy.Login != "initiator" {
		t.Fatalf("StoppedBy = %+v, want the initiator frozen on the task", done.StoppedBy)
	}
}

func TestM5StopDuringTransferThenResume(t *testing.T) {
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "400")
	files := map[string]string{}
	for i := 0; i < 5; i++ {
		files[fmt.Sprintf("V1.0.0-demo/f%d.txt", i)] = fmt.Sprintf("content-%d\n", i)
	}
	fx := newLayerFixtureCustom(t, files)
	// rc5 §16.1: this pins the per-file path (still used for
	// spec-unsafe names and single-file folders), where a file's
	// completion is booked live. The batch path's stop is pinned by
	// TestRC5B9SpecStopKillsBatch and TestRC2Field_StopKills….
	fx.mgr.SpecUpload = false
	task, _, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	// Wait until at least one file is in the books, then stop:
	// the file in flight finishes, the rest never start.
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, _ := fx.mgr.Get(task.ID)
		if cur != nil && len(cur.Folders) > 0 && cur.Folders[0].Uploaded >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no file uploaded within deadline")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	done := waitTaskTerminal(t, fx.mgr, task.ID)
	if done.State != StateStopped {
		t.Fatalf("state = %q, want stopped (%s)", done.State, done.Message)
	}
	fr := done.Folders[0]
	if fr.Outcome != OutcomeStopped {
		t.Fatalf("folder outcome = %q, want stopped（可续传）", fr.Outcome)
	}
	if fr.Uploaded < 1 || fr.Uploaded >= 5 {
		t.Fatalf("uploaded = %d, want 1..4 (in-flight file finished, later files never started)", fr.Uploaded)
	}
	if !strings.Contains(done.Message, "1 个可续传") {
		t.Fatalf("message = %q", done.Message)
	}
	// Derivation (§4 row 3): the folder now reads 已停止（可续传）.
	if st := statusOf(t, fx.mgr, testLayerRel, "V1.0.0-demo"); st.Status != StatusStoppedResumable {
		t.Fatalf("derived status = %q, want %q", st.Status, StatusStoppedResumable)
	}
	// Locks were released on entering the terminal state: a new
	// task starts at once and resumes to done.
	task2, existing, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil || existing {
		t.Fatalf("resume start: existing=%v err=%v", existing, err)
	}
	done2 := waitTaskTerminal(t, fx.mgr, task2.ID)
	if done2.State != StateDone {
		t.Fatalf("resume task state = %q (%s)", done2.State, done2.Message)
	}
	if got := len(stubLoad(t, fx.stateEnv)); got != 5 {
		t.Fatalf("remote files = %d, want all 5 after resume", got)
	}
}

func TestM5StopAtVerifyBoundary(t *testing.T) {
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1200")
	startFile := filepath.Join(t.TempDir(), "upload-starts.log")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", startFile)
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.0.0-demo/a.txt": "a\n",
		"V1.0.0-demo/b.txt": "b\n",
	})
	task, _, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	// Wait until the SECOND upload has actually begun (the stub
	// appends to the start file before its delay sleep): the stop
	// then deterministically lands while that file is in flight,
	// inside the transfer phase, and must take effect BEFORE
	// verification.
	//
	// Synchronizing on the first upload's COMPLETION instead
	// (stubUploads >= 1) races the pipeline's between-file stop
	// check: the stub records a completion only at the very end
	// of a transfer, and the manager still has to reap the CLI
	// process, do its bookkeeping and pass the stop check before
	// the next transfer starts. On a loaded runner the stop can
	// land in that gap — where Uploaded == 1 is the CORRECT §6
	// outcome (a stop takes effect between files), not the
	// in-flight-finish this test exists to pin.
	deadline := time.Now().Add(15 * time.Second)
	for stubUploadStarts(t, startFile) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("second upload never started")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	done := waitTaskTerminal(t, fx.mgr, task.ID)
	if done.State != StateStopped {
		t.Fatalf("state = %q, want stopped (%s)", done.State, done.Message)
	}
	fr := done.Folders[0]
	if fr.Outcome != OutcomeStopped {
		t.Fatalf("folder outcome = %q, want stopped（可续传）", fr.Outcome)
	}
	// Under G-B (<=5s stop gate), StopTask cancels the in-flight
	// second file immediately while preserving the completed first file and
	// preventing post-upload verification.
	if fr.Uploaded != 1 {
		t.Fatalf("uploaded = %d, want 1 (first file completed, second file cancelled immediately before verification)", fr.Uploaded)
	}
	if !fr.CheckedAt.IsZero() {
		t.Fatalf("CheckedAt set — verification ran despite the stop")
	}
}

func TestM5StopTaskErrors(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{"V1.0.0-demo/a.txt": "a\n"})
	if err := fx.mgr.StopTask("no-such-task", stopInitiator); err == nil {
		t.Fatal("stopping an unknown task must error")
	}
	task, _, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitTaskTerminal(t, fx.mgr, task.ID)
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err == nil {
		t.Fatal("stopping a terminal task must error")
	}
}
