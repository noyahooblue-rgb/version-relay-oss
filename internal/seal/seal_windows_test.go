//go:build windows

package seal

import (
	"os"
	"path/filepath"
	"testing"
)

// On Windows the §6.5 "read-only as an anti-mistake marker" is the
// DOS read-only attribute: after Seal the files must refuse writes,
// and Unseal must restore writability. (The authoritative lock is
// the service state machine; this only proves the attribute really
// lands on real Windows files.)
func TestSealSetsReadOnlyAttribute(t *testing.T) {
	ss, root, _ := newFixture(t)
	if _, _, err := ss.Seal(testVersionRel, "tester"); err != nil {
		t.Fatalf("seal: %v", err)
	}
	target := filepath.Join(root, filepath.FromSlash(testVersionRel), "程序包.bin")
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o200 != 0 {
		t.Fatalf("sealed file still has the owner-write bit: mode %v", fi.Mode())
	}
	f, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err == nil {
		f.Close()
		t.Fatal("sealed file could be opened for writing on Windows")
	}
	if err := ss.Unseal(testVersionRel, "tester"); err != nil {
		t.Fatalf("unseal: %v", err)
	}
	f2, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("unsealed file still not writable: %v", err)
	}
	f2.Close()
}
