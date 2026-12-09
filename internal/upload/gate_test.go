package upload

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/oplock"
	"version-relay/internal/store"
)

// §10 竞态与目录 (M1 part): the commit gate and the §1.1 creation
// whitelist on the upload landing path.
func TestCompleteCommitGateAndTypeWhitelist(t *testing.T) {
	root := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	frozen := map[string]bool{}
	ops := oplock.New(func(layer string) bool { return frozen[layer] })
	m, err := New(filepath.Join(t.TempDir(), "tmp"), filepath.Join(t.TempDir(), "trash"),
		st, NeverSealed{}, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetCommitGate(ops)
	m.SetTypeNameChecker(func(name string) bool {
		return name == "正式版本" || name == "功能版本"
	})

	land := func(target string) error {
		content := []byte("payload for " + target)
		sum := fmt.Sprintf("%x", sha256.Sum256(content))
		meta, err := m.Init("alice", target, int64(len(content)), sum, 4, "")
		if err != nil {
			return err
		}
		for i := 0; i < meta.TotalChunks; i++ {
			lo := i * 4
			hi := lo + 4
			if hi > len(content) {
				hi = len(content)
			}
			if _, err := m.Chunk(meta.ID, "alice", i, content[lo:hi]); err != nil {
				return err
			}
		}
		_, err = m.Complete(meta.ID, "alice", false)
		return err
	}

	// Whitelist: creating a non-compliant level-3 directory is refused.
	if err := land("项目/批次/测试版本/V1/f.bin"); err == nil || !strings.Contains(err.Error(), "正式版本") {
		t.Fatalf("non-whitelist type dir creation: %v", err)
	}
	// Whitelisted names land fine.
	if err := land("项目/批次/功能版本/V1/f.bin"); err != nil {
		t.Fatalf("whitelisted landing: %v", err)
	}
	// An EXISTING non-compliant directory is never blocked (§1.1:
	// the whitelist constrains creation only).
	if err := os.MkdirAll(filepath.Join(root, "项目", "批次", "测试版本", "V1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := land("项目/批次/测试版本/V1/f.bin"); err != nil {
		t.Fatalf("landing into existing non-compliant dir: %v", err)
	}
	// Commit gate: freeze the layer after init; the landing (commit
	// point) is refused and nothing lands.
	layer := "项目/批次/功能版本"
	target := layer + "/V2/g.bin"
	content := []byte("payload for " + target)
	sum := fmt.Sprintf("%x", sha256.Sum256(content))
	meta, err := m.Init("alice", target, int64(len(content)), sum, 4, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < meta.TotalChunks; i++ {
		lo, hi := i*4, i*4+4
		if hi > len(content) {
			hi = len(content)
		}
		if _, err := m.Chunk(meta.ID, "alice", i, content[lo:hi]); err != nil {
			t.Fatal(err)
		}
	}
	frozen[layer] = true
	if _, err := m.Complete(meta.ID, "alice", false); !errors.Is(err, ErrSealed) {
		t.Fatalf("commit under freeze: %v, want ErrSealed", err)
	}
	if _, err := os.Stat(filepath.Join(root, "项目", "批次", "功能版本", "V2", "g.bin")); !os.IsNotExist(err) {
		t.Fatal("refused commit must not land the file")
	}
	// Unfreeze: the same session completes (the refusal is not sticky).
	frozen[layer] = false
	if _, err := m.Complete(meta.ID, "alice", false); err != nil {
		t.Fatalf("commit after unfreeze: %v", err)
	}
}
