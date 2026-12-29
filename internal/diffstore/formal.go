package diffstore

// rc6 batch 1 (design "比对规则：只比正式版"): only 正式版本 are compared.
// 功能版本 are neither captured nor compared, and can never carry the
// 已上生产 mark. Since 0.9.4 a person starts every comparison (plan.go,
// compare.go); this file also holds the card that shows the result.

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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
	ErrCrossSubVersion = errors.New("只能比对同一产品、同一子版本的正式版本")
	// ErrPreparing and ErrNotPrepared refuse to compare a version that was
	// sealed again: the snapshot there is shows it as it was before.
	ErrPreparing   = errors.New("正在准备比对数据，稍后再比")
	ErrNotPrepared = errors.New("重新封版后的比对数据还没有建成，系统会自动再试，请稍后再比")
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

// CheckManualPair enforces the rc6 manual-comparison rule: two 正式版本
// of the same sub-version. Baseline uploads (source baseline_upload)
// keep their own layer type and follow the same rule. Unrecognised
// version names (no sub-version parsed) stay allowed on purpose: nothing
// is suggested for them, so a person picking both sides by hand is the
// only way to compare them.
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

// NewCard is the card of a version nobody compared yet.
func NewCard(m SnapshotMeta) *CardSummary {
	return &CardSummary{
		VersionRel: m.VersionRel, VersionName: m.VersionName, SnapshotID: m.ID,
		Unrecognized: m.Unrecognized, State: CardNotCompared,
	}
}

// ref is the result a card shows, for its history.
func (c *CardSummary) ref() (ReportRef, bool) {
	if c.ReportID == "" {
		return ReportRef{}, false
	}
	at := c.ComparedAt
	if at == 0 {
		at = c.UpdatedAt
	}
	return ReportRef{ReportID: c.ReportID, Label: c.BaselineLabel, By: c.ComparedBy, At: at, OldRules: c.Rules < cardRules}, true
}

// remember moves the shown result of a card, and the second one that cards
// had before 0.9.4, into the history of the next.
func (c *CardSummary) remember(old *CardSummary) {
	if old == nil {
		return
	}
	if r, ok := old.ref(); ok {
		c.History = append(c.History, r)
	}
	if old.SameBatchReportID != "" {
		c.History = append(c.History, ReportRef{ReportID: old.SameBatchReportID, Label: old.SameBatchLabel, At: old.UpdatedAt, OldRules: true})
	}
	c.History = append(c.History, old.History...)
	if len(c.History) > maxHistory {
		c.History = c.History[:maxHistory]
	}
}

// WithoutSQL is the card for someone who may not see the SQL list. The
// result stays on the card in every state, so the state does not matter.
func (c CardSummary) WithoutSQL() *CardSummary {
	c.Warnings -= c.SQLWarnings
	c.Reverted -= c.Tally.SQLReverted
	c.SQLChangeCount, c.SameBatchSQL, c.SQLWarnings, c.Tally.SQLReverted = 0, 0, 0, 0
	if c.SummaryText != "" {
		t := c.Tally
		if c.Rules < cardRules { // it did not count the parts
			t.Compared = 1
		}
		c.SummaryText = resultLine(c.BaselineLabel, c.AddedCount, c.ModifiedCount, c.DeletedCount, 0, c.Reverted, c.Warnings, t, false)
	}
	if c.SameBatchSummary != "" {
		c.SameBatchSummary = CardLine(c.SameBatchLabel, c.SameBatchAdded, c.SameBatchModified, c.SameBatchDeleted, 0, false)
	}
	return &c
}

// changeCard stores a changed copy of the card of rel.
func (s *Store) changeCard(rel string, f func(c *CardSummary)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degraded {
		return ErrDiffPaused
	}
	c := CardSummary{VersionRel: rel}
	if old := s.state.Cards[rel]; old != nil {
		c = *old
	}
	f(&c)
	c.UpdatedAt = time.Now().Unix()
	s.state.Cards[rel] = &c
	return s.saveStateLocked()
}

// WantsCapture: there is no snapshot of what is sealed now, and nobody is
// known to be taking one after a restart.
func (c *CardSummary) WantsCapture() bool {
	return c.SnapshotID == "" && (c.State == CardPending || c.State == CardFailed)
}

// BeginCapture shows that a snapshot of the version is being taken.
func (s *Store) BeginCapture(rel string) error {
	return s.changeCard(rel, func(c *CardSummary) {
		_, _, _, c.VersionName = ParseLayerFromVersionRel(rel)
		if c.SnapshotID != "" {
			c.OldSnapshotID, c.SnapshotID = c.SnapshotID, ""
		}
		c.State, c.Error = CardPending, ""
	})
}

// FailCapture shows that no snapshot could be taken. When it was only to
// be taken anew, the one there is and its result stay.
func (s *Store) FailCapture(rel, cause string) error {
	return s.changeCard(rel, func(c *CardSummary) {
		if cur, ok := s.currentLocked(rel); ok && !recycled(cur) && c.SnapshotID == cur.ID {
			return
		}
		_, _, _, c.VersionName = ParseLayerFromVersionRel(rel)
		c.State, c.Error = CardFailed, cause
	})
}

// Captured brings the card up to date after a snapshot was taken. A result
// stays when the content is the same and only the rules changed.
func (s *Store) Captured(m SnapshotMeta) error {
	if m.LayerType != LayerFormal {
		return nil
	}
	return s.changeCard(m.VersionRel, func(c *CardSummary) {
		metas := s.state.Snapshots
		if cur, ok := s.currentLocked(m.VersionRel); ok {
			m = cur // two captures may end in either order
		}
		id := cmp.Or(c.OldSnapshotID, c.SnapshotID)
		i := slices.IndexFunc(metas, func(o SnapshotMeta) bool { return o.ID == id })
		if c.ReportID != "" && i >= 0 && sameContent(metas[i], m) {
			c.RulesChanged = c.RulesChanged || metas[i].SQLConfigHash != m.SQLConfigHash
			c.State, c.SnapshotID, c.OldSnapshotID, c.Error = CardReady, m.ID, "", ""
			return
		}
		old := *c
		*c = *NewCard(m)
		c.remember(&old)
	})
}

// sameContent: two snapshots of the very same files.
func sameContent(a, b SnapshotMeta) bool {
	return a.ID == b.ID || a.ContentDigest != "" && a.ContentDigest == b.ContentDigest
}

// MarkRulesChanged notes on every result that our own jars were chosen
// anew since.
func (s *Store) MarkRulesChanged() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degraded {
		return ErrDiffPaused
	}
	for rel, c := range s.state.Cards {
		if c != nil && c.ReportID != "" && c.Rules >= cardRules {
			n := *c
			n.RulesChanged = true
			s.state.Cards[rel] = &n
		}
	}
	return s.saveStateLocked()
}

// BeginCompare marks a comparison as running on the card, so that a stop of
// the service shows.
func (s *Store) BeginCompare(m SnapshotMeta, by string) error {
	var refused error
	err := s.changeCard(m.VersionRel, func(c *CardSummary) {
		if refused = c.outdated(); refused != nil {
			return
		}
		if c.State == "" || c.State == CardFailed || c.State == CardPending {
			old := *c
			*c = *NewCard(m)
			c.remember(&old)
		}
		c.Job, c.JobBy, c.JobError = JobRunning, by, ""
	})
	return cmp.Or(refused, err)
}

// outdated tells why the snapshot on record is not of what is sealed now.
func (c *CardSummary) outdated() error {
	switch {
	case c.SnapshotID != "":
		return nil
	case c.State == CardPending:
		return ErrPreparing
	case c.State == CardFailed && c.OldSnapshotID != "":
		return ErrNotPrepared
	}
	return nil
}

// EndCompare puts the result, or what went wrong, on the card.
func (s *Store) EndCompare(m SnapshotMeta, rep *Report, cause string) error {
	var suggested map[string]string
	if rep != nil {
		if p, err := s.Plan(rep.NewSnapshot.ID); err == nil {
			suggested = p.lastBases()
		}
	}
	return s.changeCard(m.VersionRel, func(c *CardSummary) {
		if rep == nil {
			c.Job, c.JobError = JobFailed, cause
			return
		}
		cur, ok := s.currentLocked(m.VersionRel)
		if ok && !sameContent(cur, m) {
			// Sealed again with other content while this ran.
			c.Job = ""
			c.History = append([]ReportRef{{ReportID: rep.ID, Label: rep.Label, By: rep.By, At: rep.CreatedAt}}, c.History...)
			return
		}
		old := *c
		*c = *NewCard(rep.NewSnapshot)
		if ok {
			c.SnapshotID = cur.ID // captured again while this ran
		}
		c.RulesChanged = rep.RulesHash != s.cfg.RulesHash()
		c.remember(&old)
		c.State, c.Rules = CardReady, cardRules
		c.ReportID, c.ComparedBy, c.ComparedAt = rep.ID, rep.By, rep.CreatedAt
		c.BaselineID, c.BaselineName, c.BaselineLabel = rep.OldSnapshot.ID, rep.OldSnapshot.VersionName, rep.Label
		c.AddedCount, c.ModifiedCount, c.DeletedCount = len(rep.Added), len(rep.Modified), len(rep.Deleted)
		c.SQLChangeCount, c.Reverted = len(rep.SQLChanges), len(rep.Reverted)
		c.Warnings = rep.warnings(true)
		c.SQLWarnings = c.Warnings - rep.warnings(false)
		c.Tally = rep.tally()
		c.SummaryText, c.Suggested = rep.SummaryText, suggested
		if old.outdated() != nil {
			// Sealed again while this ran: the new snapshot is still to
			// come, and the card must go on saying so.
			c.State, c.Error, c.SnapshotID, c.OldSnapshotID = old.State, old.Error, "", c.SnapshotID
		}
	})
}

// FeatureMigration is the rc6 start-up cleanup of 功能版本 leftovers,
// returned once for the audit log.
type FeatureMigration struct {
	ProductionCleared []SnapshotMeta // 已上生产 marks removed from 功能版本
	CardsHidden       int            // 功能版本 cards dropped (reports stay on disk)
}

// migrateFeatureLocked removes 已上生产 marks and cards of 功能版本 and
// nothing else: snapshot and report files are left to retention.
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
