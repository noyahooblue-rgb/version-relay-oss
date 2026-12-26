package diffstore

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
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
	maxSnapArchiveDepth  = 5
	maxSnapTextBlobBytes = 2 << 20
	maxSnapCompRatio     = 200
	minSnapRatioBytes    = 4 << 20
)

// maxSnapInMemZipBytes caps a nested archive read into memory (a var
// so tests can lower it).
var maxSnapInMemZipBytes = 64 << 20

var (
	ErrSnapshotNotFound = errors.New("未找到对应的比对快照")
	ErrReportNotFound   = errors.New("未找到对应的比对报告")
)

// FileRecord describes one file or nested archive entry recorded in a snapshot.
type FileRecord struct {
	Path            string `json:"path"`
	Size            uint64 `json:"size"`
	SHA256          string `json:"sha256"`
	IsContainer     bool   `json:"is_container,omitempty"`
	IsText          bool   `json:"is_text,omitempty"`
	HasBlob         bool   `json:"has_blob,omitempty"`
	IsOwnClass      bool   `json:"is_own_class,omitempty"`
	IsThirdPartyJar bool   `json:"is_third_party_jar,omitempty"`
	// rc5 §11.3: an entry of a third-party jar is taken from the zip
	// central directory only (never decompressed). SHA256 then holds
	// "crc32:<hex>" so older readers still see a change as a change.
	CDOnly bool   `json:"cd_only,omitempty"`
	CRC32  uint32 `json:"crc32,omitempty"`
}

// SnapshotMeta is the lightweight metadata stored in state.json for fast listing.
type SnapshotMeta struct {
	ID            string `json:"id"`
	VersionRel    string `json:"version_rel"`
	VersionName   string `json:"version_name"`
	Project       string `json:"project"`
	Batch         string `json:"batch"`
	LayerType     string `json:"layer_type"`
	Region        string `json:"region"`
	App           string `json:"app,omitempty"`
	SubVersion    string `json:"sub_version,omitempty"`
	ChainKey      string `json:"chain_key"`
	Unrecognized  bool   `json:"unrecognized,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	SealedAt      int64  `json:"sealed_at,omitempty"`
	Seq           int64  `json:"seq"`
	Source        string `json:"source"` // "seal" | "baseline_upload"
	Production    bool   `json:"production,omitempty"`
	ProductionBy  string `json:"production_by,omitempty"`
	ProductionAt  int64  `json:"production_at,omitempty"`
	FileCount     int    `json:"file_count"`
	DeltaBytes    int64  `json:"delta_bytes"`    // new deduplicated bytes written on disk for this snapshot
	SnapshotBytes int64  `json:"snapshot_bytes"` // size of snapshots/<id>.json.gz
	BlobRefs      int    `json:"blob_refs"`

	// rc5 §3.2 reuse fingerprint and §2.2 state.
	ContentDigest   string `json:"content_digest,omitempty"`  // §1.9 folder digest
	SQLVersion      int    `json:"sql_version,omitempty"`     // SQLRulesVersion at capture
	SQLConfigHash   string `json:"sql_config_hash,omitempty"` // Config.RulesHash at capture
	Superseded      bool   `json:"superseded,omitempty"`      // a newer snapshot of the same folder exists
	SourceDeletedAt int64  `json:"source_deleted_at,omitempty"`
	ResealedAt      int64  `json:"resealed_at,omitempty"` // last seal that reused this snapshot

	// rc5 §2.2(2) retention: keep | recyclable | recycled ("" = not yet evaluated).
	RetainState     string `json:"retain_state,omitempty"`
	RetainReason    string `json:"retain_reason,omitempty"`
	RecyclableSince int64  `json:"recyclable_since,omitempty"`
}

// Snapshot is the full persisted snapshot stored in snapshots/<id>.json.gz.
type Snapshot struct {
	Meta       SnapshotMeta `json:"meta"`
	Files      []FileRecord `json:"files"`
	SQLEntries []SQLEntry   `json:"sql_entries,omitempty"`
	// rc5 §4.3(2): mapper files that did not parse, and files/packages
	// the SQL scan could not cover (never silent).
	SQLUnparsable []string  `json:"sql_unparsable,omitempty"`
	SQLUnscanned  []SQLSkip `json:"sql_unscanned,omitempty"`
}

// CardSummary is the N9-07 version card diff conclusion persisted per version folder.
type CardSummary struct {
	VersionRel     string `json:"version_rel"`
	VersionName    string `json:"version_name"`
	State          string `json:"state"` // "pending" | "ready" | "failed" | "no_baseline"
	SnapshotID     string `json:"snapshot_id,omitempty"`
	Unrecognized   bool   `json:"unrecognized,omitempty"`
	ReportID       string `json:"report_id,omitempty"`
	BaselineID     string `json:"baseline_id,omitempty"`
	BaselineName   string `json:"baseline_name,omitempty"`
	AddedCount     int    `json:"added_count"`
	ModifiedCount  int    `json:"modified_count"`
	DeletedCount   int    `json:"deleted_count"`
	SQLChangeCount int    `json:"sql_change_count"`
	SummaryText    string `json:"summary_text,omitempty"`
	Error          string `json:"error,omitempty"`
	// rc6 B1: BaselineLabel names the cross-batch line ("比上批次 X",
	// "比上一次上传的同名版本", "比手动基线 X"); the SameBatch* fields
	// are the second conclusion of a 正式版本 — against the previous
	// 正式版本 of the same batch and sub-version (absent for the
	// batch's first). 功能版本 have no card at all.
	BaselineLabel         string `json:"baseline_label,omitempty"`
	SameBatchReportID     string `json:"same_batch_report_id,omitempty"`
	SameBatchBaselineID   string `json:"same_batch_baseline_id,omitempty"`
	SameBatchBaselineName string `json:"same_batch_baseline_name,omitempty"`
	SameBatchLabel        string `json:"same_batch_label,omitempty"`
	SameBatchAdded        int    `json:"same_batch_added,omitempty"`
	SameBatchModified     int    `json:"same_batch_modified,omitempty"`
	SameBatchDeleted      int    `json:"same_batch_deleted,omitempty"`
	SameBatchSQL          int    `json:"same_batch_sql,omitempty"`
	SameBatchSummary      string `json:"same_batch_summary,omitempty"`
	SameBatchError        string `json:"same_batch_error,omitempty"`
	UpdatedAt             int64  `json:"updated_at"`
}

type storeState struct {
	NextSeq           int64                   `json:"next_seq"`
	Snapshots         []SnapshotMeta          `json:"snapshots"`
	ChainBaselines    map[string]string       `json:"chain_baselines"`
	Cards             map[string]*CardSummary `json:"cards"`
	RetentionAlert    bool                    `json:"retention_alert,omitempty"`
	RetentionAlertMsg string                  `json:"retention_alert_msg,omitempty"`
}

// SpaceSummary reports snapshot storage usage and retention alert state.
type SpaceSummary struct {
	UsedBytes         int64  `json:"used_bytes"`
	MaxBytes          int64  `json:"max_bytes"`
	SnapshotCount     int    `json:"snapshot_count"`
	KeepCount         int    `json:"keep_count"`
	RecyclableCount   int    `json:"recyclable_count"`
	RecyclableBytes   int64  `json:"recyclable_bytes"`
	RecycledCount     int    `json:"recycled_count"`
	ProductionCount   int    `json:"production_count"`
	RetentionAlert    bool   `json:"retention_alert"`
	RetentionAlertMsg string `json:"retention_alert_msg,omitempty"`
}

// DroppedBaseline records a legacy ChainBaselines entry that could not be mapped
// to any valid v1.6 chain key during migration and was discarded (for audit logging).
type DroppedBaseline struct {
	OldKey     string
	BaselineID string
	Reason     string
}

// Store manages snapshots, content-addressed blobs, reports, chains, and card summaries.
type Store struct {
	dir         string
	shouldYield func() bool
	workSem     chan struct{}
	yields      atomic.Int64
	// rc5 §4.4-10: mapper parse-cache counters.
	sqlCacheHits   atomic.Int64
	sqlCacheMisses atomic.Int64
	sqlMemMu       sync.Mutex
	sqlMem         map[string]*sqlMemEntry
	sqlMemBytes    int64
	reconcileWG    sync.WaitGroup
	reconcileHook  func() // test-only hook invoked inside background reconcile before Compare

	mu               sync.RWMutex
	cfg              Config
	state            storeState
	droppedBaselines []DroppedBaseline
	mergedSuperseded int
	featureMig       FeatureMigration // rc6 B1 start-up cleanup (formal.go)

	// rc5 §2.2 retention (retention.go).
	retainMu     sync.Mutex
	now          func() time.Time // nil: time.Now (tests inject a clock)
	folderExists func(versionRel string) bool
	pins         map[string]int // blob sha -> in-flight captures (under mu)
	gcRuns       atomic.Int64

	// rc5 §12 persistence (dbstate.go): db is <data_dir>/vr.db; nil
	// only for the legacy JSON backend (tests) or when degraded.
	db            *sql.DB
	legacyJSON    bool
	degraded      bool
	degradeReason string
	migEvent      *MigrationEvent
	decompiler    *Decompiler // rc6 B5: optional Vineflower decompiler
}

// SetDecompiler attaches a Vineflower decompiler for own .class comparisons.
func (s *Store) SetDecompiler(d *Decompiler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decompiler = d
}

// Open initializes or loads a diffstore rooted at dir (e.g. <data_dir>/diff).
func Open(dir string, shouldYield func() bool) (*Store, error) {
	return openStore(dir, shouldYield, nil)
}

func openStore(dir string, shouldYield func() bool, reconcileHook func(), opts ...openOpts) (*Store, error) {
	for _, sub := range []string{"", "blobs", "snapshots", "reports"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("创建比对存储目录失败: %w", err)
		}
	}
	// Left behind when the service was killed during a baseline upload.
	left, _ := filepath.Glob(filepath.Join(dir, baselineTemp))
	for _, p := range left {
		_ = os.Remove(p)
	}
	s := &Store{
		dir:           dir,
		shouldYield:   shouldYield,
		workSem:       make(chan struct{}, 2),
		reconcileHook: reconcileHook,
		cfg:           DefaultConfig(),
		state: storeState{
			ChainBaselines: make(map[string]string),
			Cards:          make(map[string]*CardSummary),
		},
	}
	for _, o := range opts {
		s.legacyJSON = s.legacyJSON || o.legacyJSON
	}
	s.loadConfig()
	if s.legacyJSON {
		s.loadState()
	} else {
		s.openBackend()
	}
	if !s.degraded {
		s.mergeDuplicates()
		s.ReconcileLegacyChains()
	}
	return s, nil
}

// WaitReconcile waits for any background legacy-chain reconciliation goroutine to finish.
func (s *Store) WaitReconcile() {
	s.reconcileWG.Wait()
}

// TakeDroppedBaselines returns and clears orphan ChainBaselines entries discarded during startup migration.
func (s *Store) TakeDroppedBaselines() []DroppedBaseline {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.droppedBaselines) == 0 {
		return nil
	}
	out := make([]DroppedBaseline, len(s.droppedBaselines))
	copy(out, s.droppedBaselines)
	s.droppedBaselines = nil
	return out
}

// YieldCount returns the cumulative G5 yield count observed by diffstore background work.
func (s *Store) YieldCount() int64 { return s.yields.Load() }

func (s *Store) maybeYield() {
	if s.shouldYield != nil && s.shouldYield() {
		s.yields.Add(1)
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *Store) configPath() string { return filepath.Join(s.dir, "config.json") }
func (s *Store) statePath() string  { return filepath.Join(s.dir, "state.json") }

func (s *Store) loadConfig() {
	raw, err := os.ReadFile(s.configPath())
	if err != nil {
		return
	}
	c := DefaultConfig() // fields an older config.json lacks keep their defaults
	if err := json.Unmarshal(raw, &c); err == nil && c.Validate() == nil {
		s.cfg = c
	}
}

func (s *Store) loadState() {
	raw, err := os.ReadFile(s.statePath())
	if err != nil {
		return
	}
	var st storeState
	if err := json.Unmarshal(raw, &st); err == nil {
		if st.ChainBaselines == nil {
			st.ChainBaselines = make(map[string]string)
		}
		if st.Cards == nil {
			st.Cards = make(map[string]*CardSummary)
		}
		s.state = st
	}
}

func (s *Store) saveStateLocked() error {
	if s.degraded {
		return ErrDiffPaused
	}
	if s.db != nil {
		return writeStateDB(s.db, s.state)
	}
	if !s.legacyJSON {
		return errors.New("比对数据库未打开")
	}
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.statePath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, s.statePath()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Config returns a copy of the current diffstore Config.
func (s *Store) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.cfg
	cp.OwnJarPrefixes = append([]string(nil), s.cfg.OwnJarPrefixes...)
	return cp
}

// SaveConfig validates and atomically persists updated N9-05 settings.
func (s *Store) SaveConfig(c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	cleaned := make([]string, 0, len(c.OwnJarPrefixes))
	for _, p := range c.OwnJarPrefixes {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	c.OwnJarPrefixes = cleaned
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.configPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, s.configPath()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.mu.Lock()
	s.cfg = c
	s.mu.Unlock()
	return nil
}

func newShortID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) blobPath(sha string) string {
	prefix := "00"
	if len(sha) >= 2 {
		prefix = sha[:2]
	}
	return filepath.Join(s.dir, "blobs", prefix, sha+".gz")
}

func (s *Store) snapshotPath(id string) string {
	return filepath.Join(s.dir, "snapshots", id+".json.gz")
}

func (s *Store) reportPath(id string) string {
	return filepath.Join(s.dir, "reports", id+".json.gz")
}

// putBlob stores a deduplicated gzipped blob if not already present, returning
// the number of new bytes written to disk (0 if deduplicated hit).
func (s *Store) putBlob(sha string, raw []byte) (int64, error) {
	dst := s.blobPath(sha)
	if _, err := os.Stat(dst); err == nil {
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	return writeCompressed(dst, raw, "."+newShortID()+".tmp")
}

// ReadBlob retrieves a stored content-addressed blob by its SHA-256 hex.
func (s *Store) ReadBlob(sha string) ([]byte, error) {
	return readCompressed(s.blobPath(sha))
}

func (s *Store) saveSnapshotFile(snap *Snapshot) (int64, error) {
	raw, err := json.Marshal(snap)
	if err != nil {
		return 0, err
	}
	return writeCompressed(s.snapshotPath(snap.Meta.ID), raw, ".tmp")
}

// LoadSnapshot loads the full snapshot by ID from disk.
func (s *Store) LoadSnapshot(id string) (*Snapshot, error) {
	f, err := os.Open(s.snapshotPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrSnapshotNotFound
		}
		return nil, err
	}
	defer f.Close()
	raw, err := decompressFrom(f)
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// CaptureFolder captures a deduplicated snapshot of a version folder on disk.
// Source is "seal" or "baseline_upload".
func (s *Store) CaptureFolder(versionRel, absDir, source string) (*Snapshot, error) {
	return s.captureFolder(versionRel, absDir, source, "")
}

// captureFolder captures unconditionally; digest, when known (seal
// record), is stored as the content digest instead of the one computed
// from the captured files.
func (s *Store) captureFolder(versionRel, absDir, source, digest string) (*Snapshot, error) {
	if s.isDegraded() {
		return nil, ErrDiffPaused
	}
	s.workSem <- struct{}{}
	defer func() { <-s.workSem }()

	cfg := s.Config()
	project, batch, layerType, versionName := ParseLayerFromVersionRel(versionRel)
	parsed := ParseVersionName(cfg.VersionPattern, versionName)
	chainKey := ""
	if !parsed.Unrecognized {
		chainKey = MakeChainKey(project, batch, layerType, parsed.Region, parsed.App, parsed.SubVersion)
	}

	c := &snapCapturer{
		store:      s,
		cfg:        cfg,
		fromFolder: true,
		digest:     digest,
	}
	defer c.unpinAll()

	err := filepath.WalkDir(absDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".version-relay.") {
			return nil
		}
		s.maybeYield()
		relFromVer, err := filepath.Rel(absDir, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relFromVer)
		return c.addDiskFile(rel, p)
	})
	if err != nil {
		return nil, err
	}

	return s.finalizeSnapshot(c, versionRel, versionName, project, batch, layerType, parsed, chainKey, source)
}

// CaptureBaselineZip captures a deduplicated baseline snapshot directly from an
// uploaded ZIP archive without placing it in the live version storage tree.
func (s *Store) CaptureBaselineZip(versionRel string, zipBytes []byte) (*Snapshot, error) {
	if s.isDegraded() {
		return nil, ErrDiffPaused
	}
	s.workSem <- struct{}{}
	defer func() { <-s.workSem }()

	cfg := s.Config()
	project, batch, layerType, versionName := ParseLayerFromVersionRel(versionRel)
	parsed := ParseVersionName(cfg.VersionPattern, versionName)
	chainKey := ""
	if !parsed.Unrecognized {
		chainKey = MakeChainKey(project, batch, layerType, parsed.Region, parsed.App, parsed.SubVersion)
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, fmt.Errorf("上传的基线包不是有效的 ZIP 文件")
	}

	c := &snapCapturer{
		store:     s,
		cfg:       cfg,
		readLimit: maxBaselineRead,
	}
	defer c.unpinAll()
	names := entryNames(zr)
	// Strip single common top-level directory matching versionName if present.
	prefixStrip := ""
	if len(names) > 0 {
		first := names[0]
		if idx := strings.IndexByte(first, '/'); idx > 0 {
			cand := first[:idx+1]
			allMatch := true
			for _, fn := range names {
				if !strings.HasPrefix(fn, cand) {
					allMatch = false
					break
				}
			}
			if allMatch {
				prefixStrip = cand
			}
		}
	}

	for i, f := range zr.File {
		if textenc.IsDir(f, names[i]) {
			continue
		}
		s.maybeYield()
		clean := strings.TrimPrefix(names[i], prefixStrip)
		if !plainPath(clean) {
			continue
		}
		if isBombEntry(f.CompressedSize64, f.UncompressedSize64) || f.UncompressedSize64 > maxBaselineTemp {
			c.addHashed(clean, f)
			continue
		}
		if f.UncompressedSize64 > uint64(maxSnapInMemZipBytes) {
			if !c.mayRead(clean, f) {
				continue
			}
			if err := c.addViaTemp(clean, f); err != nil {
				return nil, err
			}
			continue
		}
		if !c.mayRead(clean, f) {
			continue
		}
		data, err := readEntry(f, int64(maxSnapInMemZipBytes))
		if err != nil {
			c.addCDRecord(clean, f, c.isThirdPartyJarPath(clean))
			continue
		}
		c.addMemoryFile(clean, data, 1)
	}

	return s.finalizeSnapshot(c, versionRel, versionName, project, batch, layerType, parsed, chainKey, "baseline_upload")
}

// entryNames returns the readable names of zr, without a leading slash.
func entryNames(zr *zip.Reader) []string {
	names, _ := textenc.ZipNames(zr.File)
	for i := range names {
		names[i] = strings.TrimPrefix(names[i], "/")
	}
	return names
}

// plainPath: not empty and no "..", which would point outside. Two dots
// inside a name are fine.
func plainPath(p string) bool {
	return p != "" && !slices.Contains(strings.Split(p, "/"), "..")
}

func readEntry(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errors.New("内容超过声明的大小")
	}
	return data, err
}

func (s *Store) finalizeSnapshot(c *snapCapturer, versionRel, versionName, project, batch, layerType string, parsed ParsedVersion, chainKey, source string) (*Snapshot, error) {
	sort.Slice(c.files, func(i, j int) bool {
		return c.files[i].Path < c.files[j].Path
	})

	s.mu.Lock()
	s.state.NextSeq++
	seq := s.state.NextSeq
	s.mu.Unlock()

	now := time.Now()
	meta := SnapshotMeta{
		ID:            newShortID(),
		VersionRel:    strings.Trim(strings.ReplaceAll(versionRel, "\\", "/"), "/"),
		VersionName:   versionName,
		Project:       project,
		Batch:         batch,
		LayerType:     layerType,
		Region:        parsed.Region,
		App:           parsed.App,
		SubVersion:    parsed.SubVersion,
		ChainKey:      chainKey,
		Unrecognized:  parsed.Unrecognized,
		CreatedAt:     now.Unix(),
		SealedAt:      now.UnixNano(),
		Seq:           seq,
		Source:        source,
		FileCount:     len(c.files),
		DeltaBytes:    c.deltaBytes,
		BlobRefs:      c.blobRefs,
		SQLVersion:    SQLRulesVersion,
		SQLConfigHash: c.cfg.RulesHash(),
	}
	if c.fromFolder {
		meta.ContentDigest = c.digest
		if meta.ContentDigest == "" {
			meta.ContentDigest = digestOfRecords(c.files)
		}
	}
	c.sqlEntries = buildSQLEntries(c.mapperDocs)
	snap := &Snapshot{
		Meta:          meta,
		Files:         c.files,
		SQLEntries:    c.sqlEntries,
		SQLUnparsable: c.sqlUnparsable,
		SQLUnscanned:  c.sqlUnscanned,
	}
	snapBytes, err := s.saveSnapshotFile(snap)
	if err != nil {
		return nil, err
	}
	snap.Meta.SnapshotBytes = snapBytes
	snap.Meta.DeltaBytes += snapBytes
	if testCaptureHook != nil {
		testCaptureHook("blobs-written")
	}

	s.mu.Lock()
	// The naming rule may have changed while the files were read; the
	// re-filing it triggers only sees snapshots that are already listed.
	if s.cfg.VersionPattern != c.cfg.VersionPattern {
		fileUnderRule(&snap.Meta, s.cfg.VersionPattern)
	}
	s.supersedeLocked(snap.Meta.VersionRel, snap.Meta.ID)
	s.state.Snapshots = append(s.state.Snapshots, snap.Meta)
	err = s.saveStateLocked()
	if err == nil {
		s.unpinLocked(c.pinned) // the metadata now references them
		c.pinned = nil
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// rc5 §2.2(3): reasons are recomputed after every new snapshot.
	s.RunRetention()
	return snap, nil
}

type snapCapturer struct {
	store      *Store
	cfg        Config
	files      []FileRecord
	sqlEntries []SQLEntry
	// rc5 §4.3: parsed mappers (expanded at finalize), and what the SQL
	// scan could not cover.
	mapperDocs    []*mapperDoc
	sqlUnparsable []string
	sqlUnscanned  []SQLSkip
	deltaBytes    int64
	blobRefs      int
	fromFolder    bool     // captured from a version folder on disk
	digest        string   // seal-record folder digest, if known
	pinned        []string // blobs pinned until the metadata is saved
	readLimit     uint64   // bytes that may be unpacked in all; 0 = no limit (version folders)
	read          uint64   // bytes unpacked so far, counted only under readLimit
}

func isZipExt(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".zip" || ext == ".jar" || ext == ".war" || ext == ".ear"
}

func isTextLikeExt(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".sql", ".xml", ".yml", ".yaml", ".properties", ".ini", ".conf", ".cfg",
		".json", ".txt", ".md", ".sh", ".bat", ".log", ".csv":
		return true
	default:
		return false
	}
}

func isBombEntry(comp, uncomp uint64) bool {
	if uncomp >= minSnapRatioBytes {
		if comp == 0 || uncomp/comp > maxSnapCompRatio {
			return true
		}
	}
	return false
}

func (c *snapCapturer) isOwnClassPath(fullPath string) bool {
	if !strings.HasSuffix(strings.ToLower(fullPath), ".class") {
		return false
	}
	if strings.Contains(fullPath, "!/BOOT-INF/classes/") || strings.HasPrefix(fullPath, "BOOT-INF/classes/") {
		return true
	}
	// Check if any enclosing jar segment matches OwnJarPrefixes.
	segs := strings.Split(fullPath, "!/")
	for _, seg := range segs[:len(segs)-1] {
		if c.cfg.IsOwnJar(seg) {
			return true
		}
	}
	return false
}

func (c *snapCapturer) isThirdPartyJarPath(fullPath string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(fullPath, "\\", "/")))
	if !strings.HasSuffix(base, ".jar") {
		return false
	}
	if !strings.Contains(fullPath, "BOOT-INF/lib/") && !strings.Contains(fullPath, "/lib/") {
		return false
	}
	return !c.cfg.IsOwnJar(base)
}

func (c *snapCapturer) addDiskFile(rel, absPath string) error {
	f, err := fsopen.Open(absPath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	sumHex := hex.EncodeToString(h.Sum(nil))
	isZip := isZipExt(rel)
	isText := isTextLikeExt(rel)
	isOwnCls := c.isOwnClassPath(rel)
	is3pJar := c.isThirdPartyJarPath(rel)

	rec := FileRecord{
		Path:            rel,
		Size:            uint64(fi.Size()),
		SHA256:          sumHex,
		IsContainer:     isZip,
		IsText:          isText,
		IsOwnClass:      isOwnCls,
		IsThirdPartyJar: is3pJar,
	}

	if (isText && fi.Size() <= maxSnapTextBlobBytes) || (isOwnCls && fi.Size() <= maxSnapTextBlobBytes) {
		if raw, err := os.ReadFile(absPath); err == nil {
			c.pin(sumHex)
			if written, err := c.store.putBlob(sumHex, raw); err == nil {
				rec.HasBlob = true
				c.deltaBytes += written
				c.blobRefs++
			}
			c.extractSQLFor(rel, raw)
		}
	}

	c.files = append(c.files, rec)

	if isZip && fi.Size() >= 22 {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			if is3pJar {
				c.walkZipCD(f, fi.Size(), rel)
			} else {
				c.walkZipReader(f, fi.Size(), rel, 1)
			}
		}
	}
	return nil
}

func (c *snapCapturer) addMemoryFile(fullPath string, data []byte, depth int) {
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	isZip := isZipExt(fullPath)
	isText := isTextLikeExt(fullPath)
	isOwnCls := c.isOwnClassPath(fullPath)
	is3pJar := c.isThirdPartyJarPath(fullPath)

	rec := FileRecord{
		Path:            fullPath,
		Size:            uint64(len(data)),
		SHA256:          sumHex,
		IsContainer:     isZip,
		IsText:          isText,
		IsOwnClass:      isOwnCls,
		IsThirdPartyJar: is3pJar,
	}

	if (isText && len(data) <= maxSnapTextBlobBytes) || (isOwnCls && len(data) <= maxSnapTextBlobBytes) {
		c.pin(sumHex)
		if written, err := c.store.putBlob(sumHex, data); err == nil {
			rec.HasBlob = true
			c.deltaBytes += written
			c.blobRefs++
		}
	}
	if isText {
		// A mapper over the blob cap is still scanned (rc5 §4.3(2)).
		c.extractSQLFor(fullPath, data)
	}
	c.files = append(c.files, rec)

	if isZip && depth < maxSnapArchiveDepth && len(data) >= 22 {
		if is3pJar {
			c.walkZipCD(bytes.NewReader(data), int64(len(data)), fullPath)
		} else {
			c.walkZipReader(bytes.NewReader(data), int64(len(data)), fullPath, depth+1)
		}
	}
}

// cdToken is what a central-directory record keeps in its SHA256 field:
// readers that predate rc5 §11.3 compare it as an opaque string, so a
// changed entry still shows up as changed.
func cdToken(crc uint32) string { return fmt.Sprintf("crc32:%08x", crc) }

// walkZipCD records a third-party jar's entries from its central
// directory only (rc5 §11.3): name, size and CRC-32, nothing is
// decompressed, nested archives are not opened, no blobs, no SQL.
func (c *snapCapturer) walkZipCD(ra io.ReaderAt, size int64, prefix string) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return
	}
	names := entryNames(zr)
	for i, zf := range zr.File {
		if i&255 == 0 {
			c.store.maybeYield()
		}
		if textenc.IsDir(zf, names[i]) || !plainPath(names[i]) {
			continue
		}
		c.addCDRecord(prefix+"!/"+names[i], zf, false)
	}
}

// addCDRecord records an entry from the central directory alone. Entries
// that cannot or must not be unpacked are kept this way, never left out:
// a file missing here would show up as added or deleted.
func (c *snapCapturer) addCDRecord(fullPath string, zf *zip.File, thirdParty bool) {
	c.files = append(c.files, FileRecord{
		Path:            fullPath,
		Size:            zf.UncompressedSize64,
		SHA256:          cdToken(zf.CRC32),
		IsContainer:     isZipExt(fullPath),
		IsText:          isTextLikeExt(fullPath),
		IsThirdPartyJar: thirdParty,
		CDOnly:          true,
		CRC32:           zf.CRC32,
	})
}

const (
	baselineTemp = "baseline-*.tmp"
	// maxBaselineTemp: the temp file of one entry.
	maxBaselineTemp = 1 << 30
)

// maxBaselineRead is how much one baseline package may unpack to, the
// packages inside it included. A few KB can claim any size, and the
// reading holds a compare slot.
var maxBaselineRead uint64 = 8 << 30

// mayRead books an entry that is about to be unpacked. Over the limit it
// records the entry from the central directory and answers false; what
// the SQL scan misses by that is listed.
func (c *snapCapturer) mayRead(fullPath string, zf *zip.File) bool {
	if c.readLimit == 0 {
		return true
	}
	if zf.UncompressedSize64 <= c.readLimit-c.read {
		c.read += zf.UncompressedSize64
		return true
	}
	thirdParty := c.isThirdPartyJarPath(fullPath)
	mapper := strings.HasSuffix(strings.ToLower(fullPath), ".xml") && c.cfg.sqlInScope(fullPath)
	if mapper || isZipExt(fullPath) && !thirdParty && !c.cfg.sqlExcluded(fullPath) {
		c.sqlUnscanned = append(c.sqlUnscanned, SQLSkip{Location: fullPath,
			Reason: fmt.Sprintf("整个包解开后超过 %d GB，后面的内容未扫描", c.readLimit>>30)})
	}
	c.addCDRecord(fullPath, zf, thirdParty)
	return false
}

// addHashed reads an entry for its checksum only, which is what a version
// folder has for the same file. Nothing inside it is looked at.
func (c *snapCapturer) addHashed(fullPath string, zf *zip.File) {
	if !c.mayRead(fullPath, zf) {
		return
	}
	thirdParty := c.isThirdPartyJarPath(fullPath)
	if isZipExt(fullPath) && !thirdParty {
		c.sqlUnscanned = append(c.sqlUnscanned, SQLSkip{Location: fullPath, Reason: "内层包太大或压缩比过高，未展开扫描"})
	}
	if rc, err := zf.Open(); err == nil {
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(rc, int64(zf.UncompressedSize64)+1))
		_ = rc.Close()
		if err == nil && uint64(n) == zf.UncompressedSize64 {
			c.files = append(c.files, FileRecord{
				Path: fullPath, Size: uint64(n), SHA256: hex.EncodeToString(h.Sum(nil)),
				IsContainer: isZipExt(fullPath), IsText: isTextLikeExt(fullPath), IsThirdPartyJar: thirdParty,
			})
			return
		}
	}
	c.addCDRecord(fullPath, zf, thirdParty)
}

// addViaTemp records an entry too large for memory the way a file in a
// version folder is recorded.
func (c *snapCapturer) addViaTemp(fullPath string, zf *zip.File) error {
	tmp, err := os.CreateTemp(c.store.dir, baselineTemp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	rc, err := zf.Open()
	if err == nil {
		var n int64
		n, err = io.Copy(tmp, io.LimitReader(rc, int64(zf.UncompressedSize64)+1))
		_ = rc.Close()
		if err == nil && uint64(n) != zf.UncompressedSize64 {
			err = zip.ErrFormat
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) || errors.Is(err, zip.ErrChecksum) {
		c.addCDRecord(fullPath, zf, c.isThirdPartyJarPath(fullPath))
		return nil
	}
	if err != nil {
		return fmt.Errorf("临时存放基线包里的大文件失败: %w", err)
	}
	return c.addDiskFile(fullPath, tmp.Name())
}

func (c *snapCapturer) walkZipReader(ra io.ReaderAt, size int64, prefix string, depth int) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return
	}
	names := entryNames(zr)
	for i, zf := range zr.File {
		if i&31 == 0 {
			c.store.maybeYield()
		}
		clean := names[i]
		if textenc.IsDir(zf, clean) || !plainPath(clean) {
			continue
		}
		fullPath := prefix + "!/" + clean
		if isBombEntry(zf.CompressedSize64, zf.UncompressedSize64) {
			c.addCDRecord(fullPath, zf, c.isThirdPartyJarPath(fullPath))
			continue
		}
		if !c.mayRead(fullPath, zf) {
			continue
		}
		isZip := isZipExt(clean)
		isText := isTextLikeExt(clean)
		isOwnCls := c.isOwnClassPath(fullPath)
		is3pJar := c.isThirdPartyJarPath(fullPath)

		// If we need content (nested zip, text blob, or own class), read into memory up to cap.
		sqlXML := strings.HasSuffix(strings.ToLower(clean), ".xml") && c.cfg.sqlInScope(fullPath)
		needBytes := (isZip && depth < maxSnapArchiveDepth && zf.UncompressedSize64 <= uint64(maxSnapInMemZipBytes)) ||
			(isText && zf.UncompressedSize64 <= maxSnapTextBlobBytes) ||
			(sqlXML && zf.UncompressedSize64 <= sqlMaxXMLBytes) ||
			(isOwnCls && zf.UncompressedSize64 <= maxSnapTextBlobBytes)
		// rc5 §4.3(2): what the SQL scan cannot cover is listed, never
		// skipped silently.
		switch {
		case sqlXML && zf.UncompressedSize64 > sqlMaxXMLBytes:
			c.sqlUnscanned = append(c.sqlUnscanned, SQLSkip{Location: fullPath, Reason: fmt.Sprintf("mapper XML 超过 %d MB，未扫描", sqlMaxXMLBytes>>20)})
		case isZip && depth < maxSnapArchiveDepth && zf.UncompressedSize64 > uint64(maxSnapInMemZipBytes) && !is3pJar && !c.cfg.sqlExcluded(clean):
			c.sqlUnscanned = append(c.sqlUnscanned, SQLSkip{Location: fullPath, Reason: fmt.Sprintf("嵌套包超过 %d MB，未展开扫描", maxSnapInMemZipBytes>>20)})
		}

		if needBytes {
			lim := int64(maxSnapInMemZipBytes)
			if !isZip {
				lim = maxSnapTextBlobBytes
				if sqlXML {
					lim = sqlMaxXMLBytes
				}
			}
			data, err := readEntry(zf, lim)
			if err != nil {
				c.addCDRecord(fullPath, zf, c.isThirdPartyJarPath(fullPath))
				continue
			}
			c.addMemoryFile(fullPath, data, depth)
			continue
		}

		// Stream-hash large binary/third-party entries without retaining bytes in memory.
		rc, err := zf.Open()
		if err != nil {
			c.addCDRecord(fullPath, zf, c.isThirdPartyJarPath(fullPath))
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, rc)
		_ = rc.Close()
		if err != nil {
			c.addCDRecord(fullPath, zf, c.isThirdPartyJarPath(fullPath))
			continue
		}
		c.files = append(c.files, FileRecord{
			Path:            fullPath,
			Size:            uint64(n),
			SHA256:          hex.EncodeToString(h.Sum(nil)),
			IsContainer:     isZip,
			IsThirdPartyJar: is3pJar,
		})
	}
}

// extractSQLFor parses an own-range mapper/sqlMap XML (rc5 §4.3: .sql
// scripts and class constants are not in the SQL list any more).
func (c *snapCapturer) extractSQLFor(location string, raw []byte) {
	if !strings.HasSuffix(strings.ToLower(location), ".xml") || !c.cfg.sqlInScope(location) {
		return
	}
	sum := sha256.Sum256(raw)
	d, err := c.store.parseMapperCached(location, raw, hex.EncodeToString(sum[:]))
	if err != nil {
		c.sqlUnparsable = append(c.sqlUnparsable, location)
		return
	}
	if d != nil {
		c.mapperDocs = append(c.mapperDocs, d)
	}
}

func decodeTextForDiff(raw []byte) string {
	text, _ := textenc.Decode(raw, false)
	return text
}

// ListSnapshots returns all snapshot metadata ordered newest-first.
func (s *Store) ListSnapshots(chainKey string) []SnapshotMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SnapshotMeta, 0, len(s.state.Snapshots))
	for _, m := range s.state.Snapshots {
		if (chainKey != "" && m.ChainKey != chainKey) || m.Superseded || recycled(m) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Seq > out[j].Seq
	})
	return out
}

// FindSnapshotByVersionRel returns the newest snapshot for a given version folder rel path.
func (s *Store) FindSnapshotByVersionRel(versionRel string) (SnapshotMeta, bool) {
	versionRel = strings.Trim(strings.ReplaceAll(versionRel, "\\", "/"), "/")
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best SnapshotMeta
	found := false
	for _, m := range s.state.Snapshots {
		if m.VersionRel == versionRel && (!found || m.Seq > best.Seq) {
			best = m
			found = true
		}
	}
	return best, found
}

func effectiveSealedAt(m SnapshotMeta) int64 {
	if m.SealedAt > 0 {
		return m.SealedAt
	}
	return m.CreatedAt * int64(time.Second)
}

func sameSubVersion(a, b SnapshotMeta) bool {
	return a.Project == b.Project &&
		a.Region == b.Region &&
		a.App == b.App &&
		a.SubVersion == b.SubVersion
}

// FindPreviousInChain finds the cross-batch baseline (rc6 rules):
//   - Only 正式版本 compare, and only within one sub-version (Y/O/M).
//   - Baseline: the latest 正式版本 (by SealedAt) from a DIFFERENT batch
//     sealed before snap; every 正式版本 of a batch uses the same one.
//   - 功能版本 never have a baseline (rc6 B1, user 12-12).
//   - A user-configured ChainBaselines entry (a 正式版本 of the same
//     sub-version) overrides; the §2.2(5) same-name upload is the fallback.
//
// The same-batch line is FindPrevFormalInBatch.
func (s *Store) FindPreviousInChain(snap SnapshotMeta) (SnapshotMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.findPreviousInChainLocked(snap)
}

func (s *Store) findPreviousInChainLocked(snap SnapshotMeta) (SnapshotMeta, bool) {
	// rc6 B1: only 正式版本 compare; a 功能版本 has no baseline.
	if snap.Unrecognized || snap.ChainKey == "" || snap.LayerType != LayerFormal {
		return SnapshotMeta{}, false
	}

	if baseID, ok := s.state.ChainBaselines[snap.ChainKey]; ok && baseID != "" && baseID != snap.ID {
		for _, m := range s.state.Snapshots {
			if m.ID == baseID && m.LayerType == LayerFormal && sameSubVersion(m, snap) {
				return m, true
			}
		}
	}

	var prev SnapshotMeta
	found := false
	for _, m := range s.state.Snapshots {
		if m.ID == snap.ID || m.VersionRel == snap.VersionRel || m.Superseded || recycled(m) {
			continue
		}
		if m.Unrecognized || m.LayerType != LayerFormal {
			continue
		}
		if !sameSubVersion(m, snap) || m.Batch == snap.Batch {
			continue
		}
		// Only consider formal releases sealed BEFORE this snapshot (never compare backwards to a newer future batch).
		if !sealedBefore(m, snap) {
			continue
		}
		if !found || sealedBefore(prev, m) {
			prev = m
			found = true
		}
	}
	if found {
		return prev, true
	}
	return s.sameNameBaselineLocked(snap)
}

// fileUnderRule sets the chain fields of m as the naming rule reads its
// version name, and reports whether anything changed.
func fileUnderRule(m *SnapshotMeta, pattern string) bool {
	parsed := ParseVersionName(pattern, m.VersionName)
	newKey := ""
	if !parsed.Unrecognized {
		newKey = MakeChainKey(m.Project, m.Batch, m.LayerType, parsed.Region, parsed.App, parsed.SubVersion)
	}
	if m.Region == parsed.Region && m.App == parsed.App && m.SubVersion == parsed.SubVersion &&
		m.Unrecognized == parsed.Unrecognized && m.ChainKey == newKey {
		return false
	}
	m.Region = parsed.Region
	m.App = parsed.App
	m.SubVersion = parsed.SubVersion
	m.Unrecognized = parsed.Unrecognized
	m.ChainKey = newKey
	return true
}

// ReconcileLegacyChains recalculates App/SubVersion/ChainKey for existing snapshots
// (without deleting any snapshot files), migrates legacy ChainBaselines keys (discarding
// unmappable orphans for audit), and schedules background recomputation for any cards
// whose baseline disagrees with v1.6 rules so Open()/serve never blocks on Compare.
func (s *Store) ReconcileLegacyChains() {
	type reconcileJob struct {
		rel      string
		snap     SnapshotMeta
		wantPrev SnapshotMeta
	}

	s.mu.Lock()
	cfg := s.cfg
	changed := false
	snapByID := make(map[string]SnapshotMeta, len(s.state.Snapshots))
	validKeys := make(map[string]bool, len(s.state.Snapshots))
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		project, batch, layerType, verName := ParseLayerFromVersionRel(m.VersionRel)
		if m.Project == "" {
			m.Project = project
		}
		if m.Batch == "" {
			m.Batch = batch
		}
		if m.LayerType == "" {
			m.LayerType = layerType
		}
		if m.VersionName == "" {
			m.VersionName = verName
		}
		if fileUnderRule(m, cfg.VersionPattern) {
			changed = true
		}
		snapByID[m.ID] = *m
		if m.ChainKey != "" {
			validKeys[m.ChainKey] = true
		}
	}

	// P2: migrate legacy ChainBaselines keys to new chain keys;
	// discard unmappable orphans and record them for audit logging.
	if len(s.state.ChainBaselines) > 0 {
		newBaselines := make(map[string]string, len(s.state.ChainBaselines))
		// Pass 1: keep entries that are already valid new chain keys.
		for k, baseID := range s.state.ChainBaselines {
			if sm, ok := snapByID[baseID]; ok && validKeys[k] && sm.ChainKey == k {
				newBaselines[k] = baseID
			}
		}
		// Pass 2: migrate legacy keys or record unmappable orphans. When
		// two chains merge, the baseline of the newer snapshot stays.
		oldKeys := make([]string, 0, len(s.state.ChainBaselines))
		for k := range s.state.ChainBaselines {
			oldKeys = append(oldKeys, k)
		}
		sort.Slice(oldKeys, func(i, j int) bool {
			a, b := snapByID[s.state.ChainBaselines[oldKeys[i]]], snapByID[s.state.ChainBaselines[oldKeys[j]]]
			if a.Seq != b.Seq {
				return a.Seq > b.Seq
			}
			return oldKeys[i] < oldKeys[j]
		})
		for _, oldKey := range oldKeys {
			baseID := s.state.ChainBaselines[oldKey]
			if _, kept := newBaselines[oldKey]; kept {
				continue
			}
			changed = true
			sm, ok := snapByID[baseID]
			if !ok {
				s.droppedBaselines = append(s.droppedBaselines, DroppedBaseline{
					OldKey:     oldKey,
					BaselineID: baseID,
					Reason:     "目标基线快照不存在",
				})
				continue
			}
			if sm.Unrecognized || sm.ChainKey == "" {
				s.droppedBaselines = append(s.droppedBaselines, DroppedBaseline{
					OldKey:     oldKey,
					BaselineID: baseID,
					Reason:     "目标基线快照无法映射到有效新链键",
				})
				continue
			}
			if kept, exists := newBaselines[sm.ChainKey]; !exists {
				newBaselines[sm.ChainKey] = baseID
			} else if kept != baseID {
				s.droppedBaselines = append(s.droppedBaselines, DroppedBaseline{
					OldKey:     oldKey,
					BaselineID: baseID,
					Reason:     "合并后的分组已有另一条手动基线 " + kept,
				})
			}
		}
		if changed {
			s.state.ChainBaselines = newBaselines
		}
	}

	// rc6 B1: 功能版本 lose 已上生产 marks, cards and manual baselines.
	if s.migrateFeatureLocked() {
		changed = true
	}

	// Fast in-memory check of cards: reset unbacked wrong cards to no_baseline immediately,
	// and mark cards needing recomputation as "pending" ("比对中") for background Compare.
	// rc6: a card is right when both its cross-batch and same-batch
	// baselines match the current rules.
	var jobs []reconcileJob
	now := time.Now().Unix()
	for rel, cs := range s.state.Cards {
		if cs == nil || cs.SnapshotID == "" {
			continue
		}
		sm, ok := snapByID[cs.SnapshotID]
		if !ok {
			continue
		}
		wantPrev, hasPrev := s.findPreviousInChainLocked(sm)
		wantSame, hasSame := s.findPrevFormalInBatchLocked(sm)
		if !hasPrev && !hasSame {
			if cs.State == "ready" || cs.BaselineID != "" || cs.ReportID != "" || cs.SameBatchBaselineID != "" {
				s.state.Cards[rel] = &CardSummary{
					VersionRel:   rel,
					VersionName:  sm.VersionName,
					SnapshotID:   sm.ID,
					Unrecognized: sm.Unrecognized,
					State:        "no_baseline",
					UpdatedAt:    now,
				}
				changed = true
			}
			continue
		}
		prevOK := (!hasPrev && cs.BaselineID == "") || (hasPrev && cs.BaselineID == wantPrev.ID && cs.ReportID != "")
		sameOK := (!hasSame && cs.SameBatchBaselineID == "") || (hasSame && cs.SameBatchBaselineID == wantSame.ID && cs.SameBatchReportID != "")
		if cs.State != "ready" || !prevOK || !sameOK {
			s.state.Cards[rel] = &CardSummary{
				VersionRel:   rel,
				VersionName:  sm.VersionName,
				SnapshotID:   sm.ID,
				Unrecognized: sm.Unrecognized,
				State:        "pending",
				SummaryText:  "比对中",
				UpdatedAt:    now,
			}
			changed = true
			jobs = append(jobs, reconcileJob{rel: rel, snap: sm, wantPrev: wantPrev})
		}
	}
	if changed {
		_ = s.saveStateLocked()
	}
	hook := s.reconcileHook
	s.mu.Unlock()

	if len(jobs) == 0 {
		return
	}

	// P1: run heavy Compare work in a background goroutine (yielding
	// via workSem + maybeYield inside Compare) so Open()/serve returns immediately.
	s.reconcileWG.Add(1)
	go func() {
		defer s.reconcileWG.Done()
		for _, job := range jobs {
			if hook != nil {
				hook()
			}
			s.maybeYield()
			if cs := s.BuildCard(job.snap); cs != nil {
				_ = s.SetCardSummary(cs)
			}
		}
	}()
}

// SetChainBaseline records or clears the user-selected baseline snapshot for a chain.
func (s *Store) SetChainBaseline(chainKey, baselineID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degraded {
		return ErrDiffPaused
	}
	if baselineID == "" {
		delete(s.state.ChainBaselines, chainKey)
	} else {
		found := false
		for _, m := range s.state.Snapshots {
			if m.ID == baselineID {
				if m.LayerType != LayerFormal {
					return ErrFeatureNoDiff // rc6 B1
				}
				found = true
				break
			}
		}
		if !found {
			return ErrSnapshotNotFound
		}
		s.state.ChainBaselines[chainKey] = baselineID
	}
	return s.saveStateLocked()
}

// SetProduction marks or unmarks a snapshot as "已上生产" (protected from space cleanup).
func (s *Store) SetProduction(snapshotID string, prod bool, actor string) (SnapshotMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degraded {
		return SnapshotMeta{}, ErrDiffPaused
	}
	for i := range s.state.Snapshots {
		if s.state.Snapshots[i].ID == snapshotID {
			// rc6 B1: only 正式版本 can be marked; cancelling is never
			// refused, so a historical wrong mark can always be undone.
			if prod && s.state.Snapshots[i].LayerType != LayerFormal {
				return SnapshotMeta{}, ErrFeatureProduction
			}
			s.state.Snapshots[i].Production = prod
			if prod {
				s.state.Snapshots[i].ProductionBy = actor
				s.state.Snapshots[i].ProductionAt = time.Now().Unix()
			} else {
				s.state.Snapshots[i].ProductionBy = ""
				s.state.Snapshots[i].ProductionAt = 0
			}
			meta := s.state.Snapshots[i]
			if err := s.saveStateLocked(); err != nil {
				return SnapshotMeta{}, err
			}
			return meta, nil
		}
	}
	return SnapshotMeta{}, ErrSnapshotNotFound
}

// SpaceSummary calculates current snapshot + blob disk usage and alert state.
func (s *Store) SpaceSummary() SpaceSummary {
	used := s.measureSnapshotDiskBytes()
	s.mu.RLock()
	defer s.mu.RUnlock()
	prod, keep, recyc, gone, live := 0, 0, 0, 0, 0
	var recycBytes int64
	for _, m := range s.state.Snapshots {
		if m.Production {
			prod++
		}
		switch m.RetainState {
		case RetainKeep:
			keep++
		case RetainRecyclable:
			recyc++
			recycBytes += m.DeltaBytes
		case RetainRecycled:
			gone++
			continue
		}
		live++
	}
	return SpaceSummary{
		UsedBytes:         used,
		MaxBytes:          s.cfg.MaxSpaceBytes,
		SnapshotCount:     live,
		KeepCount:         keep,
		RecyclableCount:   recyc,
		RecyclableBytes:   recycBytes,
		RecycledCount:     gone,
		ProductionCount:   prod,
		RetentionAlert:    s.state.RetentionAlert,
		RetentionAlertMsg: s.state.RetentionAlertMsg,
	}
}

func (s *Store) measureSnapshotDiskBytes() int64 {
	var total int64
	for _, sub := range []string{"blobs", "snapshots"} {
		_ = filepath.WalkDir(filepath.Join(s.dir, sub), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, serr := d.Info(); serr == nil {
					total += fi.Size()
				}
			}
			return nil
		})
	}
	return total
}

// SetCardSummary atomically updates the N9-07 card summary for versionRel.
func (s *Store) SetCardSummary(cs *CardSummary) error {
	key := strings.Trim(strings.ReplaceAll(cs.VersionRel, "\\", "/"), "/")
	cs.VersionRel = key
	cs.UpdatedAt = time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degraded {
		return ErrDiffPaused
	}
	cp := *cs
	s.state.Cards[key] = &cp
	return s.saveStateLocked()
}

// GetCardSummary returns the card summary for a version folder, if any.
func (s *Store) GetCardSummary(versionRel string) (*CardSummary, bool) {
	key := strings.Trim(strings.ReplaceAll(versionRel, "\\", "/"), "/")
	s.mu.RLock()
	defer s.mu.RUnlock()
	cs, ok := s.state.Cards[key]
	if !ok || cs == nil {
		return nil, false
	}
	cp := *cs
	return &cp, true
}

// UncapturedPendingCards lists the versions whose card waits for a
// snapshot. Cards that have one are taken up again by Open itself.
func (s *Store) UncapturedPendingCards() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for rel, cs := range s.state.Cards {
		if cs != nil && cs.State == "pending" && cs.SnapshotID == "" {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// ListCardsInLayer returns all card summaries belonging to a layer prefix (e.g. "DEMO-PROJ/DEMO-BATCH/正式版本").
func (s *Store) ListCardsInLayer(layerRel string) map[string]*CardSummary {
	prefix := strings.Trim(strings.ReplaceAll(layerRel, "\\", "/"), "/") + "/"
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*CardSummary)
	for k, cs := range s.state.Cards {
		if strings.HasPrefix(k, prefix) {
			name := strings.TrimPrefix(k, prefix)
			if !strings.Contains(name, "/") {
				cp := *cs
				out[name] = &cp
			}
		}
	}
	return out
}
