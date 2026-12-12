package diffstore

// rc6 batch 1 (design "比对规则：只比正式版", "功能版也能标已上生产"):
// a 正式版本 gets a same-batch and a cross-batch conclusion; 功能版本
// are not compared and never carry 已上生产; start-up cleans up.

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rc6Cap(t *testing.T, s *Store, rel, body string) SnapshotMeta {
	t.Helper()
	snap, err := s.CaptureFolder(rel, b3Dir(t, map[string]string{"a.txt": body}), "seal")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct sealed_at
	return snap.Meta
}

// Two conclusions: B44 #2 vs B44 #1 (same batch) and vs B43 (latest
// formal of an earlier batch); B44 #1 only has the cross-batch line;
// another sub-version is never a baseline.
func TestRC6B1FormalTwoConclusions(t *testing.T) {
	s := b3Store(t)
	b42 := rc6Cap(t, s, "DEMO-PROJ/DEMO-B42/正式版本/DEMO-G-APP_V01.1Y_B42", "42")
	b43 := rc6Cap(t, s, "DEMO-PROJ/DEMO-B43/正式版本/DEMO-G-APP_V01.1Y_B43", "43")
	rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1O_B44", "o44")
	rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.03", "feat")
	first := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "44a")
	second := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "44b")
	_ = b42

	if _, ok := s.FindPrevFormalInBatch(first); ok {
		t.Fatal("the batch's first 正式版本 must have no same-batch line")
	}
	if p, ok := s.FindPrevFormalInBatch(second); !ok || p.ID != first.ID {
		t.Fatalf("same-batch baseline of #2 = %s, want #1", p.VersionName)
	}
	for _, m := range []SnapshotMeta{first, second} {
		if p, ok := s.FindPreviousInChain(m); !ok || p.ID != b43.ID {
			t.Fatalf("cross-batch baseline of %s = %s, want B43", m.VersionName, p.VersionName)
		}
	}

	cs := s.BuildCard(second)
	if cs == nil || cs.State != "ready" || cs.BaselineID != b43.ID || cs.SameBatchBaselineID != first.ID ||
		cs.ReportID == "" || cs.SameBatchReportID == "" {
		t.Fatalf("card of #2 = %+v", cs)
	}
	if !strings.HasPrefix(cs.SummaryText, "比上批次 DEMO-B43：") {
		t.Errorf("cross-batch line %q", cs.SummaryText)
	}
	if !strings.HasPrefix(cs.SameBatchSummary, "比本批次上一次（DEMO-G-APP_V01.1Y_B44）：") || cs.SameBatchModified != 1 {
		t.Errorf("same-batch line %q (modified %d)", cs.SameBatchSummary, cs.SameBatchModified)
	}
	c1 := s.BuildCard(first)
	if c1 == nil || c1.SameBatchBaselineID != "" || c1.SameBatchSummary != "" || c1.BaselineID != b43.ID {
		t.Fatalf("card of #1 = %+v", c1)
	}
}

// Only the same-batch line exists (no earlier batch): still a result.
func TestRC6B1SameBatchOnlyIsReady(t *testing.T) {
	s := b3Store(t)
	a := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "a")
	b := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "b")
	cs := s.BuildCard(b)
	if cs == nil || cs.State != "ready" || cs.ReportID != "" || cs.SameBatchBaselineID != a.ID {
		t.Fatalf("card = %+v", cs)
	}
	if cs := s.BuildCard(a); cs == nil || cs.State != "no_baseline" {
		t.Fatalf("first formal, no earlier batch: %+v", cs)
	}
}

// 已上生产: refused on a 功能版本, cancelling always allowed.
func TestRC6B1ProductionFormalOnly(t *testing.T) {
	s := b3Store(t)
	f := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.01", "f")
	g := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "g")
	if _, err := s.SetProduction(f.ID, true, "demo-admin"); !errors.Is(err, ErrFeatureProduction) {
		t.Fatalf("feature mark: err %v, want ErrFeatureProduction", err)
	}
	if _, err := s.SetProduction(f.ID, false, "demo-admin"); err != nil {
		t.Fatalf("cancelling on a feature refused: %v", err)
	}
	if m, err := s.SetProduction(g.ID, true, "demo-admin"); err != nil || !m.Production {
		t.Fatalf("formal mark: %+v %v", m, err)
	}
	if !s.ProductionFor(g.VersionRel) {
		t.Fatal("ProductionFor(formal) = false")
	}
}

// Manual comparisons: two 正式版本 of one sub-version only.
func TestRC6B1ManualPairRule(t *testing.T) {
	s := b3Store(t)
	y1 := rc6Cap(t, s, "DEMO-PROJ/DEMO-B43/正式版本/DEMO-G-APP_V01.1Y_B43", "1")
	y2 := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "2")
	o := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1O_B44", "o")
	f := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.01", "f")
	if err := s.CheckManualPair(y1.ID, y2.ID); err != nil {
		t.Fatalf("Y vs Y: %v", err)
	}
	if err := s.CheckManualPair(y1.ID, o.ID); !errors.Is(err, ErrCrossSubVersion) {
		t.Fatalf("Y vs O: %v", err)
	}
	if err := s.CheckManualPair(f.ID, y2.ID); !errors.Is(err, ErrFeatureNoDiff) {
		t.Fatalf("feature vs formal: %v", err)
	}
	if err := s.SetChainBaseline(f.ChainKey, f.ID); !errors.Is(err, ErrFeatureNoDiff) {
		t.Fatalf("feature as manual baseline: %v", err)
	}
}

// Start-up cleanup: 已上生产 removed from 功能版本 (reported once for
// the audit), their cards hidden, manual baselines to them dropped; a
// 正式版本 card without its same-batch line is recomputed.
func TestRC6B1StartupMigration(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "diff")
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	f1 := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.01", "f1")
	a := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "a")
	b := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "b")
	// An rc5 store: a wrong mark, a feature card, a manual baseline
	// to a feature, and a formal card with the old single line.
	s.mu.Lock()
	for i := range s.state.Snapshots {
		if s.state.Snapshots[i].ID == f1.ID {
			s.state.Snapshots[i].Production = true
			s.state.Snapshots[i].ProductionBy = "demo-user"
		}
	}
	s.state.ChainBaselines[f1.ChainKey] = f1.ID
	s.state.Cards[f1.VersionRel] = &CardSummary{VersionRel: f1.VersionRel, SnapshotID: f1.ID, State: "no_baseline"}
	s.state.Cards[b.VersionRel] = &CardSummary{VersionRel: b.VersionRel, SnapshotID: b.ID, State: "no_baseline"}
	if err := s.saveStateLocked(); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	_ = s.Close()

	s2, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	s2.WaitReconcile()
	mig := s2.TakeFeatureMigration()
	if len(mig.ProductionCleared) != 1 || mig.ProductionCleared[0].ID != f1.ID || mig.ProductionCleared[0].ProductionBy != "demo-user" {
		t.Fatalf("production cleared = %+v", mig.ProductionCleared)
	}
	if mig.CardsHidden != 1 {
		t.Fatalf("cards hidden = %d, want 1", mig.CardsHidden)
	}
	if again := s2.TakeFeatureMigration(); len(again.ProductionCleared) != 0 || again.CardsHidden != 0 {
		t.Fatal("migration result reported twice")
	}
	if s2.ProductionFor(f1.VersionRel) {
		t.Fatal("feature still marked 已上生产 after start-up")
	}
	dropped := s2.TakeDroppedBaselines()
	if len(dropped) != 1 || dropped[0].BaselineID != f1.ID {
		t.Fatalf("dropped baselines = %+v", dropped)
	}
	if _, ok := s2.GetCardSummary(f1.VersionRel); ok {
		t.Fatal("feature card still listed")
	}
	cs, ok := s2.GetCardSummary(b.VersionRel)
	if !ok || cs.State != "ready" || cs.SameBatchBaselineID != a.ID || cs.SameBatchReportID == "" {
		t.Fatalf("formal card after reconcile = %+v", cs)
	}
}

func TestRC6B1CardLine(t *testing.T) {
	cases := []struct {
		got, want string
	}{
		{CardLine("比上批次 DEMO-B43", 0, 0, 0, 0, true), "比上批次 DEMO-B43：无变化"},
		{CardLine("比上批次 DEMO-B43", 1, 2, 3, 4, true), "比上批次 DEMO-B43：新增 1、修改 2、删除 3 个文件；SQL 变化 4 条"},
		{CardLine("比上批次 DEMO-B43", 1, 2, 3, 4, false), "比上批次 DEMO-B43：新增 1、修改 2、删除 3 个文件"},
		{CardLine("比上批次 DEMO-B43", 0, 0, 0, 4, false), "比上批次 DEMO-B43：无变化"},
		{CardLine("", 0, 0, 0, 0, true), "比上一版：无变化"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if !IsFeatureLayerRel("DEMO-PROJ/DEMO-B44/功能版本/") || IsFeatureLayerRel("DEMO-PROJ/DEMO-B44/正式版本") {
		t.Error("IsFeatureLayerRel")
	}
}
