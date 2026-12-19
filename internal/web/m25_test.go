package web

// plan-0.8.0 §13.10 test group (M2.5, web layer): admin API role
// matrix, unified login failure, two-layer IP checks, self-IP
// warning, rejected-login feed, upgrade migration + session wipe,
// frozen operator identity, file uploader metadata, self-service
// password change.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"version-relay/internal/config"
	"version-relay/internal/session"
	"version-relay/internal/users"
)

const (
	m25AdminLogin  = "admin1"
	m25AdminPass   = "admin-pass-123"
	m25WorkerLogin = "worker1"
	m25WorkerPass  = "worker-pass-123"
	testClientIP   = "192.0.2.1"
)

// newM25Server builds the M2 fixture and adds a sysadmin （DEMO-USER-A）
// and a version manager （DEMO-USER-B）. All fixture requests originate
// from the one httptest client IP, which the M2 fixture account
// already owns as a single IP — so the two M2.5 people bind the
// enclosing /24 instead (a §13.3-legal overlap that only warns).
func newM25Server(t *testing.T) (*Server, string) {
	t.Helper()
	srv, _, dataDir := newM2Server(t, "")
	if err := srv.Users().CreateAccount(users.AccountSpec{
		DisplayName: "DEMO-USER-A", Login: m25AdminLogin, Password: m25AdminPass, Role: users.RoleAdmin,
	}, 10); err != nil {
		t.Fatal(err)
	}
	if err := srv.Users().CreateAccount(users.AccountSpec{
		DisplayName: "DEMO-USER-B", Login: m25WorkerLogin, Password: m25WorkerPass, Role: users.RoleManager,
	}, 10); err != nil {
		t.Fatal(err)
	}
	return srv, dataDir
}

// loginFrom performs a form login from a chosen source IP.
func loginFrom(t *testing.T, srv *Server, user, pass, ip string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"username": {user}, "password": {pass}, "next": {"/browse/"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = ip + ":1234"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// loginAsM25 logs in and returns (cookie, csrf).
func loginAsM25(t *testing.T, srv *Server, user, pass string) (*http.Cookie, string) {
	t.Helper()
	rec := loginFrom(t, srv, user, pass, testClientIP)
	if rec.Code != http.StatusFound {
		t.Fatalf("login %s = %d: %s", user, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c, csrfFor(t, srv, c)
		}
	}
	t.Fatalf("login %s carried no session cookie", user)
	return nil, ""
}

func adminCall(t *testing.T, srv *Server, path, body string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	return authedReq(t, srv, path, strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
}

func TestM25AdminAPIRoleMatrix(t *testing.T) {
	srv, _ := newM25Server(t)
	// Unauthenticated → 401 (guardWrite).
	rec := doReq(t, srv, http.MethodPost, "/api/admin/users/list", strings.NewReader(`{}`),
		map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous admin list = %d", rec.Code)
	}
	// Version manager → 403 (§13.5.1: 管理/查看列表 sysadmin only).
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	rec = adminCall(t, srv, "/api/admin/users/list", `{}`, wc, wcsrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager admin list = %d: %s", rec.Code, rec.Body.String())
	}
	// System administrator → 200 with the §13.6 payload.
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	rec = adminCall(t, srv, "/api/admin/users/list", `{}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	// Redesign v2: no IP payload any more.
	for _, k := range []string{"current_ip", "transition_count", "config_ips"} {
		if _, ok := body[k]; ok {
			t.Fatalf("list still carries retired field %q", k)
		}
	}
	rows := body["users"].([]any)
	var worker map[string]any
	for _, r := range rows {
		if r.(map[string]any)["login"] == m25WorkerLogin {
			worker = r.(map[string]any)
		}
	}
	if worker == nil || worker["display_name"] != "DEMO-USER-B" || worker["status"] != "正常" ||
		worker["last_login_ip"] != testClientIP || worker["last_login_at"] == nil {
		t.Fatalf("worker row = %v", worker)
	}
}

func TestM25AdminCRUDAndTombstone(t *testing.T) {
	srv, _ := newM25Server(t)
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)

	// Create (no IP list since redesign v2) → succeeds.
	rec := adminCall(t, srv, "/api/admin/users/create",
		`{"display_name":"DEMO-USER-C","login":"demo-user-c","password":"demo-user-c-pass-1","role":"manager"}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	// A client still sending the retired "ips" field is refused
	// (strict decoding), never silently half-applied.
	rec = adminCall(t, srv, "/api/admin/users/create",
		`{"display_name":"DEMO-USER-D","login":"demo-user-d","password":"demo-user-d-pass-1","role":"manager","ips":[]}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create with retired ips field = %d", rec.Code)
	}
	// Edit: rename.
	rec = adminCall(t, srv, "/api/admin/users/update",
		`{"login":"demo-user-c","display_name":"DEMO-USER-C五"}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d: %s", rec.Code, rec.Body.String())
	}
	// Delete needs the heavy confirmation (retype the login).
	rec = adminCall(t, srv, "/api/admin/users/delete", `{"login":"demo-user-c"}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete without confirm = %d", rec.Code)
	}
	rec = adminCall(t, srv, "/api/admin/users/delete", `{"login":"demo-user-c","confirm_login":"demo-user-b"}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete with wrong confirm = %d", rec.Code)
	}
	rec = adminCall(t, srv, "/api/admin/users/delete", `{"login":"demo-user-c","confirm_login":"demo-user-c"}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	// §13.10 tombstone: the same login can never be created again.
	rec = adminCall(t, srv, "/api/admin/users/create",
		`{"display_name":"新DEMO-USER-C","login":"demo-user-c","password":"demo-user-c-pass-1","role":"manager"}`, ac, acsrf)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "不能复用") {
		t.Fatalf("recreate tombstoned = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestM25TargetsSetAdminOnly(t *testing.T) {
	srv, _, _ := newM4Server(t) // m2User here is a sysadmin fixture
	if err := srv.Users().CreateAccount(users.AccountSpec{
		DisplayName: "DEMO-USER-B", Login: m25WorkerLogin, Password: m25WorkerPass, Role: users.RoleManager,
	}, 10); err != nil {
		t.Fatal(err)
	}
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	// §13.5.1: a version manager may view but never modify the
	// JFrog repository-path settings.
	rec := targetsSet(t, srv, wc, wcsrf, `{"default":"vr-test-repo/x/"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "系统管理员") {
		t.Fatalf("manager targets/set = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := targetsGet(t, srv, wc, wcsrf); rec["default"] != "vr-test-repo/" {
		t.Fatalf("manager targets/get default = %v (read must stay open)", rec["default"])
	}
	ac, acsrf := loginAsM25(t, srv, m2User, m2Pass)
	rec = targetsSet(t, srv, ac, acsrf, `{"default":"vr-test-repo/x/","revision":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin targets/set = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestM25LoginUnifiedMessageAndAudit(t *testing.T) {
	srv, dataDir := newM25Server(t)
	// Wrong password → unified message (§13.10), which no longer
	// mentions the source computer (redesign v2).
	rec := loginFrom(t, srv, m25WorkerLogin, "wrong-password", testClientIP)
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "登录名或密码不正确") ||
		strings.Contains(rec.Body.String(), "来源电脑") {
		t.Fatalf("wrong-password login = %d: %s", rec.Code, rec.Body.String())
	}
	// Unknown login name → the very same message.
	rec = loginFrom(t, srv, "demo-nobody", m25WorkerPass, testClientIP)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "登录名或密码不正确") {
		t.Fatalf("unknown-login = %d: %s", rec.Code, rec.Body.String())
	}
	// CORRECT password from a different computer → logged in (the
	// IP restriction is gone).
	rec = loginFrom(t, srv, m25WorkerLogin, m25WorkerPass, "198.51.100.99")
	if rec.Code != http.StatusFound {
		t.Fatalf("login from another computer = %d: %s", rec.Code, rec.Body.String())
	}
	// The audit log records the TRUE reason and the display name
	// (§13.9 item 12).
	day := time.Now().Format("2006-01-02")
	raw, err := os.ReadFile(filepath.Join(dataDir, "logs", "audit-"+day+".log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if !strings.Contains(log, "用户名或密码不正确") {
		t.Fatalf("audit lacks the true bad-credentials reason:\n%s", log)
	}
	// S8-1: audit lines are JSON now — the
	// display name is the record's "name" field, checked
	// structurally instead of by text shape.
	nameOK := false
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		var rec struct {
			Login string `json:"login"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err == nil &&
			rec.Login == m25WorkerLogin && rec.Name == "DEMO-USER-B" {
			nameOK = true
		}
	}
	if !nameOK {
		t.Fatalf("audit lines lack the display-name field:\n%s", log)
	}
	// The access log keeps IPs only — no display names (§13.9:
	// 下载者不显示姓名； access lines are method/path/status).
	araw, err := os.ReadFile(filepath.Join(dataDir, "logs", "access-"+day+".log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(araw), "DEMO-USER-B") || strings.Contains(string(araw), "DEMO-USER-A") {
		t.Fatalf("access log contains a display name:\n%s", araw)
	}
}

func TestM25MigrationWipesSessions(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(versionRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	// Legacy (pre-0.8.0) account file: no version field, no §13
	// fields at all.
	hash, err := bcrypt.GenerateFromPassword([]byte("old-pass-12345"), users.BcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(map[string]any{"users": []map[string]any{{
		"name": "old1", "password_hash": string(hash), "user_version": 3,
	}}})
	if err := os.WriteFile(filepath.Join(dataDir, "users.json"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	// A live pre-upgrade session for old1.
	sum := sha256.Sum256([]byte("tok-m25"))
	recs := []*session.Record{{
		IDHash: hex.EncodeToString(sum[:]), Username: "old1", UserVersion: 3,
		CSRFToken: "csrf-x", IP: testClientIP, CreatedAt: time.Now(), LastSeenAt: time.Now(),
	}}
	sdata, _ := json.Marshal(recs)
	if err := os.WriteFile(filepath.Join(dataDir, "sessions.json"), sdata, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("\nserver:\n  listen: \":0\"\nstorage:\n  root: %q\n  data_dir: %q\n", root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-m25")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	// §13.8: migrated in place — name = login, transition set, ID.
	u, ok := srv.Users().Get("old1")
	if !ok || !u.Transition || u.DisplayName != "old1" || u.ID == "" {
		t.Fatalf("migrated user = %+v", u)
	}
	// §13.10/§13.4: the pre-upgrade session is dead.
	req := httptest.NewRequest(http.MethodPost, "/api/admin/users/list", strings.NewReader(`{}`))
	req.Header.Set("Origin", "http://example.com")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-m25"})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old session after upgrade = %d, want 401", rec.Code)
	}
	// And the transition account can log in fresh from anywhere.
	rec2 := loginFrom(t, srv, "old1", "old-pass-12345", "203.0.113.7")
	if rec2.Code != http.StatusFound {
		t.Fatalf("transition login = %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestM25SealHistoryFrozenIdentity(t *testing.T) {
	srv, _ := newM25Server(t)
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	sealLayerViaHTTP(t, srv, ac, acsrf, layerRelOf)
	// Rename the sealer afterwards: history must NOT move (§13.10).
	if err := srv.Users().SetDisplayName(m25AdminLogin, "DEMO-USER-A丰"); err != nil {
		t.Fatal(err)
	}
	hist, err := srv.Seals().History(layerRelOf)
	if err != nil {
		t.Fatal(err)
	}
	var sealEv bool
	for _, ev := range hist {
		if ev.Action == "seal" {
			sealEv = true
			if ev.Name != "DEMO-USER-A" || ev.User != m25AdminLogin || ev.IP != testClientIP || ev.UserID == "" {
				t.Fatalf("seal event identity = %+v", ev)
			}
			if ev.DisplayName() != "DEMO-USER-A" {
				t.Fatalf("seal event display = %q", ev.DisplayName())
			}
		}
	}
	if !sealEv {
		t.Fatal("no seal event in history")
	}
}

func TestM25UploadRecordsUploaderMetadata(t *testing.T) {
	srv, _ := newM25Server(t)
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	target := versionRel + "/接口上传.txt"
	landed := uploadViaHTTP(t, srv, wc, wcsrf, target, []byte("虚构内容\n"))
	// §13.9 item 7: the landed file carries the uploader's frozen
	// identity in the metadata store.
	e, ok := srv.filemeta.Get(landed)
	if !ok {
		t.Fatalf("no filemeta entry for %s", landed)
	}
	if e.Display() != "DEMO-USER-B" || e.Login != m25WorkerLogin || e.IP != testClientIP || e.UserID == "" {
		t.Fatalf("filemeta entry = %+v", e)
	}
	// A file that only exists on disk (Explorer-copied) has none.
	if _, ok := srv.filemeta.Get(versionRel + "/说明.txt"); ok {
		t.Fatal("disk-only file unexpectedly has uploader metadata")
	}
}

func TestM25SelfPasswordChange(t *testing.T) {
	srv, _ := newM25Server(t)
	wc, wcsrf := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	// A second, independent session of the same account.
	wc2, wcsrf2 := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	// probe reports whether a session is still alive: a live session
	// reaches the password check (「当前密码不正确」), a dead one is
	// stopped by the guard (「未登录或会话已失效」). Both are 401.
	probe := func(cookie *http.Cookie, csrf string) string {
		rec := adminCall(t, srv, "/api/account/password",
			`{"current_password":"probe-wrong-pw","new_password":"probe-new-456"}`, cookie, csrf)
		return rec.Body.String()
	}
	// Wrong current password → 401.
	rec := adminCall(t, srv, "/api/account/password",
		`{"current_password":"nope-nope-nope","new_password":"worker-new-456"}`, wc, wcsrf)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-current password change = %d", rec.Code)
	}
	// Correct → 200. §13.4 as revised by S4 — this test
	// previously asserted the changing session DIED; the graded rule
	// is the opposite: the current session is kept, the account's
	// OTHER sessions die with the version bump.
	rec = adminCall(t, srv, "/api/account/password",
		`{"current_password":"`+m25WorkerPass+`","new_password":"worker-new-456"}`, wc, wcsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("password change = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["session_invalidated"] != false || body["current_session_kept"] != true {
		t.Fatalf("password change response = %s", rec.Body.String())
	}
	// M5 item 5 (batch): a successful self-service change
	// ROTATES the credential material — the response carries a fresh
	// session cookie and a fresh CSRF token, and the old pair dies on
	// the spot. The kept session is therefore probed with the NEW
	// credentials; the old ones must already be rejected.
	var newCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			newCookie = c
		}
	}
	newCSRF, _ := body["csrf_token"].(string)
	if newCookie == nil || newCookie.Value == wc.Value || newCSRF == "" || newCSRF == wcsrf {
		t.Fatalf("password change did not rotate credentials: cookie=%v csrf=%q", newCookie, newCSRF)
	}
	if got := probe(newCookie, newCSRF); !strings.Contains(got, "当前密码不正确") {
		t.Fatalf("current session after self password change should be ALIVE, probe: %s", got)
	}
	if got := probe(wc, wcsrf); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("old credentials after rotation should be DEAD, probe: %s", got)
	}
	if got := probe(wc2, wcsrf2); !strings.Contains(got, "未登录或会话已失效") {
		t.Fatalf("other session after self password change should be DEAD, probe: %s", got)
	}
	// The new password logs in (loginAsM25 fails the test if not).
	loginAsM25(t, srv, m25WorkerLogin, "worker-new-456")
}
