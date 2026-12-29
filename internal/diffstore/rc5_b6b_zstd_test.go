package diffstore

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rc5 batch 6b (design-rc5-field-fixes §13): new snapshots, reports and
// blobs are zstd; gzip files keep being read; export-legacy turns them
// back into gzip for an older exe.

var (
	b6bZstd = []byte{0x28, 0xb5, 0x2f, 0xfd}
	b6bGzip = []byte{0x1f, 0x8b}
)

func b6bHead(t *testing.T, p string) []byte {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := make([]byte, 4)
	_, _ = io.ReadFull(f, h)
	return h
}

// b6bPair captures two versions whose config file differs and compares
// them; it returns the report ID.
func b6bPair(t *testing.T, s *Store) string {
	t.Helper()
	mk := func(v string) string {
		d := t.TempDir()
		body := strings.Repeat("  <entry key=\"demo.k\" value=\"v\"/>\n", 200) + "<!-- " + v + " -->\n"
		d2 := filepath.Join(d, "demo-a", "BOOT-INF", "classes")
		if err := os.MkdirAll(d2, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d2, "demo-config.xml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return d
	}
	o, err := s.CaptureFolder("DEMO-PROJ/DEMO-B46/正式版本/DEMO-G-APP_V01.1Y_B46.01", mk("one"), "seal")
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.CaptureFolder("DEMO-PROJ/DEMO-B46/正式版本/DEMO-G-APP_V01.1Y_B46.02", mk("two"), "seal")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Compare(o.Meta.ID, n.Meta.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Modified) != 1 || len(rep.Modified[0].LineDiff) == 0 {
		t.Fatalf("report: %+v", rep.Modified)
	}
	return rep.ID
}

func b6bFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, sub := range []string{"snapshots", "reports", "blobs"} {
		_ = filepath.WalkDir(filepath.Join(dir, sub), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".gz") {
				out = append(out, p)
			}
			return nil
		})
	}
	return out
}

func TestRC5B6bNewFilesZstd(t *testing.T) {
	s := b3Store(t)
	b6bPair(t, s)
	files := b6bFiles(t, s.dir)
	if len(files) < 5 {
		t.Fatalf("expected 2 snapshots, 1 report and 2 blobs, got %v", files)
	}
	for _, p := range files {
		if !bytes.Equal(b6bHead(t, p), b6bZstd) {
			t.Errorf("%s is not zstd (head % x)", filepath.Base(p), b6bHead(t, p))
		}
	}
}

func b6bRegzip(t *testing.T, p string, raw []byte) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Files written before the upgrade are gzip and must still be read.
func TestRC5B6bOldGzipStillRead(t *testing.T) {
	s := b3Store(t)
	repID := b6bPair(t, s)
	for _, m := range s.ListSnapshotsAll("", true) {
		snap, err := s.LoadSnapshot(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(snap)
		b6bRegzip(t, s.snapshotPath(m.ID), raw)
		for _, f := range snap.Files {
			if f.HasBlob {
				b, err := s.ReadBlob(f.SHA256)
				if err != nil {
					t.Fatal(err)
				}
				b6bRegzip(t, s.blobPath(f.SHA256), b)
			}
		}
	}
	rep, err := s.LoadReport(repID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rep)
	b6bRegzip(t, s.reportPath(repID), raw)
	if _, err := s.LoadReport(repID); err != nil {
		t.Fatalf("gzip report: %v", err)
	}
	ms := s.ListSnapshotsAll("", true)
	if _, err := s.Compare(ms[1].ID, ms[0].ID, "manual"); err != nil {
		t.Fatalf("compare over gzip snapshots and blobs: %v", err)
	}
}

// §13: export-legacy leaves only gzip files for the old exe.
func TestRC5B6bExportLegacyBackToGzip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "diff")
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	b6bPair(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	res, err := ExportLegacy(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := b6bFiles(t, dir)
	if res.Converted != len(files) {
		t.Errorf("converted %d of %d files", res.Converted, len(files))
	}
	for _, p := range files {
		if !bytes.Equal(b6bHead(t, p)[:2], b6bGzip) {
			t.Fatalf("%s still not gzip after export-legacy", filepath.Base(p))
		}
		f, _ := os.Open(p)
		gr, err := gzip.NewReader(f)
		if err == nil {
			_, err = io.ReadAll(gr)
		}
		f.Close()
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(p), err)
		}
	}
}

// Windows CI fixture (rollback, §13): with VR_ZSTD_FIXTURE_DIR set,
// leave a diff directory written by this build and exported for the
// previous one; quality/rc5-b6-oldread_test.go.txt then reads it with
// the main branch's code.
func TestRC5B6bRollbackFixture(t *testing.T) {
	dir := os.Getenv("VR_ZSTD_FIXTURE_DIR")
	if dir == "" {
		t.Skip("VR_ZSTD_FIXTURE_DIR not set")
	}
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	b6bPair(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	res, err := ExportLegacy(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 回退.bat keeps vr.db aside under another name.
	if err := os.Rename(dbPathFor(dir), dbPathFor(dir)+".rc5-kept"); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture in %s: %d snapshots exported, %d files converted to gzip", dir, res.Snapshots, res.Converted)
}
