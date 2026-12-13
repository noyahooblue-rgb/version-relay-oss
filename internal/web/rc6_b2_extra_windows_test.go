//go:build windows

package web

// rc6 batch 2 extra acceptance case 2 (Atlas, 2026-12-13): a file
// inside the version being cleaned is held open WITHOUT delete
// sharing (a real Win32 handle, share-read only — the shape of a
// user previewing / an AV scanner / a backup agent holding the
// file), so moving the version folder into the trash fails. The
// version must stay COMPLETE in place: every file, byte for byte,
// the layer resealed with the same digests, the failure audited,
// no trash residue, no journal left. The locked file is
// deliberately NOT the first file of the folder: a move that
// copies-then-deletes file by file would already have removed the
// earlier files when it hits the locked one, and a rollback that
// deletes the copies would lose them — this case catches exactly
// that. After the handle is released the same cleanup must
// succeed, proving the failure left a retryable state.

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"version-relay/internal/seal"
)

func TestRC6B2ExtraLockedFileMoveFailsVersionIntact(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := b2xLayer
	old := b2xOld
	cur := b2xCur

	oldAbs := filepath.Join(root, filepath.FromSlash(layer+"/"+old))
	files := map[string]string{
		"a.txt":            "first-file",
		"m.txt":            "middle-file",
		"sub/z-locked.bin": "locked-file-content",
	}
	for rel, body := range files {
		p := filepath.Join(oldAbs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rc6Ver(t, root, layer+"/"+cur, "cur")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	oldDigestBefore := b2AcceptDigest(t, srv, layer, old)
	curDigestBefore := b2AcceptDigest(t, srv, layer, cur)
	if oldDigestBefore == "" || curDigestBefore == "" {
		t.Fatalf("digests missing before cleanup: old=%q cur=%q", oldDigestBefore, curDigestBefore)
	}

	// Hold sub/z-locked.bin open: read access, share-read only
	// (no FILE_SHARE_WRITE / FILE_SHARE_DELETE), so the folder
	// cannot be renamed away and the file cannot be removed.
	lockedAbs := filepath.Join(oldAbs, "sub", "z-locked.bin")
	p16, err := syscall.UTF16PtrFromString(lockedAbs)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile hold: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			syscall.CloseHandle(h)
		}
	}()

	ck, csrf := managerSessionForTest(t, srv)
	task := b2AcceptCleanup(t, srv, ck, csrf,
		`{"layer":"`+layer+`","folders":["`+old+`"],"reason":"已被新功能版替代","confirm":"`+old+`"}`)
	t.Logf("cleanup task with locked file: state=%s cleaned=%v error=%q", task.State, task.Cleaned, task.Error)
	if task.State == "done" || len(task.Cleaned) != 0 {
		t.Fatalf("cleanup succeeded despite locked file: %+v", task)
	}
	if task.Error == "" {
		t.Fatal("cleanup failure carries no error for the operator")
	}

	// The version is complete in place, byte for byte — including
	// the files that sort before the locked one.
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(oldAbs, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("version incomplete in place: %s unreadable after failed move: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("version file %s changed by failed move: %q, want %q", rel, got, want)
		}
	}
	// Layer resealed cleanly, both digests unchanged.
	lr := srv.Seals().LayerRecordOf(layer)
	if lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("layer not resealed after failed move: %+v", lr)
	}
	if got := b2AcceptDigest(t, srv, layer, old); got != oldDigestBefore {
		t.Fatalf("old digest changed: %s -> %s", oldDigestBefore, got)
	}
	if got := b2AcceptDigest(t, srv, layer, cur); got != curDigestBefore {
		t.Fatalf("cur digest changed: %s -> %s", curDigestBefore, got)
	}
	// No journal, no trash residue from the failed move.
	if js, _ := filepath.Glob(filepath.Join(srv.cleanupJournalDir(), "*.json")); len(js) != 0 {
		t.Fatalf("journal left after failed move: %v", js)
	}
	ents, _ := os.ReadDir(srv.trashDir)
	for _, e := range ents {
		if isFeatureCleanupSession(e.Name()) && subtreeHasRegularFile(filepath.Join(srv.trashDir, e.Name())) {
			t.Fatalf("failed move left files in trash session %s", e.Name())
		}
	}
	// The failure is auditable and says the version stayed put.
	audit := b2AcceptAudit(t, srv)
	if !strings.Contains(audit, "移入回收区失败") || !strings.Contains(audit, "版本留在原位") {
		t.Fatalf("audit lacks auditable move-failure record:\n%s", audit)
	}
	t.Logf("locked move failed as required; version intact, layer resealed, audit recorded")

	// Release the handle: the same cleanup now succeeds, proving
	// the failure left a clean, retryable state.
	syscall.CloseHandle(h)
	closed = true
	task = b2AcceptCleanup(t, srv, ck, csrf,
		`{"layer":"`+layer+`","folders":["`+old+`"],"reason":"已被新功能版替代","confirm":"`+old+`"}`)
	if task.State != "done" || len(task.Cleaned) != 1 {
		t.Fatalf("cleanup after unlocking = %+v, want done with 1 cleaned", task)
	}
	if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
		t.Fatal("old folder still in place after successful retry")
	}
	lr = srv.Seals().LayerRecordOf(layer)
	if lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("layer not sealed after retry: %+v", lr)
	}
	if got := b2AcceptDigest(t, srv, layer, cur); got != curDigestBefore {
		t.Fatalf("cur digest changed after retry: %s -> %s", curDigestBefore, got)
	}
	t.Logf("retry after unlock succeeded; layer sealed, cur digest unchanged")
}
