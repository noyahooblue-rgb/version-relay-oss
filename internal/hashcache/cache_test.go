package hashcache

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func sumOf(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func TestCacheHitMissAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "hashcache.db")
	c, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "数据.bin")
	content := []byte("虚构内容 v1")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}

	// First lookup: miss + correct hash. Second: hit.
	got, err := c.Hash(target, "数据.bin")
	if err != nil {
		t.Fatal(err)
	}
	if got != sumOf(content) {
		t.Fatalf("hash = %s", got)
	}
	if _, err := c.Hash(target, "数据.bin"); err != nil {
		t.Fatal(err)
	}
	hits, misses := c.Stats()
	if hits != 1 || misses != 1 {
		t.Fatalf("stats hits=%d misses=%d, want 1/1", hits, misses)
	}

	// Content change with a different size: key changes → miss, new hash.
	content2 := []byte("虚构内容 v2,更长一些")
	if err := os.WriteFile(target, content2, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = c.Hash(target, "数据.bin")
	if err != nil {
		t.Fatal(err)
	}
	if got != sumOf(content2) {
		t.Fatalf("after edit hash = %s", got)
	}
	if _, misses := c.Stats(); misses != 2 {
		t.Fatalf("misses = %d, want 2", misses)
	}

	// Same-size edit with the mtime rolled back: every other key
	// field is then identical BY CONSTRUCTION (same file record,
	// same size, mtime restored to the captured value), so
	// invalidation rests entirely on the change stamp (unix ctime;
	// NTFS ChangeTime — the rollback SetFileTime call is itself a
	// metadata change).
	//
	// Windows caveat, root-caused 2026-11-24 (identical hashcache
	// code passed CI runs 45383479549 / 45385832209 and failed
	// 45388250172 / 45392670390): NTFS ChangeTime values are taken
	// from the Windows system clock, which advances only at the
	// timer interval (up to ~15.6 ms). A rewrite + rollback stamped
	// inside the SAME interval as the original write carries the
	// identical ChangeTime, the key stays identical, and the stale
	// hash is served. That outcome sits inside the §6.4 trust
	// boundary (this cache never feeds seal/verify), but it made
	// this test a coin flip. On Windows, wait out several worst-
	// case intervals before the edit so it is stamped strictly
	// later than the original write; the assertion below itself is
	// unchanged, and on failure it prints both identity tuples so
	// a recurrence shows exactly which field collided.
	keyBefore, err := keyFor(target, "数据.bin")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		time.Sleep(100 * time.Millisecond)
	}
	fi, _ := os.Stat(target)
	content3 := []byte("虚构内容 v3,等长一些")
	if len(content3) != len(content2) {
		t.Fatal("fixture lengths differ")
	}
	if err := os.WriteFile(target, content3, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	got, err = c.Hash(target, "数据.bin")
	if err != nil {
		t.Fatal(err)
	}
	if got != sumOf(content3) {
		keyAfter, _ := keyFor(target, "数据.bin")
		t.Fatalf("same-size edit with rolled-back mtime served stale hash %s (identity before=%+v after=%+v)", got, keyBefore, keyAfter)
	}
}

func TestCachePersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "hashcache.db")
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("persist me"), 0o644); err != nil {
		t.Fatal(err)
	}
	c1, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.Hash(target, "a.txt"); err != nil {
		t.Fatal(err)
	}
	c2, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Hash(target, "a.txt"); err != nil {
		t.Fatal(err)
	}
	hits, misses := c2.Stats()
	if hits != 1 || misses != 0 {
		t.Fatalf("reopened cache hits=%d misses=%d, want 1/0", hits, misses)
	}
}

// rc5 §11.1: an upload's streamed digests are filed under the landed
// file's identity, so the next Hashes() is a hit without reading it.
func TestRC5B7aPutThenHit(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(filepath.Join(dir, "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "demo.bin")
	if err := os.WriteFile(p, []byte("demo"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := Hashes{SHA256: strings.Repeat("a", 64), SHA1: strings.Repeat("b", 40), MD5: strings.Repeat("c", 32)}
	if err := c.Put(p, "x/demo.bin", fake); err != nil {
		t.Fatal(err)
	}
	h, err := c.Hashes(p, "x/demo.bin")
	if err != nil {
		t.Fatal(err)
	}
	if hits, misses := c.Stats(); h != fake || hits != 1 || misses != 0 {
		t.Fatalf("Hashes = %+v, hits %d misses %d", h, hits, misses)
	}
	if sum, _ := c.Hash(p, "x/demo.bin"); sum != fake.SHA256 {
		t.Fatalf("Hash = %s", sum)
	}
	// Survives a reopen like any other entry.
	c2, err := Open(filepath.Join(dir, "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := c2.Hashes(p, "x/demo.bin"); h != fake {
		t.Fatalf("after reopen %+v", h)
	}
	// A sha256-only Put serves Hash but not the triple.
	q := filepath.Join(dir, "only.bin")
	_ = os.WriteFile(q, []byte("only"), 0o644)
	_ = c.Put(q, "x/only.bin", Hashes{SHA256: strings.Repeat("d", 64)})
	if sum, _ := c.Hash(q, "x/only.bin"); sum != strings.Repeat("d", 64) {
		t.Fatalf("sha256-only Put not served: %s", sum)
	}
}
