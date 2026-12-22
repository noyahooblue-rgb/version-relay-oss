package upload

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"version-relay/internal/store"
)

func auditManager(t *testing.T) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(t.TempDir(), "tmp"), filepath.Join(t.TempDir(), "trash"), st, nil, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, root
}

const auditRel = "P/B/正式版本/V/a.bin"

// auditReplace uploads "NEW" over an existing "OLD" and completes it.
func auditReplace(t *testing.T, m *Manager, root string) (id, abs string, rep *ReplaceInfo, err error) {
	t.Helper()
	abs = filepath.Join(root, filepath.FromSlash(auditRel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("NEW"))
	me, ierr := m.Init("u", auditRel, 3, hex.EncodeToString(sum[:]), 8, "")
	if ierr != nil {
		t.Fatal(ierr)
	}
	if _, cerr := m.Chunk(me.ID, "u", 0, []byte("NEW")); cerr != nil {
		t.Fatal(cerr)
	}
	_, rep, err = m.CompleteWithInfo(me.ID, "u", true)
	return me.ID, abs, rep, err
}

// TestAuditA2FailedReplaceKeepsOldFile: the old file used to be gone
// from the version, listed nowhere, when the last rename failed.
func TestAuditA2FailedReplaceKeepsOldFile(t *testing.T) {
	m, root := auditManager(t)
	old := commitRename
	commitRename = func(string, string) error { return errors.New("simulated lock") }
	id, abs, rep, err := auditReplace(t, m, root)
	commitRename = old
	if !errors.Is(err, ErrConflict) || rep != nil {
		t.Fatalf("err = %v rep = %v, want a conflict without a trash session", err, rep)
	}
	if b, _ := os.ReadFile(abs); string(b) != "OLD" {
		t.Fatalf("old file = %q, want it back in place", b)
	}
	if des, _ := os.ReadDir(m.trashDir); len(des) != 0 {
		t.Fatalf("trash holds %d leftover sessions", len(des))
	}
	// The upload is still there: the retry lands.
	if _, rep, err = m.CompleteWithInfo(id, "u", true); err != nil || rep == nil {
		t.Fatalf("retry: rep = %v err = %v", rep, err)
	}
	if b, _ := os.ReadFile(abs); string(b) != "NEW" {
		t.Fatalf("after retry = %q", b)
	}
}

// TestAuditA2FailedUndoIsReported: when the old file cannot be put back
// either, the caller learns the trash session and the file is there.
func TestAuditA2FailedUndoIsReported(t *testing.T) {
	m, root := auditManager(t)
	oldC, oldU := commitRename, undoMove
	commitRename = func(string, string) error { return errors.New("simulated lock") }
	undoMove = commitRename
	_, _, rep, err := auditReplace(t, m, root)
	commitRename, undoMove = oldC, oldU
	if !errors.Is(err, ErrConflict) || rep == nil {
		t.Fatalf("err = %v rep = %v, want the trash session", err, rep)
	}
	b, _ := os.ReadFile(filepath.Join(m.trashDir, rep.Session, filepath.FromSlash(auditRel)))
	if string(b) != "OLD" {
		t.Fatalf("trash copy = %q", b)
	}
}

// TestAuditA4ListWhileUploading fails under -race when session state is
// read without synchronisation.
func TestAuditA4ListWhileUploading(t *testing.T) {
	m, _ := auditManager(t)
	b := make([]byte, 64)
	sum := sha256.Sum256(b)
	hash := hex.EncodeToString(sum[:])
	me, err := m.Init("u", auditRel, 64, hash, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m.ListUnfinished("u", time.Now(), time.Hour)
			m.FindResumable("u", auditRel, 64, hash)
			m.CleanupExpired(time.Now(), time.Hour)
		}
	}()
	for i := 0; i < 64; i++ {
		if _, err := m.Chunk(me.ID, "u", i, b[:1]); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}
