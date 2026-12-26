package pkgview

// One piece of unpacking work: which slot it holds, how much memory and
// time it has used, and how it opens nested archives.

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"version-relay/internal/fsopen"
	"version-relay/internal/textenc"
)

const (
	// smallEntryBytes: a file taken out of a nested archive stays in
	// memory up to this size; larger ones go through a temp file.
	smallEntryBytes = 1 << 20
	copyChunk       = 256 << 10
	// indexTimeFactor: building an index walks the whole package, so it
	// may take this many times the limit of a single step.
	indexTimeFactor = 10
	// tempReasonRetry: an index that left something out for a passing
	// reason (queue, time, disk) is built again after this long.
	tempReasonRetry = time.Minute
)

var (
	ErrQueueTimeout   = errors.New("现在打开大包的人较多，排队超时")
	ErrProcessTimeout = errors.New("解开这个包用时过长，已停止")
	ErrTooLarge       = errors.New("内层包超过预览上限")
	ErrTempSpace      = errors.New("预览用的临时空间不够")
	ErrTooManyWaiting = errors.New("你同时打开的包太多，请等前面的打开后再试")
	ErrSuperseded     = errors.New("已改为打开另一个文件")
	errAborted        = errors.New("读取中断")
)

// Temporary reports whether trying again later can help.
func Temporary(err error) bool {
	return errors.Is(err, ErrQueueTimeout) || errors.Is(err, ErrProcessTimeout) ||
		errors.Is(err, ErrTempSpace) || errors.Is(err, ErrTooManyWaiting) || gaveUp(err)
}

// gaveUp: the request that did the work left before finishing.
func gaveUp(err error) bool {
	return errors.Is(err, ErrSuperseded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errAborted)
}

// Client says for whom work is done. Key is the fairness unit (account
// or address), ID the browser page; a new preview replaces the previous
// one of the same Key and ID. Background work has no person waiting.
type Client struct {
	Key        string
	ID         string
	Background bool
}

func (c Client) ticket() *ticket {
	if c.Background {
		return &ticket{key: "\x00background", bg: true}
	}
	return &ticket{key: c.Key}
}

// layer is one opened archive. Its bytes come from the package itself,
// from memory or from a temp file; an in-memory layer can be moved to a
// temp file while it is open.
type layer struct {
	ra     io.ReaderAt
	size   int64
	mem    []byte
	sp     *spoolFile
	nested int64
	prefix string
}

func (l *layer) ReadAt(p []byte, off int64) (int, error) { return l.ra.ReadAt(p, off) }

type memReader []byte

func (m memReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(m)) {
		return 0, io.EOF
	}
	n := copy(p, m[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type op struct {
	m       *Manager
	ctx     context.Context
	t       *ticket
	disk    string // identity of the package: path, size, time
	wait    time.Duration
	limit   time.Duration
	yields  *atomic.Int64
	release func()
	since   time.Time
	spent   time.Duration
	layers  []*layer // opened nested archives, outermost first
	noBig   bool     // stop waiting for the big lane after one timeout
	onQueue func(waiting bool)
}

func (m *Manager) newOp(ctx context.Context, t *ticket, diskPath string, fi os.FileInfo) *op {
	return &op{m: m, ctx: ctx, t: t, wait: m.queueWait, limit: m.processTimeout, yields: &m.previewYields,
		disk: fmt.Sprintf("%s\x00%d\x00%d", diskPath, fi.Size(), fi.ModTime().UnixNano())}
}

// enter takes a normal slot.
func (o *op) enter(wait time.Duration) error {
	rel, err := o.lane(laneNormal, wait)
	if err != nil {
		return err
	}
	o.release, o.since = rel, time.Now()
	return nil
}

func (o *op) lane(which int, wait time.Duration) (func(), error) {
	rel, queued, err := o.m.queue.acquire(o.ctx, which, o.t, wait, func() {
		o.m.semWaits.Add(1)
		if o.onQueue != nil {
			o.onQueue(true)
		}
	})
	if queued && o.onQueue != nil {
		o.onQueue(false)
	}
	return rel, err
}

// park gives the normal slot back. Memory may only be held together
// with a slot, so in-memory layers move to temp files first.
func (o *op) park() error {
	for _, l := range o.layers {
		if l.mem == nil {
			continue
		}
		sp, err := o.m.spool.create("", o.owner(), l.size, false)
		if err != nil {
			return err
		}
		_, err = sp.f.WriteAt(l.mem, 0)
		o.m.spool.finish(sp, err == nil)
		if err != nil {
			return ErrTempSpace
		}
		l.ra, l.sp, l.mem = sp.f, sp, nil
	}
	o.leave()
	return nil
}

func (o *op) leave() {
	if o.release != nil {
		o.spent += time.Since(o.since)
		o.release()
		o.release = nil
	}
}

// close returns the slot and every layer.
func (o *op) close() {
	for len(o.layers) > 0 {
		o.pop()
	}
	o.leave()
}

func (o *op) pop() {
	l := o.layers[len(o.layers)-1]
	o.layers = o.layers[:len(o.layers)-1]
	if l.sp != nil {
		o.m.spool.unref(l.sp)
	}
	l.ra, l.mem, l.sp = nil, nil, nil
}

func (o *op) owner() string {
	o.m.queue.mu.Lock()
	defer o.m.queue.mu.Unlock()
	return o.t.key
}

func (o *op) used() (mem, nested int64) {
	for _, l := range o.layers {
		mem += int64(len(l.mem))
		nested += l.nested
	}
	return mem, nested
}

// check stops work whose browser has left or that ran out of time.
func (o *op) check() error {
	if err := context.Cause(o.ctx); err != nil {
		return err
	}
	spent := o.spent
	if o.release != nil {
		spent += time.Since(o.since)
	}
	if spent > o.limit {
		return ErrProcessTimeout
	}
	return nil
}

// again is the time allowed for getting a slot back in the middle of a
// job: the one ahead may need its whole time limit.
func (o *op) again() time.Duration { return o.m.queueWait + o.m.processTimeout }

// giveWay lets others go first between two nested archives.
func (o *op) giveWay() error {
	if !o.m.queue.shouldGiveWay(o.t) || o.park() != nil {
		return nil
	}
	return o.enter(o.again())
}

// open opens the nested archive f found in parent and pushes it on
// o.layers. A *skipError says why it stays closed; any other error ends
// the whole job.
func (o *op) open(parent io.ReaderAt, f *zip.File, prefix string) (*layer, error) {
	// Stored without compression: read in place, nothing to unpack.
	if ra, size, ok := storedSection(parent, f); ok {
		l := &layer{ra: ra, size: size, prefix: prefix}
		o.layers = append(o.layers, l)
		return l, nil
	}
	size := f.UncompressedSize64
	if reason := checkEntrySafety(f.CompressedSize64, size, o.m.limits); reason != "" {
		return nil, &skipError{reason: reason, err: ErrUnsafeArchive}
	}
	mem, nested := o.used()
	if size > o.m.limits.MaxNested || uint64(nested)+size > o.m.limits.MaxNested {
		return nil, &skipError{reason: "这里没展开：" + o.m.Explain(ErrTooLarge), err: ErrTooLarge}
	}
	l := &layer{size: int64(size), nested: int64(size), prefix: prefix}
	if uint64(mem)+size <= o.m.limits.MaxInMemArchiveBytes {
		buf := make([]byte, size)
		n := 0
		err := o.copyEntry(f, func(p []byte) error { n += copy(buf[n:], p); return nil })
		if err != nil {
			return nil, o.skip(err)
		}
		l.ra, l.mem = memReader(buf), buf
	} else {
		sp, err := o.unpack(f, prefix)
		if err != nil {
			return nil, o.skip(err)
		}
		l.ra, l.sp = sp.f, sp
	}
	o.layers = append(o.layers, l)
	return l, nil
}

// skipError: one nested archive stays closed, the rest can go on.
type skipError struct {
	reason string
	err    error
	temp   bool
}

func (e *skipError) Error() string { return e.reason }
func (e *skipError) Unwrap() error { return e.err }

// skip turns a failure to open one nested archive into a skipError,
// unless the job as a whole is over or has lost its slot.
func (o *op) skip(err error) error {
	if cerr := o.check(); cerr != nil {
		return cerr
	}
	if o.release == nil {
		return err
	}
	if Temporary(err) {
		return &skipError{reason: "这里没展开：" + o.m.Explain(err) + "，1 分钟后重新打开会再试", err: err, temp: true}
	}
	return &skipError{reason: "这里没展开：读取嵌套压缩包失败", err: errBadNested}
}

var errBadNested = fmt.Errorf("%w: 内层压缩包已损坏", ErrUnsafeArchive)

// unpack writes a nested archive into a temp file, or reuses the one a
// recent request left there. Big archives go through the big lane, one
// at a time, and hold no normal slot meanwhile.
func (o *op) unpack(f *zip.File, prefix string) (*spoolFile, error) {
	return o.unpackAs(f, o.disk+"\x00"+prefix, false)
}

// unpackAs does it under a given name; out marks a file that is sent to
// the browser rather than read here.
func (o *op) unpackAs(f *zip.File, key string, out bool) (*spoolFile, error) {
	if sp := o.m.spool.get(key); sp != nil {
		return sp, nil
	}
	big := f.UncompressedSize64 > o.m.limits.MaxInMemArchiveBytes
	if !big {
		return o.toSpool(f, key, out, o.check)
	}
	if o.noBig {
		return nil, ErrQueueTimeout
	}
	if err := o.park(); err != nil {
		return nil, err
	}
	var sp *spoolFile
	var err error
	for {
		var v any
		mine := false
		v, err = o.m.flights.do(o.ctx, o.m.queue, "big\x00"+key, o.t, gaveUp, func() (any, error) {
			mine = true
			if sp := o.m.spool.get(key); sp != nil {
				return sp, nil
			}
			rel, err := o.lane(laneBig, o.wait+o.m.processTimeout)
			if err != nil {
				return nil, err
			}
			defer rel()
			start := time.Now()
			return o.toSpool(f, key, out, func() error {
				if err := context.Cause(o.ctx); err != nil {
					return err
				}
				if time.Since(start) > o.m.processTimeout {
					return ErrProcessTimeout
				}
				return nil
			})
		})
		if err != nil {
			break
		}
		sp = v.(*spoolFile)
		if mine || o.m.spool.ref(sp) {
			break
		}
		sp = nil // already dropped again: unpack it ourselves
	}
	if errors.Is(err, ErrQueueTimeout) {
		o.noBig = true
	}
	if e := o.enter(o.again()); e != nil {
		if sp != nil {
			o.m.spool.unref(sp)
		}
		return nil, e
	}
	return sp, err
}

// toSpool copies one entry into a new temp file.
func (o *op) toSpool(f *zip.File, key string, out bool, check func() error) (*spoolFile, error) {
	sp, err := o.m.spool.create(key, o.owner(), int64(f.UncompressedSize64), out)
	if err != nil {
		return nil, err
	}
	var off int64
	err = o.copyChecked(f, check, func(p []byte) error {
		n, werr := sp.f.WriteAt(p, off)
		off += int64(n)
		if werr != nil {
			return fmt.Errorf("%w: %v", ErrTempSpace, werr)
		}
		return nil
	})
	o.m.spool.finish(sp, err == nil)
	if err != nil {
		return nil, err
	}
	return sp, nil
}

func (o *op) copyEntry(f *zip.File, write func([]byte) error) error {
	return o.copyChecked(f, o.check, write)
}

// copyChecked reads exactly the declared size: one byte more, one byte
// less or a wrong checksum is an error.
func (o *op) copyChecked(f *zip.File, check func() error, write func([]byte) error) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	left := f.UncompressedSize64
	buf := make([]byte, min(copyChunk, left+1))
	for left > 0 {
		if err := check(); err != nil {
			return err
		}
		o.m.maybeYield(o.yields)
		p := buf[:min(uint64(len(buf)), left)]
		if _, err := io.ReadFull(rc, p); err != nil {
			return errBadNested
		}
		if err := write(p); err != nil {
			return err
		}
		left -= uint64(len(p))
	}
	if n, err := rc.Read(buf[:1]); n != 0 || err != io.EOF {
		return errBadNested
	}
	return nil
}

func storedSection(parent io.ReaderAt, f *zip.File) (io.ReaderAt, int64, bool) {
	if f.Method != zip.Store {
		return nil, 0, false
	}
	off, err := f.DataOffset()
	if err != nil || off < 0 {
		return nil, 0, false
	}
	return io.NewSectionReader(parent, off, int64(f.CompressedSize64)), int64(f.CompressedSize64), true
}

func findEntry(ra io.ReaderAt, size, maxDir int64, seg string, lim Limits) (*zip.File, error) {
	zr, err := openZip(ra, size, maxDir)
	if errors.Is(err, ErrDirTooBig) {
		return nil, err
	}
	if err != nil {
		return nil, ErrNotArchive
	}
	names, _ := textenc.ZipNames(zr.File)
	for i, zf := range zr.File {
		if clean, ok := sanitizeZipEntryName(names[i]); ok && clean == seg && !textenc.IsDir(zf, names[i]) {
			// Always check bomb / ratio limits before touching bytes.
			if reason := checkEntrySafety(zf.CompressedSize64, zf.UncompressedSize64, lim); reason != "" {
				return nil, fmt.Errorf("%w: %s", ErrUnsafeArchive, reason)
			}
			return zf, nil
		}
	}
	return nil, ErrEntryNotFound
}

func entryFor(segments []string, zf *zip.File) (Entry, error) {
	if zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/") {
		return Entry{}, ErrInvalidInner
	}
	return Entry{
		Path:           strings.Join(segments, ArchiveSep),
		Name:           path.Base(segments[len(segments)-1]),
		Depth:          len(segments),
		Size:           zf.UncompressedSize64,
		CompressedSize: zf.CompressedSize64,
		ModTime:        zf.Modified.Unix(),
	}, nil
}

// locate walks to an inner file, opening the nested archives on the way.
func (o *op) locate(f *os.File, fileSize int64, segments []string) (*zip.File, Entry, error) {
	var ra io.ReaderAt = f
	size, maxDir := fileSize, maxRootDir
	for i, seg := range segments {
		zf, err := findEntry(ra, size, maxDir, seg, o.m.limits)
		if err != nil {
			return nil, Entry{}, err
		}
		if i == len(segments)-1 {
			ent, err := entryFor(segments, zf)
			return zf, ent, err
		}
		l, err := o.open(ra, zf, strings.Join(segments[:i+1], ArchiveSep))
		if err != nil {
			var s *skipError
			if errors.As(err, &s) && errors.Is(s.err, ErrUnsafeArchive) {
				return nil, Entry{}, fmt.Errorf("%w: %s", ErrUnsafeArchive, s.reason)
			}
			if s != nil {
				return nil, Entry{}, s.err
			}
			return nil, Entry{}, err
		}
		ra, size, maxDir = l, l.size, maxInnerDir
	}
	return nil, Entry{}, ErrEntryNotFound
}

// openDirect opens an inner file that needs nothing unpacked first: it
// lies in the package itself or in nested archives stored uncompressed.
func openDirect(f *os.File, fileSize int64, segments []string, lim Limits) (*zip.File, Entry, bool, error) {
	var ra io.ReaderAt = f
	size, maxDir := fileSize, maxRootDir
	for i, seg := range segments {
		zf, err := findEntry(ra, size, maxDir, seg, lim)
		if err != nil {
			return nil, Entry{}, false, err
		}
		if i == len(segments)-1 {
			ent, err := entryFor(segments, zf)
			return zf, ent, true, err
		}
		var ok bool
		if ra, size, ok = storedSection(ra, zf); !ok {
			return nil, Entry{}, false, nil
		}
		maxDir = maxInnerDir
	}
	return nil, Entry{}, false, ErrEntryNotFound
}

func openPackage(diskPath string) (*os.File, os.FileInfo, error) {
	f, err := fsopen.Open(diskPath)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		_ = f.Close()
		return nil, nil, ErrNotArchive
	}
	return f, fi, nil
}
