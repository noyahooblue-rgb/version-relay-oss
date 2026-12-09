package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

const (
	m2User = "uploader1"
	m2Pass = "correct-horse-42"
)

// newM2Server builds a fixture server with the M2 config surface
// (1 MiB chunks) plus one uploader account. extraYAML adds indented
// lines inside the upload section (e.g. the IP whitelist test).
func newM2Server(t *testing.T, extraYAML string) (*Server, string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "说明.txt"), []byte("虚构\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf(`
server:
  listen: ":0"
storage:
  root: %q
  data_dir: %q
download:
  max_streams: 2
upload:
  chunk_size_mb: 1
%s
`, root, dataDir, extraYAML)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-m2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	if err := srv.Users().Add(m2User, m2Pass, cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	bindTestClientIP(t, srv)
	return srv, root, dataDir
}

// bindTestClientIP binds the httptest default client IP (192.0.2.1)
// to the shared test account — plan-0.8.0 §13.2 requires the login
// source IP to be inside the account's own allowed list.
func bindTestClientIP(t *testing.T, srv *Server) {
	t.Helper()
	if _, err := srv.Users().SetAllowedIPs(m2User, []users.IPBinding{{Value: "192.0.2.1"}}); err != nil {
		t.Fatal(err)
	}
}

// promoteTestAdmin makes the shared fixture account a system
// administrator — the JFrog/settings fixtures (M4, stage1d) drive
// the §13.5.1 sysadmin-only settings surface.
func promoteTestAdmin(t *testing.T, srv *Server) {
	t.Helper()
	if err := srv.Users().SetRole(m2User, users.RoleAdmin); err != nil {
		t.Fatal(err)
	}
}

// doReq issues one request against the test server. origin=true adds a
// same-origin Origin header (the write guard's second line, §5.3).
func doReq(t *testing.T, srv *Server, method, target string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// login performs a successful form login and returns the session cookie.
func login(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	form := url.Values{"username": {m2User}, "password": {m2Pass}, "next": {"/browse/"}}
	rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       "http://example.com",
	})
	if rec.Code != http.StatusFound {
		t.Fatalf("login status = %d, body = %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatal("login response carried no session cookie")
	return nil
}

// csrfFor fetches the browse page with the cookie and extracts the CSRF
// token rendered for the upload UI.
var csrfRe = regexp.MustCompile(`window\.__VR__ = \{ csrf: "([^"]+)"`)

func csrfFor(t *testing.T, srv *Server, cookie *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/browse/", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("browse status = %d", rec.Code)
	}
	m := csrfRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("browse page has no CSRF token (logged-in view missing?): %s", rec.Body.String()[:400])
	}
	return m[1]
}

// writeHeaders builds the standard guarded-write header set.
func writeHeaders(cookie *http.Cookie, csrf string) map[string]string {
	h := map[string]string{"Origin": "http://example.com"}
	if csrf != "" {
		h["X-CSRF-Token"] = csrf
	}
	return h
}

func authedReq(t *testing.T, srv *Server, target string, body io.Reader, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, body)
	req.AddCookie(cookie)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("response is not JSON: %s", rec.Body.String())
	}
	return m
}

func TestUnauthenticatedWritesRejected(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	body := strings.NewReader(`{"target":"a/b.bin","size":1,"sha256":"` + strings.Repeat("0", 64) + `"}`)
	rec := doReq(t, srv, http.MethodPost, "/api/upload/init", body, map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated init = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	// Write endpoints are POST-only (§5.3).
	rec = doReq(t, srv, http.MethodGet, "/api/upload/init", nil, nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET init = %d, want 405", rec.Code)
	}
	// Read paths stay open without login (§5.5).
	rec = doReq(t, srv, http.MethodGet, "/browse/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous browse = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "upload-panel") {
		t.Fatal("anonymous browse renders the upload panel")
	}
}

func TestLoginFlowAndSessionResign(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	// Wrong password: unified message, 401.
	form := url.Values{"username": {m2User}, "password": {"wrong-password"}, "next": {"/browse/"}}
	rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       "http://example.com",
	})
	// §13.2 unified message (replaces the §5.4 wording): it does not
	// reveal whether the password or the source IP was at fault.
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "登录名、密码或来源电脑不符") {
		t.Fatalf("wrong-password login = %d: %s", rec.Code, rec.Body.String())
	}
	// Successful login re-signs: a pre-login cookie value is replaced.
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(
		url.Values{"username": {m2User}, "password": {m2Pass}, "next": {"/browse/"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "pre-login-token"})
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusFound {
		t.Fatalf("login = %d: %s", rec2.Code, rec2.Body.String())
	}
	var newCookie *http.Cookie
	for _, c := range rec2.Result().Cookies() {
		if c.Name == sessionCookie {
			newCookie = c
		}
	}
	if newCookie == nil || newCookie.Value == "" || newCookie.Value == "pre-login-token" {
		t.Fatalf("session was not re-signed: %+v", newCookie)
	}
	if !newCookie.HttpOnly || newCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie attributes wrong: %+v", newCookie)
	}
}

func TestCSRFAndOriginGuard(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	initBody := `{"target":"a/b.bin","size":1,"sha256":"` + strings.Repeat("0", 64) + `"}`
	// Missing CSRF token → 403.
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie,
		map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("init without CSRF = %d, want 403", rec.Code)
	}
	// Wrong CSRF token → 403.
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie,
		writeHeaders(cookie, "bogus-token"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("init with wrong CSRF = %d, want 403", rec.Code)
	}
	// Token but no Origin/Referer → 403 (second line, §5.3).
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie,
		map[string]string{"X-CSRF-Token": csrf})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("init without Origin = %d, want 403", rec.Code)
	}
	// Token but cross-site Origin → 403.
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie,
		map[string]string{"X-CSRF-Token": csrf, "Origin": "http://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("init with foreign Origin = %d, want 403", rec.Code)
	}
	// All lines satisfied → 200.
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie,
		writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("guarded init = %d: %s", rec.Code, rec.Body.String())
	}
}

// uploadViaHTTP runs the whole protocol for one file and returns the
// landed relative path.
func uploadViaHTTP(t *testing.T, srv *Server, cookie *http.Cookie, csrf, target string, content []byte) string {
	t.Helper()
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	initBody := fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), sha)
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d: %s", rec.Code, rec.Body.String())
	}
	meta := decodeJSON(t, rec)
	id := meta["upload_id"].(string)
	chunkSize := int64(meta["chunk_size"].(float64))
	total := int(meta["total_chunks"].(float64))
	for i := 0; i < total; i++ {
		start := int64(i) * chunkSize
		end := start + chunkSize
		if end > int64(len(content)) {
			end = int64(len(content))
		}
		rec := authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=%d", id, i),
			bytes.NewReader(content[start:end]), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("chunk %d = %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", rec.Code, rec.Body.String())
	}
	return decodeJSON(t, rec)["landed"].(string)
}

func TestUploadFullChainHTTP(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	content := bytes.Repeat([]byte("VersionRelay-M2-虚构数据-"), 50000) // > 1 MiB → multi-chunk
	target := versionRel + "/新程序包.zip"
	landed := uploadViaHTTP(t, srv, cookie, csrf, target, content)
	if landed != target {
		t.Fatalf("landed = %q", landed)
	}
	// The landed file downloads back byte-identical without login.
	rec := doReq(t, srv, http.MethodGet, "/dl/"+escaped(target), nil, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("download-back mismatch: code %d, %d vs %d bytes", rec.Code, rec.Body.Len(), len(content))
	}
	// The operation audit log names the uploader (§8.3).
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	if len(logs) == 0 {
		t.Fatal("no audit log written")
	}
	logData, _ := os.ReadFile(logs[0])
	if !strings.Contains(string(logData), m2User) || !strings.Contains(string(logData), "上传完成") {
		t.Fatalf("audit log missing upload record:\n%s", logData)
	}
	_ = root
}

func TestUploadResumeAcrossInitHTTP(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	content := make([]byte, (1<<20)+123)
	for i := range content {
		content[i] = byte(i % 251)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	target := versionRel + "/resume.bin"
	initBody := fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), sha)
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
	meta := decodeJSON(t, rec)
	id := meta["upload_id"].(string)
	// Send only chunk 0, then "refresh": init again → same session,
	// bitmap preserved; status agrees.
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content[:1<<20]), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk0 = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
	meta2 := decodeJSON(t, rec)
	if meta2["upload_id"] != id || meta2["bitmap"] != "10" {
		t.Fatalf("resume meta = %v", meta2)
	}
	rec = authedReq(t, srv, "/api/upload/status", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
	if st := decodeJSON(t, rec); st["received"].(float64) != 1 {
		t.Fatalf("status = %v", st)
	}
	// Finish and land.
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=1", id),
		bytes.NewReader(content[1<<20:]), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk1 = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUploadHashMismatchHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	content := []byte("some bytes")
	wrongSHA := fmt.Sprintf("%x", sha256.Sum256([]byte("other bytes")))
	target := versionRel + "/bad.bin"
	initBody := fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), wrongSHA)
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("mismatch complete = %d, want 422: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(target))); !os.IsNotExist(err) {
		t.Fatal("hash-mismatched file exists in storage")
	}
}

func TestUploadInsufficientStorageHTTP(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	initBody := fmt.Sprintf(`{"target":"big.bin","size":%d,"sha256":%q}`, int64(1)<<62, strings.Repeat("a", 64))
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
	if rec.Code != 507 {
		t.Fatalf("huge init = %d, want 507: %s", rec.Code, rec.Body.String())
	}
}

func TestSessionKilledByPasswdAndDisable(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	initBody := `{"target":"a/b.bin","size":1,"sha256":"` + strings.Repeat("0", 64) + `"}`
	tryInit := func() int {
		rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
		return rec.Code
	}
	if code := tryInit(); code != http.StatusOK {
		t.Fatalf("init before passwd change = %d", code)
	}
	// Password change (CLI-side store write) kills the live session.
	if err := srv.Users().SetPassword(m2User, "brand-new-password-1", 10); err != nil {
		t.Fatal(err)
	}
	if code := tryInit(); code != http.StatusUnauthorized {
		t.Fatalf("init after passwd change = %d, want 401", code)
	}
	// Log in with the new password, then disable: session dies at once.
	form := url.Values{"username": {m2User}, "password": {"brand-new-password-1"}, "next": {"/browse/"}}
	rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       "http://example.com",
	})
	if rec.Code != http.StatusFound {
		t.Fatalf("re-login = %d: %s", rec.Code, rec.Body.String())
	}
	var cookie2 *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie2 = c
		}
	}
	csrf2 := csrfFor(t, srv, cookie2)
	if err := srv.Users().SetDisabled(m2User, true); err != nil {
		t.Fatal(err)
	}
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie2, writeHeaders(cookie2, csrf2))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("init after disable = %d, want 401", rec.Code)
	}
}

func TestLoginLockoutAndUnlockHTTP(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	tryLogin := func(pw string) int {
		form := url.Values{"username": {m2User}, "password": {pw}, "next": {"/browse/"}}
		rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
			"Origin":       "http://example.com",
		})
		return rec.Code
	}
	for i := 0; i < 5; i++ {
		if code := tryLogin("wrong-password"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d", i, code)
		}
	}
	// Locked: correct password refused with 429.
	if code := tryLogin(m2Pass); code != http.StatusTooManyRequests {
		t.Fatalf("locked login = %d, want 429", code)
	}
	// userunlock (store-level, as the CLI does) restores access.
	if err := srv.Users().Unlock(m2User); err != nil {
		t.Fatal(err)
	}
	if code := tryLogin(m2Pass); code != http.StatusFound {
		t.Fatalf("post-unlock login = %d, want 302", code)
	}
}

func TestIPWhitelistBlocksWritesNotReads(t *testing.T) {
	srv, _, _ := newM2Server(t, "  ip_whitelist: [\"198.19.0.0/16\"]\n")
	// Since 0.8.5 the effective whitelist is the config file ∪ page
	// bindings; move the account's binding off the client so
	// 192.0.2.1 is outside the union, not just outside the config.
	if _, err := srv.Users().SetAllowedIPs(m2User, []users.IPBinding{{Value: "198.19.4.1"}}); err != nil {
		t.Fatal(err)
	}
	// httptest requests originate from 192.0.2.1 — outside the whitelist.
	form := url.Values{"username": {m2User}, "password": {m2Pass}, "next": {"/browse/"}}
	rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       "http://example.com",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("whitelist login = %d, want 403", rec.Code)
	}
	rec = doReq(t, srv, http.MethodGet, "/browse/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("whitelist browse (read) = %d, want 200", rec.Code)
	}
	rec = doReq(t, srv, http.MethodGet, "/api/health", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("whitelist health (read) = %d, want 200", rec.Code)
	}
}
