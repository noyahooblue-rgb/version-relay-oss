package web

// 0.8.2 F5 audit page shell wiring (contract §8, appendix A):
// GET /admin/audit follows the /admin/users shell pattern — the
// route itself is session-level (anonymous visitors redirect to
// the login page; any logged-in account gets the shell), while
// the data route POST /api/admin/audit/list stays sysadmin-only.
// The shell was registered by ahead of UI group 1, which
// delivers the real template body.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUI5V082AuditPageShell(t *testing.T) {
	srv, _ := newM25Server(t)
	get := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/audit", nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Anonymous: redirect to the login page with the return path,
	// exactly like the other management page shells.
	rec := get(nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login?next=/admin/audit" {
		t.Fatalf("anonymous GET /admin/audit = %d Location %q, want 302 /login?next=/admin/audit",
			rec.Code, rec.Header().Get("Location"))
	}

	// Sysadmin: the shell renders with the page title and the
	// admin-only top-bar entry pointing back at itself.
	ac, _ := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	rec = get(ac)
	if rec.Code != http.StatusOK {
		t.Fatalf("sysadmin GET /admin/audit = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "审计日志") || !strings.Contains(body, `href="/admin/audit"`) {
		t.Fatalf("sysadmin shell lacks the audit title / nav entry:\n%s", body)
	}

	// Version manager: the shell pattern serves the page (the
	// notice lives in the template), the top bar must NOT offer
	// the admin-only audit entry, and the data route refuses the
	// manager outright — the permAdmin split the shell relies on.
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	rec = get(wc)
	if rec.Code != http.StatusOK {
		t.Fatalf("manager GET /admin/audit = %d, want 200 (shell pattern): %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `href="/admin/audit"`) {
		t.Fatalf("manager shell exposes the admin-only audit nav entry:\n%s", rec.Body.String())
	}
	rec = adminCall(t, srv, "/api/admin/audit/list", `{}`, wc, wcsrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager POST /api/admin/audit/list = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}
