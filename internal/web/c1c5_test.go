package web

// S4/S6 incremental-confirmation conditions, web level:
//   C1 — the self-service password change REQUIRES the current
//        password: a wrong one fails the change and leaves the
//        password untouched.
//   C5 — a session created from a ::ffff: (mapped) source is bound
//        to the canonical IPv4 address: it works from the plain
//        spelling and dies with its IPv4 binding.

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"version-relay/internal/users"
)

func TestC1SelfPasswordChangeRequiresCurrentPassword(t *testing.T) {
	srv, _ := newM25Server(t)
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	// Wrong current password → 401 with the dedicated message.
	rec := adminCall(t, srv, "/api/account/password",
		`{"current_password":"wrong-wrong-wrong","new_password":"worker-new-456"}`, wc, wcsrf)
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "当前密码不正确") {
		t.Fatalf("wrong-current password change = %d: %s", rec.Code, rec.Body.String())
	}
	// The failed attempt changed NOTHING: the proposed new password
	// does not log in…
	if rec := loginFrom(t, srv, m25WorkerLogin, "worker-new-456", testClientIP); rec.Code == http.StatusFound {
		t.Fatal("password was changed despite a wrong current password (C1)")
	}
	// …and the old password still does (loginAsM25 fails otherwise).
	loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
}

func TestC5WebMappedLoginBindsCanonicalIPv4(t *testing.T) {
	srv, _ := newM25Server(t)
	// Log in from the IPv4-mapped spelling of 192.0.2.1.
	form := url.Values{"username": {m25WorkerLogin}, "password": {m25WorkerPass}, "next": {"/browse/"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = "[::ffff:192.0.2.1]:1234"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("mapped login = %d: %s", rec.Code, rec.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("mapped login carried no session cookie")
	}
	// (That the session record itself stores the folded canonical
	// IPv4 — never the ::ffff: spelling — is asserted directly at
	// the store/session level by TestC5MappedSessionIPCanonical.)
	// From the plain IPv4 spelling the session is fully usable (the
	// CSRF fetch + probe run through the ordinary helpers).
	csrf := csrfFor(t, srv, cookie)
	if got := probeFromIP(t, srv, cookie, csrf, "192.0.2.1"); !strings.Contains(got, "当前密码不正确") {
		t.Fatalf("mapped-login session not usable from plain IPv4, probe: %s", got)
	}
	// Narrowing the account's list away from 192.0.2.1 evicts it.
	if _, err := srv.Users().SetAllowedIPs(m25WorkerLogin,
		[]users.IPBinding{{Value: "192.0.2.2"}}); err != nil {
		t.Fatal(err)
	}
	if got := probeFromIP(t, srv, cookie, csrf, "192.0.2.1"); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("mapped-login session survived its IPv4 binding being removed, probe: %s", got)
	}
}
