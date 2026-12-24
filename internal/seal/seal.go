// Package seal implements the version sealing state machine of plan §6.
//
// Fixed points from the plan:
//   - the seal unit is the level-4 version directory (§8.0); sealing
//     generates its SHA256 manifest (format §6.1) by FULLY recomputing
//     every file — the hash cache is never consulted on the seal or
//     verify paths (§6.5), so a rolled-back mtime buys an attacker
//     nothing at these two moments;
//   - the manifest's own SHA256 lives in service-private metadata
//     (<data_dir>/seals/<hash-of-rel-path>.json), and every consumer
//     verifies the manifest body against it before trusting the
//     manifest (§6.2: a tampered manifest alarms first);
//   - the record also carries a directory fingerprint (file count +
//     total size + manifest hash); when the live directory disagrees
//     (it was moved/replaced out-of-band), the record is treated as
//     stale and the directory as unsealed, never as sealed-by-mistake
//     (§6.2 anti-misattribution rule);
//   - sealed versions reject uploads (via the upload package's
//     SealChecker hook), overwrites, deletes and renames; sealing also
//     sets the read-only attribute on every file as an anti-fumble
//     auxiliary line — explicitly NOT a security boundary (§6.3);
//   - verification demands strict set equality between the manifest
//     and the directory: missing, extra or content-changed files all
//     count as tampering (§6.5).
package seal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
	"version-relay/internal/store"
)

// Seal states stored in the record.
const (
	StateSealed   = "sealed"
	StateUnsealed = "unsealed"
)

var (
	ErrAlreadySealed    = errors.New("该版本已封版")
	ErrNotSealed        = errors.New("该版本未封版")
	ErrManifestTampered = errors.New("封版清单本体校验失败：清单文件已被改动，拒绝使用")
	ErrNotVersionDir    = errors.New("目标不是版本目录")
)

// Record is the service-private seal state for one version directory
// (§6.2). It never lives inside the version directory itself, so it
// cannot appear in listings, downloads or manifests.
type Record struct {
	Rel            string    `json:"rel"`
	State          string    `json:"state"`
	SealedBy       string    `json:"sealed_by,omitempty"`
	SealedAt       time.Time `json:"sealed_at,omitempty"`
	UnsealedBy     string    `json:"unsealed_by,omitempty"`
	UnsealedAt     time.Time `json:"unsealed_at,omitempty"`
	ManifestSHA256 string    `json:"manifest_sha256,omitempty"`
	FileCount      int       `json:"file_count"`
	TotalSize      int64     `json:"total_size"`
}

// Info is the effective seal status of a version directory after the
// §6.2 fingerprint re-check.
type Info struct {
	Record      *Record // nil when the directory was never sealed
	Sealed      bool    // effective state (fingerprint-verified)
	Stale       bool    // record claims sealed but the directory disagrees
	StaleReason string
	// ManifestTampered marks the specific disagreement where the
	// file set still matches the record exactly and ONLY the manifest
	// body hash differs: that is tamper evidence, not a directory
	// swap, so the directory stays sealed (fail-closed) and consumers
	// must alarm (§6.2 manifest-first rule) instead of degrading.
	ManifestTampered bool
}

// Diff is the outcome of a full verification (§6.5).
type Diff struct {
	OK               bool     `json:"ok"`
	ManifestTampered bool     `json:"manifest_tampered,omitempty"`
	ManifestMissing  bool     `json:"manifest_missing,omitempty"`
	Missing          []string `json:"missing,omitempty"` // in manifest, gone from disk
	Extra            []string `json:"extra,omitempty"`   // on disk, absent from manifest
	Changed          []string `json:"changed,omitempty"` // present, content differs
}

// Store owns the seal records under <data_dir>/seals.
type Store struct {
	dir          string
	archiveDir   string // released legacy manifests land here (§7)
	manifestName string
	st           *store.Store

	// ops is the shared lock manager (plan-0.8.0 §6): SealLayer
	// waits for in-flight upload commits to drain through it. Set
	// via SetOps after construction (the wiring layer owns the
	// manager); nil disables the drain wait.
	ops OpsDrainer

	// hashHook, when set, runs inside SealLayerBy after the layer
	// record has entered the sealing state (and in-flight commits
	// have drained) but before the hash pass. Test support only —
	// it lets tests hold a layer mid-sealing deterministically;
	// production wiring never sets it.
	hashHook func()
	// afterHashHook runs after the hash pass, before the manifest is
	// final (rc5 §11.2 tests: change files between the two passes).
	afterHashHook func()

	// cache, when set, serves digests of files whose identity has not
	// changed since they were hashed (rc5 §11.2), and is filled by
	// every seal pass.
	cache *hashcache.Cache

	mu    sync.Mutex // serializes record file writes
	locks *keyedMutex

	recoverMu sync.Mutex     // one recovery decision at a time (recover.go)
	recoverWG sync.WaitGroup // background checks of recovered layers
	closing   atomic.Bool    // set by Close: background reads stop

	layerWalks atomic.Int64 // rc5 §17: full layer walks (collectLayer)

	holdMu sync.Mutex
	holds  map[string]string // layers with an unfinished delete or restore, see Hold

	treeMu    sync.Mutex
	treeCache map[string]*sealedTree // sealed layers only, see sealedTreeOf
}

// LayerWalks reports how many full layer walks have run.
func (s *Store) LayerWalks() int64 { return s.layerWalks.Load() }

// OpsDrainer is the slice of the shared lock manager the seal store
// needs (internal/oplock.Manager implements it).
type OpsDrainer interface {
	WaitCommitsDrained(layer string)
}

// SetOps installs the shared lock manager (wiring layer).
func (s *Store) SetOps(ops OpsDrainer) { s.ops = ops }

// SetHashHook installs the mid-sealing test hook (see the
// hashHook field). Passing nil removes it.
func (s *Store) SetHashHook(f func()) { s.hashHook = f }

// New opens (creating if needed) the seal store.
func New(dir string, st *store.Store, manifestName string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建封版状态目录失败: %w", err)
	}
	archiveDir := filepath.Join(filepath.Dir(dir), "seal-archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建旧清单归档目录失败: %w", err)
	}
	return &Store{dir: dir, archiveDir: archiveDir, manifestName: manifestName, st: st, locks: newKeyedMutex()}, nil
}

// ManifestName returns the configured manifest file name (§6.1).
func (s *Store) ManifestName() string { return s.manifestName }

// GoverningVersion maps any slash path to the version directory that
// governs it: the first four segments (§8.0). Paths shallower than a
// version directory have no governing version.
func GoverningVersion(rel string) (string, bool) {
	if rel == "" {
		return "", false
	}
	segs := strings.Split(rel, "/")
	if len(segs) < 4 {
		return "", false
	}
	return strings.Join(segs[:4], "/"), true
}

// IsVersionDir reports whether rel is exactly a level-4 version path
// (§4.4.8 protocol constraint for seal/unseal/delete).
func IsVersionDir(rel string) bool {
	if rel == "" {
		return false
	}
	return len(strings.Split(rel, "/")) == 4
}

// ---------- records ----------

func (s *Store) recordPath(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".json")
}

func (s *Store) loadRecord(rel string) (*Record, error) {
	data, err := os.ReadFile(s.recordPath(rel))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取封版状态失败: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("封版状态文件损坏: %w", err)
	}
	if rec.Rel != rel {
		return nil, nil // key collision / foreign file: never misattribute
	}
	return &rec, nil
}

func (s *Store) saveRecord(rec *Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	// Startup reconciliation removes the seals directory wholesale
	// when it holds only orphan manifests: record writes must never
	// assume the directory still exists.
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("写封版状态失败: %w", err)
	}
	tmp := s.recordPath(rec.Rel) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("写封版状态失败: %w", err)
	}
	if err := atomicfile.Replace(tmp, s.recordPath(rec.Rel)); err != nil {
		return fmt.Errorf("替换封版状态失败: %w", err)
	}
	return nil
}

// Forget drops a version's record (used after the version directory
// itself is deleted into the trash).
func (s *Store) Forget(rel string) error {
	err := os.Remove(s.recordPath(rel))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// resolveDir validates rel end-to-end and returns its absolute path.
func (s *Store) resolveDir(rel string) (string, error) {
	segs, err := store.SplitRel(rel)
	if err != nil {
		return "", err
	}
	if store.IsHidden(segs) {
		return "", store.ErrNotFound
	}
	abs, err := s.st.Resolve(segs)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", store.ErrNotFound
		}
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrNotVersionDir, rel)
	}
	return abs, nil
}

// ---------- status (§6.2) ----------

// Status returns the effective seal state of a version directory. A
// record claiming "sealed" is only believed after the directory
// fingerprint (file count + total size + manifest body hash) is
// re-checked against the live directory; any disagreement degrades
// the directory to unsealed with a stale warning, so a directory that
// was moved or replaced out-of-band can never inherit a seal.
func (s *Store) Status(rel string) Info {
	rec, err := s.loadRecord(rel)
	if err != nil || rec == nil {
		return Info{Record: rec}
	}
	if rec.State != StateSealed {
		return Info{Record: rec}
	}
	stale := func(reason string) Info {
		return Info{Record: rec, Stale: true, StaleReason: reason}
	}
	abs, err := s.resolveDir(rel)
	if err != nil {
		return stale("版本目录不存在或不可访问")
	}
	entries, err := hashman.Collect(abs, s.manifestName)
	if err != nil {
		return stale("目录遍历失败: " + err.Error())
	}
	var total int64
	for _, e := range entries {
		total += e.Size
	}
	if len(entries) != rec.FileCount || total != rec.TotalSize {
		return stale(fmt.Sprintf("目录指纹不一致（记录 %d 个文件/%d 字节，实际 %d 个文件/%d 字节）",
			rec.FileCount, rec.TotalSize, len(entries), total))
	}
	body, err := os.ReadFile(filepath.Join(abs, s.manifestName))
	if err != nil {
		return stale("封版清单文件缺失")
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		// The file set matches the record exactly; only the manifest
		// body was touched. That is the §6.2 alarm case, not a swap:
		// stay sealed and flag it, so no consumer silently degrades
		// to unsealed and no one serves or trusts the forged body.
		return Info{Record: rec, Sealed: true, ManifestTampered: true,
			StaleReason: "封版清单本体与服务记录不一致（疑似被篡改）"}
	}
	return Info{Record: rec, Sealed: true}
}

// IsSealed implements the upload package's SealChecker hook. Under
// the 0.8.0 model a directory is sealed when its governing TYPE
// LAYER is frozen (sealing / sealed / abnormal, plan-0.8.0 §3), or
// when its governing version folder still carries an effective
// format-1 legacy seal (§7 recognition: a 0.7.0 seal keeps its
// folder frozen until it is released through the one-click entry).
func (s *Store) IsSealed(dirRel string) bool {
	return s.FrozenForPath(dirRel)
}

// SealedAt returns the recorded seal time of a version directory
// when it is (fingerprint-verified) sealed — the moment the version
// became immutable. The cleanup scanner uses it to age sealed
// versions from their seal instead of their newest file's mtime
// (disposition D41): a sealed version's content no longer changes,
// so its "age" for retention is when it was sealed. ok is false
// for unsealed or stale versions.
func (s *Store) SealedAt(rel string) (time.Time, bool) {
	// 0.8.0: a version folder under a sealed type layer ages from
	// the layer's seal moment.
	if layer, ok := GoverningLayer(rel); ok {
		if rec, err := s.loadLayerRecord(layer); err == nil && rec != nil && rec.State == StateSealed {
			return rec.SealedAt, true
		}
	}
	info := s.Status(rel)
	if !info.Sealed || info.Record == nil {
		return time.Time{}, false
	}
	return info.Record.SealedAt, true
}

// ---------- seal / unseal (§6.3) ----------

// Seal generates the manifest for a version directory by fully
// recomputing every file (§6.5: no cache), writes it into the
// directory, re-verifies it (§6.3 second pass), records the seal in
// the service-private state and finally sets every file read-only as
// the anti-fumble auxiliary line. Returns the record and any read-only
// warnings (read-only failures do not undo a seal: the hash state is
// the integrity anchor, §6.3).
func (s *Store) Seal(rel, username string) (*Record, []string, error) {
	unlock := s.locks.Lock(rel)
	defer unlock()

	abs, err := s.resolveDir(rel)
	if err != nil {
		return nil, nil, err
	}
	if s.Status(rel).Sealed {
		return nil, nil, fmt.Errorf("%w: %s", ErrAlreadySealed, rel)
	}
	entries, err := hashman.Collect(abs, s.manifestName)
	if err != nil {
		return nil, nil, err
	}
	pairs := make([]hashman.Pair, 0, len(entries))
	var total int64
	for _, e := range entries {
		sum, err := hashman.HashFile(e.Abs) // fresh full hash, never cached
		if err != nil {
			return nil, nil, fmt.Errorf("计算 %s 的哈希失败: %w", e.Rel, err)
		}
		pairs = append(pairs, hashman.Pair{Rel: e.Rel, Hash: sum})
		total += e.Size
	}
	text := hashman.Render(pairs)

	// Write the manifest atomically (dot-prefixed temp in the same
	// directory: invisible to listings and excluded from Collect).
	manifestAbs := filepath.Join(abs, s.manifestName)
	tmpAbs := filepath.Join(abs, "."+s.manifestName+".tmp")
	if err := os.WriteFile(tmpAbs, []byte(text), 0o644); err != nil {
		return nil, nil, fmt.Errorf("写封版清单失败: %w", err)
	}
	// Windows rename cannot replace an existing file; a previous
	// (stale) manifest is removed first — the record is only saved
	// after the new manifest verifies, so a crash here just leaves
	// the directory unsealed and re-sealable.
	_ = os.Remove(manifestAbs)
	if err := atomicfile.Replace(tmpAbs, manifestAbs); err != nil {
		os.Remove(tmpAbs)
		return nil, nil, fmt.Errorf("落位封版清单失败: %w", err)
	}

	// Second pass (§6.3): re-read the manifest from disk and prove the
	// directory still matches it exactly (set + sizes), so a file
	// that changed or landed mid-seal cannot slip into a sealed set.
	fail := func(err error) (*Record, []string, error) {
		os.Remove(manifestAbs)
		return nil, nil, err
	}
	back, err := os.ReadFile(manifestAbs)
	if err != nil {
		return fail(fmt.Errorf("复核时重读清单失败: %w", err))
	}
	backPairs, err := hashman.Parse(string(back))
	if err != nil {
		return fail(fmt.Errorf("复核时清单解析失败: %w", err))
	}
	if len(backPairs) != len(pairs) {
		return fail(fmt.Errorf("封版复核不一致：清单条目数发生变化，请重试"))
	}
	for i := range pairs {
		if backPairs[i] != pairs[i] {
			return fail(fmt.Errorf("封版复核不一致：%s 在封版期间发生变化，请重试", pairs[i].Rel))
		}
	}
	entries2, err := hashman.Collect(abs, s.manifestName)
	if err != nil {
		return fail(err)
	}
	if len(entries2) != len(entries) {
		return fail(fmt.Errorf("封版复核不一致：文件集合在封版期间发生变化，请重试"))
	}
	for i := range entries {
		if entries2[i].Rel != entries[i].Rel || entries2[i].Size != entries[i].Size {
			return fail(fmt.Errorf("封版复核不一致：%s 在封版期间发生变化，请重试", entries[i].Rel))
		}
	}

	rec := &Record{
		Rel:            rel,
		State:          StateSealed,
		SealedBy:       username,
		SealedAt:       time.Now(),
		ManifestSHA256: sha256Hex(text),
		FileCount:      len(entries),
		TotalSize:      total,
	}
	if err := s.saveRecord(rec); err != nil {
		return nil, nil, err
	}

	var warnings []string
	for _, e := range entries {
		if err := setReadOnly(e.Abs, true); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s 设置只读失败: %v", e.Rel, err))
		}
	}
	return rec, warnings, nil
}

// Unseal lifts a seal: read-only attributes are cleared and the record
// flips to unsealed. The manifest file stays on disk but is stale from
// this moment; the next seal regenerates it (§6.3).
func (s *Store) Unseal(rel, username string) error {
	unlock := s.locks.Lock(rel)
	defer unlock()

	rec, err := s.loadRecord(rel)
	if err != nil {
		return err
	}
	if rec == nil || rec.State != StateSealed {
		return fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	if abs, err := s.resolveDir(rel); err == nil {
		if entries, err := hashman.Collect(abs, s.manifestName); err == nil {
			for _, e := range entries {
				_ = setReadOnly(e.Abs, false) // best effort
			}
		}
		// The manifest itself was never read-only (it is written after
		// hashing), nothing to clear for it.
	}
	rec.State = StateUnsealed
	rec.UnsealedBy = username
	rec.UnsealedAt = time.Now()
	return s.saveRecord(rec)
}

// ---------- verification (§6.5) ----------

// Verify fully recomputes a sealed version and diffs it against its
// manifest. The manifest body is authenticated against the
// service-private record before it is trusted (§6.2); content checks
// always recompute from disk (§6.5: no cache, so mtime rollback and
// cache poisoning gain an attacker nothing here).
func (s *Store) Verify(rel string) (*Diff, error) {
	unlock := s.locks.Lock(rel)
	defer unlock()

	rec, err := s.loadRecord(rel)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.State != StateSealed {
		return nil, fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	abs, err := s.resolveDir(rel)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(filepath.Join(abs, s.manifestName))
	if err != nil {
		if os.IsNotExist(err) {
			return &Diff{ManifestMissing: true}, nil
		}
		return nil, err
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		return &Diff{ManifestTampered: true}, nil
	}
	pairs, err := hashman.Parse(string(body))
	if err != nil {
		// A body whose hash matched yet does not parse cannot occur
		// unless the record itself was forged; treat as tampering.
		return &Diff{ManifestTampered: true}, nil
	}
	entries, err := hashman.Collect(abs, s.manifestName)
	if err != nil {
		return nil, err
	}
	want := make(map[string]string, len(pairs))
	for _, p := range pairs {
		want[p.Rel] = p.Hash
	}
	have := make(map[string]hashman.Entry, len(entries))
	for _, e := range entries {
		have[e.Rel] = e
	}
	d := &Diff{}
	for _, p := range pairs {
		e, ok := have[p.Rel]
		if !ok {
			d.Missing = append(d.Missing, p.Rel)
			continue
		}
		sum, err := hashman.HashFile(e.Abs)
		if err != nil {
			return nil, fmt.Errorf("校验 %s 时读取失败: %w", p.Rel, err)
		}
		if sum != p.Hash {
			d.Changed = append(d.Changed, p.Rel)
		}
	}
	for _, e := range entries {
		if _, ok := want[e.Rel]; !ok {
			d.Extra = append(d.Extra, e.Rel)
		}
	}
	sort.Strings(d.Missing)
	sort.Strings(d.Extra)
	sort.Strings(d.Changed)
	d.OK = !d.ManifestTampered && !d.ManifestMissing &&
		len(d.Missing) == 0 && len(d.Extra) == 0 && len(d.Changed) == 0
	return d, nil
}

// ManifestBody returns the on-disk manifest of a sealed version after
// authenticating its body against the service-private record (§6.2) —
// the /api/manifest path for sealed directories serves exactly this,
// never a recomputation and never an unauthenticated body.
func (s *Store) ManifestBody(rel string) (string, error) {
	rec, err := s.loadRecord(rel)
	if err != nil {
		return "", err
	}
	if rec == nil || rec.State != StateSealed {
		return "", fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	abs, err := s.resolveDir(rel)
	if err != nil {
		return "", err
	}
	body, err := os.ReadFile(filepath.Join(abs, s.manifestName))
	if err != nil {
		return "", err
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		return "", ErrManifestTampered
	}
	return string(body), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// keyedMutex is a refcounted per-key mutex (per-version operation
// locks: seal/unseal/verify of one version never interleave).
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*refMutex
}

type refMutex struct {
	mu   sync.Mutex
	refs int
}

func newKeyedMutex() *keyedMutex { return &keyedMutex{m: map[string]*refMutex{}} }

func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	rm, ok := k.m[key]
	if !ok {
		rm = &refMutex{}
		k.m[key] = rm
	}
	rm.refs++
	k.mu.Unlock()
	rm.mu.Lock()
	return func() {
		rm.mu.Unlock()
		k.mu.Lock()
		rm.refs--
		if rm.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
