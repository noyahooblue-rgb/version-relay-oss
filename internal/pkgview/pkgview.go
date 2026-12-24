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
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"

	"version-relay/internal/atomicfile"
	"version-relay/internal/fsopen"
)

const (
	// ArchiveSep separates nested archive layers in logical inner paths,
	// matching tools/samplepkg/make_sample.py and expected-diff.md.
	ArchiveSep = "!/"

	// DefaultMaxDepth is the default maximum nested archive depth (N9-04).
	DefaultMaxDepth = 5
	// DefaultMaxFiles caps indexed entries per package to prevent zip-flooding.
	DefaultMaxFiles = 50000
	// DefaultMaxTotalUncompressed caps cumulative declared uncompressed bytes (4 GiB).
	// Every nesting level counts again, so a 384 MB archive two levels
	// down already adds more than twice its size.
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
)

// Limits controls safety bounds during archive indexing and extraction.
type Limits struct {
	MaxDepth             int
	MaxFiles             int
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
	Depth             int    `json:"depth"`
	Size              uint64 `json:"size"`
	CompressedSize    uint64 `json:"compressed_size,omitempty"`
	ModTime           int64  `json:"mod_time,omitempty"`
}

// Index is the persisted or temporary directory index of a single archive file.
type Index struct {
	Version    int      `json:"version"`
	RelPath    string   `json:"rel_path"`
	FileSize   int64    `json:"file_size"`
	ModTime    int64    `json:"mod_time"`
	Sealed     bool     `json:"sealed"`
	BuiltAt    int64    `json:"built_at"`
	Truncated  bool     `json:"truncated,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	TotalFiles int      `json:"total_files"`
	Entries    []Entry  `json:"entries"`
	// MaxNested is the preview limit the index was built with (Version 2).
	MaxNested uint64 `json:"max_nested,omitempty"`
	// retryAt is set when something was left out for a passing reason:
	// the index is not stored and is built again after this time.
	retryAt time.Time
}

// indexVersion 2 records the limit the index was built with.
const indexVersion = 2

// outdated reports whether an index left something closed under limits
// other than today's. Everything else stays valid, so changing the limit
// does not rebuild every package.
func (idx *Index) outdated(lim Limits) bool {
	if idx.Version >= indexVersion && idx.MaxNested == lim.MaxNested {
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
	Encoding     string `json:"encoding,omitempty"` // "UTF-8" | "GBK"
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
	default:
		return err.Error()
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
	_, err = zip.NewReader(f, fi.Size())
	return err == nil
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
	totalFiles      int
	archivesScanned int
	totalUncomp     uint64
	truncated       bool
}

func (b *indexBuilder) addWarn(msg string) {
	if !b.warnSeen[msg] {
		b.warnSeen[msg] = true
		b.warnings = append(b.warnings, msg)
	}
}

func (b *indexBuilder) ensureDirs(prefix, innerDir string, depth int) {
	if innerDir == "" || innerDir == "." {
		return
	}
	parts := strings.Split(innerDir, "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		parent := prefix
		if cur != "" {
			if prefix != "" {
				parent = prefix + ArchiveSep + cur
			} else {
				parent = cur
			}
			cur = cur + "/" + seg
		} else {
			cur = seg
		}
		full := cur
		if prefix != "" {
			full = prefix + ArchiveSep + cur
		}
		if b.dirSeen[full] {
			continue
		}
		b.dirSeen[full] = true
		b.entries = append(b.entries, Entry{
			Path:   full,
			Parent: parent,
			Name:   seg,
			IsDir:  true,
			Depth:  depth,
		})
	}
}

func (b *indexBuilder) walkZip(ra io.ReaderAt, size int64, prefix string, depth int) error {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotArchive, err)
	}
	b.archivesScanned++
	b.mgr.maybeYield(&b.mgr.indexYields)

	for i, f := range zr.File {
		if i&63 == 0 {
			b.mgr.maybeYield(&b.mgr.indexYields)
			b.mgr.updateProgress(b.relPath, b.totalFiles, b.archivesScanned)
			if err := b.op.check(); err != nil {
				return err
			}
		}
		if b.totalFiles >= b.limits.MaxFiles {
			b.truncated = true
			b.addWarn(fmt.Sprintf("这里没展开：条目数超过上限（%d），其余条目已省略", b.limits.MaxFiles))
			return nil
		}

		cleanName, ok := sanitizeZipEntryName(f.Name)
		if !ok {
			b.addWarn("已忽略含非法越界路径的条目")
			continue
		}
		if cleanName == "" {
			continue
		}

		isDir := f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/")
		fullPath := cleanName
		if prefix != "" {
			fullPath = prefix + ArchiveSep + cleanName
		}

		dirPart := path.Dir(cleanName)
		if dirPart == "." {
			dirPart = ""
		}
		if dirPart != "" {
			b.ensureDirs(prefix, dirPart, depth)
		}
		parent := prefix
		if dirPart != "" {
			if prefix != "" {
				parent = prefix + ArchiveSep + dirPart
			} else {
				parent = dirPart
			}
		}

		if isDir {
			if !b.dirSeen[fullPath] {
				b.dirSeen[fullPath] = true
				b.entries = append(b.entries, Entry{
					Path:    fullPath,
					Parent:  parent,
					Name:    path.Base(cleanName),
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
			Name:           path.Base(cleanName),
			IsDir:          false,
			Depth:          depth,
			Size:           f.UncompressedSize64,
			CompressedSize: f.CompressedSize64,
			ModTime:        f.Modified.Unix(),
		}

		// Bomb / ratio check BEFORE any decompression.
		if reason := checkEntrySafety(f.CompressedSize64, f.UncompressedSize64, b.totalUncomp, b.limits); reason != "" {
			entry.Blocked = true
			entry.NotExpanded = true
			entry.NotExpandedReason = reason
			b.addWarn(reason)
			b.entries = append(b.entries, entry)
			continue
		}
		b.totalUncomp += f.UncompressedSize64

		// Check if nested archive.
		if IsArchiveCandidate(entry.Name) {
			if depth >= b.limits.MaxDepth {
				entry.IsArchive = true
				entry.NotExpanded = true
				entry.NotExpandedReason = fmt.Sprintf("这里没展开：超过最大嵌套层数上限（%d 层）", b.limits.MaxDepth)
				b.entries = append(b.entries, entry)
				continue
			}

			child, err := b.op.open(ra, f, fullPath)
			var skip *skipError
			if errors.As(err, &skip) {
				entry.IsArchive = true
				entry.NotExpanded = true
				entry.NotExpandedReason = skip.reason
				b.tempSkip = b.tempSkip || skip.temp
				b.addWarn(skip.reason)
				b.entries = append(b.entries, entry)
				continue
			}
			if err != nil {
				return err
			}
			// Probe whether child is actually a valid zip (e.g. non-zip .exe is treated as normal file).
			if _, probeErr := zip.NewReader(child, child.size); probeErr == nil {
				entry.IsArchive = true
				entry.Expanded = true
				b.entries = append(b.entries, entry)
				if err := b.walkZip(child, child.size, fullPath, depth+1); err != nil {
					return err
				}
				b.op.pop()
				if err := b.op.giveWay(); err != nil {
					return err
				}
				continue
			}
			b.op.pop()
		}

		b.entries = append(b.entries, entry)
	}
	return nil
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
	}
	if err := b.walkZip(f, fi.Size(), "", 1); err != nil {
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
		TotalFiles: b.totalFiles,
		Entries:    b.entries,
	}
	if b.tempSkip {
		idx.retryAt = time.Now().Add(tempReasonRetry)
	}
	return idx, nil
}

// ListDir returns direct children of dirPath ("" for root of archive) in idx.
func ListDir(idx *Index, dirPath string) []Entry {
	dirPath = strings.Trim(strings.TrimSpace(dirPath), "/")
	dirPath = strings.TrimSuffix(dirPath, ArchiveSep)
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
	if sp := m.spool.get(key); sp != nil {
		return &extracted{ent: ent, sp: sp}, nil
	}
	sp, err := o.toSpool(zf, key, true, o.check)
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
	switch ext {
	case ".txt", ".log", ".md", ".csv":
		return PreviewClass{Kind: "text", Language: strings.TrimPrefix(ext, "."), MIMEType: "text/plain; charset=utf-8"}
	case ".sql":
		return PreviewClass{Kind: "text", Language: "sql", MIMEType: "text/plain; charset=utf-8"}
	case ".xml":
		return PreviewClass{Kind: "text", Language: "xml", MIMEType: "text/plain; charset=utf-8"}
	case ".yml", ".yaml":
		return PreviewClass{Kind: "text", Language: "yaml", MIMEType: "text/plain; charset=utf-8"}
	case ".properties", ".ini", ".conf", ".cfg":
		return PreviewClass{Kind: "text", Language: "properties", MIMEType: "text/plain; charset=utf-8"}
	case ".json":
		return PreviewClass{Kind: "text", Language: "json", MIMEType: "text/plain; charset=utf-8"}
	case ".sh", ".bat":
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

// PreviewEntry reads up to 2 MiB of a text entry (auto-detecting UTF-8 / GBK),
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

	text, enc := decodeTextAuto(raw)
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

// decodeTextAuto detects UTF-8 vs GBK automatically without mojibake.
func decodeTextAuto(raw []byte) (string, string) {
	// Strip UTF-8 BOM if present.
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		raw = raw[3:]
	}
	if utf8.Valid(raw) {
		return string(raw), "UTF-8"
	}
	decoded, err := simplifiedchinese.GBK.NewDecoder().Bytes(raw)
	if err == nil && utf8.Valid(decoded) {
		return string(decoded), "GBK"
	}
	// Fallback: replace invalid sequences cleanly as UTF-8.
	return strings.ToValidUTF8(string(raw), "\uFFFD"), "UTF-8"
}

func checkEntrySafety(comp, uncomp, accumUncomp uint64, lim Limits) string {
	if uncomp >= lim.RatioCheckMinBytes {
		if comp == 0 || uncomp/comp > lim.MaxCompressionRatio {
			ratio := uint64(0)
			if comp > 0 {
				ratio = uncomp / comp
			}
			return fmt.Sprintf("这里没展开：检测到高压缩比样本（约 %d:1），已拦截", ratio)
		}
	}
	if accumUncomp+uncomp > lim.MaxTotalUncompressed {
		return "这里没展开：累计解压总量超过安全上限，已拦截"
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
	inner = strings.TrimSpace(inner)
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
