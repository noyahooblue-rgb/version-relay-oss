package web

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

func TestRC6B6_ShareArea_PublicBrowseDownload_RoleUploadDelete_QuotaAudit(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Storage.Root = filepath.Join(dir, "storage")
	cfg.Storage.DataDir = filepath.Join(dir, "data")
	cfg.Storage.TmpDir = filepath.Join(dir, "tmp")
	cfg.Share.Root = filepath.Join(dir, "share")
	cfg.Share.QuotaGB = 0.0001 // ~100 KB for quota test
	cfg.Download.MaxStreams = 8
	cfg.Session.TTLHours = 12
	cfg.Session.IdleTimeoutHours = 2
	cfg.Login.MaxFailures = 5
	cfg.Login.LockMinutes = 15
	cfg.Login.PasswordMinLength = 6
	cfg.Upload.ChunkSizeMB = 4
	cfg.Upload.SessionExpireHours = 24
	if err := os.MkdirAll(cfg.Storage.Root, 0o755); err != nil {
		t.Fatal(err)
	}

	srv, err := New(cfg, "test-rc6-b6")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Create 1 admin + 1 normal version admin (default role)
	if err := srv.users.Add("demo-admin", "Pass1234!", 6); err != nil {
		t.Fatal(err)
	}
	if err := srv.users.SetRole("demo-admin", users.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := srv.users.Add("demo-user", "Pass1234!", 6); err != nil {
		t.Fatal(err)
	}
	_, _ = srv.users.AddIP("demo-admin", users.IPBinding{Value: "127.0.0.1"})
	_, _ = srv.users.AddIP("demo-user", users.IPBinding{Value: "127.0.0.1"})
	// Allow loopback login in test by enabling transition flag on test accounts.
	uPath := filepath.Join(cfg.Storage.DataDir, "users.json")
	if ub, err := os.ReadFile(uPath); err == nil {
		ub = bytes.ReplaceAll(ub, []byte(`"role":`), []byte(`"transition":true,"role":`))
		_ = os.WriteFile(uPath, ub, 0o600)
	}
	srv.users, _ = users.Open(uPath)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Anonymous GET /share & /api/share/list -> 200
	resp, err := http.Get(ts.URL + "/share")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "共享区") {
		t.Fatalf("GET /share = %d, body missing 共享区", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/share/list")
	if err != nil {
		t.Fatal(err)
	}
	var listRes struct {
		CanManage  bool  `json:"can_manage"`
		QuotaBytes int64 `json:"quota_bytes"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&listRes)
	resp.Body.Close()
	if resp.StatusCode != 200 || listRes.CanManage || listRes.QuotaBytes <= 0 {
		t.Fatalf("anon /api/share/list = %d %+v", resp.StatusCode, listRes)
	}

	// 2. Anonymous POST /api/share/upload & /api/share/delete -> 401
	rUnauth, _ := http.Post(ts.URL+"/api/share/delete", "application/json", strings.NewReader(`{"path":"a.txt"}`))
	if rUnauth.StatusCode != 401 {
		t.Fatalf("anon delete = %d, want 401", rUnauth.StatusCode)
	}
	rUnauth.Body.Close()

	// Helper: login
	login := func(u, p string) (*http.Client, string) {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		form := "username=" + u + "&password=" + p
		req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", ts.URL)
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 302 && r.StatusCode != 303 && r.StatusCode != 200 {
			t.Fatalf("login %s failed: %d", u, r.StatusCode)
		}
		// Fetch /share to extract CSRF token
		r2, err := c.Get(ts.URL + "/share")
		if err != nil {
			t.Fatal(err)
		}
		b2, _ := io.ReadAll(r2.Body)
		r2.Body.Close()
		s := string(b2)
		idx := strings.Index(s, `data-csrf="`)
		if idx < 0 {
			t.Fatalf("no data-csrf in /share page")
		}
		rest := s[idx+len(`data-csrf="`):]
		csrf := rest[:strings.IndexByte(rest, '"')]
		return c, csrf
	}

	userClient, userCSRF := login("demo-user", "Pass1234!")
	adminClient, adminCSRF := login("demo-admin", "Pass1234!")

	// 3. RoleUser uploads a small file -> 200
	uploadFile := func(c *http.Client, csrf, dirPath, fname string, content []byte) *http.Response {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("path", dirPath)
		fw, _ := mw.CreateFormFile("file", fname)
		_, _ = fw.Write(content)
		_ = mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Origin", ts.URL)
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	rUp := uploadFile(userClient, userCSRF, "tools-doc", "demo-guide.txt", []byte("hello share area"))
	rUp.Body.Close()
	if rUp.StatusCode != 200 {
		t.Fatalf("user upload = %d, want 200", rUp.StatusCode)
	}

	// 4. Anonymous downloads uploaded file -> 200 with exact content
	rDl, err := http.Get(ts.URL + "/share-raw/tools-doc/demo-guide.txt")
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(rDl.Body)
	rDl.Body.Close()
	if rDl.StatusCode != 200 || string(dlBytes) != "hello share area" {
		t.Fatalf("anon download = %d %q", rDl.StatusCode, string(dlBytes))
	}

	// 5. Quota enforcement: uploading 200 KB (> ~100 KB quota) -> 413
	big := bytes.Repeat([]byte("A"), 200*1024)
	rBig := uploadFile(userClient, userCSRF, "", "too-big.bin", big)
	rBig.Body.Close()
	if rBig.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-quota upload = %d, want 413", rBig.StatusCode)
	}

	// 6. Quota change: RoleUser gets 403, RoleAdmin gets 200
	postJSON := func(c *http.Client, csrf, url, body string) *http.Response {
		req, _ := http.NewRequest("POST", url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Origin", ts.URL)
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	rQUser := postJSON(userClient, userCSRF, ts.URL+"/api/share/quota", `{"quota_gb":5}`)
	rQUser.Body.Close()
	if rQUser.StatusCode != 403 {
		t.Fatalf("non-admin quota change = %d, want 403", rQUser.StatusCode)
	}
	rQAdm := postJSON(adminClient, adminCSRF, ts.URL+"/api/share/quota", `{"quota_gb":5}`)
	rQAdm.Body.Close()
	if rQAdm.StatusCode != 200 {
		t.Fatalf("admin quota change = %d, want 200", rQAdm.StatusCode)
	}

	// 7. Path traversal rejected -> 400
	rTrav := postJSON(userClient, userCSRF, ts.URL+"/api/share/delete", `{"path":"../storage/escape"}`)
	rTrav.Body.Close()
	if rTrav.StatusCode != 400 {
		t.Fatalf("traversal delete = %d, want 400", rTrav.StatusCode)
	}

	// 8. RoleUser deletes uploaded file -> 200, file gone
	rDel := postJSON(userClient, userCSRF, ts.URL+"/api/share/delete", `{"path":"tools-doc/demo-guide.txt"}`)
	rDel.Body.Close()
	if rDel.StatusCode != 200 {
		t.Fatalf("user delete = %d, want 200", rDel.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(cfg.Share.Root, "tools-doc", "demo-guide.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted share file still exists")
	}

	// 9. Audit log contains 共享区上传 and 共享区删除
	logsDir := filepath.Join(cfg.Storage.DataDir, "logs")
	entries, _ := os.ReadDir(logsDir)
	var allLogs strings.Builder
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "audit-") {
			b, _ := os.ReadFile(filepath.Join(logsDir, e.Name()))
			allLogs.Write(b)
		}
	}
	logText := allLogs.String()
	if !strings.Contains(logText, "共享区上传") || !strings.Contains(logText, "共享区删除") {
		t.Fatalf("audit logs missing 共享区上传 / 共享区删除: %s", logText)
	}
}
