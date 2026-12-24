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
// names, and names with different bytes stay different, so a name shown
// to a reader finds its entry again.
//
// A name marked as UTF-8 is taken as it is, then the Unicode name some
// tools add next to the raw one (Info-ZIP field 0x7075). The rest is
// judged together, because one archive is written by one tool and a
// single short name can be valid in both encodings.
func ZipNames(files []*zip.File) ([]string, NameStats) {
	names := make([]string, len(files))
	var open []int
	gbk, wide := false, false
	for i, f := range files {
		switch raw := f.Name; {
		case isASCII(raw), f.Flags&flagUTF8 != 0 && utf8.ValidString(raw):
			names[i] = raw
		default:
			if u, ok := unicodeName(f); ok {
				names[i] = u
				continue
			}
			open = append(open, i)
			if !utf8.ValidString(raw) {
				gbk = true
			} else if !narrow(raw) {
				wide = true
			}
		}
	}
	var st NameStats
	// Valid UTF-8, but only two-byte characters: Greek or Cyrillic
	// letters that make up Chinese characters when read as GBK.
	if !gbk && !wide && len(open) > 0 {
		gbk = true
		for _, i := range open {
			if _, bad := decodeGB(files[i].Name); bad {
				gbk = false
			}
		}
	}
	for _, i := range open {
		names[i] = files[i].Name
		if gbk {
			var bad bool
			names[i], bad = decodeGB(files[i].Name)
			st.GBK++
			if bad {
				st.Bad++
			}
		}
	}
	// Only now: the second byte of a GBK character can be a backslash.
	for i := range names {
		names[i] = strings.ReplaceAll(names[i], `\`, "/")
	}
	return names, st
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
