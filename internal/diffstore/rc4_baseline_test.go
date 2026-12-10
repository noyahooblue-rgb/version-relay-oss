package diffstore

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func makeTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRC4_ParseSubVersionAndChainKey(t *testing.T) {
	py := ParseVersionName(DefaultVersionPattern, "DEMO-G-APP_V01.1Y_B44")
	po := ParseVersionName(DefaultVersionPattern, "DEMO-G-APP_V01.1O_B44")
	pm := ParseVersionName(DefaultVersionPattern, "DEMO-G-APP_V01.1M_B44")
	if py.Unrecognized || py.App != "G-APP" || py.SubVersion != "Y" {
		t.Fatalf("unexpected Y parse: %+v", py)
	}
	if po.SubVersion != "O" || pm.SubVersion != "M" {
		t.Fatalf("unexpected O/M parse: %+v / %+v", po, pm)
	}
	ky := MakeChainKey("DEMO-PROJ", "DEMO-BATCH1", "正式版本", py.Region, py.App, py.SubVersion)
	ko := MakeChainKey("DEMO-PROJ", "DEMO-BATCH1", "正式版本", po.Region, po.App, po.SubVersion)
	ky2 := MakeChainKey("DEMO-PROJ", "DEMO-BATCH2", "正式版本", py.Region, py.App, py.SubVersion)
	if ky == ko {
		t.Fatalf("Y and O must not share chain key: %q", ky)
	}
	if ky != ky2 {
		t.Fatalf("formal Y across batches should share chain key: %q vs %q", ky, ky2)
	}
	fy1 := MakeChainKey("DEMO-PROJ", "DEMO-BATCH1", "功能版本", py.Region, py.App, py.SubVersion)
	fy2 := MakeChainKey("DEMO-PROJ", "DEMO-BATCH2", "功能版本", py.Region, py.App, py.SubVersion)
	if fy1 == fy2 {
		t.Fatalf("feature Y across batches must not share chain key: %q", fy1)
	}
}

func TestRC4_FormalBaselineCrossBatchAndMultipleSameBatch(t *testing.T) {
	st, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	// Batch 1: two formal 1Y releases (second has later SealedAt)
	b1y1, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/正式版本/DEMO-G-APP_V01.1Y_B43.01", makeTestZip(t, map[string]string{"a.txt": "b1-1"}))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	b1y2, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/正式版本/DEMO-G-APP_V01.1Y_B43.02", makeTestZip(t, map[string]string{"a.txt": "b1-2"}))
	if err != nil {
		t.Fatal(err)
	}
	// Batch 2: 1O, 1M, then 1Y #1 and 1Y #2
	time.Sleep(5 * time.Millisecond)
	b2o, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1O_B44.01", makeTestZip(t, map[string]string{"o.txt": "o"}))
	if err != nil {
		t.Fatal(err)
	}
	b2m, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1M_B44.01", makeTestZip(t, map[string]string{"m.txt": "m"}))
	if err != nil {
		t.Fatal(err)
	}
	b2y1, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B44.01", makeTestZip(t, map[string]string{"a.txt": "b2-1"}))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	b2y2, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B44.02", makeTestZip(t, map[string]string{"a.txt": "b2-2"}))
	if err != nil {
		t.Fatal(err)
	}

	// b1y1 and b1y2 have no prior batch -> no baseline
	if _, ok := st.FindPreviousInChain(b1y1.Meta); ok {
		t.Fatal("b1y1 should have no baseline")
	}
	if _, ok := st.FindPreviousInChain(b1y2.Meta); ok {
		t.Fatal("b1y2 (same batch as b1y1) should have no baseline")
	}
	// b2o and b2m have no prior O/M formal batch -> must NOT compare against Y!
	if prev, ok := st.FindPreviousInChain(b2o.Meta); ok {
		t.Fatalf("b2o must not compare against Y/other subversion, got %+v", prev)
	}
	if prev, ok := st.FindPreviousInChain(b2m.Meta); ok {
		t.Fatalf("b2m must not compare against Y/other subversion, got %+v", prev)
	}
	// Both b2y1 and b2y2 must compare against b1y2 (latest non-same-batch formal 1Y by SealedAt), NOT b2y1 or b2o/b2m.
	prev1, ok := st.FindPreviousInChain(b2y1.Meta)
	if !ok || prev1.ID != b1y2.Meta.ID {
		t.Fatalf("b2y1 baseline = %+v (ok=%v), want b1y2 (%s)", prev1, ok, b1y2.Meta.ID)
	}
	prev2, ok := st.FindPreviousInChain(b2y2.Meta)
	if !ok || prev2.ID != b1y2.Meta.ID {
		t.Fatalf("b2y2 baseline = %+v (ok=%v), want b1y2 (%s), must not compare against same-batch b2y1", prev2, ok, b1y2.Meta.ID)
	}
}

func TestRC4_FeatureBaselineSameBatchSameSubVersion(t *testing.T) {
	st, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	f1y, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/功能版本/DEMO-G-APP_V01.1Y_B44.01", makeTestZip(t, map[string]string{"a.txt": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	f1o, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/功能版本/DEMO-G-APP_V01.1O_B44.01", makeTestZip(t, map[string]string{"o.txt": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	f2y, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/功能版本/DEMO-G-APP_V01.1Y_B44.02", makeTestZip(t, map[string]string{"a.txt": "2"}))
	if err != nil {
		t.Fatal(err)
	}
	if prev, ok := st.FindPreviousInChain(f1o.Meta); ok {
		t.Fatalf("feature 1O must not compare against 1Y, got %+v", prev)
	}
	prev, ok := st.FindPreviousInChain(f2y.Meta)
	if !ok || prev.ID != f1y.Meta.ID {
		t.Fatalf("feature 1Y #2 baseline = %+v (ok=%v), want f1y (%s)", prev, ok, f1y.Meta.ID)
	}
}

func TestRC4_ReconcileLegacyCrossSubVersionChains(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	sO, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1O_B44", makeTestZip(t, map[string]string{"o.txt": "o"}))
	if err != nil {
		t.Fatal(err)
	}
	sY, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B44", makeTestZip(t, map[string]string{"y.txt": "y"}))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate legacy corrupt state: both snapshots had old chain key without app/subversion,
	// and Y's card pointed to a wrong cross-subversion report against O.
	wrongRep, err := st.Compare(sO.Meta.ID, sY.Meta.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	for i := range st.state.Snapshots {
		st.state.Snapshots[i].App = ""
		st.state.Snapshots[i].SubVersion = ""
		st.state.Snapshots[i].ChainKey = "DEMO-PROJ|DEMO-BATCH2|正式版本|DEMO"
	}
	st.state.Cards[sY.Meta.VersionRel] = &CardSummary{
		VersionRel:   sY.Meta.VersionRel,
		VersionName:  sY.Meta.VersionName,
		SnapshotID:   sY.Meta.ID,
		State:        "ready",
		ReportID:     wrongRep.ID,
		BaselineID:   sO.Meta.ID,
		BaselineName: sO.Meta.VersionName,
		SummaryText:  wrongRep.SummaryText,
	}
	_ = st.saveStateLocked()
	st.mu.Unlock()

	// Re-open store -> ReconcileLegacyChains must fix ChainKey and clear wrong Y-vs-O card without deleting snapshots.
	st2, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	snaps := st2.ListSnapshots("")
	if len(snaps) != 2 {
		t.Fatalf("legacy snapshots must not be deleted, got %d", len(snaps))
	}
	if _, err := os.Stat(filepath.Join(dir, "snapshots", sO.Meta.ID+".json.gz")); err != nil {
		t.Fatalf("snapshot O file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "snapshots", sY.Meta.ID+".json.gz")); err != nil {
		t.Fatalf("snapshot Y file missing: %v", err)
	}
	cards := st2.ListCardsInLayer("DEMO-PROJ/DEMO-BATCH2/正式版本")
	csY := cards["DEMO-G-APP_V01.1Y_B44"]
	if csY == nil || csY.State != "no_baseline" || csY.ReportID != "" {
		t.Fatalf("wrong cross-subversion card should reset to no_baseline with empty report_id, got %+v", csY)
	}
}

func TestRC4_FormatCardSummaryNoChange(t *testing.T) {
	if got := FormatCardSummary(0, 0, 0, 0); got != "比上一版：无变化" {
		t.Fatalf("FormatCardSummary(0,0,0,0) = %q, want 比上一版：无变化", got)
	}
}

func TestRC4_OpenDoesNotBlockDuringLegacyReconcile(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	b1y, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/正式版本/DEMO-G-APP_V01.1Y_B43", makeTestZip(t, map[string]string{"a.txt": "v1"}))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	b2o, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1O_B44", makeTestZip(t, map[string]string{"o.txt": "o"}))
	if err != nil {
		t.Fatal(err)
	}
	b2y, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B44", makeTestZip(t, map[string]string{"a.txt": "v2"}))
	if err != nil {
		t.Fatal(err)
	}
	wrongRep, err := st.Compare(b2o.Meta.ID, b2y.Meta.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	// Plant legacy corrupt state where b2y pointed to wrong cross-subversion b2o.
	st.mu.Lock()
	for i := range st.state.Snapshots {
		st.state.Snapshots[i].App = ""
		st.state.Snapshots[i].SubVersion = ""
		st.state.Snapshots[i].ChainKey = "DEMO-PROJ|" + st.state.Snapshots[i].Batch + "|正式版本|DEMO"
	}
	st.state.Cards[b2y.Meta.VersionRel] = &CardSummary{
		VersionRel:   b2y.Meta.VersionRel,
		VersionName:  b2y.Meta.VersionName,
		SnapshotID:   b2y.Meta.ID,
		State:        "ready",
		ReportID:     wrongRep.ID,
		BaselineID:   b2o.Meta.ID,
		BaselineName: b2o.Meta.VersionName,
		SummaryText:  wrongRep.SummaryText,
	}
	_ = st.saveStateLocked()
	st.mu.Unlock()

	// Block background reconcile before Compare to prove openStore returns immediately.
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	start := time.Now()
	st2, err := openStore(dir, nil, func() {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	if elapsed > 500*time.Millisecond {
		close(release)
		t.Fatalf("openStore blocked on legacy reconcile: took %v, want immediate return", elapsed)
	}
	// While background reconcile is paused, the stale card must show "pending" ("比对中") and no old wrong report.
	csPending, ok := st2.GetCardSummary(b2y.Meta.VersionRel)
	if !ok || csPending.State != "pending" || csPending.SummaryText != "比对中" || csPending.ReportID != "" {
		close(release)
		t.Fatalf("while reconciling, card = %+v, want pending/比对中 with empty report_id", csPending)
	}
	// Release background worker and wait for completion.
	close(release)
	st2.WaitReconcile()
	csReady, ok := st2.GetCardSummary(b2y.Meta.VersionRel)
	if !ok || csReady.State != "ready" || csReady.BaselineID != b1y.Meta.ID || csReady.ReportID == "" || csReady.ReportID == wrongRep.ID {
		t.Fatalf("after background reconcile, card = %+v, want ready with baseline b1y (%s)", csReady, b1y.Meta.ID)
	}
}

func TestRC4_ChainBaselineMigrationAndOrphanDrop(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	b1y, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH1/正式版本/DEMO-G-APP_V01.1Y_B43", makeTestZip(t, map[string]string{"a.txt": "v1"}))
	if err != nil {
		t.Fatal(err)
	}
	// Plant one mappable legacy key + one orphan key pointing to a non-existent snapshot.
	st.mu.Lock()
	st.state.ChainBaselines["DEMO-PROJ|DEMO-BATCH1|正式版本|DEMO"] = b1y.Meta.ID
	st.state.ChainBaselines["DEMO-PROJ|OLD-BATCH|正式版本|OLD"] = "missing-snap-id"
	_ = st.saveStateLocked()
	st.mu.Unlock()

	st2, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	st2.WaitReconcile()

	// Mappable legacy key must migrate to b1y's new ChainKey.
	wantNewKey := MakeChainKey("DEMO-PROJ", "DEMO-BATCH1", "正式版本", "DEMO", "G-APP", "Y")
	st2.mu.RLock()
	gotID := st2.state.ChainBaselines[wantNewKey]
	_, oldStillThere := st2.state.ChainBaselines["DEMO-PROJ|DEMO-BATCH1|正式版本|DEMO"]
	_, orphanStillThere := st2.state.ChainBaselines["DEMO-PROJ|OLD-BATCH|正式版本|OLD"]
	st2.mu.RUnlock()
	if gotID != b1y.Meta.ID {
		t.Fatalf("migrated ChainBaselines[%q] = %q, want %q", wantNewKey, gotID, b1y.Meta.ID)
	}
	if oldStillThere || orphanStillThere {
		t.Fatalf("legacy/orphan keys should not remain: old=%v orphan=%v", oldStillThere, orphanStillThere)
	}
	dropped := st2.TakeDroppedBaselines()
	if len(dropped) != 1 || dropped[0].OldKey != "DEMO-PROJ|OLD-BATCH|正式版本|OLD" || dropped[0].BaselineID != "missing-snap-id" {
		t.Fatalf("dropped baselines = %+v, want 1 orphan record", dropped)
	}
}
