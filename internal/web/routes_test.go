package web

// Route-registry tests (plan-0.8.0 §11, M3 prerequisite —
// M2.5 review P6, second half):
//
//   - TestRouteRegistryGuardMatrix walks the registry and proves
//     the guard behaviour each entry declares: every guarded POST
//     answers 401 with no session and 403 with a session but no
//     CSRF token; a version manager additionally gets 403 on every
//     sysadmin route even with CSRF. GET routes declare public or
//     session-level access and are asserted accordingly (below).
//   - TestNoDirectMuxRegistrationOutsideRegistry is the gate: the
//     registry file is the only place in the package allowed to
//     call mux.Handle / mux.HandleFunc.
//   - TestClientIPIgnoresForwardingHeaders is the P4 regression:
//     clientIP reads RemoteAddr only, so spoofed X-Forwarded-For /
//     X-Real-IP / Forwarded headers change nothing — at login or
//     on the write path.
//
// GET assertion shape: read paths are login-free (§5), so a public
// GET must NOT answer 401/403 to an anonymous request (any other
// status — 200, a redirect, 404 for a sample path that does not
// exist — proves it was not stopped by an auth guard). The one
// session-level GET (the JFrog settings page) must redirect
// anonymous visitors to the login page and serve 200 to any
// logged-in account.

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// samplePath turns a registered pattern into one concrete URL to
// probe. Guard rejections happen before any path handling, and the
// public GET samples deliberately name files that do not exist —
// a 404 still proves no auth guard stopped the request.
func samplePath(pattern string) string {
	switch pattern {
	case "/{$}":
		return "/"
	case "/static/":
		return "/static/no-such-thing.css"
	case "/api/file":
		return "/api/file?path=no-such-thing"
	case "/api/manifest":
		return "/api/manifest?path=no-such-thing"
	case "/api/hash":
		return "/api/hash?path=no-such-thing"
	}
	return strings.Replace(pattern, "{rest...}", "no-such-thing", 1)
}

func TestRouteRegistryGuardMatrix(t *testing.T) {
	srv, _ := newM25Server(t)
	entries := srv.Routes()
	if len(entries) == 0 {
		t.Fatal("route registry is empty")
	}
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		key := e.Method + " " + e.Pattern
		if seen[key] {
			t.Fatalf("duplicate route registration: %s", key)
		}
		seen[key] = true
		if e.Pattern != "/static/" && e.Handler == nil {
			t.Fatalf("route %s registered without a handler", key)
		}
	}

	mgrCk, mgrCsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)

	do := func(method, path string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		if cookie != nil {
			req.AddCookie(cookie)
		}
		req.Header.Set("Origin", "http://example.com")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	var nPublic, nSessionGET, nFeatureRead, nAPIToken, nUser, nAdmin, nSelfGuarded int
	for _, e := range entries {
		key := e.Method + " " + e.Pattern
		path := samplePath(e.Pattern)
		if e.Method == http.MethodGet || e.Method == http.MethodHead {
			switch e.Perm {
			case permPublic:
				nPublic++
				if rec := do(e.Method, path, nil, ""); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
					t.Errorf("public %s answered %d to an anonymous request", key, rec.Code)
				}
			case permFeatureRead:
				nFeatureRead++
				if strings.HasPrefix(e.Pattern, "/diff") || strings.HasPrefix(e.Pattern, "/api/diff/") {
					if rec := do(e.Method, path, nil, ""); rec.Code != http.StatusUnauthorized {
						t.Errorf("default-login feature GET %s anonymous = %d, want 401", key, rec.Code)
					}
					if rec := do(e.Method, path, mgrCk, ""); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
						t.Errorf("default-login feature GET %s logged-in = %d, want allowed", key, rec.Code)
					}
				} else {
					if rec := do(e.Method, path, nil, ""); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
						t.Errorf("default-anonymous feature GET %s answered %d to an anonymous request", key, rec.Code)
					}
				}
			case permSession:
				nSessionGET++
				rec := do(e.Method, path, nil, "")
				if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
					t.Errorf("session GET %s anonymous = %d Location %q, want redirect to login", key, rec.Code, rec.Header().Get("Location"))
				}
				// The sample {name} is no real help file: past the login it is a plain 404.
				want := http.StatusOK
				if e.Pattern == "/help/member/{name}" {
					want = http.StatusNotFound
				}
				if rec := do(e.Method, path, mgrCk, ""); rec.Code != want {
					t.Errorf("session GET %s with a session = %d, want %d", key, rec.Code, want)
				}
			case permAPIToken:
				nAPIToken++
				if rec := do(e.Method, path, mgrCk, ""); rec.Code != http.StatusUnauthorized {
					t.Errorf("API token GET %s without Bearer = %d, want 401", key, rec.Code)
				}
			default:
				t.Errorf("GET route %s declares %v; GET routes must be public, session, featureRead or apiToken", key, e.Perm)
			}
			continue
		}
		// Non-GET routes.
		switch e.Perm {
		case permPublic:
			// Self-guarded form posts: login and logout run their
			// own checks and never answer a session probe with the
			// guard chain's codes. Pinning the set means a future
			// self-guarded POST is a conscious decision.
			nSelfGuarded++
			if e.Pattern != "/login" && e.Pattern != "/logout" {
				t.Errorf("unexpected self-guarded POST route: %s", key)
			}
		case permUser, permAdmin:
			if rec := do(e.Method, path, nil, ""); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s with no session = %d, want 401", key, rec.Code)
			}
			if rec := do(e.Method, path, mgrCk, ""); rec.Code != http.StatusForbidden {
				t.Errorf("%s with a session but no CSRF = %d, want 403", key, rec.Code)
			}
			if e.Perm == permAdmin {
				nAdmin++
				if rec := do(e.Method, path, mgrCk, mgrCsrf); rec.Code != http.StatusForbidden {
					t.Errorf("sysadmin route %s with a version-manager session = %d, want 403", key, rec.Code)
				}
			} else {
				nUser++
			}
		case permAPIToken:
			nAPIToken++
			if rec := do(e.Method, path, mgrCk, ""); rec.Code != http.StatusUnauthorized {
				t.Errorf("API token %s without Bearer = %d, want 401", key, rec.Code)
			}
		default:
			t.Errorf("POST route %s declares %v; POST routes must be public, user, admin or apiToken", key, e.Perm)
		}
	}
	// M5 (permPublic condition ①): among
	// the interfaces that would otherwise need a login, the ONLY
	// login-free exception is the script's target-expansion GET.
	// The long-standing public read set (browse / download / zip /
	// health / list / file / manifest / hash / static / login page
	// and the self-guarded login/logout posts) is enumerated
	// explicitly; any OTHER permPublic route fails this test, so a
	// future login-free addition is a conscious, reviewed decision.
	knownPublic := map[string]bool{
		"GET /{$}": true, "GET /browse": true, "GET /browse/{rest...}": true,
		"GET /dl/{rest...}": true, "HEAD /dl/{rest...}": true,
		"GET /zip/{rest...}": true, "GET /api/health": true,
		"GET /api/list": true, "GET /api/file": true, "HEAD /api/file": true,
		"GET /api/manifest": true, "GET /api/hash": true,
		"GET /static/": true, "GET /login": true,
		"POST /login": true, "POST /logout": true,
		"GET /latest/{chain...}": true, "GET /p/{rest...}": true,
		"GET /api/search": true, "GET /api/home/chains": true,
		"GET /share": true, "GET /share/{path...}": true,
		"GET /share-raw/{path...}": true, "GET /api/share/list": true,
		"GET /help": true, "GET /help/public/{name}": true,
	}
	var exceptions []string
	for _, e := range entries {
		if e.Perm == permPublic && !knownPublic[e.Method+" "+e.Pattern] {
			exceptions = append(exceptions, e.Method+" "+e.Pattern)
		}
	}
	if len(exceptions) != 1 || exceptions[0] != "GET /api/jfrog/targets/expand" {
		t.Errorf("login-free exceptions beyond the public read set = %v, want exactly [GET /api/jfrog/targets/expand]", exceptions)
	}
	// Coverage sanity: the matrix must actually span the write
	// surface (upload / seal / delete / JFrog / targets / admin /
	// account), not silently shrink if the table is edited badly.
	// nSessionGET is pinned exactly: it was 1 (the JFrog settings
	// page) until M5 added the 版本管理员 and 空间管理 page shells;
	// 0.8.2 F5 added the 审计日志 page shell (4); 0.9.0 added the
	// 版本命名规则 page shell (6); 0.9.1 added the files of the
	// signed-in help edition (7). Any change to
	// the count must be a deliberate page addition or removal,
	// never a silent registry edit.
	// 0.9.4 added GET /api/diff/plan and /api/diff/jobs (feature read 14).
	// N9-13 ③: assert /api/v1/* has ZERO DELETE method and ZERO delete/unseal/overwrite routes.
	for _, e := range entries {
		if strings.HasPrefix(e.Pattern, "/api/v1/") {
			if e.Perm != permAPIToken {
				t.Errorf("/api/v1 route %s %s must use permAPIToken", e.Method, e.Pattern)
			}
			if e.Method != http.MethodGet && e.Method != http.MethodPost && e.Method != http.MethodPut {
				t.Errorf("/api/v1 route %s uses disallowed HTTP method %s (only GET/POST/PUT permitted)", e.Pattern, e.Method)
			}
			lp := strings.ToLower(e.Pattern)
			for _, bad := range []string{"delete", "remove", "unseal", "overwrite", "trash"} {
				if strings.Contains(lp, bad) {
					t.Errorf("/api/v1 route %s contains forbidden semantics %q", e.Pattern, bad)
				}
			}
		}
	}
	// nAPIToken: 6 open-API routes + GET /api/v1/status + POST .../claim (phase 1).
	if nUser < 20 || nAdmin < 9 || nSessionGET != 7 || nFeatureRead != 14 || nAPIToken != 8 || nSelfGuarded != 2 {
		t.Fatalf("guard coverage shrank: user=%d admin=%d sessionGET=%d featureRead=%d selfGuarded=%d publicGET=%d",
			nUser, nAdmin, nSessionGET, nFeatureRead, nSelfGuarded, nPublic)
	}
	t.Logf("registry: %d routes — %d guarded user POSTs, %d sysadmin POSTs, %d public GET/HEAD, %d session GET, %d self-guarded POSTs",
		len(entries), nUser, nAdmin, nPublic, nSessionGET, nSelfGuarded)
}

func TestNoDirectMuxRegistrationOutsideRegistry(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file")
	}
	dir := filepath.Dir(thisFile)
	call := regexp.MustCompile(`\.Handle(Func)?\s*\(`)
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := f.Name()
		if f.IsDir() || !strings.HasSuffix(name, ".go") ||
			strings.HasSuffix(name, "_test.go") || name == "routes.go" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if loc := call.FindIndex(body); loc != nil {
			line := 1 + strings.Count(string(body[:loc[0]]), "\n")
			t.Fatalf("%s:%d calls .Handle/.HandleFunc directly — routes must go through the registry (routes.go)", name, line)
		}
	}
}

func TestClientIPIgnoresForwardingHeaders(t *testing.T) {
	srv, _ := newM25Server(t)
	spoof := func(req *http.Request) {
		// Every header names the fixture IP the worker is bound to
		// (inside 192.0.2.0/24). If any of them were trusted, both
		// probes below would be judged as coming from that IP.
		req.Header.Set("X-Forwarded-For", testClientIP)
		req.Header.Set("X-Real-IP", testClientIP)
		req.Header.Set("Forwarded", "for="+testClientIP)
	}

	// Login: since redesign v2 any source may log in, so the proof
	// that no header is trusted is the RECORDED login IP — it must be
	// the real RemoteAddr, not the spoofed address.
	form := url.Values{"username": {m25WorkerLogin}, "password": {m25WorkerPass}, "next": {"/browse/"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	spoof(req)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("login with spoofed forwarding headers = %d: %s", rec.Code, rec.Body.String())
	}
	if u, _ := srv.Users().Get(m25WorkerLogin); u.LastLoginIP != "203.0.113.9" {
		t.Fatalf("recorded login IP = %q, want the real RemoteAddr 203.0.113.9 (a header was trusted)", u.LastLoginIP)
	}

	// Write path: a genuine session created from the client IP,
	// replayed from another real IP with spoofed headers. The
	// session's IP binding judges by RemoteAddr, so the guard must
	// stop it (401) before the handler ever sees it.
	ck, csrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	req = httptest.NewRequest(http.MethodPost, "/api/account/password",
		strings.NewReader(`{"current_password":"probe-wrong-pw","new_password":"probe-new-456"}`))
	req.RemoteAddr = "203.0.113.9:1234"
	req.AddCookie(ck)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-CSRF-Token", csrf)
	spoof(req)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "未登录或会话已失效") {
		t.Fatalf("write from an unbound real IP with spoofed forwarding headers = %d: %s, want the guard's 401",
			rec.Code, rec.Body.String())
	}
}
