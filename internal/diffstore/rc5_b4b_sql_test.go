package diffstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rc5 batch 4b (design-rc5-field-fixes §4.3(8), §4.4-10).

func b4bMapper(i int, body string) string {
	return b4Mapper(fmt.Sprintf("com.demo.sql.M%02d", i), `<select id="q">`+body+`</select>`)
}

// b4bDir writes a version folder holding demo-sql-1.0.jar with the
// given mapper files.
func b4bDir(t *testing.T, mappers map[string]string) string {
	t.Helper()
	var es []b4Entry
	for name, x := range mappers {
		es = append(es, b4E("mapper/"+name, x))
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "demo-sql-1.0.jar"), b4Zip(t, es...), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// makeLegacy rewrites a snapshot as if captured under SQL rules v2
// (no statement identities).
func makeLegacy(t *testing.T, s *Store, id string) {
	t.Helper()
	snap, err := s.LoadSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range snap.SQLEntries {
		snap.SQLEntries[i].Key, snap.SQLEntries[i].Module, snap.SQLEntries[i].StmtType = "", "", ""
	}
	snap.Meta.SQLVersion = 2
	if _, err := s.saveSnapshotFile(snap); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	for i := range s.state.Snapshots {
		if s.state.Snapshots[i].ID == id {
			s.state.Snapshots[i].SQLVersion = 2
		}
	}
	_ = s.saveStateLocked()
	s.mu.Unlock()
}

// §4.3(8): a baseline captured under the old rules is re-extracted from
// its stored mapper blobs; only what has no blob is reported missing.
func TestRC5B4bLegacyBaselineReextracted(t *testing.T) {
	s := b3Store(t)
	o, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01",
		b4bDir(t, map[string]string{"A.xml": b4bMapper(1, "SELECT a FROM demo_t"), "B.xml": b4bMapper(2, "SELECT b FROM demo_t")}), "seal")
	if err != nil {
		t.Fatal(err)
	}
	makeLegacy(t, s, o.Meta.ID)
	n, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02",
		b4bDir(t, map[string]string{"A.xml": b4bMapper(1, "SELECT a2 FROM demo_t"), "B.xml": b4bMapper(2, "SELECT b FROM demo_t")}), "seal")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Compare(o.Meta.ID, n.Meta.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	if rep.SQLLegacy || len(rep.SQLChanges) != 1 || rep.SQLChanges[0].Key != "com.demo.sql.M01.q" {
		t.Fatalf("legacy baseline: legacy=%v changes=%+v, want one change on M01.q", rep.SQLLegacy, rep.SQLChanges)
	}

	// A mapper over the 2 MB blob cap has nothing to re-extract from.
	big := b4bMapper(3, "SELECT c FROM demo_t") + "<!--" + strings.Repeat("x", 3<<20) + "-->"
	o2, _ := s.CaptureFolder("DEMO-PROJ/DEMO-B45/正式版本/DEMO-G-APP_V01.1Y_B45.01", b4bDir(t, map[string]string{"C.xml": big}), "seal")
	makeLegacy(t, s, o2.Meta.ID)
	n2, _ := s.CaptureFolder("DEMO-PROJ/DEMO-B45/正式版本/DEMO-G-APP_V01.1Y_B45.02", b4bDir(t, map[string]string{"C.xml": big}), "seal")
	rep2, err := s.Compare(o2.Meta.ID, n2.Meta.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	if !rep2.SQLLegacy {
		t.Fatal("baseline with an unrecoverable mapper not flagged")
	}
}

// §4.4-10: the second version changes one mapper of 40; the parse cache
// serves the rest.
func TestRC5B4bParseCacheHits(t *testing.T) {
	s := b3Store(t)
	m := map[string]string{}
	for i := 0; i < 40; i++ {
		m[fmt.Sprintf("M%02d.xml", i)] = b4bMapper(i, fmt.Sprintf("SELECT c%d FROM demo_t", i))
	}
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", b4bDir(t, m), "seal"); err != nil {
		t.Fatal(err)
	}
	h0, m0 := s.SQLCacheStats()
	m["M07.xml"] = b4bMapper(7, "SELECT changed FROM demo_t")
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", b4bDir(t, m), "seal"); err != nil {
		t.Fatal(err)
	}
	h1, m1 := s.SQLCacheStats()
	hits, misses := h1-h0, m1-m0
	t.Logf("second capture: %d cache hits, %d misses", hits, misses)
	if hits+misses != 40 || float64(hits)/40 < 0.95 {
		t.Fatalf("cache hits %d / misses %d, want >= 95%% of 40", hits, misses)
	}
}

// §4.3(8): cache entries go with the blobs no live snapshot uses. (The
// cache is in memory: a disk cache measured slower than parsing, see
// sqlmapper.go.)
func TestRC5B4bParseCacheGC(t *testing.T) {
	s, clk := b3RetainStore(t)
	x1 := b4bMapper(1, "SELECT one FROM demo_t")
	x2 := b4bMapper(1, "SELECT two FROM demo_t")
	cached := func(x string) bool {
		sum := sha256.Sum256([]byte(x))
		return s.sqlCached(hex.EncodeToString(sum[:]))
	}
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", b4bDir(t, map[string]string{"A.xml": x1}), "seal"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", b4bDir(t, map[string]string{"A.xml": x2}), "seal"); err != nil {
		t.Fatal(err)
	}
	// 0.9.4 keeps the last two releases of a module.
	time.Sleep(2 * time.Millisecond)
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.03", b4bDir(t, map[string]string{"A.xml": x2, "B.xml": x2}), "seal"); err != nil {
		t.Fatal(err)
	}
	if !cached(x1) {
		t.Fatal("no cache entry after the first capture")
	}
	s.RunRetention()
	clk.t = clk.t.AddDate(0, 0, 8)
	s.RunRetention()
	if cached(x1) {
		t.Fatal("cache entry of a recycled snapshot's mapper kept")
	}
	if !cached(x2) {
		t.Fatal("cache entry of a live snapshot's mapper removed")
	}
}

// §4.3(2): the card text says when part of the package was not scanned.
func TestRC5B4bPartialInSummary(t *testing.T) {
	old := maxSnapInMemZipBytes
	maxSnapInMemZipBytes = 64 << 10
	t.Cleanup(func() { maxSnapInMemZipBytes = old })
	s := b3Store(t)
	s.SetMaxNested(64 << 10)
	o, _ := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", b4bDir(t, map[string]string{"A.xml": b4bMapper(1, "SELECT 1")}), "seal")
	pad := make([]byte, 128<<10) // incompressible
	_, _ = rand.New(rand.NewSource(2)).Read(pad)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "demo-app.jar"), b4Zip(t,
		b4Entry{"BOOT-INF/lib/demo-huge-1.0.jar", b4Zip(t, b4Entry{"pad.bin", pad})}), 0o644)
	n, _ := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", dir, "seal")
	rep, err := s.Compare(o.Meta.ID, n.Meta.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.SQLPartial || !strings.Contains(rep.SummaryText, "部分未扫描") {
		t.Fatalf("partial=%v summary=%q, want 部分未扫描", rep.SQLPartial, rep.SummaryText)
	}
}
