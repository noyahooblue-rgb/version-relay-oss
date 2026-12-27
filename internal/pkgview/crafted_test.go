package pkgview

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 0.9.3: what a package of a few KB makes the preview hold in memory is
// bounded, and the listing says what it left out.

func zipOf(t testing.TB, files map[string][]byte, order ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range order {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store})
		if err == nil {
			_, err = w.Write(files[n])
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// deepZip has n files, each under its own chain of long folder names.
func deepZip(t testing.TB, n int) []byte {
	seg := strings.Repeat("d", 250)
	var order []string
	for i := range n {
		order = append(order, fmt.Sprintf("%03d%s", i, seg)+strings.Repeat("/"+seg, maxPathLevels-2)+"/f")
	}
	return zipOf(t, nil, order...)
}

func buildOf(t testing.TB, data []byte) (*Index, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "demo.zip")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager("", Options{TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m.GetOrBuild(context.Background(), Client{}, "demo.zip", p, false)
}

func rowOf(idx *Index, p string) *Entry {
	for i := range idx.Entries {
		if idx.Entries[i].Path == p {
			return &idx.Entries[i]
		}
	}
	return nil
}

func TestDeepFoldersShareTheirNames(t *testing.T) {
	inner := deepZip(t, 10)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	idx, err := buildOf(t, zipOf(t, map[string][]byte{"in.zip": inner}, "in.zip"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if len(idx.Entries) != 1+10*maxPathLevels {
		t.Fatalf("%d rows", len(idx.Entries))
	}
	// 2000 folders of up to 50 KB: spelled out one by one that is over 100 MB.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 30 {
		t.Errorf("the listing took %d MB", got)
	}
}

func TestListingTextHasALimit(t *testing.T) {
	defer func(n int) { maxListingText = n }(maxListingText)
	maxListingText = 20 << 20
	small := zipOf(t, nil, "a/b.txt")
	idx, err := buildOf(t, zipOf(t, map[string][]byte{"big.zip": deepZip(t, 10), "ok.zip": small}, "big.zip", "ok.zip", "x.txt"))
	if err != nil {
		t.Fatal(err)
	}
	big := rowOf(idx, "big.zip")
	if big == nil || !big.NotExpanded || big.Expanded || big.NotExpandedReason == "" || len(ListDir(idx, "big.zip")) != 0 {
		t.Errorf("big.zip: %+v", big)
	}
	if rowOf(idx, "ok.zip!/a/b.txt") == nil || rowOf(idx, "x.txt") == nil || idx.TotalFiles != 4 {
		t.Errorf("the rest must be listed: %d files", idx.TotalFiles)
	}
	// The package itself: cut, and it says how many are missing.
	idx, err = buildOf(t, deepZip(t, 10))
	if err != nil {
		t.Fatal(err)
	}
	left := 10 - idx.TotalFiles
	if !idx.Truncated || left <= 0 || !strings.Contains(strings.Join(idx.Notes[""], ""), fmt.Sprintf("还有 %d 个没有列出", left)) {
		t.Errorf("%d files, notes %q", idx.TotalFiles, idx.Notes)
	}
}

func TestDirectoryOfInnerArchiveHasALimit(t *testing.T) {
	defer func(a, b int64) { maxInnerDir, maxRootDir = a, b }(maxInnerDir, maxRootDir)
	var many []string
	for i := range 3000 {
		many = append(many, fmt.Sprintf("n%05d", i))
	}
	data := zipOf(t, map[string][]byte{"many.zip": zipOf(t, nil, many...)}, "many.zip", "x.txt")
	maxInnerDir = 100 << 10
	idx, err := buildOf(t, data)
	if err != nil {
		t.Fatal(err)
	}
	if e := rowOf(idx, "many.zip"); e == nil || !e.NotExpanded || !strings.Contains(e.NotExpandedReason, "条目太多") || rowOf(idx, "x.txt") == nil {
		t.Errorf("%+v", e)
	}
	maxRootDir = 100
	if _, err := buildOf(t, data); !errors.Is(err, ErrDirTooBig) {
		t.Errorf("err = %v", err)
	}
}
