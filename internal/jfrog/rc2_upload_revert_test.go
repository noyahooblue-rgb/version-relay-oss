package jfrog

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// RED 4: Self-written HTTP upload path and transport switch must be completely removed.
func TestRC2Field_NoHTTPTransportOrConfigSwitch(t *testing.T) {
	if _, err := os.Stat("http_transport.go"); err == nil {
		t.Errorf("http_transport.go still exists; self-written HTTP upload path must be deleted")
	}
	cfgBytes, err := os.ReadFile("../config/config.go")
	if err != nil {
		t.Fatalf("read config.go: %v", err)
	}
	if strings.Contains(string(cfgBytes), `yaml:"transport"`) {
		t.Errorf("internal/config/config.go still defines yaml:transport switch")
	}
	pubBytes, err := os.ReadFile("publish.go")
	if err != nil {
		t.Fatalf("read publish.go: %v", err)
	}
	if strings.Contains(string(pubBytes), `json:"transport"`) {
		t.Errorf("internal/jfrog/publish.go still defines json:transport switch")
	}
}

// RED 5: Windows must implement CLI child process-tree termination on cancel.
func TestRC2Field_WindowsStopProcessTreeImplemented(t *testing.T) {
	winBytes, err := os.ReadFile("job_windows.go")
	if err != nil {
		t.Fatalf("read job_windows.go: %v", err)
	}
	s := string(winBytes)
	if !strings.Contains(s, "cmd.Cancel") {
		t.Errorf("job_windows.go does not set cmd.Cancel to terminate child process tree on Windows")
	}
	if !strings.Contains(s, "taskkill") && !strings.Contains(s, "TerminateJobObject") {
		t.Errorf("job_windows.go does not kill child process tree via taskkill /T or TerminateJobObject")
	}
}

// RED 5: Stopping an in-flight CLI upload must:
//   - finish within <= 5s (both Linux and Windows)
//   - terminate the CLI and its child process tree (no orphan grandchild)
//   - leave already-uploaded f1.bin intact and zero partial artifact for f2.bin on remote
func TestRC2Field_StopKillsChildProcessTreeWithin5sNoPartial(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.0.0-demo/f1.bin": "part1-complete-the-bigger-file-goes-first",
		"V1.0.0-demo/f2.bin": "part2-in-flight",
	})

	startFile := filepath.Join(t.TempDir(), "starts.log")
	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", startFile)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_ONLY", "f2.bin")
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "15000")
	t.Setenv("JFROG_STUB_SPAWN_CHILD_PID_FILE", childPIDFile)

	task, existing, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil || existing {
		t.Fatalf("start: existing=%v err=%v", existing, err)
	}

	// Wait until f2.bin has started AND spawned its grandchild process.
	var childPID int
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if raw, rerr := os.ReadFile(childPIDFile); rerr == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("f2.bin CLI upload never spawned grandchild process")
	}
	if !isProcessAlive(childPID) {
		t.Fatalf("grandchild pid=%d expected alive before StopTask", childPID)
	}

	t0 := time.Now()
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	done := waitTaskTerminal(t, fx.mgr, task.ID)
	elapsed := time.Since(t0)

	if done.State != StateStopped {
		t.Fatalf("state = %q, want %q", done.State, StateStopped)
	}
	if done.Stopping {
		t.Fatal("terminal stopped task must have Stopping=false")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("CLI StopTask took %v, exceeds <=5s gate", elapsed)
	}

	// Verify grandchild process tree was terminated.
	killDeadline := time.Now().Add(2 * time.Second)
	for isProcessAlive(childPID) && time.Now().Before(killDeadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if isProcessAlive(childPID) {
		t.Fatalf("grandchild pid=%d still alive after StopTask (process tree not killed)", childPID)
	}

	// Verify remote state: f1.bin completed cleanly, f2.bin left ZERO partial artifact.
	remote := stubLoad(t, fx.stateEnv)
	var hasF1, hasF2 bool
	for k := range remote {
		if strings.HasSuffix(k, "/f1.bin") {
			hasF1 = true
		}
		if strings.HasSuffix(k, "/f2.bin") {
			hasF2 = true
		}
	}
	if !hasF1 {
		t.Fatalf("expected f1.bin uploaded on remote, got keys=%v", remote)
	}
	if hasF2 {
		t.Fatalf("expected f2.bin absent on remote (zero partial), got keys=%v", remote)
	}
	t.Logf("CLI process-tree stop verified: elapsed=%v childPID=%d killed=true f1=present f2=absent", elapsed, childPID)
}

// RED 1 (updated #188): CLI upload must populate live SentBytes
// and CurrentFileElapsedMS mid-flight on the very first file via outer-layer OS I/O polling.
func TestRC2Field_CLIUploadLiveSentBytesAndElapsed(t *testing.T) {
	payload := string(bytes.Repeat([]byte("A"), 2<<20)) // 2 MiB
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.0.0-demo/big.bin": payload,
	})
	fx.mgr.cli.ProgressInterval = 80 * time.Millisecond

	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1400")
	t.Setenv("JFROG_STUB_UPLOAD_STREAM", "1")

	task, existing, err := startLayerBy(t, fx.mgr, stopInitiator, testLayerRel, LayerStartOptions{})
	if err != nil || existing {
		t.Fatalf("start: existing=%v err=%v", existing, err)
	}

	var sawLiveSent bool
	var sawElapsed bool
	var maxMidSent int64
	var maxElapsedMS int64

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		snap, ok := fx.mgr.Get(task.ID)
		if !ok {
			t.Fatalf("task %s disappeared", task.ID)
		}
		if snap.State == StateRunning {
			for _, f := range snap.Files {
				if f.SentBytes > 0 && f.SentBytes < f.Size {
					sawLiveSent = true
					if f.SentBytes > maxMidSent {
						maxMidSent = f.SentBytes
					}
				}
			}
			for _, fr := range snap.Folders {
				if fr.CurrentFile != "" && fr.CurrentFileElapsedMS > 0 {
					sawElapsed = true
					if fr.CurrentFileElapsedMS > maxElapsedMS {
						maxElapsedMS = fr.CurrentFileElapsedMS
					}
				}
			}
		} else {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}

	done := waitTaskTerminal(t, fx.mgr, task.ID)
	if done.State != StateDone {
		t.Fatalf("final state = %q, want %q", done.State, StateDone)
	}
	if !sawLiveSent {
		t.Fatalf("CLI upload never reported mid-flight 0 < SentBytes < Size (maxMidSent=%d)", maxMidSent)
	}
	if !sawElapsed {
		t.Fatalf("CLI upload never reported mid-flight CurrentFileElapsedMS > 0 (maxElapsedMS=%d)", maxElapsedMS)
	}
	t.Logf("CLI live progress verified: maxMidSent=%d/%d, maxElapsedMS=%d", maxMidSent, len(payload), maxElapsedMS)
}

// RED: Remove remaining time / ETA completely;
// live status snapshot must expose CurrentFileElapsedMS without any "eta" field.
func TestRC2Field_NoETALiveProgressOnly(t *testing.T) {
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	tk := &Task{
		State:      StateRunning,
		DoneBytes:  10_000_000,
		TotalBytes: 110_000_000,
		Files: []FileEntry{
			{Rel: "v1/prev.bin", Sub: "v1", Size: 10_000_000, State: FileUploaded, DurationMS: 1000},
			{Rel: "v1/big.bin", Sub: "v1", Size: 100_000_000, SentBytes: 20_000_000, State: FilePending},
		},
		Folders: []FolderResult{{
			Name:                 "v1",
			FileCount:            2,
			Uploaded:             1,
			Phase:                PhaseUpload,
			CurrentFile:          "big.bin",
			CurrentFileSize:      100_000_000,
			CurrentFileAttempt:   1,
			CurrentFileStartedAt: now.Add(-10 * time.Second),
		}},
	}
	tk.fillLive(now)
	if tk.Folders[0].CurrentFileElapsedMS != 10000 {
		t.Fatalf("CurrentFileElapsedMS = %d, want 10000", tk.Folders[0].CurrentFileElapsedMS)
	}
	raw, err := json.Marshal(tk)
	if err != nil {
		t.Fatalf("marshal task: %v", err)
	}
	if strings.Contains(string(raw), `"eta"`) {
		t.Errorf("task status JSON still emits eta field: %s", string(raw))
	}
	timingSrc, err := os.ReadFile("timing.go")
	if err != nil {
		t.Fatalf("read timing.go: %v", err)
	}
	if strings.Contains(string(timingSrc), "ETAEstimate") || strings.Contains(string(timingSrc), "约剩") {
		t.Errorf("timing.go still contains ETAEstimate / 约剩 logic")
	}
}
