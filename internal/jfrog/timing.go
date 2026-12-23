package jfrog

// Phase timing and live-transfer visibility.
//
// Stage timing, persisted in the task record (local record, no protocol
// change): every folder keeps an ordered list of phase spans (准备中 /
// 预检中 / 等待上传 / 上传中 / 核对中 with start and end), and every
// file keeps its transfer start/end and duration (the size is already on
// the row).
//
// File in flight: FolderResult carries the current file's name, size,
// attempt number and the start of THIS attempt (the page ticks
// "已用 m:ss" every second from it); the status API adds the elapsed time
// at the moment of the snapshot so client/server clock skew never affects
// the live timer.

import (
	"time"
)

// PhaseSpan is one stretch of a folder's life in one phase.
// FinishedAt is zero while the span is still open.
//
// ElapsedMS (rc5 §5.2) is filled on status snapshots only, for the
// open span: the server-measured time spent in the phase so far. The
// page ticks the live stage timer from it and never subtracts the
// server's StartedAt from the browser clock (field: 5 s showed 1:05
// with a one-minute clock difference). Never persisted.
type PhaseSpan struct {
	Phase      string    `json:"phase"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	// A pointer so an open span in its first millisecond still sends
	// 0 (omitempty dropped a plain 0, the page flashed "—"); finished
	// spans leave it nil (antigravity P2-2).
	ElapsedMS *int64 `json:"elapsed_ms,omitempty"`
}

// enterPhase moves the folder into phase: the open span (if any) is
// closed and a new one opened. Re-entering the phase already open
// changes nothing. An empty phase only closes.
func (fr *FolderResult) enterPhase(phase string, now time.Time) {
	fr.Phase = phase
	if n := len(fr.Spans); n > 0 && fr.Spans[n-1].FinishedAt.IsZero() {
		if fr.Spans[n-1].Phase == phase {
			return
		}
		fr.Spans[n-1].FinishedAt = now
	}
	if phase != "" {
		fr.Spans = append(fr.Spans, PhaseSpan{Phase: phase, StartedAt: now})
	}
}

// closeSpan ends the open span, if any, without opening another.
func (fr *FolderResult) closeSpan(now time.Time) {
	if n := len(fr.Spans); n > 0 && fr.Spans[n-1].FinishedAt.IsZero() {
		fr.Spans[n-1].FinishedAt = now
	}
}

// clearCurrent forgets the file in flight.
func (fr *FolderResult) clearCurrent() {
	fr.CurrentFile = ""
	fr.CurrentFileSize = 0
	fr.CurrentFileAttempt = 0
	fr.CurrentFileStartedAt = time.Time{}
	fr.CurrentFileElapsedMS = 0
	fr.clearLive()
}

// clearLive forgets the running transfer's live numbers.
func (fr *FolderResult) clearLive() {
	fr.BatchStarted, fr.BatchDone, fr.BatchTotal = 0, 0, 0
	fr.LiveBytes, fr.InFlight = 0, nil
}

// fillLive computes the snapshot-time elapsed durations (file in
// flight, open phase spans) and the server clock on a COPY of a task.
// Nothing here is persisted or fed back into the live task: the
// caller deep-copies Folders and Spans first (Manager.getCopy).
func (t *Task) fillLive(now time.Time) {
	sn := now
	t.ServerNow = &sn
	for i := range t.Folders {
		fr := &t.Folders[i]
		for j := range fr.Spans {
			sp := &fr.Spans[j]
			if !sp.FinishedAt.IsZero() || sp.StartedAt.IsZero() {
				continue
			}
			var ms int64
			if d := now.Sub(sp.StartedAt); d > 0 {
				ms = d.Milliseconds()
			}
			sp.ElapsedMS = &ms
		}
		for j := range fr.InFlight {
			f := &fr.InFlight[j]
			f.ElapsedMS = max(now.Sub(f.StartedAt).Milliseconds(), 0)
		}
		if fr.Phase != PhaseUpload || fr.CurrentFile == "" || fr.CurrentFileStartedAt.IsZero() {
			continue
		}
		elapsed := now.Sub(fr.CurrentFileStartedAt)
		if elapsed < 0 {
			elapsed = 0
		}
		fr.CurrentFileElapsedMS = elapsed.Milliseconds()
	}
}
