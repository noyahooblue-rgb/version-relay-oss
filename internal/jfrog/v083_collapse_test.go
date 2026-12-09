package jfrog

// 0.8.3 收尾批 #4: FolderResult.current_file —
// the publish card's running block shows 「当前文件」, so the task
// status output must carry the file the upload loop is moving.
// The server sets it before each per-file upload and clears it
// when the folder leaves the upload phase; this test pins both
// ends with the stub's upload delay holding the phase open.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestV083CurrentFileSetDuringUploadAndClearedAfter(t *testing.T) {
	fx := newFixture(t)
	// A's two files at 1.2 s apiece: the upload phase stays open
	// long enough to observe current_file mid-flight.
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1200")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"app.bin": true, "散装.txt": true}
	deadline := time.Now().Add(20 * time.Second)
	var seen string
	for time.Now().Before(deadline) {
		cp, ok := fx.mgr.Get(task.ID)
		if !ok {
			t.Fatalf("task %s vanished", task.ID)
		}
		fr := folderResult(t, cp, "V1.2.0A")
		if fr.Phase == PhaseUpload && fr.CurrentFile != "" {
			seen = fr.CurrentFile
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if seen == "" {
		t.Fatalf("current_file never observed during A's upload phase")
	}
	if !want[seen] {
		t.Fatalf("current_file = %q, want one of A's in-folder rel paths %v", seen, want)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone, StatePartial)
	for _, name := range []string{"V1.2.0A", "V1.2.0B", "V1.2.0C"} {
		if fr := folderResult(t, done, name); fr.CurrentFile != "" {
			t.Fatalf("%s current_file after task end = %q, want cleared", name, fr.CurrentFile)
		}
	}
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("A outcome = %+v, want uploaded", fr)
	}
	// The wire name is part of the frontend contract (jfrog.js
	// runHTML reads fr.current_file): pin the JSON key.
	out, err := json.Marshal(FolderResult{CurrentFile: "app.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"current_file":"app.bin"`) {
		t.Fatalf("FolderResult JSON = %s, want current_file key", out)
	}
}
