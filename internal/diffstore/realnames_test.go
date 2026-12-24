package diffstore

import (
	"archive/zip"
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// gbkZip stores names in GBK without a UTF-8 mark, as Windows tools do.
func gbkZip(t *testing.T, kv ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i := 0; i < len(kv); i += 2 {
		name, err := simplifiedchinese.GB18030.NewEncoder().String(kv[i])
		if err != nil {
			t.Fatal(err)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, NonUTF8: true, Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(kv[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func capture(t *testing.T, st *Store, rel string, files map[string][]byte) *Snapshot {
	t.Helper()
	dir := t.TempDir()
	for n, b := range files {
		p := filepath.Join(dir, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := st.CaptureFolder(rel, dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func record(s *Snapshot, p string) *FileRecord {
	for i := range s.Files {
		if s.Files[i].Path == p {
			return &s.Files[i]
		}
	}
	return nil
}

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	return st
}

const (
	relA = "DEMO-PROJ/DEMO-BATCH1/正式版本/DEMO-G-APP_V01.1Y_B44"
	relB = "DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B45"
)

func TestSnapshotKeepsEveryEntryUnderItsRealName(t *testing.T) {
	st := openTest(t)
	bomb := string(make([]byte, 8<<20))
	a := capture(t, st, relA, map[string][]byte{"包.zip": gbkZip(t,
		"脚本/建表.sql", "select 1;", "a..b.txt", "x", `目录\誠.txt`, "y", "zero.bin", bomb, "../out.txt", "z")})
	for _, p := range []string{"包.zip!/脚本/建表.sql", "包.zip!/a..b.txt", "包.zip!/目录/誠.txt", "包.zip!/zero.bin"} {
		if record(a, p) == nil {
			t.Errorf("快照里没有 %q", p)
		}
	}
	if len(a.Files) != 5 {
		t.Errorf("%d 条", len(a.Files))
	}
	b := capture(t, st, relB, map[string][]byte{"包.zip": gbkZip(t,
		"脚本/建表.sql", "select 2;", "a..b.txt", "x", `目录\誠.txt`, "y", "zero.bin", bomb)})
	rep, err := st.Compare(a.Meta.ID, b.Meta.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added)+len(rep.Deleted) != 0 || len(rep.Modified) != 2 {
		t.Fatalf("新增 %+v\n删除 %+v\n修改 %+v", rep.Added, rep.Deleted, rep.Modified)
	}
}

// The snapshot of the version before the upgrade has garbled names.
func TestGarbledNamesOfOldSnapshotsMatch(t *testing.T) {
	files := func(sql string) map[string][]byte {
		return map[string][]byte{"包.zip": gbkZip(t, "脚本/建表.sql", sql, "说明甲.txt", "same", "说明乙.txt", "same too",
			"配置/app.yml", sql, "配置/其他.yml", "same three")}
	}
	st := openTest(t)
	old, cur := capture(t, st, relA, files("select 1;")), capture(t, st, relB, files("select 2;"))
	garble := func(name string) string {
		raw, _ := simplifiedchinese.GB18030.NewEncoder().String(name)
		return string([]rune(raw)) // what encoding/json makes of it
	}
	for i, f := range old.Files {
		if in, ok := bytes.CutPrefix([]byte(f.Path), []byte("包.zip!/")); ok {
			old.Files[i].Path = "包.zip!/" + garble(string(in))
		}
	}
	if record(old, "包.zip!/脚本/建表.sql") != nil {
		t.Fatal("夹具没有变成旧样子")
	}
	for _, pair := range [][2]*Snapshot{{old, cur}, {cur, old}} {
		rep := st.compareSnapshots(pair[0], pair[1], "manual")
		var changed []string
		for _, m := range rep.Modified {
			changed = append(changed, m.Path)
		}
		// 配置/其他.yml proves the folder of app.yml. Nothing proves the
		// name of the changed 脚本/建表.sql.
		if !slices.Equal(changed, []string{"包.zip", "包.zip!/配置/app.yml"}) || len(rep.Added) != 1 || len(rep.Deleted) != 1 {
			t.Errorf("新增 %+v\n删除 %+v\n修改 %q", rep.Added, rep.Deleted, changed)
		}
	}

	// Two unrelated files whose names garble alike are not one change.
	x := capture(t, st, relA, map[string][]byte{"p.zip": gbkZip(t, "补丁.sql", "select 1;")})
	x.Files[slices.IndexFunc(x.Files, func(f FileRecord) bool { return f.Path == "p.zip!/补丁.sql" })].Path = "p.zip!/" + garble("补丁.sql")
	rep := st.compareSnapshots(x, capture(t, st, relB, map[string][]byte{"p.zip": gbkZip(t, "备份.sql", "drop;")}), "manual")
	if len(rep.Added) != 1 || len(rep.Deleted) != 1 || len(rep.Modified) != 1 {
		t.Errorf("新增 %+v 删除 %+v 修改 %+v", rep.Added, rep.Deleted, rep.Modified)
	}
}

// Same size, other content: a change, also for files that are only
// hashed because they compress so well.
func TestBaselineSeesChangeInHighlyCompressedFile(t *testing.T) {
	a, b := make([]byte, 8<<20), make([]byte, 8<<20)
	b[7] = 1
	st := openTest(t)
	base, err := st.CaptureBaselineZip(relA, gbkZip(t, "zero.bin", string(a)))
	if err != nil {
		t.Fatal(err)
	}
	if rep := st.compareSnapshots(base, capture(t, st, relB, map[string][]byte{"zero.bin": b}), "manual"); len(rep.Modified) != 1 {
		t.Errorf("%+v", rep.Modified)
	}
	if rep := st.compareSnapshots(base, capture(t, st, relB, map[string][]byte{"zero.bin": a}), "manual"); len(rep.Modified)+len(rep.Added)+len(rep.Deleted) != 0 {
		t.Errorf("%+v", rep)
	}
}

// The bytes read only for checksums are limited per package, not per file.
func TestBaselineHashingHasOneLimitPerPackage(t *testing.T) {
	defer func(n uint64) { maxBaselineHash = n }(maxBaselineHash)
	maxBaselineHash = 10 << 20
	zero := string(make([]byte, 8<<20))
	base, err := openTest(t).CaptureBaselineZip(relA, gbkZip(t, "a.bin", zero, "b.bin", zero))
	if err != nil || len(base.Files) != 2 {
		t.Fatalf("%v %+v", err, base)
	}
	if base.Files[0].CDOnly || !base.Files[1].CDOnly {
		t.Errorf("%+v", base.Files)
	}
}

// A baseline package keeps files over the memory limit, opened the same
// way as in a version folder.
func TestBaselineKeepsLargeFiles(t *testing.T) {
	defer func(n int) { maxSnapInMemZipBytes = n }(maxSnapInMemZipBytes)
	maxSnapInMemZipBytes = 1000
	noise := make([]byte, 3000)
	rand.New(rand.NewSource(1)).Read(noise)
	inner := gbkZip(t, "说明.txt", "甲", "big.bin", string(noise))
	st := openTest(t)
	folder := capture(t, st, relB, map[string][]byte{"app.jar": inner, "big.bin": noise})
	base, err := st.CaptureBaselineZip(relA, gbkZip(t, "app.jar", string(inner), "big.bin", string(noise)))
	if err != nil {
		t.Fatal(err)
	}
	rep := st.compareSnapshots(base, folder, "manual")
	if len(rep.Added)+len(rep.Deleted)+len(rep.Modified) != 0 || len(base.Files) != 4 {
		t.Fatalf("%d 条，新增 %+v 删除 %+v 修改 %+v", len(base.Files), rep.Added, rep.Deleted, rep.Modified)
	}
	if left, _ := filepath.Glob(filepath.Join(st.dir, "*.tmp")); len(left) != 0 {
		t.Fatal("临时文件没删")
	}
}
