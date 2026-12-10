package jfrog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// antigravity P2-2 (PR #4 review, 12-10): an open span in its first
// millisecond reports elapsed_ms 0 instead of dropping the field; a
// finished span reports none.
func TestRC5ElapsedZeroKept(t *testing.T) {
	now := time.Now()
	task := &Task{Folders: []FolderResult{{Spans: []PhaseSpan{
		{Phase: "hash", StartedAt: now.Add(-time.Second), FinishedAt: now},
		{Phase: "upload", StartedAt: now},
	}}}}
	task.fillLive(now)
	b, err := json.Marshal(task.Folders[0].Spans)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Count(s, `"elapsed_ms":0`) != 1 || strings.Count(s, "elapsed_ms") != 1 {
		t.Fatalf("spans JSON = %s, want elapsed_ms:0 on the open span only", s)
	}
}
