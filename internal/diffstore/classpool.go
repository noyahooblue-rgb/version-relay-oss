// Package diffstore implements VersionRelay 0.9 Batch 3:
// N9-05 (content-addressed snapshots, version chains, retention, file-level diff),
// N9-06 (pure-Go SQL change list from .sql, mapper XML, and .class constant pools),
// and N9-07 (version card diff summaries).
package diffstore

import (
	"encoding/binary"
	"errors"
	"strings"
)

var errNotClassFile = errors.New("not a valid JVM class file")

// ParseClassSQLStrings parses a JVM .class file's constant pool directly in Go
// (without requiring a JDK) and returns SQL-like string literals and annotation
// UTF-8 constants in deterministic order (deduplicated).
func ParseClassSQLStrings(data []byte) ([]string, error) {
	if len(data) < 10 || data[0] != 0xCA || data[1] != 0xFE || data[2] != 0xBA || data[3] != 0xBE {
		return nil, errNotClassFile
	}
	cpCount := int(binary.BigEndian.Uint16(data[8:10]))
	if cpCount < 1 {
		return nil, errNotClassFile
	}

	utf8ByIndex := make(map[int]string)
	stringRefs := make([]int, 0)
	allUTF8Order := make([]int, 0)

	pos := 10
	for i := 1; i < cpCount; i++ {
		if pos >= len(data) {
			return nil, errNotClassFile
		}
		tag := data[pos]
		pos++
		switch tag {
		case 1: // CONSTANT_Utf8
			if pos+2 > len(data) {
				return nil, errNotClassFile
			}
			ln := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			if pos+ln > len(data) {
				return nil, errNotClassFile
			}
			s := decodeModifiedUTF8(data[pos : pos+ln])
			pos += ln
			utf8ByIndex[i] = s
			allUTF8Order = append(allUTF8Order, i)
		case 3, 4: // Integer, Float
			pos += 4
		case 5, 6: // Long, Double (occupy two constant pool slots)
			pos += 8
			i++
		case 7, 16, 19, 20: // Class, MethodType, Module, Package
			pos += 2
		case 8: // CONSTANT_String
			if pos+2 > len(data) {
				return nil, errNotClassFile
			}
			idx := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			stringRefs = append(stringRefs, idx)
		case 9, 10, 11, 12, 17, 18: // Fieldref, Methodref, InterfaceMethodref, NameAndType, Dynamic, InvokeDynamic
			pos += 4
		case 15: // MethodHandle
			pos += 3
		default:
			return nil, errNotClassFile
		}
		if pos > len(data) {
			return nil, errNotClassFile
		}
	}

	seen := make(map[string]bool)
	var out []string
	consider := func(s string) {
		s = strings.TrimSpace(s)
		if !LooksLikeSQL(s) {
			return
		}
		norm := NormalizeSQL(s)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, s)
	}

	// 1. Prefer CONSTANT_String targets first (in-code string literals).
	for _, idx := range stringRefs {
		if s, ok := utf8ByIndex[idx]; ok {
			consider(s)
		}
	}
	// 2. Also scan remaining CONSTANT_Utf8 entries (captures annotation values like @Select/@Query).
	for _, idx := range allUTF8Order {
		consider(utf8ByIndex[idx])
	}
	return out, nil
}

// decodeModifiedUTF8 decodes JVM Modified UTF-8 (handles 0xC0 0x80 null encoding).
func decodeModifiedUTF8(b []byte) string {
	// Fast path: standard UTF-8 without modified null.
	hasModNull := false
	for i := 0; i+1 < len(b); i++ {
		if b[i] == 0xC0 && b[i+1] == 0x80 {
			hasModNull = true
			break
		}
	}
	if !hasModNull {
		return string(b)
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if i+1 < len(b) && b[i] == 0xC0 && b[i+1] == 0x80 {
			out = append(out, 0)
			i++
		} else {
			out = append(out, b[i])
		}
	}
	return string(out)
}
