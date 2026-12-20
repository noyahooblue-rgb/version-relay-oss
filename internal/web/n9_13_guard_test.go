package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"version-relay/internal/apitoken"
)

// pre-merge verifications:
//  1. IP allowlist trusts only the real connection address; a forged
//     X-Forwarded-For must not bypass it.
//  2. Revoking a token mid-resume makes the very next request 401
//     (every /api/v1 request re-verifies; no cached auth).
func TestN9_13_ForgedForwardedForAndRevokeMidResume(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)

	cRec := doAuthPOST(t, srv, "/api/admin/tokens/create",
		`{"name":"demo-guard-bot","scopes":["ingest","read"],"allowed_ips":["192.0.2.1"],"ttl_days":90}`, ck, csrf)
	if cRec.Code != http.StatusOK {
		t.Fatalf("create token = %d: %s", cRec.Code, cRec.Body.String())
	}
	var cBody struct {
		Token     apitoken.Record `json:"token"`
		Plaintext string          `json:"plaintext"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &cBody); err != nil || cBody.Plaintext == "" {
		t.Fatalf("decode create token: %v / %s", err, cRec.Body.String())
	}
	tok := cBody.Plaintext

	do := func(method, target, body, remoteIP string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.RemoteAddr = remoteIP + ":12345"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Real source not allowlisted; forged headers claiming the
	// allowlisted address must still be rejected.
	for _, hdr := range []map[string]string{
		{"X-Forwarded-For": "192.0.2.1"},
		{"X-Real-IP": "192.0.2.1"},
		{"Forwarded": "for=192.0.2.1"},
	} {
		if r := do(http.MethodGet, "/api/v1/versions/DEMO-PROJ/DEMO-BATCH/正式版本", "", "198.51.100.7", hdr); r.Code != http.StatusForbidden {
			t.Fatalf("forged header %v bypass = %d, want 403", hdr, r.Code)
		}
	}
	// Sanity: the real allowlisted source passes auth (404/200, not 401/403).
	if r := do(http.MethodGet, "/api/v1/versions/DEMO-PROJ/DEMO-BATCH/正式版本", "", "192.0.2.1", nil); r.Code == http.StatusUnauthorized || r.Code == http.StatusForbidden {
		t.Fatalf("allowlisted source rejected = %d", r.Code)
	}

	// 2. Start an ingest (resume session), revoke the token, next
	// request with the same token must be 401 immediately.
	ing := do(http.MethodPost, "/api/v1/ingest",
		`{"target_path":"DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01","files":[{"rel":"a.jar","size":1,"sha256":"`+strings.Repeat("a", 64)+`"}]}`,
		"192.0.2.1", nil)
	if ing.Code == http.StatusUnauthorized || ing.Code == http.StatusForbidden {
		t.Fatalf("ingest before revoke = %d: %s", ing.Code, ing.Body.String())
	}
	rv := doAuthPOST(t, srv, "/api/admin/tokens/revoke",
		`{"id":"`+cBody.Token.ID+`"}`, ck, csrf)
	if rv.Code != http.StatusOK {
		t.Fatalf("revoke = %d: %s", rv.Code, rv.Body.String())
	}
	if r := do(http.MethodGet, "/api/v1/versions/DEMO-PROJ/DEMO-BATCH/正式版本", "", "192.0.2.1", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("after revoke = %d, want 401", r.Code)
	}
}
