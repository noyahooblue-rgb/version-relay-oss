// Package zipseg finds the member contents inside a zip-based package
// (jar, war, zip) without reading them: the central directory names
// every member's CRC-32 and sizes. Two builds of the same package
// differ in time stamps and a few classes, so nearly every member of a
// new build already lies, byte for byte, inside the previous one.
//
// The key is only a hint for finding equal bytes. Whoever uses it must
// verify the assembled result with a strong hash.
//
// web/src/lib/transfer/zip.ts is the browser's side of the same
// parsing.
package zipseg

import (
	"encoding/binary"
	"errors"
	"io"
)

// Key identifies a member's compressed content.
type Key struct{ CRC, CSize, USize uint32 }

// Member is one compressed member inside a file.
type Member struct {
	Key
	Header int64 // offset of its local file header
}

const (
	// MinSize: smaller members are cheaper to send than to refer to.
	MinSize    = 128
	maxDepth   = 3
	maxMembers = 400_000
	maxCD      = 64 << 20
)

// ErrNotZip: the data has no usable central directory.
var ErrNotZip = errors.New("不是可识别的 zip 包")

// List returns the members of the zip in r. A member that is itself a
// zip stored without compression (Spring Boot jars) is replaced by its
// own members.
func List(r io.ReaderAt, size int64) ([]Member, error) {
	var out []Member
	err := list(r, 0, size, 0, &out)
	return out, err
}

func list(r io.ReaderAt, base, size int64, depth int, out *[]Member) error {
	cd, n, err := directory(r, base, size)
	if err != nil {
		return err
	}
	le := binary.LittleEndian
	for p := 0; n > 0; n-- {
		if p+46 > len(cd) || le.Uint32(cd[p:]) != 0x02014b50 {
			return ErrNotZip
		}
		method := le.Uint16(cd[p+10:])
		k := Key{CRC: le.Uint32(cd[p+16:]), CSize: le.Uint32(cd[p+20:]), USize: le.Uint32(cd[p+24:])}
		hdr := int64(le.Uint32(cd[p+42:]))
		p += 46 + int(le.Uint16(cd[p+28:])) + int(le.Uint16(cd[p+30:])) + int(le.Uint16(cd[p+32:]))
		if k.CSize < MinSize || k.CSize == 0xffffffff || hdr == 0xffffffff || hdr+30+int64(k.CSize) > size {
			continue
		}
		if method == 0 && depth < maxDepth {
			if data, err := DataOffset(r, base+hdr); err == nil && data+int64(k.CSize) <= base+size {
				mark := len(*out)
				if list(r, data, int64(k.CSize), depth+1, out) == nil {
					continue
				}
				*out = (*out)[:mark]
			}
		}
		if len(*out) >= maxMembers {
			return ErrNotZip
		}
		*out = append(*out, Member{Key: k, Header: base + hdr})
	}
	return nil
}

// directory returns the central directory and its record count.
func directory(r io.ReaderAt, base, size int64) ([]byte, int, error) {
	tail := min(size, 22+65535)
	if tail < 22 {
		return nil, 0, ErrNotZip
	}
	// Nearly every file has no comment: try the last 22 bytes first.
	for _, t := range []int64{22, tail} {
		b := make([]byte, t)
		if _, err := r.ReadAt(b, base+size-t); err != nil && err != io.EOF {
			return nil, 0, err
		}
		le := binary.LittleEndian
		for i := len(b) - 22; i >= 0; i-- {
			if le.Uint32(b[i:]) != 0x06054b50 || i+22+int(le.Uint16(b[i+20:])) != len(b) {
				continue
			}
			n, cdLen, cdOff := int(le.Uint16(b[i+10:])), int64(le.Uint32(b[i+12:])), int64(le.Uint32(b[i+16:]))
			eocd := size - t + int64(i)
			// Zip64 and archives with data in front are left alone.
			if n == 0xffff || cdOff == 0xffffffff || cdOff+cdLen != eocd || cdLen > maxCD {
				return nil, 0, ErrNotZip
			}
			cd := make([]byte, cdLen)
			if _, err := r.ReadAt(cd, base+cdOff); err != nil && err != io.EOF {
				return nil, 0, err
			}
			return cd, n, nil
		}
	}
	return nil, 0, ErrNotZip
}

// DataOffset reads the local header at off and returns where the
// member's compressed bytes start.
func DataOffset(r io.ReaderAt, off int64) (int64, error) {
	var h [30]byte
	if _, err := r.ReadAt(h[:], off); err != nil {
		return 0, err
	}
	le := binary.LittleEndian
	if le.Uint32(h[:]) != 0x04034b50 {
		return 0, ErrNotZip
	}
	return off + 30 + int64(le.Uint16(h[26:])) + int64(le.Uint16(h[28:])), nil
}
