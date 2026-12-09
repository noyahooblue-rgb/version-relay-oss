//go:build windows

package upload

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Windows sharing semantics: a file opened by another process
// WITHOUT delete sharing cannot be moved away. The overwrite path
// of §4.3 must surface that as ErrConflict (HTTP 409) — never force
// the replace, never corrupt the open file. This is the "目标文件被
// 打开占用时覆盖返回 409" acceptance item, proven with a real
// Win32 handle held open for the whole Complete call.
func TestCompleteOverwriteLockedTargetConflict(t *testing.T) {
	m, root, _ := newMgr(t)
	target := "DEMO-演示项目/DEMO/正式版本/V1/app.bin"
	abs := filepath.Join(root, filepath.FromSlash(target))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	old := []byte("old-content")
	if err := os.WriteFile(abs, old, 0o644); err != nil {
		t.Fatal(err)
	}
	// Hold the existing target open: read access, share-read only
	// (no FILE_SHARE_WRITE / FILE_SHARE_DELETE).
	p16, err := syscall.UTF16PtrFromString(abs)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile hold: %v", err)
	}
	defer syscall.CloseHandle(h)

	content := []byte("new-content-0123456789")
	meta := uploadAll(t, m, "alice", target, content, 8)
	if _, err := m.Complete(meta.ID, "alice", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("Complete over locked target = %v, want ErrConflict (409)", err)
	}
	// The locked original is untouched.
	got, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(old) {
		t.Fatalf("locked target was modified: %q", got)
	}
	// After releasing the handle, the same session completes
	// (the temp file is retained across a 409 by design).
	syscall.CloseHandle(h)
	if _, err := m.Complete(meta.ID, "alice", true); err != nil {
		t.Fatalf("Complete after unlock: %v", err)
	}
	got, err = os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("after unlock target = %q", got)
	}
}
