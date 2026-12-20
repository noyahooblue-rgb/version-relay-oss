package web

import (
	"archive/zip"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/access"
)

// TestSanitizeNextRejectsOpenRedirectsAndEncodedBypass verifies that
// sanitizeNext only accepts single-leading-slash relative on-site paths and
// rejects //, /\, backslashes, control characters, percent-encoded bypasses
// (%2F%2F, %5C, double-encoded forms), and scheme/host URLs, both directly and
// through POST /login Location headers.
func TestSanitizeNextRejectsOpenRedirectsAndEncodedBypass(t *testing.T) {
	allowed := []string{
		"/browse/",
		"/admin/users",
		"/settings/jfrog",
		"/browse/DEMO-P/DEMO-B/%E6%AD%A3%E5%BC%8F%E7%89%88%E6%9C%AC/",
		"/browse/演示项目/正式版本/",
		"/admin/audit#top",
		"/／example.invalid",
		"/browse/／demo",
		"/browse/DEMO-P/50%25off/",
		"/diff?target=DEMO-P/DEMO-B/V1",
		"/diff?target=a%5Cb",
		"/share/?dir=a/b",
		"/share/?dir=a%2F%2Fb",
	}
	for _, in := range allowed {
		if got := sanitizeNext(in); got != in {
			t.Errorf("sanitizeNext(%q) = %q, want %q", in, got, in)
		}
	}

	rejected := []string{
		"",
		"browse/",
		"http://example.invalid/",
		"https://example.invalid/browse/",
		"javascript:alert(1)",
		"//example.invalid/",
		"///example.invalid/",
		`/\example.invalid/`,
		`/\\example.invalid/`,
		`\example.invalid/`,
		`/browse/a\b`,
		"/%2F%2Fexample.invalid/",
		"/%2f%2fexample.invalid/",
		"/%2Fexample.invalid/",
		"/%5Cexample.invalid/",
		"/%5cexample.invalid/",
		"%2F%2Fexample.invalid/",
		"%5Cexample.invalid/",
		"/%255Cexample.invalid/",
		"/%252F%252Fexample.invalid/",
		"/%25252F%25252F/example.invalid/",
		"/%2525252F%2525252F/example.invalid/",
		"/%25255C/example.invalid/",
		"/%2525255C/example.invalid/",
		"/browse/\r\nLocation: http://example.invalid/",
		"/browse/\x00evil",
		"/\texample.invalid/",
		"/%0d%0aSet-Cookie:a=1",
		"/%09example.invalid/",
		"/%00/x",
		"/%7f/x",
		"/browse/%zzinvalid",
	}
	for _, in := range rejected {
		if got := sanitizeNext(in); got != "/browse/" {
			t.Errorf("sanitizeNext(%q) = %q, want /browse/", in, got)
		}
	}

	// End-to-end POST /login with next=/\example.invalid/ must redirect to /browse/.
	srv, _, _ := newM2Server(t, "")
	if err := srv.users.Add("sec-login-user", "SecLoginPass123!", 6); err != nil {
		t.Fatalf("add user: %v", err)
	}
	for _, evil := range []string{`/\example.invalid/`, `/%5Cexample.invalid/`, `/%2F%2Fexample.invalid/`} {
		form := url.Values{}
		form.Set("username", "sec-login-user")
		form.Set("password", "SecLoginPass123!")
		form.Set("next", evil)
		rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
			"Origin":       "http://example.com",
		})
		if rec.Code != http.StatusFound {
			t.Fatalf("POST /login (next=%q) = %d, want 302", evil, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/browse/" {
			t.Fatalf("POST /login (next=%q) Location = %q, want /browse/", evil, loc)
		}
	}
}

func writeDemoJar(t *testing.T, jarPath, entryName, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(jarPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(jarPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create(entryName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestDiffCompareStripsSQLWhenNoPermission verifies that POST /api/diff/compare
// enforces FeatureSQLList identically to GET /api/diff/report and clears all
// SQL-related fields when the caller does not have SQL permission.
func TestDiffCompareStripsSQLWhenNoPermission(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)

	// Seed two formal versions with real mapper XML DML + DDL SQL changes inside an own jar.
	v1Rel := "DEMO-SEC/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B01.01"
	v2Rel := "DEMO-SEC/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B01.02"
	v1Dir := filepath.Join(root, filepath.FromSlash(v1Rel))
	v2Dir := filepath.Join(root, filepath.FromSlash(v2Rel))

	m1 := `<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.sec.OrderMapper">
  <select id="findOrder">SELECT id FROM demo_orders WHERE status = 1</select>
</mapper>`
	m2 := `<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.sec.OrderMapper">
  <select id="findOrder">SELECT id, amount FROM demo_orders WHERE status = 1</select>
  <insert id="createOrder">INSERT INTO demo_orders(id) VALUES(#{id})</insert>
  <update id="alterOrders">ALTER TABLE demo_orders ADD COLUMN note VARCHAR(64)</update>
</mapper>`
	writeDemoJar(t, filepath.Join(v1Dir, "demo-order-1.0.jar"), "mapper/OrderMapper.xml", m1)
	writeDemoJar(t, filepath.Join(v2Dir, "demo-order-1.0.jar"), "mapper/OrderMapper.xml", m2)

	srv.captureAndDiffVersionFolder(v1Rel, v1Dir)
	srv.captureAndDiffVersionFolder(v2Rel, v2Dir)
	snaps := srv.diffs.ListSnapshots("")
	var oldID, newID string
	for _, s := range snaps {
		if s.VersionRel == v1Rel {
			oldID = s.ID
		}
		if s.VersionRel == v2Rel {
			newID = s.ID
		}
	}
	if oldID == "" || newID == "" {
		t.Fatalf("missing snapshot ids: old=%q new=%q", oldID, newID)
	}

	// Disable FeatureSQLList while keeping FeatureDiff enabled.
	pol := srv.AccessPolicy().Policy()
	pol.Features[access.FeatureDiff] = true
	pol.Features[access.FeatureSQLList] = false
	if _, err := srv.AccessPolicy().Set(pol); err != nil {
		t.Fatalf("Set policy: %v", err)
	}

	body := `{"old_id":"` + oldID + `","new_id":"` + newID + `"}`
	rec := doAuthPOST(t, srv, "/api/diff/compare", body, ck, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/diff/compare = %d: %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		ReportID string `json:"report_id"`
		CanSQL   bool   `json:"can_sql"`
		Report   struct {
			SQLChanges    []any  `json:"sql_changes"`
			SQLGroups     []any  `json:"sql_groups"`
			SQLDDLChanges []any  `json:"sql_ddl_changes"`
			SQLModules    []any  `json:"sql_modules"`
			SQLUnparsable []any  `json:"sql_unparsable"`
			SQLUnscanned  []any  `json:"sql_unscanned"`
			SQLPartial    bool   `json:"sql_partial"`
			SQLLegacy     bool   `json:"sql_legacy"`
			SummaryText   string `json:"summary_text"`
		} `json:"report"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal compare response: %v", err)
	}
	if parsed.CanSQL {
		t.Fatal("compare returned can_sql=true when FeatureSQLList=false")
	}
	if len(parsed.Report.SQLChanges) != 0 || len(parsed.Report.SQLGroups) != 0 ||
		len(parsed.Report.SQLDDLChanges) != 0 || len(parsed.Report.SQLModules) != 0 ||
		len(parsed.Report.SQLUnparsable) != 0 || len(parsed.Report.SQLUnscanned) != 0 ||
		parsed.Report.SQLPartial || parsed.Report.SQLLegacy {
		t.Fatalf("POST /api/diff/compare leaked SQL fields when FeatureSQLList=false: %+v", parsed.Report)
	}
	if strings.Contains(parsed.Report.SummaryText, "SQL") {
		t.Fatalf("POST /api/diff/compare summary_text leaked SQL info: %q", parsed.Report.SummaryText)
	}

	// POST /api/diff/baseline with pair IDs must also strip SQL fields when FeatureSQLList=false.
	baseBody := `{"baseline_id":"` + oldID + `","target_id":"` + newID + `"}`
	baseRec := doAuthPOST(t, srv, "/api/diff/baseline", baseBody, ck, csrf)
	if baseRec.Code != http.StatusOK {
		t.Fatalf("POST /api/diff/baseline = %d: %s", baseRec.Code, baseRec.Body.String())
	}
	var baseParsed struct {
		OK     bool `json:"ok"`
		CanSQL bool `json:"can_sql"`
		Report struct {
			SQLChanges    []any  `json:"sql_changes"`
			SQLGroups     []any  `json:"sql_groups"`
			SQLDDLChanges []any  `json:"sql_ddl_changes"`
			SQLModules    []any  `json:"sql_modules"`
			SQLUnparsable []any  `json:"sql_unparsable"`
			SQLUnscanned  []any  `json:"sql_unscanned"`
			SQLPartial    bool   `json:"sql_partial"`
			SQLLegacy     bool   `json:"sql_legacy"`
			SummaryText   string `json:"summary_text"`
		} `json:"report"`
	}
	if err := json.Unmarshal(baseRec.Body.Bytes(), &baseParsed); err != nil {
		t.Fatalf("unmarshal baseline response: %v", err)
	}
	if !baseParsed.OK || baseParsed.CanSQL {
		t.Fatalf("baseline returned ok=%v can_sql=%v when FeatureSQLList=false", baseParsed.OK, baseParsed.CanSQL)
	}
	if len(baseParsed.Report.SQLChanges) != 0 || len(baseParsed.Report.SQLGroups) != 0 ||
		len(baseParsed.Report.SQLDDLChanges) != 0 || len(baseParsed.Report.SQLModules) != 0 ||
		len(baseParsed.Report.SQLUnparsable) != 0 || len(baseParsed.Report.SQLUnscanned) != 0 ||
		baseParsed.Report.SQLPartial || baseParsed.Report.SQLLegacy {
		t.Fatalf("POST /api/diff/baseline leaked SQL fields when FeatureSQLList=false: %+v", baseParsed.Report)
	}
	if strings.Contains(baseParsed.Report.SummaryText, "SQL") {
		t.Fatalf("POST /api/diff/baseline summary_text leaked SQL info: %q", baseParsed.Report.SummaryText)
	}

	// Re-enable FeatureSQLList: both /api/diff/report and /api/diff/compare itself must preserve sql_changes.
	pol.Features[access.FeatureSQLList] = true
	if _, err := srv.AccessPolicy().Set(pol); err != nil {
		t.Fatalf("re-enable policy: %v", err)
	}
	repRec := doAuthGET(t, srv, "/api/diff/report?id="+url.QueryEscape(parsed.ReportID), ck, "")
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /api/diff/report = %d: %s", repRec.Code, repRec.Body.String())
	}
	if !strings.Contains(repRec.Body.String(), "createOrder") {
		t.Fatalf("persisted report lost SQL changes after re-enabling FeatureSQLList: %s", repRec.Body.String())
	}

	cmpWithSQLRec := doAuthPOST(t, srv, "/api/diff/compare", body, ck, csrf)
	if cmpWithSQLRec.Code != http.StatusOK {
		t.Fatalf("POST /api/diff/compare (with SQL) = %d: %s", cmpWithSQLRec.Code, cmpWithSQLRec.Body.String())
	}
	var withSQL struct {
		CanSQL bool `json:"can_sql"`
		Report struct {
			SQLChanges  []any  `json:"sql_changes"`
			SummaryText string `json:"summary_text"`
		} `json:"report"`
	}
	if err := json.Unmarshal(cmpWithSQLRec.Body.Bytes(), &withSQL); err != nil {
		t.Fatalf("unmarshal compare (with SQL): %v", err)
	}
	if !withSQL.CanSQL || len(withSQL.Report.SQLChanges) == 0 || !strings.Contains(cmpWithSQLRec.Body.String(), "createOrder") {
		t.Fatalf("POST /api/diff/compare (with SQL) missing sql_changes: can_sql=%v len=%d body=%s",
			withSQL.CanSQL, len(withSQL.Report.SQLChanges), cmpWithSQLRec.Body.String())
	}
	if !strings.Contains(withSQL.Report.SummaryText, "SQL 变化") {
		t.Fatalf("POST /api/diff/compare (with SQL) summary_text missing SQL count: %q", withSQL.Report.SummaryText)
	}
}
