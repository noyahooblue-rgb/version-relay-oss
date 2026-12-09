package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/instancelock"
	"version-relay/internal/jfrog"
)

type fileSnap struct {
	data  []byte
	mtime time.Time
}

// snapshotTree records every file under root (relative path -> bytes
// and mtime) plus every directory, so a test can prove nothing was
// created, rewritten or removed.
func snapshotTree(t *testing.T, root string) (files map[string]fileSnap, dirs map[string]bool) {
	t.Helper()
	files = map[string]fileSnap{}
	dirs = map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			dirs[rel] = true
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files[rel] = fileSnap{b, info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return
}

// 0.8.6 pre-tag fix 2: a second instance on a data directory that a
// first instance owns must fail fast WITHOUT writing to the task
// store (startup reconciliation would mark the first instance's
// in-flight tasks interrupted) or creating anything else.
func TestSecondInstanceLeavesRunningTaskUntouched(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	root := filepath.Join(base, "storage-root") // deliberately NOT created
	tasksDir := filepath.Join(data, "jfrog-tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Instance A: owns the lock and has an in-flight task on disk.
	a, err := instancelock.Acquire(data)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	running := jfrog.Task{
		ID:            "t-running-1",
		StructVersion: jfrog.TaskStructVersion,
		State:         jfrog.StateRunning,
		Target:        "repo/path",
		User:          "alice",
		Message:       "上传中",
		CreatedAt:     time.Now().Add(-time.Minute),
		UpdatedAt:     time.Now().Add(-time.Second),
	}
	raw, err := json.MarshalIndent(&running, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	taskFile := filepath.Join(tasksDir, running.ID+".json")
	if err := os.WriteFile(taskFile, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	// Age the file so an accidental rewrite changes the mtime visibly.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(taskFile, old, old); err != nil {
		t.Fatal(err)
	}
	beforeFiles, beforeDirs := snapshotTree(t, base)

	// Instance B: same data dir.
	cfg := &config.Config{}
	cfg.Storage.Root = root
	cfg.Storage.DataDir = data
	srv, err := New(cfg, "test")
	if err == nil {
		srv.Close()
		t.Fatal("second instance started on a data dir that is already locked")
	}
	if srv != nil {
		t.Fatal("failed New must return a nil Server")
	}
	if !errors.Is(err, instancelock.ErrHeld) {
		t.Fatalf("want instancelock.ErrHeld, got %v", err)
	}

	// A's task record: byte-for-byte and mtime unchanged.
	got, err := os.ReadFile(taskFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("running task record was rewritten by the losing instance:\n%s", got)
	}
	var back jfrog.Task
	if err := json.Unmarshal(got, &back); err != nil || back.State != jfrog.StateRunning {
		t.Fatalf("task no longer running: state=%q err=%v", back.State, err)
	}

	// Nothing else appeared, vanished or changed anywhere.
	afterFiles, afterDirs := snapshotTree(t, base)
	if len(afterFiles) != len(beforeFiles) || len(afterDirs) != len(beforeDirs) {
		t.Fatalf("tree changed: files %d->%d dirs %d->%d", len(beforeFiles), len(afterFiles), len(beforeDirs), len(afterDirs))
	}
	for rel, b := range beforeFiles {
		af, ok := afterFiles[rel]
		if !ok {
			t.Fatalf("file vanished: %s", rel)
		}
		// server.lock content must be intact, but its mtime is exempt:
		// the holder keeps the handle open and NTFS may flush the pid
		// write's timestamp between snapshots (windows-ci 2026-12-06).
		isLock := filepath.Base(rel) == instancelock.FileName
		if !bytes.Equal(af.data, b.data) || (!isLock && !af.mtime.Equal(b.mtime)) {
			t.Fatalf("file touched by loser: %s", rel)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("storage root must not be created by the loser (stat err=%v)", err)
	}
}
