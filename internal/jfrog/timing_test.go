package jfrog

import (
	"testing"
	"time"
)

// Item 3: the folder keeps an ordered phase timeline.
func TestEnterPhaseSpans(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	var fr FolderResult
	fr.enterPhase(PhasePreparing, t0)
	fr.enterPhase(PhasePreparing, t0.Add(time.Second)) // re-entering the open phase changes nothing
	fr.enterPhase(PhasePrecheck, t0.Add(2*time.Second))
	fr.enterPhase(PhaseUpload, t0.Add(5*time.Second))
	fr.enterPhase(PhaseVerify, t0.Add(9*time.Second))
	if fr.Phase != PhaseVerify {
		t.Fatalf("Phase = %q", fr.Phase)
	}
	if len(fr.Spans) != 4 {
		t.Fatalf("spans = %+v, want 4", fr.Spans)
	}
	want := []string{PhasePreparing, PhasePrecheck, PhaseUpload, PhaseVerify}
	for i, p := range want {
		if fr.Spans[i].Phase != p {
			t.Errorf("span %d phase = %q, want %q", i, fr.Spans[i].Phase, p)
		}
	}
	// Each span ends exactly where the next begins; the last is open.
	for i := 0; i < 3; i++ {
		if !fr.Spans[i].FinishedAt.Equal(fr.Spans[i+1].StartedAt) {
			t.Errorf("span %d ends %v, next starts %v", i, fr.Spans[i].FinishedAt, fr.Spans[i+1].StartedAt)
		}
	}
	if !fr.Spans[3].FinishedAt.IsZero() {
		t.Error("the last span must still be open")
	}
	// The outcome closes it.
	fr.closeSpan(t0.Add(12 * time.Second))
	if !fr.Spans[3].FinishedAt.Equal(t0.Add(12 * time.Second)) {
		t.Errorf("closeSpan: %v", fr.Spans[3].FinishedAt)
	}
	fr.closeSpan(t0.Add(99 * time.Second)) // a second close changes nothing
	if !fr.Spans[3].FinishedAt.Equal(t0.Add(12 * time.Second)) {
		t.Error("closing twice moved the end")
	}
}

// Item 3: a transferred file always carries a window and a duration >= 1ms.
func TestSetTransferWindow(t *testing.T) {
	var f FileEntry
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	setTransferWindow(&f, start, start.Add(1500*time.Millisecond))
	if f.DurationMS != 1500 || !f.StartedAt.Equal(start) {
		t.Fatalf("window = %+v", f)
	}
	setTransferWindow(&f, start, start) // sub-millisecond
	if f.DurationMS != 1 {
		t.Fatalf("DurationMS = %d, want 1", f.DurationMS)
	}
}

// fillLive populates CurrentFileElapsedMS for uploading folders without touching byte totals.
func TestFillLive(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 10, 0, 0, time.UTC)
	mk := func(files []FileEntry, curStart time.Time) *Task {
		return &Task{
			State: StateRunning, DoneBytes: 10_000_000, TotalBytes: 100_000_000,
			Files: files,
			Folders: []FolderResult{{
				Name: "v1", Phase: PhaseUpload, CurrentFile: "big.bin",
				CurrentFileSize: 30_000_000, CurrentFileAttempt: 1, CurrentFileStartedAt: curStart,
			}},
		}
	}
	first := mk([]FileEntry{{Rel: "v1/big.bin", Size: 30_000_000, State: FilePending}}, now.Add(-4*time.Second))
	first.fillLive(now)
	if first.Folders[0].CurrentFileElapsedMS != 4000 {
		t.Fatalf("elapsed = %d, want 4000", first.Folders[0].CurrentFileElapsedMS)
	}
	if first.DoneBytes != 10_000_000 || first.TotalBytes != 100_000_000 {
		t.Fatalf("progress bytes changed: done=%d total=%d", first.DoneBytes, first.TotalBytes)
	}

	// A folder that is not uploading has no live elapsed time.
	idle := mk(nil, time.Time{})
	idle.Folders[0].Phase = PhaseVerify
	idle.fillLive(now)
	if idle.Folders[0].CurrentFileElapsedMS != 0 {
		t.Fatalf("idle folder got live fields: %+v", idle)
	}
}

// clearCurrent forgets every current-file field.
func TestClearCurrent(t *testing.T) {
	fr := FolderResult{CurrentFile: "x", CurrentFileSize: 5, CurrentFileAttempt: 2,
		CurrentFileStartedAt: time.Now(), CurrentFileElapsedMS: 9}
	fr.clearCurrent()
	if fr.CurrentFile != "" || fr.CurrentFileSize != 0 || fr.CurrentFileAttempt != 0 ||
		!fr.CurrentFileStartedAt.IsZero() || fr.CurrentFileElapsedMS != 0 {
		t.Fatalf("not cleared: %+v", fr)
	}
}

// endPhase leaves no live phase behind.
func TestEndPhase(t *testing.T) {
	tk := Task{Phase: TaskPhasePreparing, Prep: &PrepState{Active: true}}
	tk.endPhase()
	if tk.Phase != "" || tk.Prep.Active {
		t.Fatalf("endPhase: %+v", tk)
	}
	var bare Task // old record without Prep
	bare.endPhase()
}
