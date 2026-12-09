package upload

// R4 (M3 review): two sessions committing the same
// not-yet-existing target concurrently — the per-directory commit
// lock serializes them, exactly one lands, the other is refused
// with ErrTargetExists, and the winner's bytes are never
// overwritten. Both sessions must record ExistedAtInit=false (the
// web layer uses it to release the loser's reservation).

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestCompleteSameNameRaceOnlyOneLands(t *testing.T) {
	m, root, _ := newMgr(t)
	target := "B001/正式版本/V1.0/race.bin"
	contentA := bytes.Repeat([]byte("A"), 64)
	contentB := bytes.Repeat([]byte("B"), 96)
	metaA := uploadAll(t, m, "alice", target, contentA, 16)
	metaB := uploadAll(t, m, "bob", target, contentB, 16)
	if metaA.ExistedAtInit || metaB.ExistedAtInit {
		t.Fatal("target did not exist at init; ExistedAtInit must be false for both")
	}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, meta := range []*Meta{metaA, metaB} {
		wg.Add(1)
		go func(i int, meta *Meta) {
			defer wg.Done()
			_, errs[i] = m.Complete(meta.ID, meta.Username, false)
		}(i, meta)
	}
	wg.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil {
			if winner >= 0 {
				t.Fatalf("both commits landed: %v", errs)
			}
			winner = i
		} else if !errors.Is(err, ErrTargetExists) {
			t.Fatalf("loser error = %v, want ErrTargetExists", err)
		}
	}
	if winner < 0 {
		t.Fatalf("no commit landed: %v", errs)
	}
	want := contentA
	if winner == 1 {
		want = contentB
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(target)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("landed content is not the winner's (the loser overwrote it)")
	}
}

// The flip side of R4: a target that already existed at init keeps
// the overwrite-confirmation semantics (ExistedAtInit=true, and a
// confirmed retry with overwrite=true lands).
func TestExistedAtInitTrueForExistingTarget(t *testing.T) {
	m, root, _ := newMgr(t)
	target := "B001/正式版本/V1.0/exists.bin"
	abs := filepath.Join(root, filepath.FromSlash(target))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	content := []byte("replacement content")
	meta := uploadAll(t, m, "alice", target, content, 16)
	if !meta.ExistedAtInit {
		t.Fatal("ExistedAtInit must be true when the target already exists")
	}
	if _, err := m.Complete(meta.ID, "alice", false); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("complete without overwrite = %v, want ErrTargetExists", err)
	}
	if _, err := m.Complete(meta.ID, "alice", true); err != nil {
		t.Fatalf("confirmed overwrite = %v", err)
	}
	got, _ := os.ReadFile(abs)
	if !bytes.Equal(got, content) {
		t.Fatal("confirmed overwrite did not land the new content")
	}
}
