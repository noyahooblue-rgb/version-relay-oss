package diffstore

import (
	"archive/zip"
	"bytes"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rc5 §11.3: a third-party jar is recorded as a whole sha256 plus its
// central directory (entry name, size, CRC-32). Its entries are never
// decompressed; own-range jars are still expanded as before.

// b7cJar builds a jar. Entries named in raw are written with a valid
// central directory (name, size, CRC) but garbage deflate data, so any
// code path that decompresses them fails.
func b7cJar(t *testing.T, files map[string]string, raw map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	for name, claimed := range raw {
		hdr := &zip.FileHeader{
			Name:               name,
			Method:             zip.Deflate,
			CRC32:              crc32.ChecksumIEEE([]byte(claimed)),
			UncompressedSize64: uint64(len(claimed)),
			CompressedSize64:   7,
		}
		w, err := zw.CreateRaw(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// b7cFatJar wraps jars into BOOT-INF/lib of a fat jar (stored, like
// Spring Boot does) plus one own class.
func b7cFatJar(t *testing.T, libs map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("BOOT-INF/classes/demo/App.class")
	_, _ = w.Write([]byte("DEMO-OWN-CLASS"))
	for name, data := range libs {
		hdr := &zip.FileHeader{Name: "BOOT-INF/lib/" + name, Method: zip.Store}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func b7cCapture(t *testing.T, st *Store, ver string, fat []byte) *Snapshot {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "demo-app.jar"), fat, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := st.CaptureFolder("DEMO-PROJ/DEMO-BATCH/功能版本/"+ver, dir, "seal")
	if err != nil {
		t.Fatalf("capture %s: %v", ver, err)
	}
	return snap
}

func b7cOpen(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.cfg.OwnJarPrefixes = []string{"demo-"}
	return st
}

func b7cFind(snap *Snapshot, suffix string) (FileRecord, bool) {
	for _, f := range snap.Files {
		if strings.HasSuffix(f.Path, suffix) {
			return f, true
		}
	}
	return FileRecord{}, false
}

func TestRC5B7cThirdPartyJarCentralDirectoryOnly(t *testing.T) {
	st := b7cOpen(t)
	third := b7cJar(t, map[string]string{"META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n"},
		map[string]string{"org/thirdparty/Tool.class": "DEMO-THIRD-PARTY-BYTES"})
	own := b7cJar(t, map[string]string{"demo/util/Text.class": "DEMO-OWN-UTIL", "mapper/a.properties": "k=v\n"}, nil)
	snap := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B1.01", b7cFatJar(t, map[string][]byte{
		"thirdparty-tool-1.0.jar": third,
		"demo-util-1.0.jar":       own,
	}))

	jar, ok := b7cFind(snap, "!/BOOT-INF/lib/thirdparty-tool-1.0.jar")
	if !ok || !jar.IsThirdPartyJar || len(jar.SHA256) != 64 {
		t.Fatalf("third-party jar must keep its whole sha256: %+v ok=%v", jar, ok)
	}
	// The entry whose data cannot be decompressed is still recorded:
	// the central directory alone is read.
	cls, ok := b7cFind(snap, "thirdparty-tool-1.0.jar!/org/thirdparty/Tool.class")
	if !ok {
		t.Fatalf("third-party entry missing (was it decompressed?): %+v", snap.Files)
	}
	wantCRC := crc32.ChecksumIEEE([]byte("DEMO-THIRD-PARTY-BYTES"))
	if !cls.CDOnly || cls.CRC32 != wantCRC || cls.Size != uint64(len("DEMO-THIRD-PARTY-BYTES")) || cls.HasBlob {
		t.Fatalf("third-party entry must be a central-directory record: %+v", cls)
	}
	if !strings.HasPrefix(cls.SHA256, "crc32:") {
		t.Fatalf("central-directory record needs a crc32 token, got %q", cls.SHA256)
	}
	mf, _ := b7cFind(snap, "thirdparty-tool-1.0.jar!/META-INF/MANIFEST.MF")
	if !mf.CDOnly || mf.HasBlob {
		t.Fatalf("third-party text entry must not be extracted: %+v", mf)
	}

	// Own-prefix jar: still expanded and hashed.
	oc, ok := b7cFind(snap, "demo-util-1.0.jar!/demo/util/Text.class")
	if !ok || oc.CDOnly || len(oc.SHA256) != 64 || !oc.IsOwnClass || !oc.HasBlob {
		t.Fatalf("own jar class must still be expanded: %+v ok=%v", oc, ok)
	}
	op, _ := b7cFind(snap, "demo-util-1.0.jar!/mapper/a.properties")
	if op.CDOnly || !op.HasBlob {
		t.Fatalf("own jar text must still be stored: %+v", op)
	}
	bc, _ := b7cFind(snap, "demo-app.jar!/BOOT-INF/classes/demo/App.class")
	if bc.CDOnly || !bc.HasBlob {
		t.Fatalf("boot classes must still be expanded: %+v", bc)
	}
}

func TestRC5B7cThirdPartyEntryChangeDetectedByCRC(t *testing.T) {
	st := b7cOpen(t)
	v1 := b7cJar(t, map[string]string{"org/thirdparty/Tool.class": "DEMO-V1", "org/thirdparty/Same.class": "DEMO-SAME"}, nil)
	v2 := b7cJar(t, map[string]string{"org/thirdparty/Tool.class": "DEMO-V2", "org/thirdparty/Same.class": "DEMO-SAME"}, nil)
	a := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B2.01", b7cFatJar(t, map[string][]byte{"thirdparty-tool-1.0.jar": v1}))
	b := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B2.02", b7cFatJar(t, map[string][]byte{"thirdparty-tool-1.0.jar": v2}))
	rep, err := st.Compare(a.Meta.ID, b.Meta.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	var mod []string
	for _, f := range rep.Modified {
		mod = append(mod, f.Path)
	}
	joined := strings.Join(mod, "\n")
	if !strings.Contains(joined, "thirdparty-tool-1.0.jar!/org/thirdparty/Tool.class") {
		t.Fatalf("changed third-party entry not reported: %v", mod)
	}
	if strings.Contains(joined, "Same.class") {
		t.Fatalf("unchanged third-party entry reported as modified: %v", mod)
	}
	if len(rep.ThirdPartyJars) != 1 || rep.ThirdPartyJars[0].ChangeType != "modified" {
		t.Fatalf("jar-level row must say modified: %+v", rep.ThirdPartyJars)
	}
}

// A snapshot taken before §11.3 has full sha256 for third-party entries;
// comparing it with a central-directory snapshot must not flood the
// report with "modified" entries of an unchanged jar.
func TestRC5B7cMixedFormatsUnchangedJarIsQuiet(t *testing.T) {
	st := b7cOpen(t)
	lib := b7cJar(t, map[string]string{"org/thirdparty/Tool.class": "DEMO-V1"}, nil)
	fat := b7cFatJar(t, map[string][]byte{"thirdparty-tool-1.0.jar": lib})
	a := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B3.01", fat)
	b := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B3.02", fat)

	old, err := st.LoadSnapshot(a.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := st.LoadSnapshot(b.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := b7cFind(newer, "thirdparty-tool-1.0.jar!/org/thirdparty/Tool.class"); !ok || !f.CDOnly {
		t.Fatalf("new side must hold a central-directory record: %+v", f)
	}
	// Turn the old side into a pre-§11.3 record.
	for i, f := range old.Files {
		if f.CDOnly {
			old.Files[i].CDOnly = false
			old.Files[i].CRC32 = 0
			old.Files[i].SHA256 = strings.Repeat("a", 64)
		}
	}
	rep := st.compareSnapshots(old, newer, "manual")
	if len(rep.Modified) != 0 || len(rep.Added) != 0 || len(rep.Deleted) != 0 {
		t.Fatalf("unchanged jar across formats must be quiet: mod=%+v add=%+v del=%+v", rep.Modified, rep.Added, rep.Deleted)
	}
}

// P2-4: mixed-format compare of an unchanged third-party jar must not
// report legacy nested archive entries as deleted.
func TestRC5B7cMixedFormatsUnchangedJarNestedArchiveQuiet(t *testing.T) {
	st := b7cOpen(t)
	lib := b7cJar(t, map[string]string{"org/thirdparty/Tool.class": "DEMO-V1"}, nil)
	fat := b7cFatJar(t, map[string][]byte{"thirdparty-tool-1.0.jar": lib})
	a := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B4.01", fat)
	b := b7cCapture(t, st, "DEMO-G-APP_V01.1Y_B4.02", fat)
	old, err := st.LoadSnapshot(a.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := st.LoadSnapshot(b.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-§11.3 snapshot that also expanded a nested archive inside the third-party jar.
	for i, f := range old.Files {
		if f.CDOnly {
			old.Files[i].CDOnly = false
			old.Files[i].CRC32 = 0
			old.Files[i].SHA256 = strings.Repeat("a", 64)
		}
	}
	old.Files = append(old.Files, FileRecord{
		Path:   "demo-app.jar!/BOOT-INF/lib/thirdparty-tool-1.0.jar!/nested.zip!/inner.txt",
		Size:   12,
		SHA256: strings.Repeat("b", 64),
	})
	rep := st.compareSnapshots(old, newer, "manual")
	if len(rep.Deleted) != 0 || len(rep.Modified) != 0 || len(rep.Added) != 0 {
		t.Fatalf("unchanged third-party jar across formats must not report legacy nested entries as deleted: del=%+v mod=%+v add=%+v", rep.Deleted, rep.Modified, rep.Added)
	}
}
