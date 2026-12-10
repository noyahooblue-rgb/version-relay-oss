package web

// rc5 batch 8 (design-rc5-field-fixes §14): every ResponseWriter
// wrapper passes ReadFrom on, so a download's *os.File reaches the
// connection (sendfile / TransmitFile) instead of a user-space copy
// loop, and a store-mode zip announces its exact length.

import (
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

// downloadSegment bounds one ReadFrom hand-over, so the no-progress
// write deadline is pushed out at least every 8 MB.
const downloadSegment = 8 << 20

// copyBufPool holds the 1 MB buffers of the copies that cannot go
// zero-copy (TLS, zip entries, non-file sources).
var copyBufPool = sync.Pool{New: func() any { b := make([]byte, 1<<20); return &b }}

// writerOnly hides a writer's ReadFrom (no recursion into ourselves).
type writerOnly struct{ io.Writer }

// readFromVia passes src to w's ReadFrom when it has one, or copies
// through a pooled buffer.
func readFromVia(w http.ResponseWriter, src io.Reader) (int64, error) {
	if rf, ok := w.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	buf := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(buf)
	return io.CopyBuffer(writerOnly{w}, src, *buf)
}

// ReadFrom hands a file over in segments (each still an
// *io.LimitedReader over the *os.File, the shape sendfile accepts) and
// pushes the write deadline out after every segment that moved bytes.
// Other sources go through Write, which does the same per write.
func (w *progressWriter) ReadFrom(src io.Reader) (int64, error) {
	var f *os.File
	var lr *io.LimitedReader
	switch v := src.(type) {
	case *os.File:
		f = v
	case *io.LimitedReader:
		if ff, ok := v.R.(*os.File); ok {
			f, lr = ff, v
		}
	}
	if f == nil {
		buf := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(buf)
		return io.CopyBuffer(writerOnly{w}, src, *buf)
	}
	var total int64
	for {
		n := int64(downloadSegment)
		if lr != nil {
			if lr.N <= 0 {
				return total, nil
			}
			n = min(n, lr.N)
		}
		m, err := readFromVia(w.ResponseWriter, &io.LimitedReader{R: f, N: n})
		total += m
		if lr != nil {
			lr.N -= m
		}
		if m > 0 {
			_ = w.rc.SetWriteDeadline(time.Now().Add(time.Duration(w.secs) * time.Second))
		}
		if err != nil || m < n {
			return total, err
		}
	}
}

// ReadFrom passes through and counts the bytes like Write.
func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := readFromVia(w.ResponseWriter, src)
	w.bytes += n
	return n, err
}

// ReadFrom passes through: file bodies carry no paths to sanitize
// (errors go through the writeX helpers, never through ReadFrom).
func (w *sanitizingWriter) ReadFrom(src io.Reader) (int64, error) {
	return readFromVia(w.ResponseWriter, src)
}

// zipStoreLength is the exact size archive/zip writes for items in
// handleZip's way (Store, Modified set, data descriptor per file, no
// comment), or false when any zip64 record would be needed.
func zipStoreLength(items []zipItem) (int64, bool) {
	const u16, u32 = 1<<16 - 1, 1<<32 - 1
	if len(items) >= u16 {
		return 0, false
	}
	var off, dir int64
	for _, it := range items {
		nameLen := int64(len(it.rel))
		if it.dir {
			nameLen++ // trailing "/"
		}
		var extra int64
		if !it.mod.IsZero() {
			extra = 9 // extended timestamp
		}
		off += 30 + nameLen + extra // local file header
		if !it.dir {
			if it.size < 0 || it.size >= u32 {
				return 0, false
			}
			off += it.size + 16 // data + data descriptor
		}
		dir += 46 + nameLen + extra // central directory header
		if off >= u32 || dir >= u32 {
			return 0, false
		}
	}
	if off+dir >= u32 {
		return 0, false
	}
	return off + dir + 22, true // + end of central directory
}
