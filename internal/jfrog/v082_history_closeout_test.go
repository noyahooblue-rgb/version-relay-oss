package jfrog

// 0.8.2 ghost-folder close-out tests (§0.5): the
// unified history rule, the fixed history status, and the H1
// exclusion of history folders from the layer summary. All
// remote behaviour is the stub CLI double — never a real
// Artifactory.

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// injectTerminalTask seeds a finished task row whose only
// sub-result is folder/outcome — the "task history" a deleted
// folder survives through.
func injectTerminalTask(fx *fixture, id, folder, outcome string) {
	fx.mgr.mu.Lock()
	defer fx.mgr.mu.Unlock()
	now := time.Now()
	fx.mgr.tasks[id] = &Task{
		ID: id, LayerRel: testLayerRel, State: StateDone, User: "alice",
		Folders: []FolderResult{{
			Name: folder, Outcome: outcome,
			CheckedAt: now, FinishedAt: now,
		}},
	}
}

// Test ① (H1-1 + H1-2): a history folder whose last outcome was
// a failure must not drag the layer summary to 需处理. The
// four-step bar's final step (data-step="done") is driven by
// layer_summary === "全部已上传" (web/static/jfrog.js
// updateSteps), so asserting the summary here asserts step ④.
func TestV082HistoryExcludedFromSummaryAndStep4(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.2.0A/app.bin": "fake-app-binary\n",
		"V1.2.0B/app.bin": "fake-app-binary-2\n",
	})
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	// The ghost: a failed sub-result in task history; the folder
	// is in neither the current manifest nor on disk.
	injectTerminalTask(fx, "ghost-failed-task", "V9.9.9Z", OutcomeFailed)

	statuses, summary := fx.mgr.FolderStatuses(testLayerRel)
	if summary != "全部已上传" {
		t.Fatalf("summary = %q, want 全部已上传 (history folders never count; step ④ reads this string)", summary)
	}
	ghost := statusOf(t, fx.mgr, testLayerRel, "V9.9.9Z")
	if !ghost.History {
		t.Fatalf("ghost folder not judged history: %+v", ghost)
	}
	if ghost.Status != StatusHistory || ghost.StatusKey != StatusKeyHistory {
		t.Fatalf("ghost status = %q key = %q, want the fixed %q / %q",
			ghost.Status, ghost.StatusKey, StatusHistory, StatusKeyHistory)
	}
	if ghost.LastResult != "上次结果：失败" {
		t.Fatalf("ghost last_result = %q, want 上次结果：失败 (the derived outcome moves to last_result)", ghost.LastResult)
	}
	for _, fs := range statuses {
		if fs.Name != "V9.9.9Z" && fs.History {
			t.Fatalf("live folder %s wrongly judged history", fs.Name)
		}
	}
}

// Test ② (H2-3): while the layer is mid-sealing, no folder is
// judged history — the sealing state is excluded from the
// unified rule even for a folder that otherwise qualifies.
func TestV082HistoryNotJudgedWhileSealing(t *testing.T) {
	fx := newFixtureBare(t)
	injectTerminalTask(fx, "ghost-failed-task", "V9.9.9Z", OutcomeFailed)

	entered := make(chan struct{})
	release := make(chan struct{})
	fx.seals.SetHashHook(func() {
		close(entered)
		<-release
	})
	defer fx.seals.SetHashHook(nil)
	sealDone := make(chan error, 1)
	go func() {
		_, _, err := fx.seals.SealLayer(testLayerRel, "tester")
		sealDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("seal never reached the mid-sealing hook")
	}
	// The layer record is in the sealing state now.
	if info := fx.seals.LayerStatus(testLayerRel); info.State != "sealing" {
		t.Fatalf("layer state = %q, want sealing while the hook holds", info.State)
	}
	ghost := statusOf(t, fx.mgr, testLayerRel, "V9.9.9Z")
	if ghost.History {
		t.Fatalf("folder judged history while the layer is sealing: %+v", ghost)
	}
	close(release)
	if err := <-sealDone; err != nil {
		t.Fatalf("seal: %v", err)
	}
}

// Test ③ (H2-5): in an UNSEALED layer, a deleted folder with
// task history is judged history too (the widened rule — the
// pre-close-out gate required a current seal).
func TestV082HistoryJudgedInUnsealedLayer(t *testing.T) {
	fx := newFixtureBare(t)
	injectTerminalTask(fx, "ghost-failed-task", "V9.9.9Z", OutcomeFailed)

	ghost := statusOf(t, fx.mgr, testLayerRel, "V9.9.9Z")
	if !ghost.History {
		t.Fatalf("deleted folder with task history in an unsealed layer not judged history: %+v", ghost)
	}
	if ghost.Status != StatusHistory || ghost.StatusKey != StatusKeyHistory {
		t.Fatalf("ghost status = %q key = %q, want the fixed %q / %q",
			ghost.Status, ghost.StatusKey, StatusHistory, StatusKeyHistory)
	}
	if ghost.LastResult != "上次结果：失败" {
		t.Fatalf("ghost last_result = %q, want 上次结果：失败", ghost.LastResult)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.History {
		t.Fatalf("folder still on disk judged history: %+v", fs)
	}
}

// Test ④ (H2-1): a folder that IS in the current manifest but
// missing on disk is NOT history — it is a local-missing card.
// LayerStatus's fingerprint pass notices the disagreement
// (manifest_stale) without any manual verify.
func TestV082HistoryNotJudgedForManifestFolderMissingOnDisk(t *testing.T) {
	fx := newFixture(t)
	if err := os.RemoveAll(filepath.Join(fx.layerAbs, "V1.2.0C")); err != nil {
		t.Fatal(err)
	}
	fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0C")
	if fs.History {
		t.Fatalf("in-manifest folder missing on disk judged history: %+v", fs)
	}
	if !fs.LocalMissing {
		t.Fatalf("in-manifest folder missing on disk lacks local_missing: %+v", fs)
	}
	if info := fx.seals.LayerStatus(testLayerRel); !info.ManifestStale {
		t.Fatal("layer-status does not flag manifest_stale for the missing folder")
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.LocalMissing {
		t.Fatalf("folder present on disk flagged local_missing: %+v", fs)
	}
}
