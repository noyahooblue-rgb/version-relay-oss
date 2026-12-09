package web

// M3-prep evidence supplement, web layer — the
// three §13.4 invalidation tiers, pinned at the exact shapes the
// review asked for:
//
//   1. Self-service password change from one of TWO login IPs: the
//      changing session (IP A) stays alive, the same account's
//      session from IP B dies. (The pre-existing
//      TestM25SelfPasswordChange pins the same rule for two
//      sessions from ONE IP; this is the two-IP shape.)
//   2. Disable tier: already pinned by
//      TestSessionKilledByPasswdAndDisable (web) and
//      TestM25CrossProcessDisableKillsSession (users) — no new
//      test needed.
//   3. Delete tier: deleting an account through the admin API
//      kills its live session immediately. (The pre-existing
//      TestM25AdminCRUDAndTombstone pins the endpoint mechanics
//      and the login tombstone, but never probed the victim's
//      session after the delete.)

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// postFromIP POSTs a JSON body to a guarded endpoint from a chosen
// source IP with the given session credentials.
func postFromIP(t *testing.T, srv *Server, path, body string, cookie *http.Cookie, csrf, ip string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = ip + ":1234"
	req.AddCookie(cookie)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-CSRF-Token", csrf)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestSelfPasswordChangeTwoIPsKeepsChangerKillsOther(t *testing.T) {
	srv, _ := newM25Server(t)
	// The worker's fixture binding is the whole 192.0.2.0/24, so it
	// can hold sessions from two addresses in the range.
	ckA, csrfA := loginFromIP(t, srv, m25WorkerLogin, m25WorkerPass, "192.0.2.1")
	ckB, csrfB := loginFromIP(t, srv, m25WorkerLogin, m25WorkerPass, "192.0.2.2")
	if !strings.Contains(probeFromIP(t, srv, ckA, csrfA, "192.0.2.1"), "当前密码不正确") ||
		!strings.Contains(probeFromIP(t, srv, ckB, csrfB, "192.0.2.2"), "当前密码不正确") {
		t.Fatal("both sessions should start alive")
	}
	// Change the password FROM IP A, with the correct current
	// password.
	rec := postFromIP(t, srv, "/api/account/password",
		`{"current_password":"`+m25WorkerPass+`","new_password":"worker-new-789"}`,
		ckA, csrfA, "192.0.2.1")
	if rec.Code != http.StatusOK {
		t.Fatalf("self password change from IP A = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["session_invalidated"] != false || body["current_session_kept"] != true {
		t.Fatalf("password change response = %s", rec.Body.String())
	}
	// M5 item 5: the kept session continues under ROTATED
	// credentials (fresh cookie in the response, fresh CSRF in the
	// body); the pre-change pair is dead immediately.
	var newCookieA *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			newCookieA = c
		}
	}
	newCSRFA, _ := body["csrf_token"].(string)
	if newCookieA == nil || newCSRFA == "" {
		t.Fatalf("password change did not rotate credentials: %s", rec.Body.String())
	}
	// The changing session (IP A) stays alive under its new credentials…
	if got := probeFromIP(t, srv, newCookieA, newCSRFA, "192.0.2.1"); !strings.Contains(got, "当前密码不正确") {
		t.Fatalf("changing session (IP A) should be ALIVE, probe: %s", got)
	}
	if got := probeFromIP(t, srv, ckA, csrfA, "192.0.2.1"); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("pre-rotation credentials (IP A) should be DEAD, probe: %s", got)
	}
	// …and the same account's session from IP B is dead.
	if got := probeFromIP(t, srv, ckB, csrfB, "192.0.2.2"); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("other-IP session (IP B) should be DEAD, probe: %s", got)
	}
	// The new password logs in from either IP.
	loginFromIP(t, srv, m25WorkerLogin, "worker-new-789", "192.0.2.2")
}

func TestAdminDeleteKillsVictimSession(t *testing.T) {
	srv, _ := newM25Server(t)
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	if got := probeFromIP(t, srv, wc, wcsrf, testClientIP); !strings.Contains(got, "当前密码不正确") {
		t.Fatalf("worker session should start alive, probe: %s", got)
	}
	// A sysadmin deletes the worker's account (heavy confirmation:
	// retype the login).
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	rec := adminCall(t, srv, "/api/admin/users/delete",
		`{"login":"`+m25WorkerLogin+`","confirm_login":"`+m25WorkerLogin+`"}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin delete = %d: %s", rec.Code, rec.Body.String())
	}
	// The deleted account's live session dies at once (§13.4: the
	// account is gone, so userCheck can never pass again).
	if got := probeFromIP(t, srv, wc, wcsrf, testClientIP); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("deleted account's session should be DEAD, probe: %s", got)
	}
}
