//go:build windows

package upload

// PR #33 acceptance (real Windows): cleaning a version folder while a
// file inside it is held open without delete sharing must fail and
// leave the version complete in place — nothing moved to trash,
// nothing lost. After the handle is released the same move succeeds.

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMoveIntoTrashOccupiedFileVersionStaysInPlace(t *testing.T) {
	root := t.TempDir()
	ver := filepath.Join(root, "DEMO-V01.1Y_B01.01")
	seedTree(t, ver, sampleTree)
	trash := filepath.Join(root, "trash")

	held := filepath.Join(ver, "sub", "b.txt")
	p16, err := syscall.UTF16PtrFromString(held)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile hold: %v", err)
	}

	_, err = MoveIntoTrashSession(trash, "20261213-223300-cleanup", ver, "DEMO-V01.1Y_B01.01")
	if err == nil {
		syscall.CloseHandle(h)
		t.Fatal("cleanup move with an occupied file must fail")
	}
	if !strings.Contains(err.Error(), "未做任何移动") {
		t.Fatalf("error should say nothing was moved: %v", err)
	}
	got := treeFiles(t, ver)
	if len(got) != len(sampleTree) {
		t.Fatalf("version not complete in place: %v", got)
	}
	for k, v := range sampleTree {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q", k, got[k], v)
		}
	}
	if left := treeFiles(t, trash); len(left) != 0 {
		t.Fatalf("files reached trash despite failure: %v", left)
	}

	syscall.CloseHandle(h)
	dst, err := MoveIntoTrashSession(trash, "20261213-223301-cleanup", ver, "DEMO-V01.1Y_B01.01")
	if err != nil {
		t.Fatalf("move after release: %v", err)
	}
	if got := treeFiles(t, dst); len(got) != len(sampleTree) {
		t.Fatalf("trash copy incomplete: %v", got)
	}
	if _, err := os.Stat(ver); !os.IsNotExist(err) {
		t.Fatalf("source still there after successful move: %v", err)
	}
}
