package diffstore

// rc5 batch 3a (design-rc5-field-fixes §3.2, §2.2(5)): content-digest
// reuse, one current snapshot per version, build-number ordering of
// feature releases, and the same-name re-upload baseline.

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"version-relay/internal/hashman"
	"version-relay/internal/seal"
)

// SQLRulesVersion is the SQL-extraction rules version recorded on
// every snapshot (§3.2). Bump it whenever the extraction rules change,
// so unchanged versions are captured again under the new rules.
const SQLRulesVersion = 3

// RulesHash fingerprints the settings that change what a snapshot
// holds: the own-jar prefixes and the version-name rule (§3.2
// sql_config_hash; batch 4 adds the SQL exclusion rules).
func (c Config) RulesHash() string {
	pre := make([]string, 0, len(c.OwnJarPrefixes))
	for _, p := range c.OwnJarPrefixes {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			pre = append(pre, p)
		}
	}
	sort.Strings(pre)
	ex := make([]string, 0, len(c.SQLExcludePackages))
	for _, p := range c.SQLExcludePackages {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			ex = append(ex, p)
		}
	}
	sort.Strings(ex)
	sum := sha256.Sum256([]byte("pattern=" + strings.TrimSpace(c.VersionPattern) + "\nown=" + strings.Join(pre, "\x00") +
		"\nsqlexclude=" + strings.Join(ex, "\x00")))
	return hex.EncodeToString(sum[:])
}

func skipInSnapshot(rel string) bool {
	return strings.HasPrefix(filepath.Base(rel), ".version-relay.")
}

// ComputeFolderDigest returns the §1.9 folder digest (seal.Digest over
// relative path, size and sha256 of every file) of a version folder,
// for capture paths that do not come from a seal record.
func ComputeFolderDigest(absDir string) (string, error) {
	entries, err := hashman.Collect(absDir, "")
	if err != nil {
		return "", err
	}
	var list []seal.ManifestEntry
	for _, e := range entries {
		if skipInSnapshot(e.Rel) {
			continue
		}
		h, err := hashman.HashFile(e.Abs)
		if err != nil {
			return "", err
		}
		list = append(list, seal.ManifestEntry{Rel: e.Rel, Size: e.Size, Hash: h})
	}
	return seal.Digest(list), nil
}

// digestOfRecords derives the folder digest from a snapshot's own file
// list (top-level files only; nested archive entries contain "!/").
func digestOfRecords(files []FileRecord) string {
	var list []seal.ManifestEntry
	for _, f := range files {
		if strings.Contains(f.Path, "!/") {
			continue
		}
		list = append(list, seal.ManifestEntry{Rel: f.Path, Size: int64(f.Size), Hash: f.SHA256})
	}
	return seal.Digest(list)
}

// currentLocked returns the current (newest, not superseded) snapshot
// of a version folder.
func (s *Store) currentLocked(versionRel string) (SnapshotMeta, bool) {
	var best SnapshotMeta
	found := false
	for _, m := range s.state.Snapshots {
		if m.VersionRel == versionRel && !m.Superseded && (!found || m.Seq > best.Seq) {
			best, found = m, true
		}
	}
	return best, found
}

// Reusable reports whether the current snapshot of versionRel already
// matches digest under the current rules, so sealing again needs no
// new snapshot and no new card (§3.2).
func (s *Store) Reusable(versionRel, digest string) bool {
	_, ok := s.reusable(versionRel, digest)
	return ok
}

func (s *Store) reusable(versionRel, digest string) (SnapshotMeta, bool) {
	if digest == "" {
		return SnapshotMeta{}, false
	}
	versionRel = strings.Trim(strings.ReplaceAll(versionRel, "\\", "/"), "/")
	rules := s.Config().RulesHash()
	s.mu.RLock()
	defer s.mu.RUnlock()
	cur, ok := s.currentLocked(versionRel)
	// A recycled snapshot has no file to reuse (found by the 3c restore
	// test: a restored version "reused" its recycled snapshot).
	if !ok || recycled(cur) || cur.ContentDigest != digest || cur.SQLVersion != SQLRulesVersion || cur.SQLConfigHash != rules {
		return SnapshotMeta{}, false
	}
	return cur, true
}

// CaptureFolderDigest captures versionRel unless its current snapshot
// already matches digest (the seal record's §1.9 folder digest; empty
// means "compute while capturing"). reused reports a skipped capture.
func (s *Store) CaptureFolderDigest(versionRel, absDir, source, digest string) (snap *Snapshot, reused bool, err error) {
	if s.isDegraded() {
		return nil, false, ErrDiffPaused
	}
	if cur, ok := s.reusable(versionRel, digest); ok {
		s.mu.Lock()
		for i := range s.state.Snapshots {
			if s.state.Snapshots[i].ID == cur.ID {
				s.state.Snapshots[i].ResealedAt = time.Now().Unix()
				cur = s.state.Snapshots[i]
			}
		}
		err := s.saveStateLocked()
		s.mu.Unlock()
		return &Snapshot{Meta: cur}, true, err
	}
	snap, err = s.captureFolder(versionRel, absDir, source, digest)
	return snap, false, err
}

// supersedeLocked marks every other snapshot of versionRel superseded.
func (s *Store) supersedeLocked(versionRel, keepID string) {
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		if m.VersionRel == versionRel && m.ID != keepID {
			m.Superseded = true
		}
	}
}

// mergeDuplicates is the one-time §3.2 migration: per version folder
// the newest snapshot stays current, older ones are superseded (files
// kept; retention handles them). Idempotent.
func (s *Store) mergeDuplicates() {
	s.mu.Lock()
	defer s.mu.Unlock()
	newest := map[string]SnapshotMeta{}
	for _, m := range s.state.Snapshots {
		if m.Superseded {
			continue
		}
		if cur, ok := newest[m.VersionRel]; !ok || m.Seq > cur.Seq {
			newest[m.VersionRel] = m
		}
	}
	n := 0
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		if !m.Superseded && newest[m.VersionRel].ID != m.ID {
			m.Superseded = true
			n++
		}
	}
	if n > 0 && s.saveStateLocked() == nil {
		s.mergedSuperseded += n
	}
}

// TakeSupersededByMerge returns, once, how many duplicate snapshots
// the start-up merge marked superseded (for the audit log).
func (s *Store) TakeSupersededByMerge() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.mergedSuperseded
	s.mergedSuperseded = 0
	return n
}

// ListSnapshotsAll lists snapshots newest first; superseded ones only
// when includeSuperseded.
func (s *Store) ListSnapshotsAll(chainKey string, includeSuperseded bool) []SnapshotMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SnapshotMeta, 0, len(s.state.Snapshots))
	for _, m := range s.state.Snapshots {
		if (chainKey != "" && m.ChainKey != chainKey) || ((m.Superseded || recycled(m)) && !includeSuperseded) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq > out[j].Seq })
	return out
}

var buildNums = regexp.MustCompile(`\d+`)

// buildKey orders feature releases by their build number (B44.9 <
// B44.10), falling back to the time the version was first captured.
type buildKey struct {
	nums      []int
	firstSeen int64
}

func (s *Store) buildKeysLocked() map[string]buildKey {
	first := map[string]int64{}
	for _, m := range s.state.Snapshots {
		if t := effectiveSealedAt(m); first[m.VersionRel] == 0 || t < first[m.VersionRel] {
			first[m.VersionRel] = t
		}
	}
	cfg := s.cfg
	keys := make(map[string]buildKey, len(first))
	for _, m := range s.state.Snapshots {
		if _, done := keys[m.VersionRel]; done {
			continue
		}
		k := buildKey{firstSeen: first[m.VersionRel]}
		if b := ParseVersionName(cfg.VersionPattern, m.VersionName).Build; b != "" {
			for _, d := range buildNums.FindAllString(b, -1) {
				n, _ := strconv.Atoi(d)
				k.nums = append(k.nums, n)
			}
		}
		keys[m.VersionRel] = k
	}
	return keys
}

func (a buildKey) less(b buildKey) bool {
	if len(a.nums) > 0 && len(b.nums) > 0 {
		for i := 0; i < len(a.nums) && i < len(b.nums); i++ {
			if a.nums[i] != b.nums[i] {
				return a.nums[i] < b.nums[i]
			}
		}
		if len(a.nums) != len(b.nums) {
			return len(a.nums) < len(b.nums)
		}
	}
	return a.firstSeen < b.firstSeen
}

// sameNameBaselineLocked is the §2.2(5) fallback: the earlier upload of
// the same version name, only if that upload was deleted or replaced
// AND its content differs from snap's.
func (s *Store) sameNameBaselineLocked(snap SnapshotMeta) (SnapshotMeta, bool) {
	var best SnapshotMeta
	found := false
	for _, m := range s.state.Snapshots {
		if m.VersionRel != snap.VersionRel || m.ID == snap.ID || m.Seq > snap.Seq {
			continue
		}
		if (m.SourceDeletedAt == 0 && !m.Superseded) || recycled(m) {
			continue
		}
		if !found || m.Seq > best.Seq {
			best, found = m, true
		}
	}
	if !found || s.sameContent(best, snap) {
		return SnapshotMeta{}, false
	}
	return best, true
}

// sameContent compares folder digests, deriving a missing (rc4) one
// from the snapshot file.
func (s *Store) sameContent(a, b SnapshotMeta) bool {
	da, db := a.ContentDigest, b.ContentDigest
	if da == "" {
		da = s.digestFromFile(a.ID)
	}
	if db == "" {
		db = s.digestFromFile(b.ID)
	}
	return da != "" && da == db
}

func (s *Store) digestFromFile(id string) string {
	snap, err := s.LoadSnapshot(id)
	if err != nil {
		return ""
	}
	return digestOfRecords(snap.Files)
}
