package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/diffstore"
	sealpkg "version-relay/internal/seal"
	"version-relay/internal/users"
)

// rc5 batch 3a (design-rc5-field-fixes §3.3-1, §3.2 API): seal ->
// unseal -> add a version -> seal again: the unchanged versions keep
// their one snapshot and their card's report; the snapshot API lists
// current snapshots only and names each one's default baseline.
func TestRC5B3ResealReusesUnchangedVersions(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)
	layer := "DEMO-PROJ/DEMO-B3/正式版本" // rc6: only 正式版本 compare
	mk := func(ver, body string) string {
		rel := layer + "/" + ver
		d := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(d, 0o755)
		if err := os.WriteFile(filepath.Join(d, "a.txt"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return rel
	}
	v1 := mk("DEMO-G-APP_V01.1Y_B44.01", "one")
	v2 := mk("DEMO-G-APP_V01.1Y_B44.02", "two")
	seal := func() {
		t.Helper()
		if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
			t.Fatal(err)
		}
		srv.triggerSealedLayerDiffs(layer)
	}
	seal()
	c1 := waitForCardReady(t, srv, v1)
	c2 := waitForCardReady(t, srv, v2)
	if c2.SameBatchReportID == "" || c2.SameBatchBaselineID != c1.SnapshotID {
		t.Fatalf("first seal: B44.02 card %+v, want a report against B44.01", c2)
	}

	if err := srv.Seals().UnsealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	v3 := mk("DEMO-G-APP_V01.1Y_B44.03", "three")
	seal()
	c3 := waitForCardReady(t, srv, v3)
	time.Sleep(200 * time.Millisecond) // let any (wrong) re-capture of v1/v2 land
	if c3.SameBatchBaselineID != c2.SnapshotID {
		t.Fatalf("B44.03 baseline %s, want B44.02's snapshot %s", c3.SameBatchBaselineID, c2.SnapshotID)
	}
	for _, v := range []struct {
		rel  string
		card *diffstore.CardSummary
	}{{v1, c1}, {v2, c2}} {
		n := 0
		for _, m := range srv.DiffStore().ListSnapshotsAll("", true) {
			if m.VersionRel == v.rel {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d snapshots after an unchanged reseal, want 1", v.rel, n)
		}
		now, _ := srv.DiffStore().GetCardSummary(v.rel)
		if now.SnapshotID != v.card.SnapshotID || now.SameBatchReportID != v.card.SameBatchReportID {
			t.Errorf("%s: card changed by an unchanged reseal: %+v -> %+v", v.rel, v.card, now)
		}
	}

	// Change B44.02, reseal: new snapshot, older one superseded.
	if err := srv.Seals().UnsealLayerMode(layer, users.Operator{Login: m2User}, sealpkg.UnsealDelete, filepath.Base(v2)); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, filepath.FromSlash(v2), "a.txt"), []byte("two-b"), 0o644)
	if err := srv.DiffStore().SetCardSummary(&diffstore.CardSummary{VersionRel: v2, State: "pending"}); err != nil {
		t.Fatal(err)
	}
	seal()
	c2b := waitForCardReady(t, srv, v2)
	if c2b.SnapshotID == c2.SnapshotID {
		t.Fatal("changed B44.02 was not captured again")
	}

	var resp struct {
		Snapshots []struct {
			ID                string `json:"id"`
			VersionRel        string `json:"version_rel"`
			Superseded        bool   `json:"superseded"`
			DefaultBaselineID string `json:"default_baseline_id"`
		} `json:"snapshots"`
	}
	body := doAuthGET(t, srv, "/api/diff/snapshots", ck, "").Body.Bytes()
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, s := range resp.Snapshots {
		seen[s.VersionRel]++
		if s.Superseded {
			t.Errorf("default list includes superseded %s", s.ID)
		}
		// rc6: the re-sealed B44.02 is now this batch's newest; its
		// default baseline is the previous 正式版本 sealed, B44.03.
		if s.VersionRel == v2 && s.DefaultBaselineID != c3.SnapshotID {
			t.Errorf("B44.02 default_baseline_id = %q, want B44.03 %s", s.DefaultBaselineID, c3.SnapshotID)
		}
	}
	for rel, n := range seen {
		if n != 1 {
			t.Errorf("%s listed %d times", rel, n)
		}
	}
	all := doAuthGET(t, srv, "/api/diff/snapshots?include_superseded=1", ck, "").Body.String()
	if !strings.Contains(all, c2.SnapshotID) {
		t.Error("include_superseded=1 does not list the superseded B44.02 snapshot")
	}
}

// §2.2(5): the card says when the baseline is the earlier upload of
// the same version name.
func TestRC5B3SameNameCardText(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B3S/正式版本"
	rel := layer + "/DEMO-G-APP_V01.1Y_B44.01"
	d := filepath.Join(root, filepath.FromSlash(rel))
	_ = os.MkdirAll(d, 0o755)
	_ = os.WriteFile(filepath.Join(d, "a.txt"), []byte("old"), 0o644)
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	srv.triggerSealedLayerDiffs(layer)
	waitForCardReady(t, srv, rel)
	if err := srv.Seals().UnsealLayerMode(layer, users.Operator{Login: m2User}, sealpkg.UnsealDelete, filepath.Base(rel)); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "a.txt"), []byte("new"), 0o644)
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	_ = srv.DiffStore().SetCardSummary(&diffstore.CardSummary{VersionRel: rel, State: "pending"})
	srv.triggerSealedLayerDiffs(layer)
	cs := waitForCardReady(t, srv, rel)
	// antigravity P2 (12-10): the prefix replaces 比上一版：, not doubles it.
	if cs.State != "ready" || !strings.Contains(cs.SummaryText, "比上一次上传的同名版本") || strings.Contains(cs.SummaryText, "比上一版") {
		t.Fatalf("same-name card = %+v, want ready with 比上一次上传的同名版本", cs)
	}
}

// 0.9.3: the service stopped while versions waited for their comparison.
func TestPendingCardsAreTakenUpAfterRestart(t *testing.T) {
	root, data := b10Dirs(t)
	srv := b10ServerOn(t, root, data, "", "")
	layer := "DEMO-PROJ/DEMO-B3R/正式版本"
	waiting, captured := layer+"/DEMO-G-APP_V01.1Y_B44.01", layer+"/DEMO-G-APP_V01.1Y_B44.02"
	for _, rel := range []string{waiting, captured} {
		d := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "a.txt"), []byte(rel), 0o644)
	}
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	pend := func(rel string) {
		if err := srv.DiffStore().SetCardSummary(&diffstore.CardSummary{VersionRel: rel, State: "pending", SummaryText: "比对中"}); err != nil {
			t.Fatal(err)
		}
	}
	pend(waiting)
	pend(captured)
	srv.Close()
	again := b10ServerOn(t, root, data, "", "")
	defer again.Close()
	waitForCardReady(t, again, waiting)
	waitForCardReady(t, again, captured)

	// Captured, but stopped before the card was written: a new seal of
	// the unchanged layer settles it as well.
	srv = again
	pend(captured)
	again.triggerSealedLayerDiffs(layer)
	waitForCardReady(t, again, captured)
}
