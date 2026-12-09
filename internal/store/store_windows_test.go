//go:build windows

package store

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Directory junctions are the Windows-native way a path can escape
// the root without privileges (mklink /J). §4.4.5 requires EVERY
// reparse point on a resolved path to be rejected, whatever it
// points at — this test proves it against real junctions created
// with the OS tool, both pointing outside and inside the root.
func TestResolveJunctionRejected(t *testing.T) {
	root := buildFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkJunction := func(link, target string) {
		t.Helper()
		cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J %s -> %s: %v (%s)", link, target, err, out)
		}
	}
	st, err := New(root)
	if err != nil {
		t.Fatal(err)
	}

	// Junction inside the tree pointing OUTSIDE the root.
	esc := filepath.Join(root, "DEMO-演示项目", "escape-junction")
	mkJunction(esc, outside)
	segs, _ := SplitRel("DEMO-演示项目/escape-junction/secret.txt")
	if _, err := st.Resolve(segs); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Resolve via outside junction = %v, want ErrForbidden", err)
	}

	// Junction pointing INSIDE the root is rejected too (all reparse
	// points, all targets).
	inner := filepath.Join(root, "DEMO-演示项目", "inner-junction")
	mkJunction(inner, filepath.Join(root, "DEMO-演示项目", "DEMO-BATCH-001"))
	segs2, _ := SplitRel("DEMO-演示项目/inner-junction")
	if _, err := st.Resolve(segs2); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Resolve via inner junction = %v, want ErrForbidden", err)
	}
}
