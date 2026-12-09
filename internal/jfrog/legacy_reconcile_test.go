package jfrog

// M1 regression, re-based on the 0.8.0 task model: a 0.7.0-format
// task record left in awaiting_confirm (a state that no longer
// exists) must be reconciled at Open into an interrupted LEGACY
// record — visible read-only as 「旧版任务」, holding no locks, and
// never mirrored into the shared lock manager as non-terminal.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/oplock"
	"version-relay/internal/store"
)

func TestLegacyAwaitingDoesNotBlockLayerOps(t *testing.T) {
	fx := newFixture(t)
	tasksDir := fx.mgr.dir
	writeTaskFile(t, tasksDir, Task{
		ID: "legacyawait00000000000000001", VersionRel: testLayerRel + "/V9.9.9-test",
		StructVersion: 1, // 0.7.0 task format
		User:          "alice", State: StateAwaitingConfirm, CreatedAt: time.Now(),
	})
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	st2, err := store.New(fx.root)
	if err != nil {
		t.Fatal(err)
	}
	mgr2, err := Open(tasksDir, cli, fx.seals, st2, "vr-test-repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr2.Close()

	got, ok := mgr2.Get("legacyawait00000000000000001")
	if !ok || got.State != StateInterrupted || !got.Legacy {
		t.Fatalf("legacy awaiting after Open = %+v", got)
	}
	// Persisted on disk, not just in memory.
	data, err := os.ReadFile(filepath.Join(tasksDir, "legacyawait00000000000000001.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"interrupted"`) || !strings.Contains(string(data), `"legacy": true`) {
		t.Fatalf("legacy state not persisted: %s", data)
	}
	// Wire the shared lock manager the way the web layer does: the
	// reconciled task must NOT be mirrored as non-terminal.
	ops := oplock.New(nil)
	mgr2.SetOps(ops)
	layer, _ := oplock.LayerOf(testLayerRel + "/V1.2.0A")
	release, err := mgr2.BeginLayerOp(layer, "旧版封版解除")
	if err != nil {
		t.Fatalf("layer op blocked by legacy task: %v", err)
	}
	release()
	// And a fresh layer task starts and runs to completion.
	mgr2.UploadBackoff = time.Millisecond
	if chk := mgr2.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("mgr2 check: %+v", chk)
	}
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "600")
	task, existing, err := startLayer(t, mgr2, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil || existing {
		t.Fatalf("start after legacy reconcile: existing=%v err=%v", existing, err)
	}
	// The new task IS mirrored: a layer op now refuses.
	if _, err := mgr2.BeginLayerOp(layer, "解封"); err == nil {
		t.Fatal("layer op must refuse while a live task is non-terminal")
	}
	waitTask(t, mgr2, task.ID, StateDone)
}
