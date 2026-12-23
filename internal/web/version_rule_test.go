package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/diffstore"
)

const looseLayer = "DEMO-PROJ/DEMO-B1/正式版本"

func addVersions(t *testing.T, root, layer string, names ...string) {
	t.Helper()
	for _, n := range names {
		d := filepath.Join(root, filepath.FromSlash(layer), n)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "demo.txt"), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func presetRule(t *testing.T, id string) string {
	t.Helper()
	for _, p := range diffstore.VersionRulePresets() {
		if p.ID == id {
			return p.Pattern
		}
	}
	t.Fatalf("no preset %s", id)
	return ""
}

func chainNames(srv *Server) string {
	var out []string
	for _, c := range srv.LatestChains() {
		out = append(out, c.ChainLabel+"="+c.VersionName)
	}
	return strings.Join(out, ";")
}

// The home page used to read names with the built-in rule whatever the
// setting said. It must follow the setting, at once and without a rescan.
func TestHomeFollowsVersionRule(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	addVersions(t, root, looseLayer, "demo-app-v2.3.1-b8")
	srv.refreshSearchIndex(true)
	if got := chainNames(srv); strings.Contains(got, "demo-app") {
		t.Fatalf("the standard rule recognised a loose name: %s", got)
	}
	if page := doAuthGET(t, srv, "/browse/", ck, "").Body.String(); !strings.Contains(page, "vr-unread-versions") {
		t.Error("the home page does not tell the administrator about unread names")
	}
	walks := srv.searchWalks.Load()

	rule := presetRule(t, "loose")
	body, _ := json.Marshal(map[string]string{"version_pattern": rule})
	if rec := doAuthPOST(t, srv, "/api/admin/diff/config/set", string(body), ck, csrf); rec.Code != http.StatusOK {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}
	if got, want := chainNames(srv), "DEMO-PROJ / 正式版本 / demo-app=demo-app-v2.3.1-b8"; got != want {
		t.Fatalf("latest = %q, want %q", got, want)
	}
	if srv.searchWalks.Load() != walks {
		t.Error("changing the rule walked the version folders again")
	}
	if srv.DiffStore().Config().OwnJarPrefixes[0] != "demo-" {
		t.Error("saving only the rule changed another setting")
	}
	loc := doAuthGET(t, srv, srv.LatestChains()[0].LatestURL, nil, "").Header().Get("Location")
	if !strings.HasSuffix(loc, "/demo-app-v2.3.1-b8/") {
		t.Errorf("latest bookmark -> %q", loc)
	}
	page := doAuthGET(t, srv, "/browse/", ck, "").Body.String()
	if !strings.Contains(page, `name="vr-version-rule" data-default="0"`) {
		t.Error("the page does not carry the custom rule")
	}
}

// Versions copied in together share a modification time; then the numbers
// in the name decide, not the spelling ("2.3.9" sorts after "2.3.18").
func TestLatestBreaksTiesByNumber(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	names := []string{"DEMO-O-DEMO_V2.3.9_B99", "DEMO-O-DEMO_V2.3.18_B7.10", "DEMO-O-DEMO_V2.3.18_B7.9"}
	addVersions(t, root, looseLayer, names...)
	at := time.Now().Add(-time.Hour)
	for _, n := range names {
		if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(looseLayer), n), at, at); err != nil {
			t.Fatal(err)
		}
	}
	srv.refreshSearchIndex(true)
	if got := chainNames(srv); !strings.Contains(got, "=DEMO-O-DEMO_V2.3.18_B7.10") {
		t.Fatalf("latest = %s", got)
	}
}

func TestVersionRulePreview(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	addVersions(t, root, looseLayer, "DEMO-G-APP_V01.1Y_B44.10")
	srv.refreshSearchIndex(true)
	before := srv.DiffStore().Config()

	post := func(pattern string, names ...string) (int, map[string]json.RawMessage) {
		body, _ := json.Marshal(map[string]any{"pattern": pattern, "names": names})
		rec := doAuthPOST(t, srv, "/api/admin/version-rule/preview", string(body), ck, csrf)
		out := map[string]json.RawMessage{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, d := post("", "DEMO-O-DEMO_V2.3.18_B7.1", " DEMO-O-DEMO_V2.3.18_B7.10 ", "", "DEMO-O-DEMO_V2.3.18_B7.1")
	if code != http.StatusOK || string(d["current"]) != "true" || string(d["suggest"]) != `"standard"` {
		t.Fatalf("preview = %d %s", code, d)
	}
	var rows []versionRuleRow
	_ = json.Unmarshal(d["rows"], &rows)
	if len(rows) != 2 || rows[0].Product != "DEMO-O-DEMO" || rows[0].Version != "2.3.18" || rows[0].SubVersion != "" ||
		rows[0].Build != "7.1" || rows[0].NewerBy != "DEMO-O-DEMO_V2.3.18_B7.10" || rows[1].NewerBy != "" {
		t.Fatalf("rows = %+v", rows)
	}

	_, d = post(presetRule(t, "semver"), "demo-app-2.3.18")
	var lib versionRuleLibrary
	_ = json.Unmarshal(d["library"], &lib)
	if lib.LostCount != 1 || len(lib.Lost) != 1 || lib.Lost[0] != "DEMO-G-APP_V01.1Y_B44.10" {
		t.Fatalf("library = %+v", lib)
	}
	if code, _ = post("(?i)x"); code != http.StatusBadRequest {
		t.Errorf("unusable rule = %d", code)
	}
	if code, _ = post("", strings.Repeat("x", 201)); code != http.StatusBadRequest {
		t.Errorf("over-long name = %d", code)
	}
	if srv.DiffStore().Config().VersionPattern != before.VersionPattern {
		t.Error("the preview changed the rule")
	}
}

func TestVersionRuleSaveRefusesUnusable(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	rec := doAuthPOST(t, srv, "/api/admin/diff/config/set", `{"version_pattern":"^(?P<app>.+)$"}`, ck, csrf)
	if rec.Code != http.StatusBadRequest || srv.DiffStore().Config().VersionPattern != diffstore.DefaultVersionPattern {
		t.Fatalf("rule without a build = %d %s", rec.Code, rec.Body)
	}
}

// Browsers send a host's cookies to every port, so two installations on
// one machine need different names; a single one keeps the old name.
func TestInstanceNamesOnPages(t *testing.T) {
	one, _, _ := newM2Server(t, "")
	two, _, _ := newM2Server(t, "instance:\n  service_name: DemoRelay2\n  site_name: \"示例<产品>\"\n")
	if one.sessionCookieName() != "vr_session" || two.sessionCookieName() != "vr_session_DemoRelay2" {
		t.Fatalf("cookies %q / %q", one.sessionCookieName(), two.sessionCookieName())
	}
	if p := doAuthGET(t, one, "/login", nil, "").Body.String(); !strings.Contains(p, `<h1 id="login-title">版本中转站</h1>`) {
		t.Error("default site name missing")
	}
	if p := doAuthGET(t, two, "/login", nil, "").Body.String(); !strings.Contains(p, `<h1 id="login-title">示例&lt;产品&gt;</h1>`) {
		t.Error("site name missing or not escaped")
	}
}

func TestVersionNamingPageIsForAdmins(t *testing.T) {
	srv, _ := newM25Server(t)
	mgr, _ := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	adm, _ := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	if p := doAuthGET(t, srv, "/settings/naming", mgr, "").Body.String(); strings.Contains(p, "naming-app") {
		t.Error("a version manager gets the settings app")
	}
	if p := doAuthGET(t, srv, "/settings/naming", adm, "").Body.String(); !strings.Contains(p, `id="naming-app"`) {
		t.Error("a sysadmin does not get the settings app")
	}
}
