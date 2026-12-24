package pkgview

// A package built the way real ones are, and the check that the listing
// agrees with it: every entry shown, under its real name, and every file
// shown can be fetched. Whenever the field finds something the tests did
// not, the shape that caused it is added to fieldPackage first.
// See docs/真实使用清单.md.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// fieldLibs × fieldClasses is more than MaxFiles, as in a real lib folder.
const (
	fieldLibs    = 260
	fieldClasses = 200
)

func gbk(t testing.TB, s string) string {
	t.Helper()
	out, err := simplifiedchinese.GB18030.NewEncoder().String(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type packer struct {
	t   testing.TB
	buf bytes.Buffer
	zw  *zip.Writer
	// want is what a reader must see: path → content of each file. It
	// comes from the builder, not from reading the archive back.
	want map[string][]byte
}

func newPacker(t testing.TB) *packer {
	p := &packer{t: t, want: map[string][]byte{}}
	p.zw = zip.NewWriter(&p.buf)
	return p
}

// add stores data under raw bytes without a UTF-8 mark; shown is the name
// a reader must see ("" = same).
func (p *packer) add(raw, shown string, data []byte) {
	p.t.Helper()
	w, err := p.zw.CreateHeader(&zip.FileHeader{Name: raw, NonUTF8: true, Method: zip.Deflate})
	if err == nil {
		_, err = w.Write(data)
	}
	if err != nil {
		p.t.Fatal(err)
	}
	if shown == "" {
		shown = raw
	}
	if !strings.HasSuffix(shown, "/") {
		p.want[shown] = data
	}
}

// nest adds an archive and what is expected to be seen inside it.
func (p *packer) nest(raw, shown string, in *packer, opened bool) {
	p.t.Helper()
	p.add(raw, shown, in.bytes())
	if shown == "" {
		shown = raw
	}
	if opened {
		for k, v := range in.want {
			p.want[shown+ArchiveSep+k] = v
		}
	}
}

func (p *packer) bytes() []byte {
	p.t.Helper()
	if err := p.zw.Close(); err != nil {
		p.t.Fatal(err)
	}
	return p.buf.Bytes()
}

func fieldPackage(t testing.TB) *packer {
	lib := newPacker(t)
	for i := range fieldClasses {
		lib.add(fmt.Sprintf("com/demo/lib/Class%03d.class", i), "", []byte{byte(i)})
	}
	libBytes := lib.bytes()

	app := newPacker(t)
	app.add("META-INF/MANIFEST.MF", "", []byte("Manifest-Version: 1.0\r\n"))
	for i := range fieldLibs {
		// The full names of real dependencies are long.
		app.add(fmt.Sprintf("BOOT-INF/lib/demo-%03d-spring-boot-starter-with-a-rather-long-artifact-name-1.0.%d-20261224.081500-1.jar", i, i), "", libBytes)
	}
	for i := range 300 {
		app.add(fmt.Sprintf("BOOT-INF/classes/com/demo/app/Service%03d.class", i), "", []byte{1, byte(i)})
	}

	sql := newPacker(t)
	sql.add(gbk(t, "增量脚本/01_建表.sql"), "增量脚本/01_建表.sql", []byte("select 1;"))

	p := newPacker(t)
	p.add(gbk(t, "部署说明/"), "部署说明/", nil)
	p.add(gbk(t, "部署说明/升级步骤（必读）.txt"), "部署说明/升级步骤（必读）.txt", []byte("步骤"))
	p.add(gbk(t, `部署说明\誠乗.txt`), "部署说明/誠乗.txt", []byte("trail byte 0x5C"))
	p.add(gbk(t, `空目录\`), "空目录/", nil)
	p.add("a..b.txt", "", []byte("two dots"))
	p.add("v1..v2/readme.txt", "", []byte("two dots in a folder"))
	p.add(" lead and trail /x.txt", "", []byte("spaces"))
	p.add("trail.txt ", "", []byte("space at the end"))
	p.add("50%off&a=b#c+d?.txt", "", []byte("characters with a meaning in a URL"))
	p.add("mark!/x.txt", "mark%21/x.txt", []byte("looks like a nested archive"))
	p.add("empty.txt", "", nil)
	p.add("bad\xFF.txt", "bad%FF.txt", []byte("no encoding explains this name"))
	p.nest(gbk(t, "数据库脚本.zip"), "数据库脚本.zip", sql, true)
	p.nest("demo-service/demo-app.jar", "", app, true)
	return p
}

func TestFieldPackageIsListedCompletely(t *testing.T) {
	p := fieldPackage(t)
	dir := t.TempDir()
	disk := filepath.Join(dir, "p.zip")
	if err := os.WriteFile(disk, p.bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(filepath.Join(dir, "idx"), Options{TempDir: filepath.Join(dir, "tmp")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	idx, err := m.GetOrBuild(context.Background(), who("a"), "p.zip", disk, true)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Truncated || len(idx.Warnings) != 0 {
		t.Errorf("truncated %v, warnings %q", idx.Truncated, idx.Warnings)
	}

	// Walk the listing folder by folder, as a reader clicks through it.
	got := map[string]bool{}
	var walk func(string)
	walk = func(d string) {
		for _, e := range ListDir(idx, d) {
			if !e.IsDir {
				got[e.Path] = true
			}
			if e.IsDir || e.Expanded {
				walk(e.Path)
			}
		}
	}
	walk("")
	var missing, extra []string
	for k := range p.want {
		if !got[k] {
			missing = append(missing, k)
		}
	}
	for k := range got {
		if _, ok := p.want[k]; !ok {
			extra = append(extra, k)
		}
	}
	slices.Sort(missing)
	slices.Sort(extra)
	if len(missing)+len(extra) > 0 {
		t.Fatalf("少列 %d 个，多出 %d 个\n少：%q\n多：%q", len(missing), len(extra), first5(missing), first5(extra))
	}

	fetched := 0
	for k, data := range p.want {
		if (strings.HasSuffix(k, ".jar") || strings.HasSuffix(k, ".class")) && fetched%25 != 0 {
			fetched++
			continue // same shape many times over
		}
		fetched++
		rc, e, err := m.OpenEntry(context.Background(), Request{Client: who("a"), RelPath: "p.zip", DiskPath: disk, Inner: k})
		if err != nil {
			t.Errorf("%q: %v", k, err)
			continue
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || sha256.Sum256(b) != sha256.Sum256(data) || e.Name != path.Base(k) {
			t.Errorf("%q: 取出来的内容不对 (%v, %q)", k, err, e.Name)
		}
	}
}

func first5(s []string) []string { return s[:min(5, len(s))] }

// A jar in a lib folder is a closed row that can be downloaded; the same
// jar elsewhere opens.
func TestLibJarsStayClosed(t *testing.T) {
	f := newFixture(t, Options{})
	in := makeTestZip(t, map[string][]byte{"A.class": {1}})
	disk := f.write(t, "p.zip", map[string][]byte{
		"BOOT-INF/lib/a.jar": in, "WEB-INF/LIB/sub/b.JAR": in, "lib/c.zip": in, "mylib/d.jar": in, "e.jar": in,
	})
	idx := f.build(t, disk)
	for p, closed := range map[string]bool{
		"BOOT-INF/lib/a.jar": true, "WEB-INF/LIB/sub/b.JAR": true, "lib/c.zip": false, "mylib/d.jar": false, "e.jar": false,
	} {
		if e := find(idx, p); e.InLib != closed || e.Expanded == closed || e.NotExpanded || !e.IsArchive {
			t.Errorf("%s: %+v", p, *e)
		}
	}
}

// An archive with more entries than are left stays closed as a whole; the
// ones next to it are still listed and opened.
func TestNestedArchiveOverTheCountStaysClosed(t *testing.T) {
	f := newFixture(t, Options{})
	f.limits.MaxFiles = 10
	many := map[string][]byte{}
	for i := range 11 {
		many[fmt.Sprint(i)] = nil
	}
	disk := f.write(t, "p.zip", map[string][]byte{
		"a.zip": makeTestZip(t, many), "b.zip": makeTestZip(t, map[string][]byte{"x": nil}), "c.txt": nil,
	})
	idx := f.build(t, disk)
	if len(ListDir(idx, "")) != 3 {
		t.Fatalf("%+v", idx.Entries)
	}
	if e := find(idx, "a.zip"); !e.NotExpanded || !strings.Contains(e.NotExpandedReason, "11") || find(idx, "a.zip!/0") != nil {
		t.Fatalf("%+v", *e)
	}
	if e := find(idx, "b.zip"); !e.Expanded || find(idx, "b.zip!/x") == nil {
		t.Fatalf("%+v", *e)
	}
}

func TestRootLimitIsSaid(t *testing.T) {
	f := newFixture(t, Options{})
	f.limits.MaxRootFiles = 2
	disk := f.write(t, "p.zip", map[string][]byte{"a": nil, "b": nil, "c": nil})
	idx := f.build(t, disk)
	if !idx.Truncated || len(idx.Notes[""]) != 1 || !strings.Contains(idx.Notes[""][0], "1 个") || len(idx.Missing("any")) != 1 {
		t.Fatalf("%v %v", idx.Truncated, idx.Notes)
	}
}

// Past 4 GB of declared content ordinary files used to be blocked.
func TestLargeTotalDoesNotBlockFiles(t *testing.T) {
	f := newFixture(t, Options{})
	f.limits.MaxTotalUncompressed = 100
	disk := f.write(t, "p.zip", map[string][]byte{
		"a.bin": noise(80, 1), "b.bin": noise(80, 2), "in.zip": makeTestZip(t, map[string][]byte{"x": noise(200, 3)}),
	})
	idx := f.build(t, disk)
	for _, p := range []string{"a.bin", "b.bin"} {
		if e := find(idx, p); e.Blocked || e.NotExpanded {
			t.Errorf("%+v", *e)
		}
	}
	if e := find(idx, "in.zip"); !e.NotExpanded || e.Blocked {
		t.Errorf("%+v", *e)
	}
}

func TestLongChineseTextIsNotCutInsideACharacter(t *testing.T) {
	f := newFixture(t, Options{})
	// One leading byte puts the 2 MB cut inside a three-byte character.
	disk := f.write(t, "p.zip", map[string][]byte{"a.log": []byte("a" + strings.Repeat("演示日志", 200000))})
	pv, _, err := f.PreviewEntry(context.Background(), Request{Client: who("a"), RelPath: "p.zip", DiskPath: disk, Inner: "a.log"})
	if err != nil || pv.Encoding != "UTF-8" || !strings.HasPrefix(pv.Content, "a演示") || strings.ContainsRune(pv.Content, '\uFFFD') || !pv.Truncated {
		t.Fatalf("%v %s %.20q", err, pv.Encoding, pv.Content)
	}
}

// The text goes on the page and into the output of pkgcheck.
func TestReadErrorsCarryNoPath(t *testing.T) {
	f := newFixture(t, Options{})
	disk := f.write(t, "DEMO-SECRET.zip", map[string][]byte{"a": nil})
	_, err := os.Open(disk + "x")
	for _, err := range []error{err, fmt.Errorf("wrapped: %w", err), fmt.Errorf("%w: %v", ErrNotArchive, err)} {
		if s := f.Explain(err); strings.Contains(s, "SECRET") {
			t.Error(s)
		}
	}
}

func TestIndexesBefore092AreRebuilt(t *testing.T) {
	lim := DefaultLimits()
	if !(&Index{Version: 2, MaxNested: lim.MaxNested, Entries: []Entry{{}}}).outdated(lim) {
		t.Fatal("旧目录里的名字和 lib 都可能不对，要重建")
	}
}
