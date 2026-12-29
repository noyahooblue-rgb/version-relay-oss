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
	waitForCardReady(t, srv, v2)
	captureAndCompare(t, srv, v2, filepath.Join(root, filepath.FromSlash(v2)))
	c2, _ := srv.DiffStore().GetCardSummary(v2)
	if c2.State != "ready" || c2.ReportID == "" {
		t.Fatalf("B44.02 card %+v, want the result of the comparison", c2)
	}

	if err := srv.Seals().UnsealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	v3 := mk("DEMO-G-APP_V01.1Y_B44.03", "three")
	seal()
	c3 := waitForCardReady(t, srv, v3)
	time.Sleep(200 * time.Millisecond) // let any (wrong) re-capture of v1/v2 land
	if c3.State != "not_compared" || c3.ReportID != "" {
		t.Fatalf("B44.03 card %+v: sealing must not compare", c3)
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
		if now.SnapshotID != v.card.SnapshotID || now.ReportID != v.card.ReportID {
			t.Errorf("%s: card changed by an unchanged reseal: %+v -> %+v", v.rel, v.card, now)
		}
	}

	// Change B44.02, reseal: new snapshot, older one superseded.
	if err := srv.Seals().UnsealLayerMode(layer, users.Operator{Login: m2User}, sealpkg.UnsealDelete, filepath.Base(v2)); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, filepath.FromSlash(v2), "a.txt"), []byte("two-b"), 0o644)
	if err := srv.DiffStore().BeginCapture(v2); err != nil {
		t.Fatal(err)
	}
	seal()
	c2b := waitForCardReady(t, srv, v2)
	if c2b.State != "not_compared" || c2b.ReportID != "" || len(c2b.History) != 1 || c2b.History[0].ReportID != c2.ReportID {
		t.Fatalf("B44.02 with other content: card %+v, want not_compared with the old report in its history", c2b)
	}
	if c2b.SnapshotID == c2.SnapshotID {
		t.Fatal("changed B44.02 was not captured again")
	}

	var resp struct {
		Snapshots []struct {
			ID         string `json:"id"`
			VersionRel string `json:"version_rel"`
			Superseded bool   `json:"superseded"`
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
