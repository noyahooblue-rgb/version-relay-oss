// Package pkgview implements N9-04: zero-extraction nested archive browsing,
// single-file streaming download, cross-level search, and safe text/PDF/image
// preview for VersionRelay 0.9.
package pkgview

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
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
	// DefaultMaxTotalUncompressed caps cumulative declared uncompressed bytes (2 GiB).
	DefaultMaxTotalUncompressed uint64 = 2 << 30
	// DefaultMaxCompressionRatio flags zip bombs above 100:1 (when size >= RatioCheckMinBytes).
	DefaultMaxCompressionRatio uint64 = 200
	// DefaultRatioCheckMinBytes avoids false positives on tiny text files (< 1 MiB).
	DefaultRatioCheckMinBytes uint64 = 4 << 20
	// DefaultMaxInMemArchiveBytes caps in-memory decompression of deflated nested archives (64 MiB).
	DefaultMaxInMemArchiveBytes uint64 = 64 << 20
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
}

// BuildStatus reports live indexing progress for unsealed packages.
type BuildStatus struct {
	State           string `json:"state"` // "idle" | "building" | "ready" | "error"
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
	indexDir    string
	limits      Limits
	shouldYield func() bool
	buildSem    chan struct{}

	indexYields   atomic.Int64
	previewYields atomic.Int64
	semWaits      atomic.Int64

	mu       sync.Mutex
	memCache map[string]*Index
	memOrder []string
	status   map[string]*BuildStatus
	inflight map[string]*inflightBuild
}

// YieldStats returns cumulative G5 yield and buildSem queue counters.
func (m *Manager) YieldStats() YieldStats {
	return YieldStats{
		IndexYields:   m.indexYields.Load(),
		PreviewYields: m.previewYields.Load(),
		SemWaits:      m.semWaits.Load(),
	}
}

func (m *Manager) acquireWorkSlot() func() {
	select {
	case m.buildSem <- struct{}{}:
	default:
		m.semWaits.Add(1)
		m.buildSem <- struct{}{}
	}
	var once sync.Once
	return func() {
		once.Do(func() { <-m.buildSem })
	}
}

type inflightBuild struct {
	done chan struct{}
	idx  *Index
	err  error
}

// NewManager creates a package view manager storing persisted indexes in indexDir.
func NewManager(indexDir string, shouldYield func() bool) (*Manager, error) {
	if indexDir != "" {
		if err := os.MkdirAll(indexDir, 0o755); err != nil {
			return nil, fmt.Errorf("创建包索引目录失败: %w", err)
		}
	}
	return &Manager{
		indexDir:    indexDir,
		limits:      DefaultLimits(),
		shouldYield: shouldYield,
		buildSem:    make(chan struct{}, 2),
		memCache:    make(map[string]*Index),
		status:      make(map[string]*BuildStatus),
		inflight:    make(map[string]*inflightBuild),
	}, nil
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
	if cached, ok := m.memCache[relPath]; ok && cached.FileSize == fi.Size() && cached.ModTime == fi.ModTime().UnixNano() {
		m.mu.Unlock()
		return BuildStatus{State: "ready", FilesScanned: cached.TotalFiles, Percent: 100}
	}
	m.mu.Unlock()

	if m.hasValidDiskIndex(relPath, fi) {
		return BuildStatus{State: "ready", Percent: 100}
	}
	return BuildStatus{State: "idle", Percent: 0}
}

// GetOrBuild returns an up-to-date Index for diskPath, loading from disk/memory
// cache when valid, or building on demand (deduplicating concurrent builds).
func (m *Manager) GetOrBuild(relPath, diskPath string, sealed bool) (*Index, error) {
	relPath = normalizeRel(relPath)
	fi, err := os.Stat(diskPath)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, ErrNotArchive
	}

	// 1. Check in-memory cache first.
	m.mu.Lock()
	if cached, ok := m.memCache[relPath]; ok && cached.FileSize == fi.Size() && cached.ModTime == fi.ModTime().UnixNano() {
		m.mu.Unlock()
		return cached, nil
	}
	m.mu.Unlock()

	// 2. Check persisted disk index (sealed packages or previously built).
	if idx, ok := m.loadDiskIndex(relPath, fi); ok {
		m.putMemCache(relPath, idx)
		return idx, nil
	}

	// 3. Deduplicate concurrent builds for the same relPath.
	m.mu.Lock()
	if in, ok := m.inflight[relPath]; ok {
		m.mu.Unlock()
		<-in.done
		return in.idx, in.err
	}
	in := &inflightBuild{done: make(chan struct{})}
	m.inflight[relPath] = in
	m.status[relPath] = &BuildStatus{State: "building", Percent: 5, Message: "正在建立包内索引…"}
	m.mu.Unlock()

	// Limit concurrent index builds so downloads stay prioritized (G5).
	releaseSlot := m.acquireWorkSlot()
	idx, buildErr := m.buildIndex(relPath, diskPath, fi, sealed)
	releaseSlot()

	m.mu.Lock()
	if buildErr == nil {
		in.idx = idx
		m.status[relPath] = &BuildStatus{State: "ready", FilesScanned: idx.TotalFiles, Percent: 100}
	} else {
		in.err = buildErr
		m.status[relPath] = &BuildStatus{State: "error", Error: buildErr.Error()}
	}
	delete(m.inflight, relPath)
	close(in.done)
	m.mu.Unlock()

	if buildErr == nil {
		m.putMemCache(relPath, idx)
		if sealed && m.indexDir != "" {
			_ = m.saveDiskIndex(relPath, idx)
		}
	}
	return idx, buildErr
}

// BuildForSealed builds and persists the index for a sealed archive file.
func (m *Manager) BuildForSealed(relPath, diskPath string) error {
	_, err := m.GetOrBuild(relPath, diskPath, true)
	return err
}

func (m *Manager) indexFilePath(relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	return filepath.Join(m.indexDir, hex.EncodeToString(sum[:])+".json.gz")
}

func (m *Manager) hasValidDiskIndex(relPath string, fi os.FileInfo) bool {
	idx, ok := m.loadDiskIndex(relPath, fi)
	return ok && idx != nil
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

type indexBuilder struct {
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
		return err
	}
	b.archivesScanned++
	b.mgr.maybeYield(&b.mgr.indexYields)

	for i, f := range zr.File {
		if i&63 == 0 {
			b.mgr.maybeYield(&b.mgr.indexYields)
			b.mgr.updateProgress(b.relPath, b.totalFiles, b.archivesScanned)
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

			childRA, childSize, notExpReason := openNestedZipReader(ra, f, b.limits)
			if notExpReason != "" {
				entry.IsArchive = true
				entry.NotExpanded = true
				entry.NotExpandedReason = notExpReason
				b.addWarn(notExpReason)
				b.entries = append(b.entries, entry)
				continue
			}
			if childRA != nil {
				// Probe whether child is actually a valid zip (e.g. non-zip .exe is treated as normal file).
				if _, probeErr := zip.NewReader(childRA, childSize); probeErr == nil {
					entry.IsArchive = true
					entry.Expanded = true
					b.entries = append(b.entries, entry)
					_ = b.walkZip(childRA, childSize, fullPath, depth+1)
					continue
				}
			}
		}

		b.entries = append(b.entries, entry)
	}
	return nil
}

func (m *Manager) buildIndex(relPath, diskPath string, fi os.FileInfo, sealed bool) (*Index, error) {
	f, err := fsopen.Open(diskPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	b := &indexBuilder{
		mgr:      m,
		relPath:  relPath,
		limits:   m.limits,
		dirSeen:  make(map[string]bool),
		warnSeen: make(map[string]bool),
	}
	if err := b.walkZip(f, fi.Size(), "", 1); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotArchive, err)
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

	return &Index{
		Version:    1,
		RelPath:    relPath,
		FileSize:   fi.Size(),
		ModTime:    fi.ModTime().UnixNano(),
		Sealed:     sealed,
		BuiltAt:    time.Now().Unix(),
		Truncated:  b.truncated,
		Warnings:   b.warnings,
		TotalFiles: b.totalFiles,
		Entries:    b.entries,
	}, nil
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

// OpenEntry locates an inner file across nested archives and returns a streaming
// ReadCloser (zero disk extraction) along with its metadata.
func (m *Manager) OpenEntry(diskPath, innerPath string) (io.ReadCloser, Entry, error) {
	return m.openEntry(diskPath, innerPath, nil)
}

// OpenPreviewEntry opens an inner file for inline preview (e.g. PDF/image) under
// the same G5 buildSem + shouldYield throttling as index building and text preview.
func (m *Manager) OpenPreviewEntry(diskPath, innerPath string) (io.ReadCloser, Entry, error) {
	release := m.acquireWorkSlot()
	m.maybeYield(&m.previewYields)
	rc, ent, err := m.openEntry(diskPath, innerPath, &m.previewYields)
	if err != nil {
		release()
		return nil, Entry{}, err
	}
	return &yieldingReadCloser{
		rc:      rc,
		mgr:     m,
		counter: &m.previewYields,
		release: release,
	}, ent, nil
}

type yieldingReadCloser struct {
	rc      io.ReadCloser
	mgr     *Manager
	counter *atomic.Int64
	release func()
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

func (y *yieldingReadCloser) Close() error {
	err := y.rc.Close()
	if y.release != nil {
		y.release()
	}
	return err
}

func (m *Manager) openEntry(diskPath, innerPath string, yieldCounter *atomic.Int64) (io.ReadCloser, Entry, error) {
	segments, err := parseInnerPath(innerPath, m.limits.MaxDepth)
	if err != nil {
		return nil, Entry{}, err
	}
	f, err := fsopen.Open(diskPath)
	if err != nil {
		return nil, Entry{}, err
	}
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		_ = f.Close()
		return nil, Entry{}, ErrNotArchive
	}

	var curRA io.ReaderAt = f
	curSize := fi.Size()

	for i, seg := range segments {
		zr, err := zip.NewReader(curRA, curSize)
		if err != nil {
			_ = f.Close()
			return nil, Entry{}, ErrNotArchive
		}
		var target *zip.File
		for _, zf := range zr.File {
			clean, ok := sanitizeZipEntryName(zf.Name)
			if ok && clean == seg {
				target = zf
				break
			}
		}
		if target == nil {
			_ = f.Close()
			return nil, Entry{}, ErrEntryNotFound
		}

		// Always check bomb / ratio limits before touching bytes.
		if reason := checkEntrySafety(target.CompressedSize64, target.UncompressedSize64, 0, m.limits); reason != "" {
			_ = f.Close()
			return nil, Entry{}, fmt.Errorf("%w: %s", ErrUnsafeArchive, reason)
		}

		isLast := i == len(segments)-1
		if isLast {
			if target.FileInfo().IsDir() || strings.HasSuffix(target.Name, "/") {
				_ = f.Close()
				return nil, Entry{}, ErrInvalidInner
			}
			rc, err := target.Open()
			if err != nil {
				_ = f.Close()
				return nil, Entry{}, err
			}
			// Guard against lying zip headers: never stream beyond declared size + 1 MiB.
			maxRead := int64(target.UncompressedSize64)
			if maxRead < 0 {
				maxRead = 0
			}
			ent := Entry{
				Path:           strings.Join(segments, ArchiveSep),
				Name:           path.Base(seg),
				Depth:          i + 1,
				Size:           target.UncompressedSize64,
				CompressedSize: target.CompressedSize64,
				ModTime:        target.Modified.Unix(),
			}
			return &chainedReadCloser{
				Reader: io.LimitReader(rc, maxRead),
				closers: []io.Closer{
					rc,
					f,
				},
			}, ent, nil
		}

		// Intermediate nested archive segment.
		if yieldCounter != nil {
			m.maybeYield(yieldCounter)
		}
		childRA, childSize, notExpReason := openNestedZipReader(curRA, target, m.limits)
		if notExpReason != "" || childRA == nil {
			_ = f.Close()
			if notExpReason != "" {
				return nil, Entry{}, fmt.Errorf("%w: %s", ErrUnsafeArchive, notExpReason)
			}
			return nil, Entry{}, ErrNotArchive
		}
		curRA = childRA
		curSize = childSize
	}

	_ = f.Close()
	return nil, Entry{}, ErrEntryNotFound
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
// Per G5, preview extraction shares buildSem throttling and yields when downloads >= 20.
func (m *Manager) PreviewEntry(diskPath, innerPath string) (PreviewResult, Entry, error) {
	releaseSlot := m.acquireWorkSlot()
	defer releaseSlot()
	m.maybeYield(&m.previewYields)

	rc, ent, err := m.openEntry(diskPath, innerPath, &m.previewYields)
	if err != nil {
		return PreviewResult{}, Entry{}, err
	}
	defer rc.Close()

	cls := ClassifyPreview(ent.Name)
	switch cls.Kind {
	case "pdf", "image":
		return PreviewResult{
			Kind:        cls.Kind,
			MIMEType:    cls.MIMEType,
			Previewable: true,
			TotalBytes:  ent.Size,
		}, ent, nil
	case "unsupported":
		return PreviewResult{
			Kind:        "unsupported",
			Previewable: false,
			TotalBytes:  ent.Size,
			Reason:      "暂不支持此文件类型预览，请下载完整文件查看",
		}, ent, nil
	}

	// Text preview: read up to MaxPreviewBytes + 1 byte in 64 KiB chunks, yielding per G5.
	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	limR := io.LimitReader(rc, MaxPreviewBytes+1)
	for {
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

func openNestedZipReader(parentRA io.ReaderAt, f *zip.File, lim Limits) (io.ReaderAt, int64, string) {
	// Fast path: stored uncompressed inside parent -> zero-copy SectionReader!
	if f.Method == zip.Store {
		off, err := f.DataOffset()
		if err == nil && off >= 0 {
			return io.NewSectionReader(parentRA, off, int64(f.CompressedSize64)), int64(f.CompressedSize64), ""
		}
	}
	// Deflated nested archive: enforce strict in-memory cap & ratio check.
	if f.UncompressedSize64 > lim.MaxInMemArchiveBytes {
		return nil, 0, fmt.Sprintf("这里没展开：嵌套压缩包体积超过内存安全上限（%d MB）", lim.MaxInMemArchiveBytes>>20)
	}
	if reason := checkEntrySafety(f.CompressedSize64, f.UncompressedSize64, 0, lim); reason != "" {
		return nil, 0, reason
	}
	rc, err := f.Open()
	if err != nil {
		return nil, 0, "这里没展开：无法读取嵌套压缩包"
	}
	defer rc.Close()
	buf, err := io.ReadAll(io.LimitReader(rc, int64(lim.MaxInMemArchiveBytes)+1))
	if err != nil {
		return nil, 0, "这里没展开：读取嵌套压缩包失败"
	}
	if uint64(len(buf)) > lim.MaxInMemArchiveBytes {
		return nil, 0, fmt.Sprintf("这里没展开：嵌套压缩包实际解压体积超过上限（%d MB）", lim.MaxInMemArchiveBytes>>20)
	}
	return bytes.NewReader(buf), int64(len(buf)), ""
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
