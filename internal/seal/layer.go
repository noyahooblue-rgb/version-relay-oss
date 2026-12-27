// Type-layer sealing (plan-0.8.0 §1.2/§1.8/§1.9/§3): the seal unit
// moved from the level-4 version directory (0.7.0) to the level-3
// type layer. One layer seal produces ONE total manifest at the
// layer root covering every version folder below it, plus the loose
// files sitting directly at the layer root (own segment, frozen but
// never uploaded). The format-1 machinery in seal.go stays for
// legacy records only (recognition + one-click release, §7).
package seal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
	"version-relay/internal/store"
	"version-relay/internal/users"
)

// Layer seal states (plan-0.8.0 §3). StateUnsealed is shared with
// the format-1 records.
const (
	StateSealing  = "sealing"
	StateAbnormal = "abnormal"
)

// LayerStateUnsealed aliases StateUnsealed for layer-side callers.
const LayerStateUnsealed = StateUnsealed

// Type layer names (§1.1 whitelist; constrains creation and sealing
// only — existing non-compliant directories keep browsing).
const (
	TypeFormal    = "正式版本"
	TypeFeature   = "功能版本"
	manifestFmtV2 = 2
)

// IsTypeName reports whether a level-3 directory name is on the
// §1.1 whitelist.
func IsTypeName(name string) bool { return name == TypeFormal || name == TypeFeature }

// IsLayerDir reports whether rel is exactly a level-3 type-layer path.
func IsLayerDir(rel string) bool {
	if rel == "" {
		return false
	}
	return len(strings.Split(rel, "/")) == 3
}

// GoverningLayer maps any slash path to its type layer (first three
// segments). Paths shallower than a layer have none.
func GoverningLayer(rel string) (string, bool) {
	if rel == "" {
		return "", false
	}
	segs := strings.Split(rel, "/")
	if len(segs) < 3 {
		return "", false
	}
	return strings.Join(segs[:3], "/"), true
}

// TypeNameOf returns the level-3 segment of a path at or below a
// layer ("" when the path is shallower).
func TypeNameOf(rel string) string {
	segs := strings.Split(rel, "/")
	if len(segs) < 3 {
		return ""
	}
	return segs[2]
}

var (
	ErrAlreadySealing   = errors.New("该类型层正在封版中")
	ErrSealAbnormal     = errors.New("该类型层处于封版异常状态")
	ErrNoVersionFolders = errors.New("该类型层下没有非空版本文件夹，不能封版")
	ErrHasLegacySeals   = errors.New("该类型层下存在旧版封版，请先一键解除后再封版")
	ErrNotTypeLayer     = errors.New("目标不是类型层目录")
	ErrTypeName         = errors.New("类型层目录名必须是「正式版本」或「功能版本」")
)

// FolderDigest is one version folder's slice of a layer manifest
// (§1.9): the digest depends only on this folder's own entries.
type FolderDigest struct {
	Name      string `json:"name"`
	Digest    string `json:"digest"`
	FileCount int    `json:"file_count"`
	TotalSize int64  `json:"total_size"`
}

// LayerRecord is the format-2 seal state of one type layer. It
// lives in the same service-private directory as format-1 records,
// keyed by the layer's relative path.
type LayerRecord struct {
	Format         int            `json:"format"`
	Rel            string         `json:"rel"`
	State          string         `json:"state"` // unsealed | sealing | sealed | abnormal
	SealedBy       string         `json:"sealed_by,omitempty"`
	SealedByID     string         `json:"sealed_by_id,omitempty"`
	SealedByName   string         `json:"sealed_by_name,omitempty"`
	SealedAt       time.Time      `json:"sealed_at,omitempty"`
	ManifestSHA256 string         `json:"manifest_sha256,omitempty"`
	Folders        []FolderDigest `json:"folders,omitempty"`
	RootDigest     string         `json:"root_digest,omitempty"`
	RootFileCount  int            `json:"root_file_count"`
	RootTotalSize  int64          `json:"root_total_size"`
	FileCount      int            `json:"file_count"`
	TotalSize      int64          `json:"total_size"`
	AbnormalReason string         `json:"abnormal_reason,omitempty"`
	// Guard is the open unseal window (v1.5), stored apart from the
	// manifest fields above; nil when no window is open.
	Guard *UnsealGuard `json:"unseal_guard,omitempty"`
	// Recovering marks an abnormal record rebuilt after damage whose
	// layer has not been proven unchanged yet (see recover.go).
	Recovering bool `json:"recovering,omitempty"`
	// Sum is the digest over the record's own text; set only on disk.
	Sum string `json:"sum,omitempty"`
}

// FolderCount is the number of non-empty version folders the seal
// covers (empty folders never enter the manifest, §1.8 (b)).
func (r *LayerRecord) FolderCount() int { return len(r.Folders) }

// HistoryEvent is one line of a layer's seal history (§3: every
// seal/unseal is kept, queryable). Legacy releases ride the same log
// (§7: 逐夹写审计与历史记录）. User is the actor's login name; the
// M2.5 fields (UserID, Name, IP) carry the identity frozen at action
// time (plan-0.8.0 §13.4) — empty on pre-M2.5 events, where display
// falls back to the login name.
type HistoryEvent struct {
	At          time.Time `json:"at"`
	Action      string    `json:"action"` // seal | unseal | legacy_release | legacy_release_all
	User        string    `json:"user"`
	UserID      string    `json:"user_id,omitempty"`
	Name        string    `json:"name,omitempty"`
	IP          string    `json:"ip,omitempty"`
	ManifestSHA string    `json:"manifest_sha256,omitempty"`
	FolderCount int       `json:"folder_count,omitempty"`
	FileCount   int       `json:"file_count,omitempty"`
	Folder      string    `json:"folder,omitempty"` // legacy release: the folder released
	LegacySHA   string    `json:"legacy_manifest_sha256,omitempty"`
	Detail      string    `json:"detail,omitempty"`
}

// DisplayName is the actor's display string for this event: the
// frozen name, falling back to the login (§13.4).
func (e HistoryEvent) DisplayName() string {
	if e.Name != "" {
		return e.Name
	}
	return e.User
}

// LayerInfo is the effective status of a type layer.
type LayerInfo struct {
	Record        *LayerRecord // nil when never sealed under the new model
	State         string       // unsealed | sealing | sealed | abnormal
	Frozen        bool         // writes refused (sealing / sealed / abnormal)
	ManifestStale bool         // sealed on record but the live tree disagrees (drives abnormal)
	StaleReason   string
	// Unreadable says why the seal could not be checked right now, e.g. a
	// virus scanner holds the manifest. Nothing disagrees with the seal.
	Unreadable       string
	ManifestTampered bool         // file set matches, only the manifest body differs (§6.2 alarm case)
	Legacy           []LegacySeal // old-format seals still present below this layer
	RootFileCount    int          // loose files at the layer root in the current manifest
}

// Digest computes the §1.9 per-folder digest over (rel, size, hash)
// triples: entries sorted by relative path BYTE order, each rendered
// "rel\0size\0sha256hex", joined with "\n", the whole string hashed
// as UTF-8. Paths are the manifest's raw bytes — no normalization
// of any kind (§1.9 byte rules) — so every implementation on every
// platform derives the identical digest.
func Digest(entries []ManifestEntry) string {
	sorted := append([]ManifestEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Rel < sorted[j].Rel })
	var b strings.Builder
	for i, e := range sorted {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s\x00%d\x00%s", e.Rel, e.Size, e.Hash)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// ManifestEntry is one file of a layer manifest: Rel is the path
// inside its segment (folder-relative for folder entries, bare name
// for the root segment).
type ManifestEntry struct {
	Rel  string
	Size int64
	Hash string
	// SHA1/MD5 are computed in the SAME read pass as Hash at seal
	// time (0.8.1) and persisted ONLY in
	// the seal record's sidecar data (see checks.go) — the
	// manifest file and the §1.9 digest inputs never carry them.
	SHA1 string
	MD5  string
	Abs  string // filesystem path (not serialized)
	// ident is the file's identity recorded around its seal hash
	// (rc5 §11.2, not serialized).
	ident hashcache.Identity
}

// layerTree is one full collection pass over a type layer.
type layerTree struct {
	Folders   map[string][]ManifestEntry // version folder name -> entries
	Root      []ManifestEntry            // loose files at the layer root
	EmptyDirs []string                   // version folders with no files at all
}

// --- sealed layer tree cache (rc5 §17) ---
//
// Every browse page of a sealed layer used to walk the whole layer
// (LayerStatus, the manifest folder set and the card previews: up to
// three walks per page, also for a version page). A sealed layer is
// frozen, so its tree is kept in memory and reused while the seal
// record and the manifest file (size and mtime) are unchanged. Write
// events and the search reconcile call Invalidate; verify, seal and
// unseal always walk (they call collectLayer directly).

type sealedTree struct {
	recKey  string
	manSize int64
	manMod  int64
	tree    *layerTree
}

func sealedRecKey(rec *LayerRecord) string {
	return rec.State + "|" + rec.ManifestSHA256 + "|" + rec.SealedAt.UTC().Format(time.RFC3339Nano)
}

// sealedTreeOf returns the layer tree, from the cache when rec is a
// sealed record and nothing it depends on changed. The tree is shared:
// callers must not modify it.
func (s *Store) sealedTreeOf(rel, abs string, rec *LayerRecord) (*layerTree, error) {
	if rec == nil || rec.State != StateSealed {
		return s.collectLayer(abs)
	}
	mi, merr := os.Stat(filepath.Join(abs, s.manifestName))
	key := sealedRecKey(rec)
	if merr == nil {
		s.treeMu.Lock()
		c := s.treeCache[rel]
		s.treeMu.Unlock()
		if c != nil && c.recKey == key && c.manSize == mi.Size() && c.manMod == mi.ModTime().UnixNano() {
			return c.tree, nil
		}
	}
	tree, err := s.collectLayer(abs)
	if err != nil || merr != nil {
		return tree, err
	}
	s.treeMu.Lock()
	if s.treeCache == nil {
		s.treeCache = map[string]*sealedTree{}
	}
	s.treeCache[rel] = &sealedTree{recKey: key, manSize: mi.Size(), manMod: mi.ModTime().UnixNano(), tree: tree}
	s.treeMu.Unlock()
	return tree, nil
}

// Invalidate drops the cached tree of every layer under rel and of the
// layer rel lies in (a project, batch, layer, version or file path).
func (s *Store) Invalidate(rel string) {
	rel = strings.Trim(strings.ReplaceAll(rel, "\\", "/"), "/")
	s.treeMu.Lock()
	defer s.treeMu.Unlock()
	for k := range s.treeCache {
		if rel == "" || k == rel || strings.HasPrefix(k, rel+"/") || strings.HasPrefix(rel, k+"/") {
			delete(s.treeCache, k)
		}
	}
}

// collectLayer walks a layer directory once and buckets every file.
// Exclusions (§1.8): the manifest file itself at the layer root; a
// manifest-named file directly inside a version folder (a 0.7.0
// legacy manifest — it belongs to the old seal, never to the new
// total manifest); hidden entries (hashman.Collect semantics); the
// trash area never lives under the storage root, and upload temp
// files live in the data dir, so neither can appear here.
func (s *Store) collectLayer(abs string) (*layerTree, error) {
	s.layerWalks.Add(1)
	tree := &layerTree{Folders: map[string][]ManifestEntry{}}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if de.Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("清单范围包含符号链接 %s，拒绝生成", name)
		}
		if !de.IsDir() {
			if name == s.manifestName {
				continue // the layer's own manifest
			}
			info, err := de.Info()
			if err != nil {
				return nil, err
			}
			tree.Root = append(tree.Root, ManifestEntry{Rel: name, Size: info.Size(), Abs: filepath.Join(abs, name)})
			continue
		}
		entries, err := hashman.Collect(filepath.Join(abs, name), "")
		if err != nil {
			return nil, err
		}
		var kept []ManifestEntry
		for _, e := range entries {
			if e.Rel == s.manifestName {
				continue // legacy manifest inside the folder (§1.8 exclusion)
			}
			kept = append(kept, ManifestEntry{Rel: e.Rel, Size: e.Size, Abs: e.Abs})
		}
		if len(kept) == 0 {
			// 口径 (b): an empty folder — including one holding ONLY a
			// legacy manifest — never enters the manifest.
			tree.EmptyDirs = append(tree.EmptyDirs, name)
			continue
		}
		tree.Folders[name] = kept
	}
	return tree, nil
}

// manifestPairs renders the total manifest (§1.8): folder segments
// first (folders in byte order, entries prefixed "<folder>/"), then
// the root segment with bare names. The plain sha256sum format is
// kept so existing tooling (`sha256sum -c` from the layer root)
// still verifies a layer tree unchanged.
func manifestPairs(tree *layerTree) []hashman.Pair {
	names := make([]string, 0, len(tree.Folders))
	for name := range tree.Folders {
		names = append(names, name)
	}
	sort.Strings(names)
	var pairs []hashman.Pair
	for _, name := range names {
		entries := append([]ManifestEntry(nil), tree.Folders[name]...)
		sort.Slice(entries, func(i, j int) bool { return entries[i].Rel < entries[j].Rel })
		for _, e := range entries {
			pairs = append(pairs, hashman.Pair{Rel: name + "/" + e.Rel, Hash: e.Hash})
		}
	}
	root := append([]ManifestEntry(nil), tree.Root...)
	sort.Slice(root, func(i, j int) bool { return root[i].Rel < root[j].Rel })
	for _, e := range root {
		pairs = append(pairs, hashman.Pair{Rel: e.Rel, Hash: e.Hash})
	}
	return pairs
}

// summarize turns a hashed tree into the record's per-folder
// digests and totals.
func summarize(tree *layerTree) (folders []FolderDigest, rootDigest string, fileCount int, totalSize int64) {
	names := make([]string, 0, len(tree.Folders))
	for name := range tree.Folders {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entries := tree.Folders[name]
		fd := FolderDigest{Name: name, Digest: Digest(entries), FileCount: len(entries)}
		for _, e := range entries {
			fd.TotalSize += e.Size
		}
		folders = append(folders, fd)
		fileCount += fd.FileCount
		totalSize += fd.TotalSize
	}
	rootDigest = Digest(tree.Root)
	for _, e := range tree.Root {
		fileCount++
		totalSize += e.Size
	}
	return folders, rootDigest, fileCount, totalSize
}

// ---------- layer records ----------

func (s *Store) loadLayerRecord(rel string) (*LayerRecord, error) {
	data, err := readRecordRetry(s.recordPath(rel))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取封版状态失败: %w", err)
	}
	if err != nil {
		if isLayerRel(rel) && s.recordLost(rel) {
			return s.recoverRecord(rel), nil
		}
		return nil, nil
	}
	rec, err := decodeRecord(data)
	if err != nil {
		if isLayerRel(rel) {
			return s.recoverRecord(rel), nil
		}
		return nil, err
	}
	if rec.Format != manifestFmtV2 || rec.Rel != rel {
		return nil, nil // a format-1 record or a foreign file: not a layer record
	}
	return rec, nil
}

func (s *Store) saveLayerRecord(rec *LayerRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec.State != StateAbnormal {
		rec.Recovering = false
	}
	data, err := encodeRecord(rec)
	if err != nil {
		return err
	}
	// Backup first: at any moment one of the two files is whole, and
	// the backup is never the older one (recover.go).
	backup := s.backupPath(rec.Rel)
	before, beforeErr := os.ReadFile(backup)
	if err := writeFlushed(backup, data); err != nil {
		return fmt.Errorf("写封版状态备份失败: %w", err)
	}
	if err := writeFlushed(s.recordPath(rec.Rel), data); err != nil {
		// The change did not happen, so the backup must not claim it.
		// If this fails too, the next start corrects the backup.
		if beforeErr == nil {
			_ = writeFlushed(backup, before)
		} else if os.IsNotExist(beforeErr) {
			_ = os.Remove(backup)
		}
		return fmt.Errorf("写封版状态失败: %w", err)
	}
	return nil
}

func (s *Store) historyPath(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".history.jsonl")
}

// appendHistory appends one event to the layer's history log. The
// log is append-only; a torn last line after a crash is tolerated
// by the reader.
func (s *Store) appendHistory(rel string, ev HistoryEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("写封版历史失败: %w", err)
	}
	f, err := os.OpenFile(s.historyPath(rel), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("写封版历史失败: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("写封版历史失败: %w", err)
	}
	// Recovery of a damaged record relies on this line.
	if err := f.Sync(); err != nil {
		return fmt.Errorf("写封版历史失败: %w", err)
	}
	return nil
}

// History returns the layer's full seal history, oldest first (§3:
// 历史封版记录全部保留，可查询）.
func (s *Store) History(rel string) ([]HistoryEvent, error) {
	data, err := os.ReadFile(s.historyPath(rel))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []HistoryEvent
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var ev HistoryEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue // torn tail line after a crash: history stays readable
		}
		out = append(out, ev)
	}
	return out, nil
}

// resolveLayerDir validates a layer path end-to-end.
func (s *Store) resolveLayerDir(rel string) (string, error) {
	segs, err := store.SplitRel(rel)
	if err != nil {
		return "", err
	}
	if len(segs) != 3 {
		return "", fmt.Errorf("%w: %s", ErrNotTypeLayer, rel)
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
		return "", fmt.Errorf("%w: %s", ErrNotTypeLayer, rel)
	}
	return abs, nil
}

// ---------- layer status (§3) ----------

// LayerStatus returns the layer's effective state. A record claiming
// "sealed" is believed only after a fingerprint pass (per-folder
// counts/sizes + manifest body hash — names and sizes, not content
// hashes; full content re-verification is VerifyLayer's job). A
// fingerprint disagreement marks the layer abnormal (§3: content
// changed under a seal is exactly the abnormal entry condition; the
// full re-verification at task start / 校验完整性 confirms it). The
// manifest-body-only disagreement keeps the §6.2 alarm semantics.
func (s *Store) LayerStatus(rel string) LayerInfo {
	info := LayerInfo{State: StateUnsealed}
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		rec = lockedRecord(rel, err)
	}
	if rec == nil {
		info.Legacy = s.LegacySeals(rel)
		return info
	}
	info.Record = rec
	info.State = rec.State
	info.Legacy = s.LegacySeals(rel)
	switch rec.State {
	case StateSealing:
		info.Frozen = true
		return info
	case StateAbnormal:
		info.Frozen = true
		info.ManifestStale = true
		info.StaleReason = rec.AbnormalReason
		return info
	case StateSealed:
		info.Frozen = true
		info.RootFileCount = rec.RootFileCount
	default:
		return info
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		info.ManifestStale = true
		info.StaleReason = "类型层目录不存在或不可访问"
		return info
	}
	tree, err := s.sealedTreeOf(rel, abs, rec)
	if rerr := recheckReadError(err, "类型层目录"); rerr != nil {
		info.Unreadable = rerr.Error()
		return info
	}
	if err != nil {
		info.ManifestStale = true
		info.StaleReason = "目录遍历失败: " + err.Error()
		return info
	}
	// Fingerprint: folder set + per-folder count/size + root count/size.
	fpOK := len(tree.Folders) == len(rec.Folders) && len(tree.Root) == rec.RootFileCount
	if fpOK {
		var rootSize int64
		for _, e := range tree.Root {
			rootSize += e.Size
		}
		fpOK = rootSize == rec.RootTotalSize
	}
	if fpOK {
		for _, fd := range rec.Folders {
			entries, ok := tree.Folders[fd.Name]
			if !ok || len(entries) != fd.FileCount {
				fpOK = false
				break
			}
			var sz int64
			for _, e := range entries {
				sz += e.Size
			}
			if sz != fd.TotalSize {
				fpOK = false
				break
			}
		}
	}
	if !fpOK {
		info.ManifestStale = true
		info.StaleReason = "目录指纹与封版记录不一致（文件集合或大小发生变化）"
		return info
	}
	body, err := readManifestFn(filepath.Join(abs, s.manifestName))
	if rerr := recheckReadError(err, "封版清单文件"); rerr != nil {
		info.Unreadable = rerr.Error()
		return info
	}
	if err != nil {
		info.ManifestStale = true
		info.StaleReason = "封版清单文件缺失"
		return info
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		info.ManifestTampered = true
		info.StaleReason = "封版清单本体与服务记录不一致（疑似被篡改）"
	}
	return info
}

// DiskFolders lists the layer's on-disk version folders in the
// manifest shape (0.8.2 backend gaps batch): folders with files
// carry their file count and total size; empty folders are
// included with zero counts — the disk-side count口径 (an empty
// folder is still a version folder on disk; it just never enters
// a seal manifest, §1.8 (b)). Digests stay empty: nothing has
// been sealed. layer-status serves this for UNSEALED layers,
// while a sealed layer's folders follow the manifest — one
// version-folder count口径 for logged-in and anonymous readers.
func (s *Store) DiskFolders(rel string) ([]FolderDigest, error) {
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return nil, err
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return nil, err
	}
	return diskFoldersOf(tree), nil
}

// diskFoldersOf renders a collected tree as the per-folder
// digests (name / file count / total size; no content digest —
// the disk is unsealed, there is nothing frozen to digest).
func diskFoldersOf(tree *layerTree) []FolderDigest {
	out := make([]FolderDigest, 0, len(tree.Folders)+len(tree.EmptyDirs))
	for name, entries := range tree.Folders {
		fd := FolderDigest{Name: name, FileCount: len(entries)}
		for _, e := range entries {
			fd.TotalSize += e.Size
		}
		out = append(out, fd)
	}
	for _, name := range tree.EmptyDirs {
		out = append(out, FolderDigest{Name: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// DiskStats is DiskFolders plus the layer-wide totals in the
// sealed record's 口径 (version folders + root loose files, see
// summarize), from ONE collection pass. It backs the layer-status
// answer for UNSEALED layers (0.8.3): the
// publish page's header statistics （总文件数 / 总大小） must show
// in the unsealed state too, with the same numbers the seal
// record will freeze when the layer is sealed.
func (s *Store) DiskStats(rel string) (folders []FolderDigest, fileCount int, totalSize int64, err error) {
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return nil, 0, 0, err
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return nil, 0, 0, err
	}
	folders = diskFoldersOf(tree)
	for _, fd := range folders {
		fileCount += fd.FileCount
		totalSize += fd.TotalSize
	}
	for _, e := range tree.Root {
		fileCount++
		totalSize += e.Size
	}
	return folders, fileCount, totalSize, nil
}

// PreviewFile is one file of a version folder's preview list
// (0.8.3 第三批 #12): Name is the path relative to the version
// folder (a plain file name for top-level files, matching the
// prototype's examples), Size in bytes.
type PreviewFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// FolderPreviews returns, per version folder of the layer, the
// folder's 3 largest files — recursive, subfolder files included
// (one metadata walk, no content reads) — ordered by size
// descending, ties by relative path ascending. Folders with no
// files are absent from the map. It backs the layer-status
// folders' preview_files field, the data the anonymous publish
// page's cards will read instead of one /api/list call per card.
func (s *Store) FolderPreviews(rel string) (map[string][]PreviewFile, error) {
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return nil, err
	}
	rec, _ := s.loadLayerRecord(rel)
	tree, err := s.sealedTreeOf(rel, abs, rec)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]PreviewFile, len(tree.Folders))
	for name, entries := range tree.Folders {
		sorted := append([]ManifestEntry(nil), entries...)
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].Size != sorted[j].Size {
				return sorted[i].Size > sorted[j].Size
			}
			return sorted[i].Rel < sorted[j].Rel
		})
		n := 3
		if len(sorted) < n {
			n = len(sorted)
		}
		pf := make([]PreviewFile, 0, n)
		for _, e := range sorted[:n] {
			pf = append(pf, PreviewFile{Name: e.Rel, Size: e.Size})
		}
		out[name] = pf
	}
	return out, nil
}

// LayerFrozen reports whether the layer currently refuses writes
// (sealing / sealed / abnormal). It is the oplock freeze predicate's
// backing function. A sealed record whose fingerprint no longer
// matches stays frozen — that disagreement IS the abnormal state.
func (s *Store) LayerFrozen(rel string) bool {
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return true // unreadable is not "unsealed" (audit A1)
	}
	if rec == nil {
		return false
	}
	switch rec.State {
	case StateSealing, StateSealed, StateAbnormal:
		return true
	}
	return false
}

// FrozenForPath reports whether any ancestor type layer of dirRel
// (including its own layer) is frozen, or the path's own version
// folder still carries an effective legacy seal (§7 recognition).
// This is the write-freeze predicate for every write path.
func (s *Store) FrozenForPath(dirRel string) bool {
	if layer, ok := GoverningLayer(dirRel); ok && s.LayerFrozen(layer) {
		return true
	}
	// v1.5: an open unseal window refuses writes into the layer root
	// and the locked version folders.
	if s.WindowRefusal(dirRel) != "" {
		return true
	}
	if gov, ok := GoverningVersion(dirRel); ok {
		if st := s.Status(gov); st.Sealed {
			return true
		}
	}
	return false
}

// VoidLayer erases a type layer's seal record when the layer
// directory itself is deleted into the trash (plan-0.8.0 §14.4):
// the record stops being effective immediately, the append-only
// history is kept and gains a "voided" event, and a later restore
// of the layer comes back UNSEALED (the §14.4 restore rule).
func (s *Store) VoidLayer(rel string, op users.Operator, detail string) error {
	_ = s.appendHistory(rel, HistoryEvent{
		At: time.Now(), Action: "voided",
		User: op.Login, UserID: op.UserID, Name: op.Name, IP: op.IP,
		Detail: detail,
	})
	s.DropLayerChecks(rel)
	for _, p := range []string{s.backupPath(rel), s.recordPath(rel)} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// FrozenLayersUnder lists the type layers at or below scope whose
// seal state is frozen (sealing / sealed / abnormal) — the §3
// ancestor-freeze judgement for deleting or renaming a project or
// batch directory: the operation is refused while any layer below
// it is frozen, and the refusal names the layers.
func (s *Store) FrozenLayersUnder(scope string) []string {
	var layers []string
	for _, rel := range s.layersOnDisk(scope) {
		if s.LayerFrozen(rel) {
			layers = append(layers, rel)
		}
	}
	return layers
}

// layersOnDisk lists every type layer directory at or below scope.
func (s *Store) layersOnDisk(scope string) []string {
	abs, err := s.st.Resolve(mustSegs(scope))
	if err != nil {
		return nil
	}
	var layers []string
	var walk func(dir, rel string, depth int)
	walk = func(dir, rel string, depth int) {
		if depth == 3 {
			layers = append(layers, rel)
			return
		}
		des, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, de := range des {
			if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
				continue
			}
			child := de.Name()
			if rel != "" {
				child = rel + "/" + de.Name()
			}
			walk(filepath.Join(dir, de.Name()), child, depth+1)
		}
	}
	depth := 0
	if scope != "" {
		depth = len(strings.Split(scope, "/"))
	}
	walk(abs, scope, depth)
	sort.Strings(layers)
	return layers
}

// mustSegs splits a relative path for resolution, tolerating bad
// input by yielding no segments (the caller then resolves the root).
func mustSegs(rel string) []string {
	segs, err := store.SplitRel(rel)
	if err != nil {
		return nil
	}
	return segs
}

// ---------- seal / unseal / verify (§3) ----------

// SealLayer seals a whole type layer. Sequence (§3): enter the
// sealing state (freeze effective from this moment) → wait for
// in-flight upload commits to drain through the lock manager →
// collect + fully hash → write the total manifest → second pass →
// record sealed + history. Any failure before the record lands
// reverts the layer to unsealed and removes the half-written
// manifest, leaving the layer re-sealable.
func (s *Store) SealLayer(rel, username string) (*LayerRecord, []string, error) {
	return s.SealLayerBy(rel, users.Operator{Login: username}, nil)
}

// SealLayerBy is SealLayer with the actor's frozen identity (§13.4)
// recorded in the layer record and the history event. progress,
// when non-nil, reports the P6 determinate progress (0.8.2): it is
// called once with (0, total) after the file set is collected and
// then as hashing advances — done is monotonic and equals total
// exactly when the seal's hash work is complete. The seal hashes
// the tree TWICE (the initial pass plus the §3 second-pass
// re-hash), so the per-file callbacks of both passes are folded
// into the file-count denominator (done = hashed/2, capped at
// total) instead of ever reporting more files than exist.
func (s *Store) SealLayerBy(rel string, op users.Operator, progress func(done, total int)) (*LayerRecord, []string, error) {
	username := op.Login
	unlock := s.locks.Lock(rel)
	defer unlock()

	if why := s.Held(rel); why != "" {
		return nil, nil, fmt.Errorf("%w：%s", ErrLayerHeld, why)
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return nil, nil, err
	}
	if !IsTypeName(TypeNameOf(rel)) {
		return nil, nil, fmt.Errorf("%w: %s", ErrTypeName, TypeNameOf(rel))
	}
	if legacy := s.LegacySeals(rel); len(legacy) > 0 {
		names := make([]string, 0, len(legacy))
		for _, l := range legacy {
			names = append(names, l.Folder)
		}
		return nil, nil, fmt.Errorf("%w（%s）", ErrHasLegacySeals, strings.Join(names, "、"))
	}
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return nil, nil, err
	}
	if rec != nil {
		switch rec.State {
		case StateSealed:
			return nil, nil, fmt.Errorf("%w: %s", ErrAlreadySealed, rel)
		case StateSealing:
			return nil, nil, fmt.Errorf("%w: %s", ErrAlreadySealing, rel)
		case StateAbnormal:
			if rec.Guard != nil {
				return nil, nil, fmt.Errorf("%w: %s（重封校验不通过，须系统管理员核对后清除）", ErrSealAbnormal, rel)
			}
			return nil, nil, fmt.Errorf("%w: %s（请先校验完整性，或由系统管理员清除）", ErrSealAbnormal, rel)
		}
	}
	// Pre-check before entering the sealing state: at least one
	// non-empty version folder must exist (§1.8 boundary — the
	// count is over NON-EMPTY folders).
	pre, err := s.collectLayer(abs)
	if err != nil {
		return nil, nil, err
	}
	if len(pre.Folders) == 0 {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoVersionFolders, rel)
	}

	if rec == nil {
		rec = &LayerRecord{Rel: rel}
	}
	rec.State = StateSealing
	rec.AbnormalReason = ""
	if err := s.saveLayerRecord(rec); err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*LayerRecord, []string, error) {
		rec.State = StateUnsealed
		rec.Folders = nil
		rec.ManifestSHA256 = ""
		_ = s.saveLayerRecord(rec)
		_ = os.Remove(filepath.Join(abs, s.manifestName))
		return nil, nil, err
	}

	// §3: commits already in flight land or are refused BEFORE the
	// hash pass starts; commits arriving from now on are refused at
	// the gate because the layer is frozen (sealing state).
	if s.ops != nil {
		s.ops.WaitCommitsDrained(rel)
	}

	tree, err := s.collectLayer(abs)
	if err != nil {
		return fail(err)
	}
	if len(tree.Folders) == 0 {
		return fail(fmt.Errorf("%w: %s", ErrNoVersionFolders, rel))
	}
	// P6 progress (see SealLayerBy): denominator = the collected
	// file count; the one content pass reports through onFile
	// (rc5 §11.2: the second pass reads no contents).
	var onFile func(size int64)
	if progress != nil {
		total := len(tree.Root)
		for _, list := range tree.Folders {
			total += len(list)
		}
		progress(0, total)
		hashed := 0
		onFile = func(size int64) {
			hashed++
			done := hashed
			if done > total {
				done = total
			}
			progress(done, total)
		}
	}
	if s.hashHook != nil {
		s.hashHook()
	}
	// rc5 §11.2: one content pass, each file opened without write
	// sharing and its identity recorded around the hash.
	if err := s.hashTreeOnce(rel, tree, onFile, false); err != nil {
		return fail(err)
	}
	// v1.5: the reseal check lives here, so the web seal, the API
	// seal and the pipeline's auto-seal all pass through it.
	if g := rec.Guard; g != nil {
		folders, rootDigest, _, _ := summarize(tree)
		if bad := checkGuard(g, tree, folders, rootDigest); bad != "" {
			rec.State = StateAbnormal
			rec.AbnormalReason = "重封校验不通过：" + bad
			rec.Folders = nil
			rec.ManifestSHA256 = ""
			_ = s.saveLayerRecord(rec)
			_ = os.Remove(filepath.Join(abs, s.manifestName))
			_ = s.appendHistory(rel, HistoryEvent{At: time.Now(), Action: "reseal_refused",
				User: username, UserID: op.UserID, Name: op.Name, IP: op.IP, Detail: bad})
			return nil, nil, fmt.Errorf("%w（%s）", ErrResealMismatch, bad)
		}
	}
	text := hashman.Render(manifestPairs(tree))
	if s.afterHashHook != nil {
		s.afterHashHook()
	}

	manifestAbs := filepath.Join(abs, s.manifestName)
	tmpAbs := filepath.Join(abs, "."+s.manifestName+".tmp")
	if err := os.WriteFile(tmpAbs, []byte(text), 0o644); err != nil {
		return fail(fmt.Errorf("写封版清单失败: %w", err))
	}
	_ = os.Remove(manifestAbs)
	if err := atomicfile.Replace(tmpAbs, manifestAbs); err != nil {
		os.Remove(tmpAbs)
		return fail(fmt.Errorf("落位封版清单失败: %w", err))
	}
	// Second pass (rc5 §11.2): re-walk the layer without reading
	// contents; the file set must be the same and every file's
	// identity unchanged (a file without a real change time is read
	// again instead).
	if err := s.recheckTree(abs, tree); err != nil {
		return fail(err)
	}

	folders, rootDigest, fileCount, totalSize := summarize(tree)
	rec.State = StateSealed
	rec.SealedBy = username
	rec.SealedByID = op.UserID
	rec.SealedByName = op.Name
	rec.SealedAt = time.Now()
	rec.ManifestSHA256 = sha256Hex(text)
	rec.Folders = folders
	rec.RootDigest = rootDigest
	rec.RootFileCount = len(tree.Root)
	rec.RootTotalSize = 0
	for _, e := range tree.Root {
		rec.RootTotalSize += e.Size
	}
	rec.FileCount = fileCount
	rec.TotalSize = totalSize
	guard := rec.Guard
	rec.Guard = nil
	if err := s.saveLayerRecord(rec); err != nil {
		rec.Guard = guard
		return fail(err)
	}
	// Remote-comparison sidecar: the
	// SHA1/MD5 from the seal read pass are persisted next to the
	// record, bound to this manifest's body hash. A write failure
	// does not undo the seal — the JFrog precheck backfills the
	// same values on demand — but it is surfaced as a warning.
	// 0.8.6: the write is retried once
	// automatically; when it still fails, the fixed
	// SidecarWarningText joins the warnings (the original warning
	// stays), which the seal result exposes as sidecar_warning.
	var warnings []string
	if _, err := s.saveLayerChecksRetry(rel, rec.ManifestSHA256,
		checksFromTree(tree, rec.ManifestSHA256, rel).Entries); err != nil {
		warnings = append(warnings,
			fmt.Sprintf("远端比对附属数据写入失败（首次预检将自动补算）: %v", err),
			SidecarWarningText)
	}
	_ = s.appendHistory(rel, HistoryEvent{
		At: rec.SealedAt, Action: "seal", User: username,
		UserID: op.UserID, Name: op.Name, IP: op.IP,
		ManifestSHA: rec.ManifestSHA256, FolderCount: len(folders), FileCount: fileCount,
	})

	for name, list := range tree.Folders {
		for _, e := range list {
			if err := s.setReadOnlyKeep(e.Abs, rel+"/"+name+"/"+e.Rel, true); err != nil {
				warnings = append(warnings, fmt.Sprintf("%s 设置只读失败: %v", e.Rel, err))
			}
		}
	}
	for _, e := range tree.Root {
		if err := s.setReadOnlyKeep(e.Abs, rel+"/"+e.Rel, true); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s 设置只读失败: %v", e.Rel, err))
		}
	}
	return rec, warnings, nil
}

// UnsealLayer opens an append unseal window (v1.5): existing
// version folders and the layer root stay locked and read-only;
// only new version folders may be added before the reseal.
func (s *Store) UnsealLayer(rel, username string) error {
	return s.UnsealLayerBy(rel, users.Operator{Login: username})
}

// UnsealLayerBy is UnsealLayer with the actor's frozen identity
// (§13.4) recorded in the history event. Abnormal layers refuse;
// see ClearAbnormalBy.
func (s *Store) UnsealLayerBy(rel string, op users.Operator) error {
	return s.UnsealLayerMode(rel, op, UnsealAppend, "")
}

// LayerDiff is the outcome of a full layer verification (§3
// 校验完整性）: per-folder rollups plus root-segment detail. It
// covers the WHOLE layer manifest including the root segment.
type LayerDiff struct {
	OK               bool     `json:"ok"`
	ManifestTampered bool     `json:"manifest_tampered,omitempty"`
	ManifestMissing  bool     `json:"manifest_missing,omitempty"`
	Missing          []string `json:"missing,omitempty"`
	Extra            []string `json:"extra,omitempty"`
	Changed          []string `json:"changed,omitempty"`
}

// VerifyLayer fully recomputes the layer and diffs it against the
// stored total manifest (body authenticated against the record
// first, §6.2). State transitions (§3): a sealed layer whose
// content disagrees ENTERS the abnormal state; an abnormal layer
// that verifies clean EXITS back to sealed (exit ①). Every file is
// read (up to 4 at a time, one under a read limit).
func (s *Store) VerifyLayer(rel string) (*LayerDiff, error) {
	return s.verifyLayer(rel, true)
}

// VerifyLayerQuick is VerifyLayer for the publish path (redesign v2
// batch 5): the manifest is authenticated and the file set compared
// exactly as in VerifyLayer, but a file whose identity (file ID, size,
// modification time, real change time) is unchanged since it was
// hashed takes its digest from the hash cache instead of being read
// again — the same proof the seal itself relies on (rc5 §11.2). Files
// without such an entry, or without a real change time, are read.
// It only runs on a sealed layer and never moves an abnormal layer
// back to sealed: only the full VerifyLayer can do that.
func (s *Store) VerifyLayerQuick(rel string) (*LayerDiff, error) {
	return s.verifyLayer(rel, false)
}

func (s *Store) verifyLayer(rel string, fresh bool) (*LayerDiff, error) {
	unlock := s.locks.Lock(rel)
	defer unlock()

	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return nil, err
	}
	if rec == nil || (rec.State != StateSealed && rec.State != StateAbnormal) {
		return nil, fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	if !fresh && rec.State != StateSealed {
		return nil, fmt.Errorf("%w: %s", ErrSealAbnormal, rel)
	}
	if rec.State == StateAbnormal && rec.Guard != nil {
		// v1.5: verify never clears a reseal mismatch.
		return nil, fmt.Errorf("%w: %s", ErrResealMismatch, rel)
	}
	if rec.Recovering {
		return s.finishRecovery(rec)
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return nil, err
	}
	// The page's 校验完整性 and one-click publish show these errors.
	readable := func(err error, what string) error {
		if rerr := recheckReadError(err, what); rerr != nil {
			return rerr
		}
		return err
	}
	body, err := readManifestFn(filepath.Join(abs, s.manifestName))
	if err != nil {
		if os.IsNotExist(err) {
			d := &LayerDiff{ManifestMissing: true}
			s.markAbnormal(rec, "封版清单文件缺失")
			return d, nil
		}
		return nil, readable(err, "封版清单文件")
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		d := &LayerDiff{ManifestTampered: true}
		// The manifest body is the forged artifact; the state does
		// not change (fail-closed, §6.2 alarm semantics).
		return d, nil
	}
	pairs, err := hashman.Parse(string(body))
	if err != nil {
		return &LayerDiff{ManifestTampered: true}, nil
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return nil, readable(err, "类型层目录")
	}
	if err := s.hashTreeOnce(rel, tree, nil, fresh); err != nil {
		if errors.Is(err, errChangedDuringSeal) {
			return nil, errChangedDuringVerify
		}
		return nil, readable(err, "版本里的文件")
	}
	want := make(map[string]string, len(pairs))
	for _, p := range pairs {
		want[p.Rel] = p.Hash
	}
	have := map[string]string{}
	for name, entries := range tree.Folders {
		for _, e := range entries {
			have[name+"/"+e.Rel] = e.Hash
		}
	}
	for _, e := range tree.Root {
		have[e.Rel] = e.Hash
	}
	d := &LayerDiff{}
	for _, p := range pairs {
		h, ok := have[p.Rel]
		if !ok {
			d.Missing = append(d.Missing, p.Rel)
			continue
		}
		if h != p.Hash {
			d.Changed = append(d.Changed, p.Rel)
		}
	}
	for rel := range have {
		if _, ok := want[rel]; !ok {
			d.Extra = append(d.Extra, rel)
		}
	}
	sort.Strings(d.Missing)
	sort.Strings(d.Extra)
	sort.Strings(d.Changed)
	d.OK = len(d.Missing) == 0 && len(d.Extra) == 0 && len(d.Changed) == 0
	switch {
	case d.OK && rec.State == StateAbnormal:
		rec.State = StateSealed
		rec.AbnormalReason = ""
		_ = s.saveLayerRecord(rec)
	case !d.OK && rec.State == StateSealed:
		s.markAbnormal(rec, "校验完整性发现差异：内容与封版清单不一致")
	}
	return d, nil
}

// SealUnchanged marks a message about a file that could not be read, as
// opposed to one that differs from the seal.
const SealUnchanged = "封版没有变"

// recheckReadError turns a file-system error that says nothing about
// the content (a file held by a virus scanner, a disk that does not
// answer) into the reason this push stops; the layer stays sealed and
// the push can be started again. It returns nil when the content really
// differs from the seal: something is gone, or is not a plain file.
func recheckReadError(err error, what string) error {
	if errors.Is(err, errFileBusy) {
		return fmt.Errorf("读取%s失败，可能正被其他程序占用；%s，请稍后重试", what, SealUnchanged)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("读取%s失败（%v），可能正被其他程序占用；%s，请稍后重试", what, pe.Err, SealUnchanged)
}

// Seams for tests: a file held by another program.
var (
	recheckHashFn  = hashFilesParallel
	readManifestFn = atomicfile.ReadFile
)

// VerifyFoldersRecheck is the §3 pre-task re-verification: it covers
// ONLY the named version folders (the root segment is never
// uploaded and stays out of this check). Any disagreement moves the
// layer to abnormal; the caller then refuses the whole task before
// any PUT (§3: 一次性全验，任一夹不一致整任务拒绝启动）.
func (s *Store) VerifyFoldersRecheck(rel string, folders []string) error {
	unlock := s.locks.Lock(rel)
	defer unlock()

	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return err
	}
	if rec == nil || (rec.State != StateSealed && rec.State != StateAbnormal) {
		return fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	if rec.State == StateAbnormal {
		// Already known-bad: any task start is refused wholesale.
		return fmt.Errorf("%w: %s", ErrSealAbnormal, rel)
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return err
	}
	body, err := readManifestFn(filepath.Join(abs, s.manifestName))
	if err != nil {
		if rerr := recheckReadError(err, "封版清单文件"); rerr != nil {
			return rerr
		}
		s.markAbnormal(rec, "封版清单文件缺失")
		return ErrManifestTampered
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		return ErrManifestTampered
	}
	pairs, err := hashman.Parse(string(body))
	if err != nil {
		return ErrManifestTampered
	}
	want := map[string]string{}
	for _, p := range pairs {
		want[p.Rel] = p.Hash
	}
	for _, folder := range folders {
		entries, err := hashman.Collect(filepath.Join(abs, folder), "")
		if err != nil {
			if rerr := recheckReadError(err, "版本 "+folder); rerr != nil {
				return rerr
			}
			s.markAbnormal(rec, "执行前重验失败: "+err.Error())
			return fmt.Errorf("%w: %s", ErrSealAbnormal, rel)
		}
		var kept []hashman.Entry
		var paths []string
		for _, e := range entries {
			if e.Rel == s.manifestName {
				continue
			}
			kept = append(kept, e)
			paths = append(paths, e.Abs)
		}
		sums, err := recheckHashFn(paths)
		if err != nil {
			if rerr := recheckReadError(err, "版本 "+folder+" 里的文件"); rerr != nil {
				return rerr
			}
			return err
		}
		have := make(map[string]string, len(kept))
		for i, e := range kept {
			have[folder+"/"+e.Rel] = sums[i]
		}
		bad := false
		for _, p := range pairs {
			if !strings.HasPrefix(p.Rel, folder+"/") {
				continue
			}
			h, ok := have[p.Rel]
			if !ok || h != p.Hash {
				bad = true
				break
			}
		}
		if !bad {
			for key := range have {
				if _, ok := want[key]; !ok {
					bad = true
					break
				}
			}
		}
		if bad {
			s.markAbnormal(rec, "执行前重验发现 "+folder+" 与封版清单不一致")
			return fmt.Errorf("%w: %s（%s 与清单不一致）", ErrSealAbnormal, rel, folder)
		}
	}
	return nil
}

// markAbnormal flips a sealed record to abnormal with a reason.
// Caller holds the layer lock.
func (s *Store) markAbnormal(rec *LayerRecord, reason string) {
	if rec.State == StateAbnormal {
		return
	}
	rec.State = StateAbnormal
	rec.AbnormalReason = reason
	_ = s.saveLayerRecord(rec)
}

// LayerManifestBody returns the stored total manifest after body
// authentication (§6.2), for the /api/manifest path of a sealed
// layer.
func (s *Store) LayerManifestBody(rel string) (string, error) {
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return "", err
	}
	if rec == nil || (rec.State != StateSealed && rec.State != StateAbnormal) {
		return "", fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return "", err
	}
	body, err := readManifestFn(filepath.Join(abs, s.manifestName))
	if rerr := recheckReadError(err, "封版清单文件"); rerr != nil {
		return "", rerr
	}
	if err != nil {
		return "", err
	}
	if sha256Hex(string(body)) != rec.ManifestSHA256 {
		return "", ErrManifestTampered
	}
	return string(body), nil
}

// LayerManifestSlice returns the manifest of one directory below a
// frozen layer: the authenticated layer manifest's lines under sub,
// with paths relative to it — the text a fresh computation over
// unchanged files gives.
func (s *Store) LayerManifestSlice(rel, sub string) (string, error) {
	body, err := s.LayerManifestBody(rel)
	if err != nil {
		return "", err
	}
	pairs, err := hashman.Parse(body)
	if err != nil {
		return "", ErrManifestTampered
	}
	prefix := strings.Trim(sub, "/") + "/"
	var out []hashman.Pair
	for _, p := range pairs {
		if r, ok := strings.CutPrefix(p.Rel, prefix); ok && r != s.manifestName {
			out = append(out, hashman.Pair{Rel: r, Hash: p.Hash})
		}
	}
	return hashman.Render(out), nil
}

// ReconcileStartup performs the §3 startup reconciliation for layer
// records: a record left in "sealing" by a crash reverts to
// unsealed and its half-written manifest is removed (the seal is
// void, the layer re-sealable). It scans the record directory for
// format-2 records.
func (s *Store) ReconcileStartup() (int, error) {
	s.reconcileRecords()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			continue
		}
		rec, err := decodeRecord(data)
		if err != nil || rec.Format != manifestFmtV2 {
			continue
		}
		if rec.State != StateSealing {
			continue
		}
		rec.State = StateUnsealed
		rec.Folders = nil
		rec.ManifestSHA256 = ""
		if err := s.saveLayerRecord(rec); err != nil {
			return n, err
		}
		if abs, err := s.resolveLayerDir(rec.Rel); err == nil {
			_ = os.Remove(filepath.Join(abs, s.manifestName))
		}
		n++
	}
	return n, nil
}
