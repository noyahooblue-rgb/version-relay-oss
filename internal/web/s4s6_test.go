package web

// plan-0.8.0 §13.10 additions for S4/S6, web layer:
//   S4 — narrowing an account's IP list evicts only the sessions
//        whose login IP fell out (§13.4 graded invalidation).
//   S6 — pure-IPv6 sources: login and writes refused with the
//        「请用 IPv4 地址访问」 hint, reads unaffected, the
//        ::ffff: mapped form still logs in; IPv6 bindings refused
//        by the admin API (§13.3).

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"version-relay/internal/users"
)

// loginFromIP logs in from a chosen IPv4 source and returns
// (cookie, csrf), fetching the CSRF token from that same source
// (sessions bind to the login IP).
func loginFromIP(t *testing.T, srv *Server, user, pass, ip string) (*http.Cookie, string) {
	t.Helper()
	rec := loginFrom(t, srv, user, pass, ip)
	if rec.Code != http.StatusFound {
		t.Fatalf("login %s from %s = %d: %s", user, ip, rec.Code, rec.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatalf("login %s from %s carried no session cookie", user, ip)
	}
	req := httptest.NewRequest(http.MethodGet, "/browse/", nil)
	req.RemoteAddr = ip + ":1234"
	req.AddCookie(cookie)
	brec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(brec, req)
	if brec.Code != http.StatusOK {
		t.Fatalf("browse for csrf = %d", brec.Code)
	}
	m := csrfRe.FindStringSubmatch(brec.Body.String())
	if m == nil {
		t.Fatal("browse page has no CSRF token")
	}
	return cookie, m[1]
}

// probeFromIP POSTs to a guarded endpoint from a chosen source and
// returns the response body: a live session reaches the handler
// (「当前密码不正确」 from the password probe), a dead one is stopped
// by the guard (「未登录或会话已失效」).
func probeFromIP(t *testing.T, srv *Server, cookie *http.Cookie, csrf, ip string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/account/password",
		strings.NewReader(`{"current_password":"probe-wrong-pw","new_password":"probe-new-456"}`))
	req.RemoteAddr = ip + ":1234"
	req.AddCookie(cookie)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-CSRF-Token", csrf)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Body.String()
}

func TestS4WebIPNarrowingEvictsOnlyOutListSession(t *testing.T) {
	srv, _ := newM25Server(t)
	// The worker's fixture binding is the whole 192.0.2.0/24, so it
	// can hold sessions from two addresses in the range.
	ckA, csrfA := loginFromIP(t, srv, m25WorkerLogin, m25WorkerPass, "192.0.2.1")
	ckB, csrfB := loginFromIP(t, srv, m25WorkerLogin, m25WorkerPass, "192.0.2.2")
	if !strings.Contains(probeFromIP(t, srv, ckA, csrfA, "192.0.2.1"), "当前密码不正确") ||
		!strings.Contains(probeFromIP(t, srv, ckB, csrfB, "192.0.2.2"), "当前密码不正确") {
		t.Fatal("both sessions should start alive")
	}
	// Narrow the list to 192.0.2.2 only (store level — the same
	// SetAllowedIPs the admin API and CLI funnel into).
	if _, err := srv.Users().SetAllowedIPs(m25WorkerLogin,
		[]users.IPBinding{{Value: "192.0.2.2"}}); err != nil {
		t.Fatal(err)
	}
	if got := probeFromIP(t, srv, ckA, csrfA, "192.0.2.1"); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("session from the evicted IP should be DEAD, probe: %s", got)
	}
	if got := probeFromIP(t, srv, ckB, csrfB, "192.0.2.2"); !strings.Contains(got, "当前密码不正确") {
		t.Fatalf("session from the still-listed IP should be ALIVE, probe: %s", got)
	}
}

func TestS6WebPureIPv6Refused(t *testing.T) {
	srv, _ := newM25Server(t)
	const v6addr = "[2001:db8::5]:1234"
	// Login from a pure-IPv6 source → 403 with the IPv4 hint
	// (§13.3 S6), NOT the unified login error.
	form := url.Values{"username": {m25WorkerLogin}, "password": {m25WorkerPass}, "next": {"/browse/"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = v6addr
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "请用 IPv4 地址访问") {
		t.Fatalf("IPv6 login = %d: %s", rec.Code, rec.Body.String())
	}
	// A write from a pure-IPv6 source → same refusal, before any
	// session handling.
	req = httptest.NewRequest(http.MethodPost, "/api/account/password",
		strings.NewReader(`{"current_password":"x","new_password":"y"}`))
	req.RemoteAddr = v6addr
	req.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "请用 IPv4 地址访问") {
		t.Fatalf("IPv6 write = %d: %s", rec.Code, rec.Body.String())
	}
	// Reads are unaffected: browsing from the same IPv6 source works.
	req = httptest.NewRequest(http.MethodGet, "/browse/", nil)
	req.RemoteAddr = v6addr
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("IPv6 browse = %d", rec.Code)
	}
	// The IPv4-mapped form is NOT "pure IPv6": it logs in as IPv4.
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = "[::ffff:192.0.2.1]:1234"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("mapped-IPv4 login = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestS6WebAdminRejectsIPv6Bindings(t *testing.T) {
	srv, _ := newM25Server(t)
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	rec := adminCall(t, srv, "/api/admin/users/create",
		`{"display_name":"DEMO-USER-D","login":"demo-user-d","password":"demo-user-d-pass-1","role":"manager","ips":[{"value":"2001:db8::1"}]}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "IPv6") {
		t.Fatalf("create with IPv6 binding = %d: %s", rec.Code, rec.Body.String())
	}
	rec = adminCall(t, srv, "/api/admin/users/update",
		`{"login":"worker1","ips":[{"value":"2001:db8::/64"}]}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "IPv6") {
		t.Fatalf("update with IPv6 range = %d: %s", rec.Code, rec.Body.String())
	}
}
