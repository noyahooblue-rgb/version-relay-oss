package web

// M2.5 review evidence: P3 (strict admin-body decoding)
// and P6 (every admin route behind the full guard chain). The rest
// of the §13.10 matrix lives in m25_test.go.

import (
	"net/http"
	"strings"
	"testing"
)

// TestM25AdminRoutesGuarded walks all eight POST /api/admin/users/*
// endpoints and asserts the three refusal layers of the guard chain
// (§5 write guard + §13.5.1 sysadmin-only): no session → 401, a
// version manager with a valid session+CSRF → 403, a system
// administrator whose request lacks the CSRF token → 403.
func TestM25AdminRoutesGuarded(t *testing.T) {
	srv, _ := newM25Server(t)
	endpoints := []struct{ path, body string }{
		{"/api/admin/users/list", `{}`},
		{"/api/admin/users/create", `{"display_name":"DEMO-USER-C","login":"demo-user-c","password":"demo-user-c-pass-1","role":"manager","ips":[{"value":"198.18.9.0/24"}]}`},
		{"/api/admin/users/update", `{"login":"worker1","display_name":"DEMO-USER-B四"}`},
		{"/api/admin/users/reset-password", `{"login":"worker1","password":"worker-new-123"}`},
		{"/api/admin/users/set-disabled", `{"login":"worker1","disabled":true}`},
		{"/api/admin/users/unlock", `{"login":"worker1"}`},
		{"/api/admin/users/delete", `{"login":"worker1","confirm_login":"worker1"}`},
		{"/api/admin/users/rejected-logins", `{"login":"worker1"}`},
	}
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	ac, _ := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	for _, ep := range endpoints {
		// No session at all → 401.
		rec := doReq(t, srv, http.MethodPost, ep.path, strings.NewReader(ep.body),
			map[string]string{"Origin": "http://example.com"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s anonymous = %d, want 401", ep.path, rec.Code)
		}
		// Version manager (valid session + CSRF) → 403 role check.
		rec = adminCall(t, srv, ep.path, ep.body, wc, wcsrf)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s as manager = %d, want 403: %s", ep.path, rec.Code, rec.Body.String())
		}
		// System administrator but no CSRF token → 403 CSRF check.
		rec = authedReq(t, srv, ep.path, strings.NewReader(ep.body), ac, writeHeaders(ac, ""))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s as admin without CSRF = %d, want 403: %s", ep.path, rec.Code, rec.Body.String())
		}
	}
}

// TestM25AdminBodyRejectsUnknownFields is the P3 evidence: the
// migration-only "transition" flag (and any other unknown field)
// must be a 400 on the admin write endpoints, not silently dropped.
func TestM25AdminBodyRejectsUnknownFields(t *testing.T) {
	srv, _ := newM25Server(t)
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)

	// update carrying "transition": true → 400, and the account is
	// untouched (still not in transition).
	rec := adminCall(t, srv, "/api/admin/users/update",
		`{"login":"worker1","transition":true}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update with transition field = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if u, _ := srv.Users().Get(m25WorkerLogin); u.Transition {
		t.Fatal("worker1 was flipped into transition by a request body")
	}
	// create carrying an unknown field → 400, no account created.
	rec = adminCall(t, srv, "/api/admin/users/create",
		`{"display_name":"DEMO-USER-C","login":"demo-user-c","password":"demo-user-c-pass-1","role":"manager","ips":[{"value":"198.18.9.0/24"}],"bogus":1}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create with unknown field = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if _, ok := srv.Users().Get("demo-user-c"); ok {
		t.Fatal("demo-user-c was created despite the unknown field")
	}
	// A well-formed update still succeeds (no false positives).
	rec = adminCall(t, srv, "/api/admin/users/update",
		`{"login":"worker1","display_name":"DEMO-USER-B四"}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean update = %d: %s", rec.Code, rec.Body.String())
	}
}
