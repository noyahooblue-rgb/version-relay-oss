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
type PhaseSpan struct {
	Phase      string    `json:"phase"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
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
}

// fillLive computes the snapshot-time elapsed duration of the file in
// flight on a COPY of a task. Nothing here is persisted or fed back into
// the live task.
func (t *Task) fillLive(now time.Time) {
	for i := range t.Folders {
		fr := &t.Folders[i]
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
