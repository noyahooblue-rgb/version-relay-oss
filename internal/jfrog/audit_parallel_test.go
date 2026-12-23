package jfrog

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func parallelFixture(t *testing.T, files map[string]string, mode string) *fixture {
	t.Helper()
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "700")
	fx := newLayerFixtureCustom(t, files)
	fx.mgr.ParallelFolders = mode
	return fx
}

// maxOverlap is the largest number of folders in their upload phase at
// one time, and of transfers: files sent alone and CLI calls carrying
// several (their files share one window).
func maxOverlap(tk *Task) (folders, conns int) {
	type span struct{ a, b time.Time }
	most := func(spans map[span]bool) (n int) {
		for s := range spans {
			at := 0
			for o := range spans {
				if !o.a.After(s.a) && o.b.After(s.a) {
					at++
				}
			}
			n = max(n, at)
		}
		return n
	}
	phases, transfers := map[span]bool{}, map[span]bool{}
	for _, fr := range tk.Folders {
		for _, sp := range fr.Spans {
			if sp.Phase == PhaseUpload {
				phases[span{sp.StartedAt, sp.FinishedAt}] = true
			}
		}
	}
	for _, f := range tk.Files {
		transfers[span{f.StartedAt, f.FinishedAt}] = true
	}
	return most(phases), most(transfers)
}

func TestAuditParallelFolders(t *testing.T) {
	files := map[string]string{}
	for i := range 4 {
		files[fmt.Sprintf("V1.0.%dA/app.bin", i)] = fmt.Sprintf("content %d", i)
	}
	for i := range 5 { // more files than connections: must not keep the others waiting
		files[fmt.Sprintf("V2.0.0A/f%d.bin", i)] = fmt.Sprintf("many %d", i)
	}
	for _, mode := range []string{ParallelOff, ParallelAuto, ParallelOn} {
		t.Run(mode, func(t *testing.T) {
			fx := parallelFixture(t, files, mode)
			task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
			if err != nil {
				t.Fatal(err)
			}
			done := waitTask(t, fx.mgr, task.ID, StateDone)
			if n := len(stubLoad(t, fx.stateEnv)); n != len(files) {
				t.Fatalf("remote has %d files, want %d", n, len(files))
			}
			folders, conns := maxOverlap(done)
			if mode == ParallelOff && folders != 1 {
				t.Errorf("%d folders at once although switched off", folders)
			}
			if mode != ParallelOff && (folders < 3 || conns > DefaultConnections) {
				t.Errorf("%d folders, %d transfers at once", folders, conns)
			}
		})
	}
}

// One folder that JFrog refuses does not touch the ones beside it, and
// nothing already there is overwritten.
func TestAuditParallelFolderFailureIsolated(t *testing.T) {
	fx := parallelFixture(t, map[string]string{"V1A/a.bin": "a", "V1B/b.bin": "b", "V1C/c.bin": "c"}, ParallelOn)
	fx.mgr.UploadBackoff = time.Millisecond
	t.Setenv("JFROG_STUB_FAIL_UPLOAD", "V1B/")
	task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTaskTerminal(t, fx.mgr, task.ID)
	for _, fr := range done.Folders {
		want := OutcomeUploaded
		if fr.Name == "V1B" {
			want = OutcomeFailed
		}
		if fr.Outcome != want {
			t.Errorf("%s: %s (%s)", fr.Name, fr.Outcome, fr.Message)
		}
	}
}

// A stop ends every folder in flight; the task ends once, with all of
// them resumable, and the next start finishes the rest.
func TestAuditParallelStopAndResume(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "starts")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", marker)
	fx := parallelFixture(t, map[string]string{"V1A/a.bin": "a", "V1B/b.bin": "b", "V1C/c.bin": "c"}, ParallelOn)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "4000")
	task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; stubUploadStarts(t, marker) < 3; i++ {
		if i > 600 {
			t.Fatal("the three folders never ran side by side")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatal(err)
	}
	done := waitTaskTerminal(t, fx.mgr, task.ID)
	if done.State != StateStopped {
		t.Fatalf("state %s: %s", done.State, done.Message)
	}
	if n := strings.Count(done.Message, "3 个可续传"); n != 1 {
		t.Errorf("message: %s", done.Message)
	}
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "0")
	task, _, err = startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	if n := len(stubLoad(t, fx.stateEnv)); n != 3 {
		t.Errorf("remote has %d files", n)
	}
}
