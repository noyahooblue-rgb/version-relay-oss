package web

// N9-16 + G4 + G2 acceptance tests covering all 3 N9-16 acceptance criteria:
//   ① Permission matrix: Anonymous / Dev CIDR / Logged-in × every feature
//   ② Dev CIDR calling ANY write endpoint is still rejected
//   ③ Direct API requests bypassing the UI are rejected; CIDR wider than /16 rejected;
//      audit logs record client IP; G4 feature toggle falls back to download-only;
//      G2 zero server absolute paths in errors.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/access"
)

func doFromIP(srv *Server, method, target, body, remoteIP string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.RemoteAddr = remoteIP + ":54321"
	r.Header.Set("Origin", "http://example.com")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if csrf != "" {
		r.Header.Set("X-CSRF-Token", csrf)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, r)
	return rec
}

func TestN9_16_1_PermissionMatrixAllFeatures(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	relZip := "DEMO-PROJ/DEMO-BATCH/正式版本/matrix.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(relZip)), map[string][]byte{
		"config/application.yml": []byte("demo:\n  ok: true\n"),
	})

	// Configure dev CIDR 198.19.5.0/24 and set all features to "login" scope.
	pol := access.DefaultPolicy()
	pol.DevCIDRs = []string{"198.19.5.0/24"}
	for _, f := range access.AllFeatures {
		pol.Scopes[f] = access.ScopeLogin
	}
	raw, _ := json.Marshal(pol)
	setRec := postJSON(t, srv, "/api/admin/access/set", string(raw), cookie, csrf)
	if setRec.Code != http.StatusOK {
		t.Fatalf("set policy = %d: %s", setRec.Code, setRec.Body.String())
	}

	const anonIP = "203.0.113.99"
	const devIP = "198.19.5.42"

	// 1. Live HTTP endpoints matrix for the 4 active Batch-2 features:
	endpoints := []struct {
		name string
		url  string
	}{
		{"pkg_browse", "/api/pkg/tree?path=" + url.QueryEscape(relZip)},
		{"pkg_search", "/api/pkg/search?path=" + url.QueryEscape(relZip) + "&q=application.yml"},
		{"pkg_preview", "/api/pkg/preview?path=" + url.QueryEscape(relZip) + "&inner=config/application.yml"},
		{"pkg_download", "/api/pkg/file?path=" + url.QueryEscape(relZip) + "&inner=config/application.yml"},
	}

	for _, ep := range endpoints {
		// Anonymous outside dev CIDR -> 401
		rAnon := doFromIP(srv, http.MethodGet, ep.url, "", anonIP, nil, "")
		if rAnon.Code != http.StatusUnauthorized {
			t.Errorf("%s anonymous = %d, want 401", ep.name, rAnon.Code)
		}
		// Anonymous inside dev CIDR -> 200
		rDev := doFromIP(srv, http.MethodGet, ep.url, "", devIP, nil, "")
		if rDev.Code != http.StatusOK {
			t.Errorf("%s dev CIDR = %d, want 200: %s", ep.name, rDev.Code, rDev.Body.String())
		}
		// Logged-in from non-dev IP (note: test session is bound to default 192.0.2.1; use default test IP)
		rLogin := doFromIP(srv, http.MethodGet, ep.url, "", "192.0.2.1", cookie, "")
		if rLogin.Code != http.StatusOK {
			t.Errorf("%s logged-in = %d, want 200: %s", ep.name, rLogin.Code, rLogin.Body.String())
		}
	}

	// 2. Reserved Batch-3 features (diff, sql_list) matrix verified via policy engine:
	for _, feat := range []string{access.FeatureDiff, access.FeatureSQLList} {
		if d := srv.AccessPolicy().EvaluateRead(feat, false, anonIP); d.Allowed || d.Status != 401 {
			t.Errorf("%s anonymous = %+v, want denied 401", feat, d)
		}
		if d := srv.AccessPolicy().EvaluateRead(feat, false, devIP); !d.Allowed || d.AuthMode != "dev_cidr" {
			t.Errorf("%s dev CIDR = %+v, want allowed/dev_cidr", feat, d)
		}
		if d := srv.AccessPolicy().EvaluateRead(feat, true, anonIP); !d.Allowed || d.AuthMode != "session" {
			t.Errorf("%s logged-in = %+v, want allowed/session", feat, d)
		}
	}
}

func TestN9_16_2_DevCIDRRefusedOnAllWriteEndpoints(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	pol := access.DefaultPolicy()
	pol.DevCIDRs = []string{"198.19.5.0/24"}
	raw, _ := json.Marshal(pol)
	if rec := postJSON(t, srv, "/api/admin/access/set", string(raw), cookie, csrf); rec.Code != http.StatusOK {
		t.Fatalf("set policy = %d: %s", rec.Code, rec.Body.String())
	}

	const devIP = "198.19.5.88"
	checked := 0
	for _, e := range srv.Routes() {
		if e.Perm != permUser && e.Perm != permAdmin {
			continue
		}
		checked++
		rec := doFromIP(srv, e.Method, samplePath(e.Pattern), `{}`, devIP, nil, "")
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("dev CIDR calling write route %s %s = %d, want 401/403", e.Method, e.Pattern, rec.Code)
		}
	}
	if checked < 25 {
		t.Fatalf("expected >= 25 write routes checked, got %d", checked)
	}
}

func TestN9_16_3_DirectAPIBypassCIDRValidationAuditAndG4Toggle(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	relZip := "DEMO-PROJ/DEMO-BATCH/正式版本/direct.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(relZip)), map[string][]byte{
		"readme.txt": []byte("hello"),
	})

	// 1. CIDR wider than /16 must be rejected both on preview and set.
	for _, badCIDR := range []string{"198.18.0.0/15", "127.0.0.0/8", "0.0.0.0/0"} {
		prevRec := postJSON(t, srv, "/api/admin/access/cidr-preview", `{"input":"`+badCIDR+`"}`, cookie, csrf)
		if prevRec.Code != http.StatusOK || !strings.Contains(prevRec.Body.String(), `"valid":false`) {
			t.Fatalf("cidr-preview %s = %d: %s", badCIDR, prevRec.Code, prevRec.Body.String())
		}
		pol := access.DefaultPolicy()
		pol.DevCIDRs = []string{badCIDR}
		raw, _ := json.Marshal(pol)
		setRec := postJSON(t, srv, "/api/admin/access/set", string(raw), cookie, csrf)
		if setRec.Code != http.StatusBadRequest {
			t.Fatalf("set wider CIDR %s = %d, want 400", badCIDR, setRec.Code)
		}
	}

	// 2. Set login-required + dev CIDR, then verify spoofed X-Forwarded-For cannot bypass!
	pol := access.DefaultPolicy()
	pol.DevCIDRs = []string{"198.19.5.0/24"}
	pol.Scopes[access.FeaturePkgBrowse] = access.ScopeLogin
	pol.Scopes[access.FeaturePkgDownload] = access.ScopeLogin
	raw, _ := json.Marshal(pol)
	if rec := postJSON(t, srv, "/api/admin/access/set", string(raw), cookie, csrf); rec.Code != http.StatusOK {
		t.Fatalf("set policy = %d: %s", rec.Code, rec.Body.String())
	}

	const attackerIP = "203.0.113.77"
	req := httptest.NewRequest(http.MethodGet, "/api/pkg/tree?path="+url.QueryEscape(relZip), nil)
	req.RemoteAddr = attackerIP + ":12345"
	req.Header.Set("X-Forwarded-For", "198.19.5.42")
	req.Header.Set("X-Real-IP", "198.19.5.42")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("spoofed X-Forwarded-For bypass = %d, want 401", rec.Code)
	}
	// G2 check: no server root path in response.
	if strings.Contains(rec.Body.String(), root) {
		t.Fatalf("G2 violation: server root leaked")
	}

	// Verify audit log recorded attackerIP on refusal.
	auditRec := postJSON(t, srv, "/api/admin/audit/list", `{"action":"开放范围拦截"}`, cookie, csrf)
	if auditRec.Code != http.StatusOK || !strings.Contains(auditRec.Body.String(), attackerIP) {
		t.Fatalf("audit log did not record refused client IP %s: %d %s", attackerIP, auditRec.Code, auditRec.Body.String())
	}

	// 3. G4 feature toggle off: pkg_browse returns 403 even for logged-in user, while /dl/ still returns 200!
	pol.Features[access.FeaturePkgBrowse] = false
	raw, _ = json.Marshal(pol)
	if rec := postJSON(t, srv, "/api/admin/access/set", string(raw), cookie, csrf); rec.Code != http.StatusOK {
		t.Fatalf("disable pkg_browse = %d", rec.Code)
	}
	rOff := doFromIP(srv, http.MethodGet, "/api/pkg/tree?path="+url.QueryEscape(relZip), "", "192.0.2.1", cookie, "")
	if rOff.Code != http.StatusForbidden {
		t.Fatalf("disabled pkg_browse = %d, want 403", rOff.Code)
	}
	rDL := doFromIP(srv, http.MethodGet, "/dl/"+url.PathEscape("DEMO-PROJ")+"/"+url.PathEscape("DEMO-BATCH")+"/"+url.PathEscape("正式版本")+"/direct.zip", "", attackerIP, nil, "")
	if rDL.Code != http.StatusOK {
		t.Fatalf("fallback normal /dl/ download = %d, want 200", rDL.Code)
	}
}
