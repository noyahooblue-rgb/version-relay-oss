package diffstore

// rc5 batch 3b (design-rc5-field-fixes §2.2(2)-(4)): snapshots are
// kept while a baseline needs them; the rest become recyclable and are
// recycled after the grace period (file removed, metadata and reports
// kept). The space cap only ever removes recyclable snapshots. Blob GC
// runs once per pass and skips blobs pinned by in-flight captures.

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Retention states (SnapshotMeta.RetainState).
const (
	RetainKeep       = "keep"
	RetainRecyclable = "recyclable"
	RetainRecycled   = "recycled"
)

// DefaultGraceDays is the recycle grace period (user decision D-1, 12-09).
const DefaultGraceDays = 7

// testCaptureHook runs at capture stages (tests only).
var testCaptureHook func(stage string)

// RetentionResult summarizes one RunRetention pass.
type RetentionResult struct {
	Recycled int
	IDs      []string // recycled in this pass
	Alert    bool
}

func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// SetFolderExists tells the store how to check whether a version
// folder still exists in the storage root (keep reason 5).
func (s *Store) SetFolderExists(fn func(versionRel string) bool) {
	s.mu.Lock()
	s.folderExists = fn
	s.mu.Unlock()
}

// GCRuns counts blob GC runs (tests and diagnostics).
func (s *Store) GCRuns() int64 { return s.gcRuns.Load() }

func recycled(m SnapshotMeta) bool { return m.RetainState == RetainRecycled }

// pinBlob protects a blob from GC until the capture that writes or
// reuses it has saved its metadata (or failed). Taken under s.mu, the
// lock GC holds while deleting, so a pin either precedes the GC's view
// (blob kept) or follows the deletion (putBlob then rewrites it).
func (s *Store) pinBlob(sha string) {
	s.mu.Lock()
	if s.pins == nil {
		s.pins = map[string]int{}
	}
	s.pins[sha]++
	s.mu.Unlock()
}

func (s *Store) unpinLocked(shas []string) {
	for _, sha := range shas {
		if s.pins[sha] <= 1 {
			delete(s.pins, sha)
		} else {
			s.pins[sha]--
		}
	}
}

func (c *snapCapturer) pin(sha string) {
	c.store.pinBlob(sha)
	c.pinned = append(c.pinned, sha)
}

// unpinAll releases this capture's pins (idempotent).
func (c *snapCapturer) unpinAll() {
	if len(c.pinned) == 0 {
		return
	}
	c.store.mu.Lock()
	c.store.unpinLocked(c.pinned)
	c.store.mu.Unlock()
	c.pinned = nil
}

func subKey(m SnapshotMeta) string {
	return m.Project + "|" + m.Region + "|" + m.App + "|" + m.SubVersion
}

// keepReasonsLocked evaluates the §2.2(3) keep reasons for every live
// snapshot.
func (s *Store) keepReasonsLocked(facts orderFacts) map[string]string {
	why := map[string]string{}
	add := func(id, reason string) {
		if _, ok := why[id]; !ok {
			why[id] = reason
		}
	}
	live := func(m SnapshotMeta) bool { return !m.Superseded && !recycled(m) }

	// 3. production.
	for _, m := range s.state.Snapshots {
		if m.Production && !recycled(m) {
			add(m.ID, "已上生产")
		}
	}
	// 6. a comparison still running uses it. One that a person started may
	// use any release of the sub-version: which ones is only known once it
	// has its turn.
	busy := map[string]bool{}
	for rel, c := range s.state.Cards {
		if c.Job == JobRunning {
			for _, m := range s.state.Snapshots {
				if m.VersionRel == rel {
					busy[subKey(m)] = true
				}
			}
		}
	}
	for _, m := range s.state.Snapshots {
		if m.LayerType != LayerFormal || recycled(m) {
			continue
		}
		if busy[subKey(m)] {
			add(m.ID, "有比对进行中")
		} else if m.PartsRules == "" && !m.Superseded {
			add(m.ID, "模块清单还没有算好")
		}
	}
	for _, c := range s.state.Cards {
		if c.State == CardPending || c.Job == JobRunning {
			if c.SnapshotID != "" {
				add(c.SnapshotID, "有比对进行中")
			}
			if c.BaselineID != "" {
				add(c.BaselineID, "有比对进行中")
			}
		}
	}
	// 1. (rc6 B1) 功能版本 are no longer compared: none of their
	// snapshots is a baseline, so they recycle after the grace period.
	// 2. formal chains (rc6: the newest 正式版本 of each batch is also
	// the same-batch baseline of the batch's next one; an earlier one
	// is not kept once its folder is gone — its reports stay readable,
	// and keeping every 正式版本 would grow the space without need).: per sub-version, the newest snapshot of each batch.
	formal := map[string]map[string]SnapshotMeta{}
	for _, m := range s.state.Snapshots {
		if !live(m) || m.Unrecognized {
			continue
		}
		switch m.LayerType {
		case LayerFormal:
			k := subKey(m)
			if formal[k] == nil {
				formal[k] = map[string]SnapshotMeta{}
			}
			if cur, ok := formal[k][m.Batch]; !ok || effectiveSealedAt(m) > effectiveSealedAt(cur) {
				formal[k][m.Batch] = m
			}
		}
	}
	for _, perBatch := range formal {
		list := make([]SnapshotMeta, 0, len(perBatch))
		for _, m := range perBatch {
			list = append(list, m)
		}
		sort.Slice(list, func(i, j int) bool { return effectiveSealedAt(list[i]) > effectiveSealedAt(list[j]) })
		if len(list) > 0 {
			add(list[0].ID, "正式版本链最新批次（下一批次的基线）")
		}
		if len(list) > 1 {
			add(list[1].ID, "上一批次正式版基线")
		}
	}
	// 0.9.4: the last two releases that shipped a module (its next
	// baseline, and the one that tells whether a fix got lost), and the
	// last one that shipped a configuration file.
	done := map[string]bool{}
	limit := map[string]int{PartModule: 2, PartConfig: 1}
	for _, m := range s.state.Snapshots {
		if !live(m) || m.Unrecognized || m.LayerType != LayerFormal || done[subKey(m)] {
			continue
		}
		done[subKey(m)] = true
		line := releaseLine(s.state.Snapshots, m, facts)
		count := map[string]int{}
		for i := len(line) - 1; i >= 0; i-- {
			if recycled(line[i]) {
				continue
			}
			for _, p := range line[i].Parts {
				if count[p.Key] < limit[p.Kind] {
					count[p.Key]++
					add(line[i].ID, "有模块最近两次出包在这里")
				}
			}
		}
	}
	// 5. the version folder is still there.
	if s.folderExists != nil {
		for _, m := range s.state.Snapshots {
			if live(m) && m.LayerType != LayerFeature && s.folderExists(m.VersionRel) {
				add(m.ID, "版本文件夹仍在")
			}
		}
	}
	return why
}

// RunRetention recomputes keep reasons, recycles what is past the
// grace period, applies the space cap to recyclable snapshots only,
// and runs blob GC once if anything was recycled.
func (s *Store) RunRetention() RetentionResult {
	s.refreshParts(true) // which releases are needed goes by their parts
	s.retainMu.Lock()
	defer s.retainMu.Unlock()
	if s.isDegraded() {
		return RetentionResult{}
	}
	now := s.clock()
	grace := time.Duration(s.Config().GraceDays) * 24 * time.Hour

	facts := s.orderFacts()
	s.mu.Lock()
	why := s.keepReasonsLocked(facts)
	var gone []string
	changed := false
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		if recycled(*m) {
			continue
		}
		before := *m
		if r, ok := why[m.ID]; ok {
			m.RetainState, m.RetainReason, m.RecyclableSince = RetainKeep, r, 0
		} else {
			if m.RetainState != RetainRecyclable {
				m.RetainState, m.RetainReason, m.RecyclableSince = RetainRecyclable, "", now.Unix()
			}
			if now.Sub(time.Unix(m.RecyclableSince, 0)) >= grace {
				m.RetainState = RetainRecycled
				gone = append(gone, m.ID)
			}
		}
		if before.RetainState != m.RetainState || before.RetainReason != m.RetainReason || before.RecyclableSince != m.RecyclableSince {
			changed = true
		}
	}
	// Metadata first, files second: a kill in between leaves only
	// files of recycled rows, which the next GC removes.
	if changed {
		_ = s.saveStateLocked()
	}
	s.mu.Unlock()
	s.removeSnapshotFiles(gone)

	// Space cap: only recyclable snapshots may go early.
	maxBytes := s.Config().MaxSpaceBytes
	used := s.measureSnapshotDiskBytes()
	if used > maxBytes {
		s.mu.Lock()
		var cands []int
		for i, m := range s.state.Snapshots {
			if m.RetainState == RetainRecyclable {
				cands = append(cands, i)
			}
		}
		sort.Slice(cands, func(a, b int) bool {
			ma, mb := s.state.Snapshots[cands[a]], s.state.Snapshots[cands[b]]
			if ma.RecyclableSince != mb.RecyclableSince {
				return ma.RecyclableSince < mb.RecyclableSince
			}
			return ma.Seq < mb.Seq
		})
		var early []string
		freed := int64(0)
		for _, i := range cands {
			if used-freed <= maxBytes {
				break
			}
			m := &s.state.Snapshots[i]
			m.RetainState = RetainRecycled
			early = append(early, m.ID)
			freed += m.DeltaBytes
		}
		_ = s.saveStateLocked()
		s.mu.Unlock()
		s.removeSnapshotFiles(early)
		gone = append(gone, early...)
	}
	if len(gone) > 0 || s.recycledFilesLeft() {
		// A pass killed after its metadata save leaves files of recycled
		// rows (and their blobs) behind; the next pass finishes the job.
		s.gcUnreferencedBlobs()
		used = s.measureSnapshotDiskBytes()
	}
	alert := used > maxBytes
	msg := ""
	if alert {
		msg = "快照空间已超上限，剩余快照都是基线需要保留的（或已上生产），未自动清理，请系统管理员处理"
	}
	s.mu.Lock()
	if s.state.RetentionAlert != alert || s.state.RetentionAlertMsg != msg {
		s.state.RetentionAlert, s.state.RetentionAlertMsg = alert, msg
		_ = s.saveStateLocked()
	}
	s.mu.Unlock()
	return RetentionResult{Recycled: len(gone), IDs: gone, Alert: alert}
}

// recycledFilesLeft reports whether a recycled row still has its
// snapshot file on disk.
func (s *Store) recycledFilesLeft() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Snapshots {
		if recycled(m) {
			if _, err := os.Stat(s.snapshotPath(m.ID)); err == nil {
				return true
			}
		}
	}
	return false
}

func (s *Store) removeSnapshotFiles(ids []string) {
	for _, id := range ids {
		_ = os.Remove(s.snapshotPath(id))
	}
}

// EnforceRetention is the pre-rc5 entry point, kept for callers: one
// retention pass.
func (s *Store) EnforceRetention() (deletedIDs []string, alert bool) {
	r := s.RunRetention()
	return r.IDs, r.Alert
}

// gcUnreferencedBlobs removes blobs no live snapshot references and no
// capture has pinned, plus snapshot files of recycled rows. The slow
// part (reading snapshot files) runs without the lock; the deletion
// runs under s.mu after re-reading snapshots added meanwhile.
func (s *Store) gcUnreferencedBlobs() {
	s.gcRuns.Add(1)
	held := map[string]bool{} // every file SHA of a live snapshot (SQL parse cache)
	collect := func(ids []string, used map[string]bool) {
		for _, id := range ids {
			snap, err := s.LoadSnapshot(id)
			if err != nil {
				continue
			}
			for _, f := range snap.Files {
				if f.SHA256 != "" {
					held[f.SHA256] = true
				}
				if f.HasBlob && f.SHA256 != "" {
					used[f.SHA256] = true
				}
			}
		}
	}
	liveIDs := func() map[string]bool {
		out := map[string]bool{}
		for _, m := range s.state.Snapshots {
			if !recycled(m) {
				out[m.ID] = true
			}
		}
		return out
	}
	s.mu.RLock()
	first := liveIDs()
	s.mu.RUnlock()
	used := map[string]bool{}
	ids := make([]string, 0, len(first))
	for id := range first {
		ids = append(ids, id)
	}
	collect(ids, used)

	s.mu.Lock()
	defer s.mu.Unlock()
	var added []string
	for id := range liveIDs() {
		if !first[id] {
			added = append(added, id)
		}
	}
	collect(added, used)
	_ = filepath.WalkDir(filepath.Join(s.dir, "blobs"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".gz") {
			return nil
		}
		sha := strings.TrimSuffix(d.Name(), ".gz")
		if !used[sha] && s.pins[sha] == 0 {
			_ = os.Remove(p)
		}
		return nil
	})
	for sha, n := range s.pins { // a capture in flight is still writing them
		if n > 0 {
			held[sha] = true
		}
	}
	s.gcSQLCache(held)
	for _, m := range s.state.Snapshots {
		if recycled(m) {
			_ = os.Remove(s.snapshotPath(m.ID))
		}
	}
}

// ReportSnapshotsRecycled reports whether either snapshot of a report
// has been recycled (the report stays readable; no new comparison).
func (s *Store) ReportSnapshotsRecycled(r *Report) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Snapshots {
		if (m.ID == r.OldSnapshot.ID || m.ID == r.NewSnapshot.ID) && recycled(m) {
			return true
		}
	}
	return false
}
