package web

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/access"
	"version-relay/internal/diffstore"
)

func jsonOf(t *testing.T, body []byte, to any) {
	t.Helper()
	if err := json.Unmarshal(body, to); err != nil {
		t.Fatalf("%v: %.300s", err, body)
	}
}

// Sealing only takes the snapshot. A person asks for the plan, starts the
// comparison of two sub-versions, and follows it to the reports.
func TestPersonComparesVersions(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	if err := srv.Users().SetDisplayName(m2User, "示例版本员"); err != nil {
		t.Fatal(err)
	}
	ck, csrf := loginAdminForTest(t, srv)
	st := srv.DiffStore()
	for batch, body := range map[string]string{"20261205": "one", "20261220": "two"} {
		layer := "DEMO-PROJ/" + batch + "/正式版本"
		for _, sub := range []string{"Y", "M"} {
			b3cVer(t, root, layer+"/DEMO-G-APP_V01.1"+sub+"_B"+batch[6:], body)
		}
		if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
			t.Fatal(err)
		}
		srv.triggerSealedLayerDiffs(layer)
		for _, sub := range []string{"Y", "M"} {
			if c := waitForCardReady(t, srv, layer+"/DEMO-G-APP_V01.1"+sub+"_B"+batch[6:]); c.State != diffstore.CardNotCompared || c.ReportID != "" {
				t.Fatalf("after sealing: %+v", c)
			}
		}
	}
	id := func(rel string) string {
		m, ok := st.FindSnapshotByVersionRel(rel)
		if !ok {
			t.Fatalf("no snapshot of %s", rel)
		}
		return m.ID
	}
	oldY := id("DEMO-PROJ/20261205/正式版本/DEMO-G-APP_V01.1Y_B05")
	newY, newM := id("DEMO-PROJ/20261220/正式版本/DEMO-G-APP_V01.1Y_B20"), id("DEMO-PROJ/20261220/正式版本/DEMO-G-APP_V01.1M_B20")

	var plan struct {
		Plan diffstore.Plan        `json:"plan"`
		Card diffstore.CardSummary `json:"card"`
	}
	jsonOf(t, doAuthGET(t, srv, "/api/diff/plan?id="+newY, ck, "").Body.Bytes(), &plan)
	if len(plan.Plan.Parts) != 1 || plan.Plan.Parts[0].Last == nil || plan.Plan.Parts[0].Last.ID != oldY || plan.Card.State != diffstore.CardNotCompared {
		t.Fatalf("%+v", plan)
	}

	// One bad item: nothing runs.
	bad := fmt.Sprintf(`{"items":[{"new_id":%q,"pick":"suggested"},{"new_id":%q,"pick":"release","base_id":%q}]}`, newY, newM, oldY)
	if rec := doAuthPOST(t, srv, "/api/diff/compare", bad, ck, csrf); rec.Code != http.StatusConflict {
		t.Fatalf("another sub-version as the baseline: %d %s", rec.Code, rec.Body)
	}
	if c, _ := st.GetCardSummary("DEMO-PROJ/20261220/正式版本/DEMO-G-APP_V01.1Y_B20"); c.Job != "" {
		t.Fatalf("started all the same: %+v", c)
	}
	for body, want := range map[string]int{`{`: 400, `{}`: 400, `{"items":[{"new_id":"nope","pick":"suggested"}]}`: 404, fmt.Sprintf(`{"items":[{"new_id":%q}]}`, newY): 400} {
		if rec := doAuthPOST(t, srv, "/api/diff/compare", body, ck, csrf); rec.Code != want {
			t.Errorf("%s: %d, want %d", body, rec.Code, want)
		}
	}
	items := fmt.Sprintf(`{"items":[{"new_id":%q,"pick":"suggested"},{"new_id":%q,"pick":"suggested"}]}`, newY, newM)
	if rec := doAuthPOST(t, srv, "/api/diff/compare", items, nil, ""); rec.Code == http.StatusAccepted {
		t.Fatal("a visitor may not start a comparison")
	}

	// The first one waits, so that a second click finds it running.
	srv.compares.run.Lock()
	if rec := doAuthPOST(t, srv, "/api/diff/compare", items, ck, csrf); rec.Code != http.StatusAccepted {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec := doAuthPOST(t, srv, "/api/diff/compare", items, ck, csrf)
	if rec.Code != http.StatusAccepted || strings.Count(rec.Body.String(), `"already":true`) != 2 {
		t.Errorf("second click: %d %s", rec.Code, rec.Body)
	}
	srv.compares.run.Unlock()

	var jobs struct{ Jobs map[string]compareJob }
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		jobs.Jobs = nil
		jsonOf(t, doAuthGET(t, srv, "/api/diff/jobs?ids="+newY+","+newM+",unknown", ck, "").Body.Bytes(), &jobs)
		if len(jobs.Jobs) == 2 && jobs.Jobs[newY].State != "running" && jobs.Jobs[newM].State != "running" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("not finished: %+v", jobs.Jobs)
		}
	}
	j := jobs.Jobs[newY]
	if j.State != "done" || j.ReportID == "" {
		t.Fatalf("%+v", j)
	}
	var rep struct {
		Report diffstore.Report
		Lines  []reportLine
	}
	jsonOf(t, doAuthGET(t, srv, "/api/diff/report?id="+j.ReportID, ck, "").Body.Bytes(), &rep)
	if len(rep.Report.Modified) != 1 || rep.Report.By != "示例版本员" || len(rep.Lines) != 1 {
		t.Fatalf("%+v", rep)
	}
	// Compared again: the earlier report stays, as a second line.
	doAuthPOST(t, srv, "/api/diff/compare", fmt.Sprintf(`{"old_id":%q,"new_id":%q}`, oldY, newY), ck, csrf)
	jsonOf(t, doAuthGET(t, srv, "/api/diff/report?id="+j.ReportID, ck, "").Body.Bytes(), &rep)
	if len(rep.Lines) != 2 || rep.Lines[1].ReportID != j.ReportID {
		t.Errorf("lines %+v", rep.Lines)
	}
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	all := ""
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		all += string(b)
	}
	if strings.Count(all, "版本比对") < 3 {
		t.Error("comparisons are not in the audit log")
	}
}

// A new list of our own jars: results stay and say so; the snapshots are
// taken again so that the jars can be opened.
func TestOwnJarListChange(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	st := srv.DiffStore()
	rel := "DEMO-PROJ/20261220/正式版本/DEMO-G-APP_V01.1Y_B20"
	b3cVer(t, root, rel, "one")
	if _, _, err := srv.Seals().SealLayer("DEMO-PROJ/20261220/正式版本", m2User); err != nil {
		t.Fatal(err)
	}
	srv.triggerSealedLayerDiffs("DEMO-PROJ/20261220/正式版本")
	was := waitForCardReady(t, srv, rel)
	captureAndCompare(t, srv, rel, "")
	first, _ := st.FindSnapshotByVersionRel(rel)
	if rec := doAuthPOST(t, srv, "/api/admin/diff/own-modules", `{}`, ck, csrf); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"saved":false`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := doAuthPOST(t, srv, "/api/admin/diff/config/set", `{"own_modules":["demo-core"]}`, ck, csrf); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		now, _ := st.GetCardSummary(rel)
		if now.SnapshotID != was.SnapshotID && now.State == diffstore.CardReady {
			if !now.RulesChanged || now.ReportID == "" {
				t.Errorf("%+v", now)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("not captured again: %+v", now)
		}
	}
	if m, _ := st.FindSnapshotByVersionRel(rel); m.FirstSealedAt != first.FirstSealedAt {
		t.Error("the place in the line moved")
	}
	if !strings.Contains(doAuthPOST(t, srv, "/api/admin/diff/own-modules", `{}`, ck, csrf).Body.String(), `"saved":true`) {
		t.Error("not saved")
	}
}

// The home page and /latest: SP and PTF stand in one line by the day their
// batch goes live, three to a sub-version.
func TestHomeListsRecentReleases(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	c := srv.DiffStore().Config()
	c.VersionPattern = strings.Replace(c.VersionPattern, "_B(?P<build>", "_(?:B|SP|PTF)(?P<build>", 1)
	if err := srv.DiffStore().SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	for i, v := range []string{"20270105/正式版本/DEMO-G-APP_V01.1Y_PTF30", "20261228/正式版本/DEMO-G-APP_V01.1Y_SP33",
		"20261215/正式版本/DEMO-G-APP_V01.1Y_PTF29", "20261201/正式版本/DEMO-G-APP_V01.1Y_SP32", "20261228/功能版本/DEMO-G-APP_V01.1Y_B53.01"} {
		d := filepath.Join(root, filepath.FromSlash(b3cVer(t, root, "DEMO-PROJ/"+v, v)))
		// The older the release, the later its folder was touched.
		when := at.Add(time.Duration(i-10) * time.Hour)
		_ = os.Chtimes(d, when, when)
	}
	srv.scanSearch("", true, false)
	body := doAuthGET(t, srv, "/browse/", nil, "").Body.String()
	pos := -1
	for _, name := range []string{"PTF30", "SP33", "PTF29"} {
		p := strings.Index(body, `title="DEMO-G-APP_V01.1Y_`+name+`"`)
		if name == "PTF30" {
			p = strings.Index(body, `>DEMO-G-APP_V01.1Y_PTF30</a> <span class="cap" data-tone="sealed">最新</span>`)
		}
		if p <= pos {
			t.Errorf("%s: at %d, after %d", name, p, pos)
		}
		pos = p
	}
	if strings.Contains(body, "DEMO-G-APP_V01.1Y_SP32") {
		t.Error("more than three releases listed")
	}
	if !strings.Contains(body, "DEMO-G-APP_V01.1Y_B53.01") {
		t.Error("the 功能版本 is gone")
	}
}

// The service stops before the versions were captured again: after the
// list was saved, or after an update from a version that left out large
// modules. The next start sees to it.
func TestRestartCapturesWhatIsOutdated(t *testing.T) {
	root, data := b10Dirs(t)
	srv := b10ServerOn(t, root, data, "", "")
	defer func() { srv.Close() }() // the last one: Windows cannot remove its open log
	seal := func(batch, body string) string {
		layer := "DEMO-PROJ/" + batch + "/正式版本"
		rel := layer + "/DEMO-G-APP_V01.1Y_B" + batch[6:]
		b3cVer(t, root, rel, body)
		if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
			t.Fatal(err)
		}
		srv.triggerSealedLayerDiffs(layer)
		waitForCardReady(t, srv, rel)
		return rel
	}
	rel := seal("20261220", "one")
	restart := func(why string, before func(m diffstore.SnapshotMeta)) {
		t.Helper()
		m, _ := srv.DiffStore().FindSnapshotByVersionRel(rel)
		before(m)
		srv = b10ServerOn(t, root, data, "", "")
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if now, _ := srv.DiffStore().FindSnapshotByVersionRel(rel); now.ID != m.ID {
				if srv.DiffStore().NeedsCapture(now, true) {
					t.Errorf("%s: captured under the old rules again", why)
				}
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s: not captured again", why)
			}
		}
	}
	restart("list saved", func(diffstore.SnapshotMeta) {
		c := srv.DiffStore().Config()
		c.OwnModules = []string{"demo-core"}
		if err := srv.DiffStore().SaveConfig(c); err != nil {
			t.Fatal(err)
		}
		srv.Close()
	})
	restart("large module left out", func(m diffstore.SnapshotMeta) {
		snap, err := srv.DiffStore().LoadSnapshot(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		srv.Close()
		snap.SQLUnscanned = []diffstore.SQLSkip{{Location: "demo-a.jar", Reason: "嵌套包超过 64 MB，未展开扫描"}}
		f, err := os.Create(filepath.Join(data, "diff", "snapshots", m.ID+".json.gz"))
		if err != nil {
			t.Fatal(err)
		}
		zw := gzip.NewWriter(f)
		if err := json.NewEncoder(zw).Encode(snap); err != nil {
			t.Fatal(err)
		}
		_ = zw.Close()
		_ = f.Close()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "vr.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("UPDATE snapshots SET meta = json_remove(meta, '$.capture_version') WHERE id = ?", m.ID); err != nil {
			t.Fatal(err)
		}
	})
}

// Whoever may not see the SQL list learns nothing of it from the cards and
// the plan either, in whatever state the version is.
func TestPlanAndCardsWithoutSQL(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)
	st := srv.DiffStore()
	var rel string
	for i, batch := range []string{"20261205", "20261220"} {
		rel = "DEMO-PROJ/" + batch + "/正式版本/DEMO-G-APP_V01.1Y_B" + batch[6:]
		abs := filepath.Join(root, filepath.FromSlash(b3cVer(t, root, rel, batch)))
		if err := os.WriteFile(filepath.Join(abs, "demo.sql"), []byte(fmt.Sprint("select ", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		captureAndCompare(t, srv, rel, abs)
	}
	m, _ := st.FindSnapshotByVersionRel(rel)
	urls := []string{"/api/diff/cards?layer=DEMO-PROJ/20261220/正式版本", "/api/diff/plan?id=" + m.ID}
	if body := doAuthGET(t, srv, urls[1], ck, "").Body.String(); !strings.Contains(body, `"kind":"sql"`) || !strings.Contains(body, "SQL 变化") {
		t.Fatal(body)
	}
	pol := srv.AccessPolicy().Policy()
	pol.Features[access.FeatureSQLList] = false
	if _, err := srv.AccessPolicy().Set(pol); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(){func() {}, func() { _ = st.BeginCapture(rel) }, func() { _ = st.FailCapture(rel, "x") }} {
		step()
		for _, u := range urls {
			body := doAuthGET(t, srv, u, ck, "").Body.String()
			if strings.Contains(body, "SQL 变化") || strings.Contains(body, `"kind":"sql"`) || !strings.Contains(body, "修改 1") {
				t.Errorf("%s: %s", u, body)
			}
		}
	}
}
