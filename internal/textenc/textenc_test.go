package textenc

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func gb(t *testing.T, s string) string {
	t.Helper()
	out, err := simplifiedchinese.GB18030.NewEncoder().String(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// zipOf writes entries the way tools without a UTF-8 mark do.
func zipOf(t *testing.T, hs ...*zip.FileHeader) []*zip.File {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, h := range hs {
		if _, err := zw.CreateHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return zr.File
}

func raw(names ...string) (hs []*zip.FileHeader) {
	for _, n := range names {
		hs = append(hs, &zip.FileHeader{Name: n, NonUTF8: true})
	}
	return hs
}

func check(t *testing.T, files []*zip.File, want ...string) NameStats {
	t.Helper()
	got, st := ZipNames(files)
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	return st
}

func TestZipNames(t *testing.T) {
	// GBK without a mark. The second byte of 誠 and 乗 is a backslash.
	st := check(t, zipOf(t, raw("a.txt", gb(t, "部署说明/升级步骤.txt"), gb(t, "誠乗.txt"), gb(t, `目录\文件.txt`))...),
		"a.txt", "部署说明/升级步骤.txt", "誠乗.txt", "目录/文件.txt")
	if st != (NameStats{GBK: 3}) {
		t.Fatalf("%+v", st)
	}
	// UTF-8 without a mark (Linux zip), and with one.
	check(t, zipOf(t, raw("说明.txt", `目录\é.txt`)...), "说明.txt", "目录/é.txt")
	check(t, zipOf(t, &zip.FileHeader{Name: "说明.txt"}), "说明.txt")
	// One name that is valid in both: 一 is D2 BB.
	check(t, zipOf(t, raw(gb(t, "一.txt"))...), "一.txt")
	// One damaged name does not change the others, nor do single signs.
	st = check(t, zipOf(t, raw("部署说明.txt", "bad\xFF.txt", "é.txt")...), "部署说明.txt", "bad%FF.txt", "é.txt")
	if st.Bad != 1 {
		t.Fatalf("%+v", st)
	}
	check(t, zipOf(t, raw("部署说明.txt", gb(t, "升级步骤.txt"))...), "部署说明.txt", "升级步骤.txt")
	check(t, zipOf(t, raw("10×20.png", "café.txt", "±5°.txt")...), "10×20.png", "café.txt", "±5°.txt")
	// A marked name next to an unmarked GBK one.
	check(t, zipOf(t, append(raw(gb(t, "甲.txt")), &zip.FileHeader{Name: "乙.txt"})...), "甲.txt", "乙.txt")
	// Four-byte GB18030, and bytes that are nothing at all.
	st = check(t, zipOf(t, raw(gb(t, "㐂甲.txt"), "x\xFFy"+gb(t, "甲"), "x\xFE y")...), "㐂甲.txt", "x%FFy甲", "x%FE y")
	if st.Bad != 2 {
		t.Fatalf("%+v", st)
	}
}

func TestUnicodeNameField(t *testing.T) {
	name := gb(t, "甲.txt")
	field := func(crc uint32) []byte {
		u := "乙.txt"
		x := binary.LittleEndian.AppendUint16(nil, 0x7075)
		x = binary.LittleEndian.AppendUint16(x, uint16(5+len(u)))
		x = binary.LittleEndian.AppendUint32(append(x, 1), crc)
		return append(x, u...)
	}
	ok := &zip.FileHeader{Name: name, NonUTF8: true, Extra: field(crc32.ChecksumIEEE([]byte(name)))}
	stale := &zip.FileHeader{Name: name, NonUTF8: true, Extra: field(1)}
	check(t, zipOf(t, ok, stale), "乙.txt", "甲.txt")
}

func TestDecode(t *testing.T) {
	long := strings.Repeat("演示中文内容，", 200)
	for n := 0; n < 4; n++ {
		if got, enc := Decode([]byte(long)[:len(long)-n], true); enc != "UTF-8" || !strings.HasPrefix(long, got) {
			t.Fatalf("cut %d: %s", n, enc)
		}
	}
	g := []byte(gb(t, long))
	for n := 0; n < 2; n++ {
		if got, enc := Decode(g[:len(g)-n], true); enc != "GBK" || !strings.HasPrefix(long, got) || !utf8.ValidString(got) {
			t.Fatalf("GBK cut %d: %s", n, enc)
		}
	}
	for _, c := range []struct{ raw, want, enc string }{
		{"\xEF\xBB\xBF中", "中", "UTF-8"},
		{"\xFF\xFE\x2D\x4E", "中", "UTF-16"},
		{"\xFE\xFF\x4E\x2D", "中", "UTF-16"},
		{long + "\xFF", long + "\uFFFD", "UTF-8"}, // one damaged byte
		{gb(t, "说明"), "说明", "GBK"},
		{"", "", "UTF-8"},
	} {
		if got, enc := Decode([]byte(c.raw), false); got != c.want || enc != c.enc {
			t.Errorf("%.20q: %.20q %s", c.raw, got, enc)
		}
	}
}

func TestMangled(t *testing.T) {
	if got := Mangled("a/甲誠.txt"); got != "a/\uFFFD\uFFFD\uFFFD/.txt" {
		t.Fatalf("%q", got)
	}
}
