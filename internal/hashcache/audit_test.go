package hashcache

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"version-relay/internal/hashman"
)

func countReads(t *testing.T, delay time.Duration) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	old := hashFile
	hashFile = func(p string) (string, string, string, error) {
		n.Add(1)
		time.Sleep(delay)
		return hashman.HashFileMulti(p)
	}
	t.Cleanup(func() { hashFile = old })
	return &n
}

func auditCache(t *testing.T) (*Cache, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := Open(filepath.Join(dir, "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

// TestAuditHashFillsAllDigests: a file hashed for the page must not be
// read a second time by the seal, which needs SHA-1 and MD5 as well.
func TestAuditHashFillsAllDigests(t *testing.T) {
	reads := countReads(t, 0)
	c, dir := auditCache(t)
	abs := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(abs, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := c.Hash(abs, "a.bin")
	if err != nil {
		t.Fatal(err)
	}
	h, err := c.Hashes(abs, "a.bin")
	if err != nil || h.SHA256 != sum || h.SHA1 == "" || h.MD5 == "" {
		t.Fatalf("%+v %v", h, err)
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("file read %d times, want 1", n)
	}
}

// TestAuditOneReaderPerFile: simultaneous requests share one read.
func TestAuditOneReaderPerFile(t *testing.T) {
	reads := countReads(t, 50*time.Millisecond)
	c, dir := auditCache(t)
	abs := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(abs, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, err := c.Hash(abs, "a.bin"); err != nil || len(s) != 64 {
				t.Errorf("%q %v", s, err)
			}
		}()
	}
	wg.Wait()
	if n := reads.Load(); n != 1 {
		t.Fatalf("file read %d times, want 1", n)
	}
}

// TestAuditStaleEntriesDropped: older versions of a path and deleted
// paths leave the cache, in memory and in the log, also after a reopen.
func TestAuditStaleEntriesDropped(t *testing.T) {
	c, dir := auditCache(t)
	for i := 0; i < 50; i++ {
		for _, name := range []string{"a.bin", "b.bin"} {
			abs := filepath.Join(dir, name)
			if err := os.WriteFile(abs, []byte(fmt.Sprintf("%s %02d", name, i)), 0o644); err != nil {
				t.Fatal(err)
			}
			mt := time.Unix(int64(1000+i), 0) // distinct identity on coarse clocks
			if err := os.Chtimes(abs, mt, mt); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Hash(abs, name); err != nil {
				t.Fatal(err)
			}
		}
	}
	if c.Len() != 2 {
		t.Fatalf("%d entries for 2 files", c.Len())
	}
	if n := c.Prune(func(rel string) bool { return rel != "b.bin" }); n != 1 || c.Len() != 1 {
		t.Fatalf("pruned %d, left %d", n, c.Len())
	}
	c2, err := Open(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Len() != 1 || c2.appends != 0 {
		t.Fatalf("after reopen: %d entries, %d surplus lines", c2.Len(), c2.appends)
	}
	h, _ := c2.Hash(filepath.Join(dir, "a.bin"), "a.bin")
	if hits, _ := c2.Stats(); hits != 1 || len(h) != 64 {
		t.Fatal("the live entry was lost")
	}
}
