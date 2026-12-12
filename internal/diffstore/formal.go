package diffstore

// rc6 batch 1 (design "比对规则：只比正式版"): only 正式版本 are compared.
// A 正式版本 gets two conclusions — against the previous 正式版本 of the
// same batch (same sub-version) and against the latest 正式版本 of an
// earlier batch. 功能版本 are neither captured nor compared, and can
// never carry the 已上生产 mark.

import (
	"errors"
	"fmt"
	"strings"
)

// Layer type folder names (the third path segment of a version rel).
const (
	LayerFormal  = "正式版本"
	LayerFeature = "功能版本"
)

var (
	// ErrFeatureNoDiff refuses a snapshot or comparison of a 功能版本.
	ErrFeatureNoDiff = errors.New("功能版本不参与比对（只比正式版本）")
	// ErrFeatureProduction refuses the 已上生产 mark on a 功能版本.
	ErrFeatureProduction = errors.New("功能版本不能标已上生产")
	// ErrCrossSubVersion refuses a manual comparison across sub-versions.
	ErrCrossSubVersion = errors.New("只能比对同一子版本（Y/O/M）的正式版本")
)

// IsFeatureVersionRel reports whether rel lies in a 功能版本 layer.
func IsFeatureVersionRel(rel string) bool {
	_, _, lt, _ := ParseLayerFromVersionRel(rel)
	return lt == LayerFeature
}

// IsFeatureLayerRel reports whether a type-layer rel ("P/B/功能版本")
// is a 功能版本 layer.
func IsFeatureLayerRel(layerRel string) bool {
	layerRel = strings.Trim(strings.ReplaceAll(layerRel, "\\", "/"), "/")
	i := strings.LastIndex(layerRel, "/")
	return layerRel[i+1:] == LayerFeature
}

// sealedBefore orders snapshots by effective seal time, then Seq.
func sealedBefore(a, b SnapshotMeta) bool {
	ea, eb := effectiveSealedAt(a), effectiveSealedAt(b)
	if ea != eb {
		return ea < eb
	}
	return a.Seq < b.Seq
}

// FindPrevFormalInBatch returns the same-batch baseline of a 正式版本:
// the latest live 正式版本 of the same project, batch and sub-version
// sealed before snap. The batch's first 正式版本 has none.
func (s *Store) FindPrevFormalInBatch(snap SnapshotMeta) (SnapshotMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.findPrevFormalInBatchLocked(snap)
}

func (s *Store) findPrevFormalInBatchLocked(snap SnapshotMeta) (SnapshotMeta, bool) {
	if snap.Unrecognized || snap.LayerType != LayerFormal || snap.Batch == "" {
		return SnapshotMeta{}, false
	}
	var best SnapshotMeta
	found := false
	for _, m := range s.state.Snapshots {
		if m.ID == snap.ID || m.VersionRel == snap.VersionRel || m.Superseded || recycled(m) || m.Unrecognized {
			continue
		}
		if m.LayerType != LayerFormal || m.Batch != snap.Batch || !sameSubVersion(m, snap) {
			continue
		}
		if !sealedBefore(m, snap) {
			continue
		}
		if !found || sealedBefore(best, m) {
			best, found = m, true
		}
	}
	return best, found
}

// MetaByID returns the metadata of one snapshot.
func (s *Store) MetaByID(id string) (SnapshotMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Snapshots {
		if m.ID == id {
			return m, true
		}
	}
	return SnapshotMeta{}, false
}

// ChainBaseline returns the manual baseline saved for a chain ("" if none).
func (s *Store) ChainBaseline(chainKey string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.ChainBaselines[chainKey]
}

// CheckManualPair enforces the rc6 manual-comparison rule: two 正式版本
// of the same sub-version. Baseline uploads (source baseline_upload)
// keep their own layer type and follow the same rule. Unrecognised
// version names (no sub-version parsed) stay allowed on purpose: the
// automatic lines skip them, so a person picking both sides by hand
// is the only way to compare them.
func (s *Store) CheckManualPair(oldID, newID string) error {
	a, ok1 := s.MetaByID(oldID)
	b, ok2 := s.MetaByID(newID)
	if !ok1 || !ok2 {
		return ErrSnapshotNotFound
	}
	if a.LayerType != LayerFormal || b.LayerType != LayerFormal {
		return ErrFeatureNoDiff
	}
	if !sameSubVersion(a, b) {
		return ErrCrossSubVersion
	}
	return nil
}

// CardLine is one conclusion line: "<label>：无变化" or the counts.
// withSQL=false leaves the SQL count out (viewer without the SQL list).
func CardLine(label string, added, modified, deleted, sqlChanges int, withSQL bool) string {
	if label == "" {
		label = "比上一版"
	}
	if added == 0 && modified == 0 && deleted == 0 && (sqlChanges == 0 || !withSQL) {
		return label + "：无变化"
	}
	if !withSQL {
		return fmt.Sprintf("%s：新增 %d、修改 %d、删除 %d 个文件", label, added, modified, deleted)
	}
	return fmt.Sprintf("%s：新增 %d、修改 %d、删除 %d 个文件；SQL 变化 %d 条", label, added, modified, deleted, sqlChanges)
}

// crossLabel names the cross-batch line for snap against prev.
func crossLabel(snap, prev SnapshotMeta) string {
	switch {
	case prev.VersionRel == snap.VersionRel:
		return "比上一次上传的同名版本"
	case prev.Batch != snap.Batch:
		return "比上批次 " + prev.Batch
	default:
		return "比手动基线 " + prev.VersionName
	}
}

// BuildCard runs both rc6 comparisons for a 正式版本 snapshot and
// returns its card. A 功能版本 (or an unrecognised name) gets nil:
// it has no card. Errors land on the card, never returned.
func (s *Store) BuildCard(snap SnapshotMeta) *CardSummary {
	if snap.LayerType != LayerFormal {
		return nil
	}
	cs := &CardSummary{
		VersionRel:   snap.VersionRel,
		VersionName:  snap.VersionName,
		SnapshotID:   snap.ID,
		Unrecognized: snap.Unrecognized,
		State:        "no_baseline",
	}
	if prev, ok := s.FindPreviousInChain(snap); ok {
		rep, err := s.Compare(prev.ID, snap.ID, "chain")
		if err != nil {
			cs.State = "failed"
			cs.Error = err.Error()
		} else {
			cs.State = "ready"
			cs.ReportID = rep.ID
			cs.BaselineID = prev.ID
			cs.BaselineName = prev.VersionName
			cs.BaselineLabel = crossLabel(snap, prev)
			cs.AddedCount = len(rep.Added)
			cs.ModifiedCount = len(rep.Modified)
			cs.DeletedCount = len(rep.Deleted)
			cs.SQLChangeCount = len(rep.SQLChanges)
			cs.SummaryText = CardLine(cs.BaselineLabel, cs.AddedCount, cs.ModifiedCount, cs.DeletedCount, cs.SQLChangeCount, true)
		}
	}
	if sb, ok := s.FindPrevFormalInBatch(snap); ok {
		cs.SameBatchBaselineID = sb.ID
		cs.SameBatchBaselineName = sb.VersionName
		cs.SameBatchLabel = "比本批次上一次（" + sb.VersionName + "）"
		rep, err := s.Compare(sb.ID, snap.ID, "same_batch")
		if err != nil {
			cs.SameBatchError = err.Error()
			if cs.State == "no_baseline" {
				// The only line failed: show the failure, not "无基线".
				cs.State = "failed"
				cs.Error = "比本批次上一次：" + err.Error()
			}
		} else {
			cs.SameBatchReportID = rep.ID
			cs.SameBatchAdded = len(rep.Added)
			cs.SameBatchModified = len(rep.Modified)
			cs.SameBatchDeleted = len(rep.Deleted)
			cs.SameBatchSQL = len(rep.SQLChanges)
			cs.SameBatchSummary = CardLine(cs.SameBatchLabel, cs.SameBatchAdded, cs.SameBatchModified, cs.SameBatchDeleted, cs.SameBatchSQL, true)
			if cs.State == "no_baseline" {
				cs.State = "ready" // the same-batch line alone is a result
			}
		}
	}
	return cs
}

// FeatureMigration is the rc6 start-up cleanup of 功能版本 leftovers,
// returned once for the audit log.
type FeatureMigration struct {
	ProductionCleared []SnapshotMeta // 已上生产 marks removed from 功能版本
	CardsHidden       int            // 功能版本 cards dropped (reports stay on disk)
}

// migrateFeatureLocked removes 已上生产 marks and cards of 功能版本 and
// drops manual chain baselines that point at one. Snapshot and report
// files are untouched: retention recycles them (7-day grace).
func (s *Store) migrateFeatureLocked() bool {
	changed := false
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		if m.LayerType == LayerFeature && m.Production {
			s.featureMig.ProductionCleared = append(s.featureMig.ProductionCleared, *m)
			m.Production, m.ProductionBy, m.ProductionAt = false, "", 0
			changed = true
		}
	}
	feature := map[string]bool{}
	for _, m := range s.state.Snapshots {
		if m.LayerType == LayerFeature {
			feature[m.ID] = true
		}
	}
	for k, id := range s.state.ChainBaselines {
		if feature[id] {
			delete(s.state.ChainBaselines, k)
			s.droppedBaselines = append(s.droppedBaselines, DroppedBaseline{
				OldKey: k, BaselineID: id, Reason: "功能版本不再比对，手动基线作废",
			})
			changed = true
		}
	}
	for rel := range s.state.Cards {
		if IsFeatureVersionRel(rel) {
			delete(s.state.Cards, rel)
			s.featureMig.CardsHidden++
			changed = true
		}
	}
	return changed
}

// TakeFeatureMigration returns and clears the start-up cleanup result.
func (s *Store) TakeFeatureMigration() FeatureMigration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.featureMig
	s.featureMig = FeatureMigration{}
	return out
}
