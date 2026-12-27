// Package pkgview implements N9-04: zero-extraction nested archive browsing,
// single-file streaming download, cross-level search, and safe text/PDF/image
// preview for VersionRelay 0.9.
package pkgview

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/fsopen"
	"version-relay/internal/textenc"
)

const (
	// ArchiveSep separates nested archive layers in logical inner paths,
	// matching tools/samplepkg/make_sample.py and expected-diff.md.
	ArchiveSep = "!/"

	// DefaultMaxDepth is the default maximum nested archive depth (N9-04).
	DefaultMaxDepth = 5
	// DefaultMaxFiles caps the entries listed from nested archives, all
	// together. An archive that would go over it stays closed as a whole.
	DefaultMaxFiles = 50000
	// DefaultMaxRootFiles caps the entries of the package itself.
	DefaultMaxRootFiles = 200000
	// maxPathLevels: every level of a name becomes a row of its own, so a
	// tiny package with very deep names could fill the memory.
	maxPathLevels = 200
	// DefaultMaxTotalUncompressed caps the declared content of the nested
	// archives that are opened (4 GiB). Every nesting level counts again,
	// so a 384 MB archive two levels down already adds more than twice
	// its size.
	DefaultMaxTotalUncompressed uint64 = 4 << 30
	// DefaultMaxCompressionRatio flags zip bombs above 100:1 (when size >= RatioCheckMinBytes).
	DefaultMaxCompressionRatio uint64 = 200
	// DefaultRatioCheckMinBytes avoids false positives on tiny text files (< 1 MiB).
	DefaultRatioCheckMinBytes uint64 = 4 << 20
	// DefaultMaxInMemArchiveBytes caps the memory one operation uses for
	// deflated nested archives, all levels together (64 MiB). What does
	// not fit goes to a temp file.
	DefaultMaxInMemArchiveBytes uint64 = 64 << 20
	// DefaultMaxNested caps what one operation unpacks from deflated
	// nested archives, all levels together (384 MiB).
	DefaultMaxNested uint64 = 384 << 20
	// DefaultQueueWait and DefaultProcessTimeout bound waiting for a turn
	// and one unpacking step.
	DefaultQueueWait      = 15 * time.Second
	DefaultProcessTimeout = 60 * time.Second
	// MaxPreviewBytes is the 2 MiB text preview limit (N9-04).
	MaxPreviewBytes = 2 << 20
	// MaxTempCacheEntries caps in-memory temporary indexes for unsealed archives.
	MaxTempCacheEntries = 16
)

var (
	ErrNotArchive    = errors.New("目标文件不是受支持的压缩包")
	ErrInvalidInner  = errors.New("包内路径不合法")
	ErrEntryNotFound = errors.New("包内文件不存在")
	ErrUnsafeArchive = errors.New("目标条目触发安全限制，已拦截")
	ErrDepthExceeded = errors.New("超过最大嵌套层数上限，这里没展开")
	ErrDirTooBig     = errors.New("这个包里的条目太多，没法在线查看，请下载整包")

	errTextFull = errors.New("listing text over the limit")
)

// Every request to a crafted package of a few KB may ask for these, so
// they bound memory rather than what a real package needs: 50 000
// entries take about 9 MB of directory, 200 000 about 36 MB.
var (
	// maxListingText is all paths and names of one index together.
	maxListingText = 128 << 20
	// maxRootDir and maxInnerDir are how much is read to open an archive:
	// its directory, which lists every entry.
	maxRootDir  int64 = 64 << 20
	maxInnerDir int64 = 16 << 20
)

// openZip is zip.NewReader reading at most maxDir bytes for the
// directory; past that it returns ErrDirTooBig.
func openZip(ra io.ReaderAt, size, maxDir int64) (*zip.Reader, error) {
	d := &dirReader{ra: ra, left: maxDir, limited: true}
	zr, err := zip.NewReader(d, size)
	d.limited = false // the entries themselves are read through it later
	return zr, err
}

type dirReader struct {
	ra      io.ReaderAt
	left    int64
	limited bool
}

func (d *dirReader) ReadAt(p []byte, off int64) (int, error) {
	if d.limited {
		if d.left -= int64(len(p)); d.left < 0 {
			return 0, ErrDirTooBig
		}
	}
	return d.ra.ReadAt(p, off)
}

// Limits controls safety bounds during archive indexing and extraction.
type Limits struct {
	MaxDepth             int
	MaxFiles             int
	MaxRootFiles         int
	MaxTotalUncompressed uint64
	MaxCompressionRatio  uint64
	RatioCheckMinBytes   uint64
	MaxInMemArchiveBytes uint64
	MaxNested            uint64
}

// DefaultLimits returns N9-04 default safety limits.
func DefaultLimits() Limits {
	return Limits{
		MaxDepth:             DefaultMaxDepth,
		MaxFiles:             DefaultMaxFiles,
		MaxRootFiles:         DefaultMaxRootFiles,
		MaxTotalUncompressed: DefaultMaxTotalUncompressed,
		MaxCompressionRatio:  DefaultMaxCompressionRatio,
		RatioCheckMinBytes:   DefaultRatioCheckMinBytes,
		MaxInMemArchiveBytes: DefaultMaxInMemArchiveBytes,
		MaxNested:            DefaultMaxNested,
	}
}

// Entry represents one file, directory, or nested archive inside a package index.
type Entry struct {
	Path              string `json:"path"`
	Parent            string `json:"parent"`
	Name              string `json:"name"`
	IsDir             bool   `json:"is_dir"`
	IsArchive         bool   `json:"is_archive,omitempty"`
	Expanded          bool   `json:"expanded,omitempty"`
	NotExpanded       bool   `json:"not_expanded,omitempty"`
	NotExpandedReason string `json:"not_expanded_reason,omitempty"`
	Blocked           bool   `json:"blocked,omitempty"`
	InLib             bool   `json:"in_lib,omitempty"` // a dependency jar: listed, never opened
	Depth             int    `json:"depth"`
	Size              uint64 `json:"size"`
	CompressedSize    uint64 `json:"compressed_size,omitempty"`
	ModTime           int64  `json:"mod_time,omitempty"`
}

// Index is the persisted or temporary directory index of a single archive file.
type Index struct {
	Version   int      `json:"version"`
	RelPath   string   `json:"rel_path"`
	FileSize  int64    `json:"file_size"`
	ModTime   int64    `json:"mod_time"`
	Sealed    bool     `json:"sealed"`
	BuiltAt   int64    `json:"built_at"`
	Truncated bool     `json:"truncated,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	// Notes says what is missing from one listing, by the path of the
	// archive it belongs to ("" = the package itself).
	Notes      map[string][]string `json:"notes,omitempty"`
	TotalFiles int                 `json:"total_files"`
	Entries    []Entry             `json:"entries"`
	// MaxNested is the preview limit the index was built with (Version 2).
	MaxNested uint64 `json:"max_nested,omitempty"`
	// Names counts names that were not UTF-8 (Version 3).
	Names textenc.NameStats `json:"names,omitzero"`
	// retryAt is set when something was left out for a passing reason:
	// the index is not stored and is built again after this time.
	retryAt time.Time
}

// indexVersion 2 records the limit the index was built with. Before
// version 3 names could be garbled and folders incomplete.
const indexVersion = 3

// outdated reports whether an index must be built again: it was made by
// an older version, or left something closed under another limit. The
// rest stays valid, so changing the limit does not rebuild every package.
func (idx *Index) outdated(lim Limits) bool {
	if idx.Version < indexVersion {
		return true
	}
	if idx.MaxNested == lim.MaxNested {
		return false
	}
	for i := range idx.Entries {
		if idx.Entries[i].NotExpanded {
			return true
		}
	}
	return false
}

// BuildStatus reports live indexing progress for unsealed packages.
type BuildStatus struct {
	State           string `json:"state"` // "idle" | "building" | "ready" | "error"
	Queued          bool   `json:"queued,omitempty"`
	FilesScanned    int    `json:"files_scanned"`
	ArchivesScanned int    `json:"archives_scanned"`
	Percent         int    `json:"percent"`
	Message         string `json:"message,omitempty"`
	Error           string `json:"error,omitempty"`
}

// PreviewResult is returned by PreviewEntry.
type PreviewResult struct {
	Kind         string `json:"kind"` // "text" | "pdf" | "image" | "unsupported"
	Language     string `json:"language,omitempty"`
	Encoding     string `json:"encoding,omitempty"` // "UTF-8" | "GBK" | "UTF-16"
	MIMEType     string `json:"mime_type,omitempty"`
	Previewable  bool   `json:"previewable"`
	Truncated    bool   `json:"truncated,omitempty"`
	PreviewBytes int64  `json:"preview_bytes,omitempty"`
	TotalBytes   uint64 `json:"total_bytes"`
	Content      string `json:"content,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// SearchHit represents one cross-level search match.
type SearchHit struct {
	Entry
	PreviewKind string `json:"preview_kind"`
}

// YieldStats reports observable G5 download-priority throttling events.
type YieldStats struct {
	IndexYields   int64
	PreviewYields int64
	SemWaits      int64
}

// Manager coordinates archive indexing, caching, progress tracking, and G5 yielding.
type Manager struct {
	indexDir       string
	limits         Limits
	shouldYield    func() bool
	queueWait      time.Duration
	processTimeout time.Duration
	queue          *queue
	flights        *flight
	spool          *spool
	base           context.Context // background work ends with it
	stop           context.CancelFunc

	indexYields   atomic.Int64
	previewYields atomic.Int64
	semWaits      atomic.Int64

	mu       sync.Mutex
	memCache map[string]*Index
	memOrder []string
	status   map[string]*BuildStatus
	opening  map[string]*BuildStatus // previews in progress, by package and inner path
	preview  map[string]*previewSlot // the current preview of each browser page
}

type previewSlot struct{ cancel context.CancelCauseFunc }

// YieldStats returns cumulative G5 yield and queue counters.
func (m *Manager) YieldStats() YieldStats {
	return YieldStats{
		IndexYields:   m.indexYields.Load(),
		PreviewYields: m.previewYields.Load(),
		SemWaits:      m.semWaits.Load(),
	}
}

// Options are the settings of a Manager; zero values mean the defaults.
type Options struct {
	// TempDir holds unpacked nested archives. It belongs to the Manager
	// alone and is emptied at startup. Empty = nothing above 64 MB opens.
	TempDir        string
	MaxNested      uint64
	QueueWait      time.Duration
	ProcessTimeout time.Duration
	// DiskOK refuses when the disk cannot take need more bytes.
	DiskOK      func(need int64) error
	ShouldYield func() bool
}

// NewManager creates a package view manager storing persisted indexes in indexDir.
func NewManager(indexDir string, opt Options) (*Manager, error) {
	if indexDir != "" {
		if err := os.MkdirAll(indexDir, 0o755); err != nil {
			return nil, fmt.Errorf("创建包索引目录失败: %w", err)
		}
	}
	lim := DefaultLimits()
	if opt.MaxNested > 0 {
		lim.MaxNested = opt.MaxNested
	}
	if opt.QueueWait <= 0 {
		opt.QueueWait = DefaultQueueWait
	}
	if opt.ProcessTimeout <= 0 {
		opt.ProcessTimeout = DefaultProcessTimeout
	}
	sp, err := newSpool(opt.TempDir, lim.MaxNested, opt.DiskOK)
	if err != nil {
		return nil, fmt.Errorf("创建预览临时目录失败: %w", err)
	}
	m := &Manager{
		indexDir:       indexDir,
		limits:         lim,
		shouldYield:    opt.ShouldYield,
		queueWait:      opt.QueueWait,
		processTimeout: opt.ProcessTimeout,
		queue:          newQueue(),
		flights:        &flight{calls: map[string]*flightCall{}},
		spool:          sp,
		memCache:       make(map[string]*Index),
		status:         make(map[string]*BuildStatus),
		opening:        make(map[string]*BuildStatus),
		preview:        make(map[string]*previewSlot),
	}
	m.base, m.stop = context.WithCancel(context.Background())
	return m, nil
}

// Close stops background work and deletes unused temp files. Files still
// being sent are deleted when their transfer ends, or at the next start.
func (m *Manager) Close() {
	m.stop()
	m.spool.close()
}

// Explain words an error for the page, naming the way out.
func (m *Manager) Explain(err error) string {
	switch {
	case errors.Is(err, ErrQueueTimeout):
		return "现在打开大包的人较多，排队超过了等待时间，请稍后再试，也可以下载整包"
	case errors.Is(err, ErrProcessTimeout):
		return fmt.Sprintf("解开这个包超过了 %d 秒，已停止，请稍后再试，也可以下载整包", int(m.processTimeout/time.Second))
	case errors.Is(err, ErrTooLarge):
		return fmt.Sprintf("内层包解开后超过预览上限（%d MB），可以下载整包", m.limits.MaxNested>>20)
	case errors.Is(err, ErrTempSpace):
		return "服务器上预览用的临时空间不够，请稍后再试，也可以下载整包"
	case errors.Is(err, ErrNotArchive):
		return ErrNotArchive.Error()
	case errors.Is(err, ErrInvalidInner), errors.Is(err, ErrEntryNotFound), errors.Is(err, ErrDepthExceeded),
		errors.Is(err, ErrUnsafeArchive), errors.Is(err, ErrTooManyWaiting), errors.Is(err, ErrSuperseded), errors.Is(err, ErrDirTooBig):
		return err.Error()
	default:
		return "读取压缩包失败" // system errors carry paths
	}
}

// Limits returns a copy of the configured safety limits.
func (m *Manager) Limits() Limits { return m.limits }

// IsArchiveCandidate reports whether a filename has a supported archive extension.
func IsArchiveCandidate(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".zip", ".jar", ".war", ".ear", ".exe":
		return true
	default:
		return false
	}
}

// IsZipFile checks whether the file on disk can be opened as a ZIP archive
// (including self-extracting .exe archives with a leading MZ stub).
func IsZipFile(diskPath string) bool {
	f, err := fsopen.Open(diskPath)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() || fi.Size() < 22 {
		return false
	}
	_, err = openZip(f, fi.Size(), maxRootDir)
	return err == nil || errors.Is(err, ErrDirTooBig)
}

// Status returns the current index build status for relPath.
func (m *Manager) Status(relPath, diskPath string, sealed bool) BuildStatus {
	relPath = normalizeRel(relPath)
	fi, err := os.Stat(diskPath)
	if err != nil || fi.IsDir() {
		return BuildStatus{State: "error", Error: "目标文件不存在"}
	}

	m.mu.Lock()
	if st, ok := m.status[relPath]; ok && st.State == "building" {
		cp := *st
		m.mu.Unlock()
		return cp
	}
	m.mu.Unlock()
	if c := m.cached(relPath, fi); c != nil {
		return BuildStatus{State: "ready", FilesScanned: c.TotalFiles, Percent: 100}
	}

	if m.hasValidDiskIndex(relPath, fi) {
		return BuildStatus{State: "ready", Percent: 100}
	}
	return BuildStatus{State: "idle", Percent: 0}
}

// EntryStatus reports whether the preview of one inner file is being
// prepared or still waits for its turn.
func (m *Manager) EntryStatus(relPath, innerPath string) BuildStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.opening[openingKey(normalizeRel(relPath), innerPath)]; ok {
		return *st
	}
	return BuildStatus{State: "idle"}
}

func openingKey(rel, inner string) string { return rel + "\x00" + inner }

func (m *Manager) cached(relPath string, fi os.FileInfo) *Index {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.memCache[relPath]
	if !ok || c.FileSize != fi.Size() || c.ModTime != fi.ModTime().UnixNano() {
		return nil
	}
	if !c.retryAt.IsZero() && time.Now().After(c.retryAt) {
		return nil
	}
	return c
}

// GetOrBuild returns an up-to-date Index for diskPath, loading from disk/memory
// cache when valid, or building on demand (deduplicating concurrent builds).
func (m *Manager) GetOrBuild(ctx context.Context, who Client, relPath, diskPath string, sealed bool) (*Index, error) {
	relPath = normalizeRel(relPath)
	fi, err := os.Stat(diskPath)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, ErrNotArchive
	}
	t := who.ticket()
	key := fmt.Sprintf("index\x00%s\x00%d\x00%d", relPath, fi.Size(), fi.ModTime().UnixNano())
	// 1. In-memory cache, 2. persisted index (sealed packages).
	if idx := m.cached(relPath, fi); idx != nil {
		return idx, nil
	}
	old, ok := m.loadDiskIndex(relPath, fi)
	if ok && !old.outdated(m.limits) {
		m.putMemCache(relPath, old)
		return old, nil
	}
	// 3. Build, sharing one build between everyone who asks.
	v, err := m.flights.do(ctx, m.queue, key, t, gaveUp, func() (any, error) {
		if idx := m.cached(relPath, fi); idx != nil {
			return idx, nil
		}
		idx, err := m.buildAndStore(ctx, t, relPath, diskPath, fi, sealed)
		if err != nil && ok && Temporary(err) && !gaveUp(err) {
			// An index made under the old limit is still correct,
			// only less complete: show it and try again later.
			old.retryAt = time.Now().Add(tempReasonRetry)
			m.putMemCache(relPath, old)
			return old, nil
		}
		return idx, err
	})
	if err != nil {
		return nil, err
	}
	return v.(*Index), nil
}

func (m *Manager) buildAndStore(ctx context.Context, t *ticket, relPath, diskPath string, fi os.FileInfo, sealed bool) (*Index, error) {
	m.mu.Lock()
	m.status[relPath] = &BuildStatus{State: "building", Percent: 5, Message: "正在建立包内索引…"}
	m.mu.Unlock()

	idx, err := m.buildIndex(ctx, t, relPath, diskPath, fi, sealed)

	m.mu.Lock()
	if err == nil {
		m.status[relPath] = &BuildStatus{State: "ready", FilesScanned: idx.TotalFiles, Percent: 100}
	} else {
		m.status[relPath] = &BuildStatus{State: "error", Error: m.Explain(err)}
	}
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.putMemCache(relPath, idx)
	if sealed && idx.retryAt.IsZero() {
		_ = m.saveDiskIndex(relPath, idx)
	}
	return idx, nil
}

// BuildForSealed builds and persists the index for a sealed archive file.
func (m *Manager) BuildForSealed(relPath, diskPath string) error {
	_, err := m.GetForSearch(relPath, diskPath)
	return err
}

// GetForSearch is GetOrBuild for the background search index.
func (m *Manager) GetForSearch(relPath, diskPath string) (*Index, error) {
	return m.GetOrBuild(m.base, Client{Background: true}, relPath, diskPath, true)
}

func (m *Manager) indexFilePath(relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	return filepath.Join(m.indexDir, hex.EncodeToString(sum[:])+".json.gz")
}

func (m *Manager) hasValidDiskIndex(relPath string, fi os.FileInfo) bool {
	idx, ok := m.loadDiskIndex(relPath, fi)
	return ok && !idx.outdated(m.limits)
}

func (m *Manager) loadDiskIndex(relPath string, fi os.FileInfo) (*Index, bool) {
	if m.indexDir == "" {
		return nil, false
	}
	f, err := os.Open(m.indexFilePath(relPath))
	if err != nil {
		return nil, false
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, false
	}
	defer gr.Close()
	var idx Index
	if err := json.NewDecoder(gr).Decode(&idx); err != nil {
		return nil, false
	}
	if idx.FileSize != fi.Size() || idx.ModTime != fi.ModTime().UnixNano() {
		return nil, false
	}
	return &idx, true
}

func (m *Manager) saveDiskIndex(relPath string, idx *Index) error {
	if m.indexDir == "" {
		return nil
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gw).Encode(idx); err != nil {
		_ = gw.Close()
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}
	dst := m.indexFilePath(relPath)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.ReplaceNoSync(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (m *Manager) putMemCache(relPath string, idx *Index) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.memCache[relPath]; !exists {
		m.memOrder = append(m.memOrder, relPath)
		if len(m.memOrder) > MaxTempCacheEntries {
			evict := m.memOrder[0]
			m.memOrder = m.memOrder[1:]
			delete(m.memCache, evict)
		}
	}
	m.memCache[relPath] = idx
}

func (m *Manager) updateProgress(relPath string, files, archives int) {
	m.mu.Lock()
	if st, ok := m.status[relPath]; ok && st.State == "building" {
		st.FilesScanned = files
		st.ArchivesScanned = archives
		pct := 10 + (files/200)*5
		if pct > 95 {
			pct = 95
		}
		st.Percent = pct
		st.Queued = false
		st.Message = fmt.Sprintf("正在扫描包内结构：已扫描 %d 个条目（%d 个嵌套包）", files, archives)
	}
	m.mu.Unlock()
}

func (m *Manager) maybeYield(counter *atomic.Int64) {
	if m.shouldYield != nil && m.shouldYield() {
		if counter != nil {
			counter.Add(1)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// setQueued shows on the page that a build waits for its turn.
func setQueued(st *BuildStatus, waiting bool) {
	st.Queued = waiting
	if waiting {
		st.Message = "前面还有人在打开大包，正在排队…"
	} else {
		st.Message = "轮到了，正在读取…"
	}
}

type indexBuilder struct {
	op              *op
	tempSkip        bool
	mgr             *Manager
	relPath         string
	limits          Limits
	entries         []Entry
	dirSeen         map[string]bool
	warnings        []string
	warnSeen        map[string]bool
	notes           map[string][]string
	names           textenc.NameStats
	totalFiles      int
	nestedFiles     int
	archivesScanned int
	totalUncomp     uint64
	truncated       bool
	text            int // bytes of Path, Parent and Name of all entries
}

func (b *indexBuilder) add(e Entry) {
	b.text += len(e.Path) + len(e.Parent) + len(e.Name)
	b.entries = append(b.entries, e)
}

func (b *indexBuilder) note(prefix, msg string) {
	b.notes[prefix] = append(b.notes[prefix], msg)
	b.addWarn(msg)
}

func (b *indexBuilder) addWarn(msg string) {
	if !b.warnSeen[msg] {
		b.warnSeen[msg] = true
		b.warnings = append(b.warnings, msg)
	}
}

// addDirs adds the folder dir and those above it, up to the archive they
// are in. All names are parts of one string: spelled out one by one, a
// deep folder takes memory by the square of its depth.
func (b *indexBuilder) addDirs(prefix, dir string, depth int) {
	top := 0
	if prefix != "" {
		top = len(prefix) + len(ArchiveSep)
	}
	for len(dir) > top && !b.dirSeen[dir] {
		b.dirSeen[dir] = true
		parent, name := prefix, dir[top:]
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			parent, name = dir[:top+i], name[i+1:]
		}
		b.add(Entry{Path: dir, Parent: parent, Name: name, IsDir: true, Depth: depth})
		dir = parent
	}
}

// nestedFile is an archive found inside another one.
type nestedFile struct {
	at int // its place in entries
	f  *zip.File
}

// walk lists one archive completely before it opens any archive inside
// it, so that nothing inside can take the place of what lies next to it.
func (b *indexBuilder) walk(zr *zip.Reader, ra io.ReaderAt, prefix string, depth int) error {
	b.archivesScanned++
	b.mgr.maybeYield(&b.mgr.indexYields)
	nested, err := b.list(zr, prefix, depth)
	if err != nil {
		return err
	}
	for _, n := range nested {
		if err := b.expand(n, ra, depth); err != nil {
			return err
		}
	}
	return nil
}

func (b *indexBuilder) list(zr *zip.Reader, prefix string, depth int) ([]nestedFile, error) {
	names, st := textenc.ZipNames(zr.File)
	b.names.GBK += st.GBK
	b.names.Bad += st.Bad
	var nested []nestedFile
	illegal, left := 0, 0
	for i, f := range zr.File {
		if i&63 == 0 {
			b.mgr.maybeYield(&b.mgr.indexYields)
			b.mgr.updateProgress(b.relPath, b.totalFiles, b.archivesScanned)
			if err := b.op.check(); err != nil {
				return nil, err
			}
		}
		full := b.text > maxListingText
		if full && prefix != "" {
			return nil, errTextFull
		}
		if prefix == "" && (full || i >= b.limits.MaxRootFiles) {
			left = len(zr.File) - i
			break
		}
		cleanName, ok := sanitizeZipEntryName(names[i])
		if !ok {
			illegal++
			continue
		}
		if cleanName == "" {
			continue
		}

		fullPath := cleanName
		if prefix != "" {
			fullPath = prefix + ArchiveSep + cleanName
		}
		parent, name := prefix, fullPath[len(fullPath)-len(cleanName):]
		if at := strings.LastIndexByte(name, '/'); at >= 0 {
			parent, name = fullPath[:len(fullPath)-len(name)+at], name[at+1:]
			b.addDirs(prefix, parent, depth)
		}

		if textenc.IsDir(f, names[i]) {
			if !b.dirSeen[fullPath] {
				b.dirSeen[fullPath] = true
				b.add(Entry{
					Path:    fullPath,
					Parent:  parent,
					Name:    name,
					IsDir:   true,
					Depth:   depth,
					ModTime: f.Modified.Unix(),
				})
			}
			continue
		}

		b.totalFiles++
		entry := Entry{
			Path:           fullPath,
			Parent:         parent,
			Name:           name,
			Depth:          depth,
			Size:           f.UncompressedSize64,
			CompressedSize: f.CompressedSize64,
			ModTime:        f.Modified.Unix(),
		}
		if reason := checkEntrySafety(f.CompressedSize64, f.UncompressedSize64, b.limits); reason != "" {
			entry.Blocked = true
			b.close(&entry, reason)
		} else if isLibJar(cleanName) {
			entry.IsArchive, entry.InLib = true, true
		} else if IsArchiveCandidate(entry.Name) {
			nested = append(nested, nestedFile{at: len(b.entries), f: f})
		}
		b.add(entry)
	}
	if illegal > 0 {
		b.note(prefix, fmt.Sprintf("有 %d 个条目的路径不合法（绝对路径、含“..”或目录层数太多），没有列出", illegal))
	}
	if left > 0 {
		b.truncated = true
		b.note(prefix, fmt.Sprintf("这个包的条目太多，只列出前 %d 个，还有 %d 个没有列出，请下载整包查看", len(zr.File)-left, left))
	}
	return nested, nil
}

// close marks an entry whose content is not shown, with the reason.
func (b *indexBuilder) close(e *Entry, reason string) {
	e.NotExpanded = true
	e.NotExpandedReason = reason
	b.addWarn(reason)
}

// expand opens one nested archive and lists it, or notes on its row why
// it stays closed.
func (b *indexBuilder) expand(n nestedFile, parent io.ReaderAt, depth int) error {
	e := b.entries[n.at]
	defer func() { b.entries[n.at] = e }()
	stay := func(reason string) error {
		e.IsArchive = true
		b.close(&e, reason)
		return nil
	}
	if depth >= b.limits.MaxDepth {
		return stay(fmt.Sprintf("这里没展开：超过最大嵌套层数上限（%d 层）", b.limits.MaxDepth))
	}
	if b.totalUncomp+e.Size > b.limits.MaxTotalUncompressed {
		return stay("这里没展开：这个包里的内层包加起来太大，可以单独下载这一个")
	}
	child, err := b.op.open(parent, n.f, e.Path)
	var skip *skipError
	if errors.As(err, &skip) {
		b.tempSkip = b.tempSkip || skip.temp
		return stay(skip.reason)
	}
	if err != nil {
		return err
	}
	zr, err := openZip(child, child.size, maxInnerDir)
	if errors.Is(err, ErrDirTooBig) {
		b.op.pop()
		return stay("这里没展开：里面的条目太多，可以单独下载")
	}
	if err != nil {
		b.op.pop() // an ordinary file with the extension of an archive
		return nil
	}
	b.totalUncomp += e.Size
	if b.nestedFiles+len(zr.File) > b.limits.MaxFiles {
		b.op.pop()
		return stay(fmt.Sprintf("这里没展开：里面有 %d 个条目，超过了一个包最多展开的数量（%d），可以单独下载", len(zr.File), b.limits.MaxFiles))
	}
	mark := *b
	b.nestedFiles += len(zr.File)
	err = b.walk(zr, child, e.Path, depth+1)
	if errors.Is(err, errTextFull) {
		b.undo(&mark)
		b.op.pop()
		return stay("这里没展开：里面的文件夹太多太深，可以单独下载")
	}
	if err != nil {
		return err
	}
	e.IsArchive, e.Expanded = true, true
	b.op.pop()
	return b.op.giveWay()
}

// undo drops what the archive opened after mark has added.
func (b *indexBuilder) undo(mark *indexBuilder) {
	for i := len(mark.entries); i < len(b.entries); i++ {
		delete(b.dirSeen, b.entries[i].Path)
	}
	clear(b.entries[len(mark.entries):])
	b.entries = b.entries[:len(mark.entries)]
	b.names, b.text = mark.names, mark.text
	b.totalFiles, b.nestedFiles = mark.totalFiles, mark.nestedFiles
}

// isLibJar: dependency jars are listed and can be downloaded, but not
// opened. A service has hundreds of them, and their classes used to push
// the jars themselves out of the listing.
func isLibJar(name string) bool {
	segs := strings.Split(strings.ToLower(name), "/")
	if !strings.HasSuffix(segs[len(segs)-1], ".jar") {
		return false
	}
	for _, s := range segs[:len(segs)-1] {
		if s == "lib" || s == "libs" || s == "lib-provided" {
			return true
		}
	}
	return false
}

func (m *Manager) buildIndex(ctx context.Context, t *ticket, relPath, diskPath string, fi os.FileInfo, sealed bool) (*Index, error) {
	f, err := fsopen.Open(diskPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	o := m.newOp(ctx, t, diskPath, fi)
	defer o.close()
	o.limit = indexTimeFactor * m.processTimeout
	o.yields = &m.indexYields
	o.onQueue = func(waiting bool) {
		m.mu.Lock()
		if st, ok := m.status[relPath]; ok && st.State == "building" {
			setQueued(st, waiting)
		}
		m.mu.Unlock()
	}
	if err := o.enter(o.wait); err != nil {
		return nil, err
	}

	b := &indexBuilder{
		op:       o,
		mgr:      m,
		relPath:  relPath,
		limits:   m.limits,
		dirSeen:  make(map[string]bool),
		warnSeen: make(map[string]bool),
		notes:    make(map[string][]string),
	}
	zr, err := openZip(f, fi.Size(), maxRootDir)
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, ErrNotArchive
	}
	if err != nil {
		return nil, err // the disk, not the file
	}
	if err := b.walk(zr, f, "", 1); err != nil {
		return nil, err
	}

	sort.Slice(b.entries, func(i, j int) bool {
		if b.entries[i].Parent != b.entries[j].Parent {
			return b.entries[i].Parent < b.entries[j].Parent
		}
		aDir := b.entries[i].IsDir || b.entries[i].IsArchive
		bDir := b.entries[j].IsDir || b.entries[j].IsArchive
		if aDir != bDir {
			return aDir
		}
		return strings.ToLower(b.entries[i].Name) < strings.ToLower(b.entries[j].Name)
	})

	idx := &Index{
		Version:    indexVersion,
		MaxNested:  m.limits.MaxNested,
		RelPath:    relPath,
		FileSize:   fi.Size(),
		ModTime:    fi.ModTime().UnixNano(),
		Sealed:     sealed,
		BuiltAt:    time.Now().Unix(),
		Truncated:  b.truncated,
		Warnings:   b.warnings,
		Notes:      b.notes,
		Names:      b.names,
		TotalFiles: b.totalFiles,
		Entries:    b.entries,
	}
	if b.tempSkip {
		idx.retryAt = time.Now().Add(tempReasonRetry)
	}
	return idx, nil
}

// LibJars counts the dependency jars, whose classes the index leaves out.
func (idx *Index) LibJars() int {
	n := 0
	for i := range idx.Entries {
		if idx.Entries[i].InLib {
			n++
		}
	}
	return n
}

// Missing says what a listing or search of dir leaves out. A package cut
// at the limit may lack entries in any folder.
func (idx *Index) Missing(dir string) []string {
	if dir != "" && idx.Truncated {
		return append(idx.Notes[""][:len(idx.Notes[""]):len(idx.Notes[""])], idx.Notes[dir]...)
	}
	return idx.Notes[dir]
}

// ListDir returns direct children of dirPath ("" for root of archive) in idx.
func ListDir(idx *Index, dirPath string) []Entry {
	dirPath = strings.Trim(strings.TrimSuffix(dirPath, ArchiveSep), "/")
	var out []Entry
	for _, e := range idx.Entries {
		if e.Parent == dirPath {
			out = append(out, e)
		}
	}
	return out
}

// Search performs a cross-level case-insensitive search on filename, class name, and full inner path.
func Search(idx *Index, query string, limit int) []SearchHit {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var hits []SearchHit
	for _, e := range idx.Entries {
		if e.IsDir {
			continue
		}
		nameLow := strings.ToLower(e.Name)
		pathLow := strings.ToLower(e.Path)
		// Support searching by class name (with or without .class) or dot-separated class name.
		classPath := strings.ReplaceAll(pathLow, "/", ".")
		if strings.Contains(nameLow, q) || strings.Contains(pathLow, q) || strings.Contains(classPath, q) {
			hits = append(hits, SearchHit{
				Entry:       e,
				PreviewKind: ClassifyPreview(e.Name).Kind,
			})
			if len(hits) >= limit {
				break
			}
		}
	}
	return hits
}

// Request names one inner file and who asks for it.
type Request struct {
	Client
	RelPath  string
	DiskPath string
	Inner    string
	// Wait bounds the time in the queue; zero = the configured time.
	Wait time.Duration
}

// OpenEntry locates an inner file across nested archives and returns a
// stream of its bytes along with its metadata. A file that needs a nested
// archive unpacked first waits for its turn and is taken out completely
// before OpenEntry returns, so a slow browser never holds a slot.
func (m *Manager) OpenEntry(ctx context.Context, req Request) (io.ReadCloser, Entry, error) {
	return m.openEntry(ctx, req, nil)
}

// OpenPreviewEntry opens an inner file for inline preview (e.g. PDF/image),
// yielding to downloads (G5). It replaces the previous preview of the same
// browser page.
func (m *Manager) OpenPreviewEntry(ctx context.Context, req Request) (io.ReadCloser, Entry, error) {
	pctx, done := m.startPreview(ctx, req)
	defer done()
	m.maybeYield(&m.previewYields)
	rc, ent, err := m.openEntry(pctx, req, &m.previewYields)
	if err != nil {
		return nil, Entry{}, err
	}
	return &yieldingReadCloser{rc: rc, mgr: m, counter: &m.previewYields}, ent, nil
}

// startPreview cancels the preview this browser page asked for before.
func (m *Manager) startPreview(ctx context.Context, req Request) (context.Context, func()) {
	pctx, cancel := context.WithCancelCause(ctx)
	if req.ID == "" {
		return pctx, func() { cancel(nil) }
	}
	key := req.Key + "\x00" + req.ID
	slot := &previewSlot{cancel: cancel}
	m.mu.Lock()
	old := m.preview[key]
	m.preview[key] = slot
	m.mu.Unlock()
	if old != nil {
		old.cancel(ErrSuperseded)
	}
	return pctx, func() {
		m.mu.Lock()
		if m.preview[key] == slot {
			delete(m.preview, key)
		}
		m.mu.Unlock()
		cancel(nil)
	}
}

type yieldingReadCloser struct {
	rc      io.ReadCloser
	mgr     *Manager
	counter *atomic.Int64
	readAcc int
}

func (y *yieldingReadCloser) Read(p []byte) (int, error) {
	n, err := y.rc.Read(p)
	if n > 0 {
		y.readAcc += n
		if y.readAcc >= 64<<10 {
			y.readAcc = 0
			y.mgr.maybeYield(y.counter)
		}
	}
	return n, err
}

func (y *yieldingReadCloser) Close() error { return y.rc.Close() }

// extracted is an inner file taken out of its nested archives.
type extracted struct {
	ent  Entry
	data []byte
	sp   *spoolFile
}

func (m *Manager) openEntry(ctx context.Context, req Request, yieldCounter *atomic.Int64) (io.ReadCloser, Entry, error) {
	segments, err := parseInnerPath(req.Inner, m.limits.MaxDepth)
	if err != nil {
		return nil, Entry{}, err
	}
	f, fi, err := openPackage(req.DiskPath)
	if err != nil {
		return nil, Entry{}, err
	}
	target, ent, direct, err := openDirect(f, fi.Size(), segments, m.limits)
	if err == nil && direct {
		rc, oerr := target.Open()
		if oerr == nil {
			// Guard against lying zip headers: never stream beyond the declared size.
			return &chainedReadCloser{
				Reader:  io.LimitReader(rc, max(0, int64(target.UncompressedSize64))),
				closers: []io.Closer{rc, f},
			}, ent, nil
		}
		err = oerr
	}
	if err != nil {
		_ = f.Close()
		return nil, Entry{}, err
	}
	defer f.Close()

	t := req.ticket()
	o := m.newOp(ctx, t, req.DiskPath, fi)
	if req.Wait > 0 {
		o.wait = req.Wait
	}
	if yieldCounter != nil {
		o.yields = yieldCounter
	}
	defer m.trackOpening(o, req)()
	key := "out\x00" + o.disk + "\x00" + strings.Join(segments, ArchiveSep)
	for {
		mine := false
		v, err := m.flights.do(ctx, m.queue, key, t, func(err error) bool {
			return gaveUp(err) || errors.Is(err, ErrQueueTimeout)
		}, func() (any, error) {
			mine = true
			return m.extract(o, f, fi.Size(), segments, key)
		})
		if err != nil {
			return nil, Entry{}, err
		}
		x := v.(*extracted)
		if x.sp == nil {
			return io.NopCloser(bytes.NewReader(x.data)), x.ent, nil
		}
		if mine || m.spool.ref(x.sp) {
			return &spoolReader{
				Reader: io.NewSectionReader(x.sp.f, 0, x.sp.size),
				done:   func() { m.spool.unref(x.sp) },
			}, x.ent, nil
		}
	}
}

// extract takes one file out of its nested archives while holding a slot.
func (m *Manager) extract(o *op, f *os.File, size int64, segments []string, key string) (*extracted, error) {
	defer o.close()
	if err := o.enter(o.wait); err != nil {
		return nil, err
	}
	zf, ent, err := o.locate(f, size, segments)
	if err != nil {
		return nil, err
	}
	if zf.UncompressedSize64 > m.limits.MaxNested {
		return nil, ErrTooLarge
	}
	if zf.UncompressedSize64 <= smallEntryBytes {
		data := make([]byte, 0, zf.UncompressedSize64)
		err := o.copyEntry(zf, func(p []byte) error { data = append(data, p...); return nil })
		return &extracted{ent: ent, data: data}, err
	}
	sp, err := o.unpackAs(zf, key, true)
	if err != nil {
		return nil, err
	}
	return &extracted{ent: ent, sp: sp}, nil
}

// trackOpening lets the page show "正在排队" while a file is prepared.
func (m *Manager) trackOpening(o *op, req Request) func() {
	key := openingKey(normalizeRel(req.RelPath), req.Inner)
	st := &BuildStatus{State: "building", Message: "正在读取…"}
	m.mu.Lock()
	m.opening[key] = st
	m.mu.Unlock()
	o.onQueue = func(waiting bool) {
		m.mu.Lock()
		setQueued(st, waiting)
		m.mu.Unlock()
	}
	return func() {
		m.mu.Lock()
		if m.opening[key] == st {
			delete(m.opening, key)
		}
		m.mu.Unlock()
	}
}

type spoolReader struct {
	io.Reader
	once sync.Once
	done func()
}

func (r *spoolReader) Close() error {
	r.once.Do(r.done)
	return nil
}

type chainedReadCloser struct {
	io.Reader
	closers []io.Closer
}

func (c *chainedReadCloser) Close() error {
	var firstErr error
	for _, cl := range c.closers {
		if err := cl.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// entryFromIndex looks an inner file up in the index already in memory.
func (m *Manager) entryFromIndex(relPath string, fi os.FileInfo, inner string) (Entry, bool) {
	idx := m.cached(relPath, fi)
	if idx == nil {
		return Entry{}, false
	}
	for _, e := range idx.Entries {
		if e.Path == inner && !e.IsDir && !e.Blocked {
			return e, true
		}
	}
	return Entry{}, false
}

// describe answers a preview request that needs no content.
func describe(cls PreviewClass, ent Entry) PreviewResult {
	if cls.Kind == "pdf" || cls.Kind == "image" {
		return PreviewResult{Kind: cls.Kind, MIMEType: cls.MIMEType, Previewable: true, TotalBytes: ent.Size}
	}
	return PreviewResult{
		Kind:       "unsupported",
		TotalBytes: ent.Size,
		Reason:     "暂不支持此文件类型预览，请下载完整文件查看",
	}
}

// PreviewClass classifies how a filename should be previewed.
type PreviewClass struct {
	Kind     string // "text" | "pdf" | "image" | "unsupported"
	Language string
	MIMEType string
}

// ClassifyPreview determines the preview mode for a filename (N9-04).
// Explicitly excludes docx/xlsx and class decompilation.
func ClassifyPreview(name string) PreviewClass {
	ext := strings.ToLower(path.Ext(name))
	if ext == "" || ext == strings.ToLower(name) {
		// Well-known text files without an extension.
		switch strings.ToUpper(name) {
		case "LICENSE", "NOTICE", "README", "CHANGELOG", "VERSION", "INDEX.LIST", "DOCKERFILE", "MAKEFILE":
			return PreviewClass{Kind: "text", Language: "txt", MIMEType: "text/plain; charset=utf-8"}
		}
	}
	switch ext {
	case ".js", ".css", ".java", ".jsp", ".vm", ".ftl", ".py", ".groovy", ".ts", ".vue", ".c", ".h", ".go",
		".list", ".lst", ".out", ".err", ".md5", ".sha1", ".sha256", ".vbs", ".ps1", ".tld", ".dtd":
		return PreviewClass{Kind: "text", Language: "txt", MIMEType: "text/plain; charset=utf-8"}
	case ".txt", ".log", ".md", ".csv":
		return PreviewClass{Kind: "text", Language: strings.TrimPrefix(ext, "."), MIMEType: "text/plain; charset=utf-8"}
	case ".sql", ".ddl", ".prc", ".pck", ".pkb", ".pks", ".fnc", ".trg":
		return PreviewClass{Kind: "text", Language: "sql", MIMEType: "text/plain; charset=utf-8"}
	case ".xml", ".xsd", ".xsl", ".xslt", ".wsdl", ".html", ".htm", ".xhtml":
		return PreviewClass{Kind: "text", Language: "xml", MIMEType: "text/plain; charset=utf-8"}
	case ".yml", ".yaml":
		return PreviewClass{Kind: "text", Language: "yaml", MIMEType: "text/plain; charset=utf-8"}
	case ".properties", ".ini", ".conf", ".cfg", ".mf", ".factories", ".imports", ".env", ".toml":
		return PreviewClass{Kind: "text", Language: "properties", MIMEType: "text/plain; charset=utf-8"}
	case ".json":
		return PreviewClass{Kind: "text", Language: "json", MIMEType: "text/plain; charset=utf-8"}
	case ".sh", ".bat", ".cmd":
		return PreviewClass{Kind: "text", Language: "shell", MIMEType: "text/plain; charset=utf-8"}
	case ".pdf":
		return PreviewClass{Kind: "pdf", MIMEType: "application/pdf"}
	case ".png":
		return PreviewClass{Kind: "image", MIMEType: "image/png"}
	case ".jpg", ".jpeg":
		return PreviewClass{Kind: "image", MIMEType: "image/jpeg"}
	case ".gif":
		return PreviewClass{Kind: "image", MIMEType: "image/gif"}
	case ".webp":
		return PreviewClass{Kind: "image", MIMEType: "image/webp"}
	case ".bmp":
		return PreviewClass{Kind: "image", MIMEType: "image/bmp"}
	default:
		return PreviewClass{Kind: "unsupported"}
	}
}

// PreviewEntry reads up to 2 MiB of a text entry (UTF-8, GBK or UTF-16),
// or returns native preview metadata for PDF/image, or unsupported for binaries/docx/xlsx/class.
// Per G5, text extraction takes a normal slot and yields when downloads >= 20.
func (m *Manager) PreviewEntry(ctx context.Context, req Request) (PreviewResult, Entry, error) {
	segments, err := parseInnerPath(req.Inner, m.limits.MaxDepth)
	if err != nil {
		return PreviewResult{}, Entry{}, err
	}
	pctx, done := m.startPreview(ctx, req)
	defer done()
	f, fi, err := openPackage(req.DiskPath)
	if err != nil {
		return PreviewResult{}, Entry{}, err
	}
	defer f.Close()

	cls := ClassifyPreview(path.Base(segments[len(segments)-1]))
	if cls.Kind != "text" {
		// Only the metadata is needed: the index usually has it.
		if ent, ok := m.entryFromIndex(normalizeRel(req.RelPath), fi, strings.Join(segments, ArchiveSep)); ok {
			return describe(cls, ent), ent, nil
		}
	}

	o := m.newOp(pctx, req.ticket(), req.DiskPath, fi)
	defer o.close()
	defer m.trackOpening(o, req)()
	if err := o.enter(o.wait); err != nil {
		return PreviewResult{}, Entry{}, err
	}
	m.maybeYield(&m.previewYields)
	zf, ent, err := o.locate(f, fi.Size(), segments)
	if err != nil {
		return PreviewResult{}, Entry{}, err
	}
	if cls.Kind != "text" {
		return describe(cls, ent), ent, nil
	}
	rc, err := zf.Open()
	if err != nil {
		return PreviewResult{}, Entry{}, err
	}
	defer rc.Close()

	// Text preview: read up to MaxPreviewBytes + 1 byte in 64 KiB chunks, yielding per G5.
	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	limR := io.LimitReader(rc, min(MaxPreviewBytes+1, int64(min(ent.Size, 1<<40))))
	for {
		if err := o.check(); err != nil {
			return PreviewResult{}, ent, err
		}
		m.maybeYield(&m.previewYields)
		n, rerr := limR.Read(chunk)
		if n > 0 {
			_, _ = buf.Write(chunk[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return PreviewResult{}, ent, rerr
		}
	}
	raw := buf.Bytes()
	truncated := false
	if len(raw) > MaxPreviewBytes {
		truncated = true
		raw = raw[:MaxPreviewBytes]
	}
	if ent.Size > MaxPreviewBytes {
		truncated = true
	}

	text, enc := textenc.Decode(raw, truncated)
	return PreviewResult{
		Kind:         "text",
		Language:     cls.Language,
		Encoding:     enc,
		MIMEType:     cls.MIMEType,
		Previewable:  true,
		Truncated:    truncated,
		PreviewBytes: int64(len(raw)),
		TotalBytes:   ent.Size,
		Content:      text,
	}, ent, nil
}

// checkEntrySafety looks for zip bombs, before anything is unpacked.
func checkEntrySafety(comp, uncomp uint64, lim Limits) string {
	if uncomp >= lim.RatioCheckMinBytes {
		if comp == 0 || uncomp/comp > lim.MaxCompressionRatio {
			ratio := uint64(0)
			if comp > 0 {
				ratio = uncomp / comp
			}
			return fmt.Sprintf("这里没展开：检测到高压缩比样本（约 %d:1），已拦截", ratio)
		}
	}
	return ""
}

// sanitizeZipEntryName normalizes an entry name and rejects path traversal or absolute paths.
func sanitizeZipEntryName(raw string) (string, bool) {
	if strings.ContainsRune(raw, 0) {
		return "", false
	}
	s := strings.ReplaceAll(raw, "\\", "/")
	s = strings.TrimSuffix(s, "/")
	// A folder whose name ends in "!" would read as a nested archive.
	s = strings.ReplaceAll(s, ArchiveSep, "%21/")
	if s == "" {
		return "", true
	}
	if strings.HasPrefix(s, "/") {
		return "", false
	}
	// Reject Windows drive prefix like C:foo
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return "", false
	}
	parts := strings.Split(s, "/")
	if len(parts) > maxPathLevels {
		return "", false
	}
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", false
		}
		out = append(out, seg)
	}
	return strings.Join(out, "/"), true
}

func parseInnerPath(inner string, maxDepth int) ([]string, error) {
	if inner == "" || strings.ContainsRune(inner, 0) {
		return nil, ErrInvalidInner
	}
	rawSegs := strings.Split(inner, ArchiveSep)
	if len(rawSegs) > maxDepth {
		return nil, ErrDepthExceeded
	}
	out := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		clean, ok := sanitizeZipEntryName(seg)
		if !ok || clean == "" {
			return nil, ErrInvalidInner
		}
		out = append(out, clean)
	}
	return out, nil
}

func normalizeRel(rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	return strings.Trim(rel, "/")
}
