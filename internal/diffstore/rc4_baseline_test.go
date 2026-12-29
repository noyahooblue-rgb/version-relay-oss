package diffstore

import (
	"archive/zip"
	"bytes"
	"errors"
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

	// 0.9.4: 正式版本 of one sub-version stand in one line, whatever their
	// batch. Outside is the last one of another batch.
	name := func(b *Base) string {
		if b == nil {
			return ""
		}
		return b.ID
	}
	for _, c := range []struct{ of, last, outside string }{
		{b1y1.Meta.ID, "", ""},
		{b1y2.Meta.ID, b1y1.Meta.ID, ""},
		{b2o.Meta.ID, "", ""}, // never another sub-version
		{b2m.Meta.ID, "", ""},
		{b2y1.Meta.ID, b1y2.Meta.ID, b1y2.Meta.ID},
		{b2y2.Meta.ID, b2y1.Meta.ID, b1y2.Meta.ID},
	} {
		p, err := st.Plan(c.of)
		if err != nil || len(p.Parts) != 1 {
			t.Fatalf("plan %+v, %v", p, err)
		}
		if q := p.Parts[0]; name(q.Last) != c.last || name(q.Outside) != c.outside {
			t.Errorf("%s: last %+v outside %+v, want %q %q", p.Target.VersionName, q.Last, q.Outside, c.last, c.outside)
		}
	}
}

func TestRC4_FeatureHasNoBaseline(t *testing.T) {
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
	// rc6 B1 (user 12-12): 功能版本 are no longer compared at all.
	for _, f := range []*Snapshot{f1y, f1o, f2y} {
		if _, err := st.Plan(f.Meta.ID); !errors.Is(err, ErrFeatureNoDiff) {
			t.Fatalf("feature %s: %v, want ErrFeatureNoDiff", f.Meta.VersionName, err)
		}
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
	wrongRep := &Report{ID: newShortID(), OldSnapshot: sO.Meta, NewSnapshot: sY.Meta, SummaryText: "旧结论"}
	if err := st.saveReport(wrongRep); err != nil {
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

	// Re-open store -> ReconcileLegacyChains must fix ChainKey without deleting snapshots; the old result stays, as one of the old rules.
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
	if csY == nil || csY.State != CardReady || csY.ReportID != wrongRep.ID || csY.Rules != 0 {
		t.Fatalf("old result: %+v", csY)
	}
}

func TestRC4_OpenDoesNotBlockDuringLegacyReconcile(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	b2o, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1O_B44", makeTestZip(t, map[string]string{"o.txt": "o"}))
	if err != nil {
		t.Fatal(err)
	}
	b2y, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B44", makeTestZip(t, map[string]string{"a.txt": "v2"}))
	if err != nil {
		t.Fatal(err)
	}
	// Plant a card whose comparison never came to an end.
	st.mu.Lock()
	for i := range st.state.Snapshots {
		st.state.Snapshots[i].App = ""
		st.state.Snapshots[i].SubVersion = ""
		st.state.Snapshots[i].ChainKey = "DEMO-PROJ|" + st.state.Snapshots[i].Batch + "|正式版本|DEMO"
	}
	st.state.Cards[b2y.Meta.VersionRel] = &CardSummary{
		VersionRel:  b2y.Meta.VersionRel,
		VersionName: b2y.Meta.VersionName,
		SnapshotID:  b2y.Meta.ID,
		State:       "pending",
		BaselineID:  b2o.Meta.ID,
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
	// 0.9.4: nothing is compared at start, so the card says at once that
	// nobody compared the version.
	cs, ok := st2.GetCardSummary(b2y.Meta.VersionRel)
	close(release)
	st2.WaitReconcile()
	if !ok || cs.State != CardNotCompared || cs.ReportID != "" {
		t.Fatalf("card = %+v, want not_compared", cs)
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

	// 0.9.4: a person picks the baseline each time; the kept ones retire.
	st2.mu.RLock()
	left := len(st2.state.ChainBaselines)
	st2.mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d manual baselines left", left)
	}
	dropped := st2.TakeDroppedBaselines()
	if len(dropped) != 2 {
		t.Fatalf("dropped baselines = %+v, want both, for the audit log", dropped)
	}
}
