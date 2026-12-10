package jfrog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// rc5 §5.2: the open phase span carries the server-measured elapsed
// milliseconds at snapshot time, so the page never subtracts the
// server's start time from the browser clock.
func TestRC5FillLivePhaseElapsed(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var fr FolderResult
	fr.enterPhase(PhasePrecheck, t0)
	fr.enterPhase(PhaseUpload, t0.Add(2*time.Second))
	task := &Task{State: "running", Folders: []FolderResult{fr}}
	now := t0.Add(7 * time.Second)
	task.fillLive(now)
	sp := task.Folders[0].Spans
	if sp[0].ElapsedMS != nil {
		t.Errorf("closed span ElapsedMS = %d, want none (finished spans use their own end)", *sp[0].ElapsedMS)
	}
	if msOf(sp[1].ElapsedMS) != 5000 {
		t.Errorf("open span ElapsedMS = %d, want 5000", msOf(sp[1].ElapsedMS))
	}
	if task.ServerNow == nil || !task.ServerNow.Equal(now) {
		t.Errorf("ServerNow = %v, want %v", task.ServerNow, now)
	}
	b, _ := json.Marshal(task.Folders[0].Spans[1])
	if !strings.Contains(string(b), `"elapsed_ms":5000`) {
		t.Errorf("open span JSON = %s, want elapsed_ms", b)
	}
	b, _ = json.Marshal(task.Folders[0].Spans[0])
	if strings.Contains(string(b), "elapsed_ms") {
		t.Errorf("closed span JSON carries elapsed_ms: %s", b)
	}

	// A start in the future (server clock stepped back) never goes negative.
	var fr2 FolderResult
	fr2.enterPhase(PhaseUpload, t0.Add(time.Minute))
	task2 := &Task{State: "running", Folders: []FolderResult{fr2}}
	task2.fillLive(t0)
	if got := task2.Folders[0].Spans[0].ElapsedMS; got == nil || *got != 0 {
		t.Errorf("future start ElapsedMS = %v, want 0", got)
	}
}

// The live task is never written: elapsed_ms and server_now exist
// only on the snapshot copy, so nothing of them is persisted.
func TestRC5ElapsedOnlyOnSnapshot(t *testing.T) {
	m := &Manager{tasks: map[string]*Task{}, stopReq: map[string]bool{}}
	var fr FolderResult
	fr.enterPhase(PhaseUpload, time.Now().Add(-3*time.Second))
	live := &Task{ID: "t1", State: "running", Folders: []FolderResult{fr}}
	m.tasks["t1"] = live
	cp, ok := m.getCopy("t1")
	if !ok {
		t.Fatal("getCopy")
	}
	if msOf(cp.Folders[0].Spans[0].ElapsedMS) < 2900 {
		t.Errorf("snapshot ElapsedMS = %d, want ≈3000", msOf(cp.Folders[0].Spans[0].ElapsedMS))
	}
	if cp.ServerNow == nil {
		t.Error("snapshot has no server_now")
	}
	if live.Folders[0].Spans[0].ElapsedMS != nil || live.ServerNow != nil {
		t.Error("the live task was written by the snapshot")
	}
}

// msOf reads an optional elapsed value (-1 when absent).
func msOf(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}
