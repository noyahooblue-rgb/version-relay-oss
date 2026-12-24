// Package textenc reads text whose encoding is not declared: file names
// in zip archives and the content of text files. Archives made on Chinese
// Windows usually store names in GBK without saying so.
package textenc

import (
	"archive/zip"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// NameStats counts the names of one archive that were not plain UTF-8.
type NameStats struct {
	GBK int // read as GBK
	Bad int // held bytes no encoding explains, shown as %XX
}

const flagUTF8 = 0x800

// ZipNames returns the readable name of every entry, in the order of
// files, with "/" as separator. The same archive always gives the same
// names, so a name shown to a reader finds its entry again.
//
// A name marked as UTF-8 is taken as it is, then the Unicode name some
// tools add next to the raw one (Info-ZIP field 0x7075). Of the rest, a
// name that is UTF-8 with Chinese characters in it is UTF-8, whatever
// lies next to it: GBK text almost never happens to look like that. A
// name with invalid bytes is GBK. Short names can be valid in both; they
// go with the others of the archive.
func ZipNames(files []*zip.File) ([]string, NameStats) {
	names := make([]string, len(files))
	var st NameStats
	var short, broken []int
	gbk, wide := false, false
	for i, f := range files {
		raw := f.Name
		names[i] = raw
		if isASCII(raw) || f.Flags&flagUTF8 != 0 && utf8.ValidString(raw) {
			continue
		}
		if u, ok := unicodeName(f); ok {
			names[i] = u
			continue
		}
		switch valid := utf8.ValidString(raw); {
		case valid && !narrow(raw):
			wide = true
		case valid:
			short = append(short, i)
		default:
			out, bad := decodeGB(raw)
			if bad {
				broken = append(broken, i)
				continue
			}
			names[i] = out
			st.GBK++
			gbk = true
		}
	}
	for _, i := range broken {
		st.Bad++
		if wide && !gbk {
			names[i] = escapeInvalid(names[i])
			continue
		}
		names[i], _ = decodeGB(names[i])
		st.GBK++
	}
	if !gbk && !wide {
		for _, i := range short {
			gbk = gbk || !latin(names[i])
		}
	}
	if gbk {
		for _, i := range short {
			if out, bad := decodeGB(names[i]); !bad {
				names[i] = out
				st.GBK++
			}
		}
	}
	// Only now: the second byte of a GBK character can be a backslash.
	for i := range names {
		names[i] = strings.ReplaceAll(names[i], `\`, "/")
	}
	return names, st
}

// latin: single accented letters or signs between ASCII, as in café or
// 10×20. GBK text of this form would be a lone, rare character.
func latin(s string) bool {
	last := false
	for _, r := range s {
		if r >= 0x100 || last && r >= utf8.RuneSelf {
			return false
		}
		last = r >= utf8.RuneSelf
	}
	return true
}

// escapeInvalid writes the bytes that are not UTF-8 as %XX.
func escapeInvalid(s string) string {
	var b strings.Builder
	for s != "" {
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&b, "%%%02X", s[0])
		} else {
			b.WriteString(s[:n])
		}
		s = s[n:]
	}
	return b.String()
}

// IsDir reports whether the entry with this readable name is a folder.
func IsDir(f *zip.File, name string) bool {
	return strings.HasSuffix(name, "/") || f.FileInfo().IsDir()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func narrow(s string) bool {
	for _, r := range s {
		if r >= 0x800 {
			return false
		}
	}
	return true
}

func unicodeName(f *zip.File) (string, bool) {
	for x := f.Extra; len(x) >= 4; {
		id, n := binary.LittleEndian.Uint16(x), int(binary.LittleEndian.Uint16(x[2:]))
		if len(x) < 4+n {
			break
		}
		d := x[4 : 4+n]
		if id == 0x7075 && n > 5 && d[0] == 1 &&
			binary.LittleEndian.Uint32(d[1:]) == crc32.ChecksumIEEE([]byte(f.Name)) && utf8.Valid(d[5:]) {
			return string(d[5:]), true
		}
		x = x[4+n:]
	}
	return "", false
}

// decodeGB reads GB18030, the superset of GBK. Bytes that are no
// character come out as %XX.
func decodeGB(s string) (string, bool) {
	dec := simplifiedchinese.GB18030.NewDecoder()
	if out, err := dec.String(s); err == nil && !strings.ContainsRune(out, utf8.RuneError) {
		return out, false
	}
	var b strings.Builder
	bad := false
	for s != "" {
		n := 1
		if s[0] >= utf8.RuneSelf {
			n = 0
			for _, try := range []int{2, 4} {
				if len(s) < try {
					break
				}
				if out, err := dec.String(s[:try]); err == nil && utf8.RuneCountInString(out) == 1 && out != "\uFFFD" {
					b.WriteString(out)
					n = try
					break
				}
			}
			if n == 0 {
				fmt.Fprintf(&b, "%%%02X", s[0])
				bad = true
				n = 1
			}
		} else {
			b.WriteByte(s[0])
		}
		s = s[n:]
	}
	return b.String(), bad
}

// Mangled is the form in which versions before 0.9.2 stored a GBK name:
// the raw bytes, with every byte that is not UTF-8 replaced by U+FFFD.
func Mangled(name string) string {
	raw, err := simplifiedchinese.GB18030.NewEncoder().String(name)
	if err != nil {
		return name
	}
	raw = strings.ReplaceAll(raw, `\`, "/")
	var b strings.Builder
	for _, r := range raw { // one U+FFFD for each invalid byte
		b.WriteRune(r)
	}
	return b.String()
}
