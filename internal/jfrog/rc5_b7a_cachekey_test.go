package jfrog

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
)

// rc5 §11.1: the backfill looks files up in the hash cache under the
// same storage-root-relative path the upload and the browse page file
// them under, so digests computed during an upload are reused here.
func TestRC5B7aBackfillUsesRootRelativeKeys(t *testing.T) {
	fx := newFixture(t)
	cache, err := hashcache.Open(filepath.Join(t.TempDir(), "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	fx.mgr.SetHashCache(cache)
	n := 0
	_ = filepath.WalkDir(fx.layerAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") || (filepath.Dir(p) == fx.layerAbs && d.Name() == "SHA256SUMS.txt") {
			return nil
		}
		rel, _ := filepath.Rel(fx.layerAbs, p)
		s256, s1, md, err := hashman.HashFileMulti(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.Put(p, testLayerRel+"/"+filepath.ToSlash(rel), hashcache.Hashes{SHA256: s256, SHA1: s1, MD5: md}); err != nil {
			t.Fatal(err)
		}
		n++
		return nil
	})
	if n == 0 {
		t.Fatal("fixture layer has no version files")
	}
	fx.seals.DropLayerChecks(testLayerRel)
	planUntilPrepared(t, fx)
	if hits, misses := cache.Stats(); hits != n || misses != 0 {
		t.Fatalf("backfill: %d hits, %d misses, want %d hits and no misses", hits, misses, n)
	}
}
