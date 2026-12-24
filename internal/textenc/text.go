package textenc

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// Decode returns raw as UTF-8 text and the name of its encoding. cut says
// that raw is only the beginning of a file and may end inside a character;
// that last piece is left out.
func Decode(raw []byte, cut bool) (string, string) {
	switch {
	case bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}):
		raw = raw[3:]
	case bytes.HasPrefix(raw, []byte{0xFF, 0xFE}):
		return decode16(raw[2:], binary.LittleEndian), "UTF-16"
	case bytes.HasPrefix(raw, []byte{0xFE, 0xFF}):
		return decode16(raw[2:], binary.BigEndian), "UTF-16"
	}
	if cut {
		for n := 1; n < utf8.UTFMax && n <= len(raw); n++ {
			if b := raw[len(raw)-n]; utf8.RuneStart(b) {
				if b >= utf8.RuneSelf && !utf8.FullRune(raw[len(raw)-n:]) && mostlyUTF8(raw[:len(raw)-n]) {
					raw = raw[:len(raw)-n]
				}
				break
			}
		}
	}
	if mostlyUTF8(raw) {
		return strings.ToValidUTF8(string(raw), "\uFFFD"), "UTF-8"
	}
	out, err := simplifiedchinese.GB18030.NewDecoder().Bytes(raw)
	if err != nil {
		return strings.ToValidUTF8(string(raw), "\uFFFD"), "UTF-8"
	}
	text := string(out)
	if cut {
		text = strings.TrimSuffix(text, "\uFFFD")
	}
	return text, "GBK"
}

// mostlyUTF8: a few damaged bytes do not turn a UTF-8 file into GBK.
func mostlyUTF8(raw []byte) bool {
	if utf8.Valid(raw) {
		return true
	}
	good, bad := 0, 0
	for len(raw) > 0 {
		r, n := utf8.DecodeRune(raw)
		if r == utf8.RuneError && n == 1 {
			bad++
		} else if n > 2 {
			good++
		}
		raw = raw[n:]
	}
	return good > 20*bad
}

func decode16(raw []byte, order binary.ByteOrder) string {
	u := make([]uint16, len(raw)/2)
	for i := range u {
		u[i] = order.Uint16(raw[2*i:])
	}
	if n := len(u); n > 0 && u[n-1] >= 0xD800 && u[n-1] < 0xDC00 {
		u = u[:n-1] // half of a pair
	}
	return string(utf16.Decode(u))
}
