package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

func newShareTestServer(t *testing.T) (*Server, *config.Config, func()) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Storage.Root = filepath.Join(dir, "storage")
	cfg.Storage.DataDir = filepath.Join(dir, "data")
	cfg.Storage.TmpDir = filepath.Join(dir, "tmp")
	cfg.Share.Root = filepath.Join(dir, "share")
	cfg.Share.QuotaGB = 1
	cfg.Seal.ManifestFileName = "MANIFEST.sha256"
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
	srv, err := New(cfg, "test-rc6-sec")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.users.Add("admin", "AdminPass123!", 6); err != nil {
		t.Fatal(err)
	}
	if err := srv.users.SetRole("admin", users.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	_, _ = srv.users.AddIP("admin", users.IPBinding{Value: "127.0.0.1"})
	uPath := filepath.Join(cfg.Storage.DataDir, "users.json")
	if ub, err := os.ReadFile(uPath); err == nil {
		ub = bytes.ReplaceAll(ub, []byte(`"role":`), []byte(`"transition":true,"role":`))
		_ = os.WriteFile(uPath, ub, 0o600)
	}
	srv.users, _ = users.Open(uPath)
	return srv, cfg, func() { srv.Close() }
}

func loginTestUser(t *testing.T, baseURL, user, pass string) (*http.Client, string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar}
	form := url.Values{"username": {user}, "password": {pass}}
	req, _ := http.NewRequest("POST", baseURL+"/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", baseURL)
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	rPage, err := cl.Get(baseURL + "/share")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rPage.Body)
	rPage.Body.Close()
	const needle = `data-csrf="`
	idx := strings.Index(string(b), needle)
	if idx < 0 {
		t.Fatalf("missing data-csrf in /share")
	}
	rest := string(b)[idx+len(needle):]
	end := strings.IndexByte(rest, '"')
	return cl, rest[:end]
}

// TestRC6B6_SharePathTraversalMatrix covers P1-2: Windows path traversal,
// trailing space/dot segments, reserved device names, ADS, UNC, and (on
// Windows) real directory junctions pointing outside shareRoot across all 4
// endpoints (list, download, upload, delete).
func TestRC6B6_SharePathTraversalMatrix(t *testing.T) {
	srv, cfg, cleanup := newShareTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminClient, adminCSRF := loginTestUser(t, ts.URL, "admin", "AdminPass123!")

	// Seed a real outside secret file and (on Windows) a junction inside shareRoot pointing to it.
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("TOP-SECRET-OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	hasJunction := false
	if runtime.GOOS == "windows" {
		juncPath := filepath.Join(cfg.Share.Root, "ext-junc")
		cmd := exec.Command("cmd.exe", "/c", "mklink", "/J", juncPath, outsideDir)
		if out, err := cmd.CombinedOutput(); err == nil {
			hasJunction = true
		} else {
			t.Fatalf("failed to create Windows junction for test: %v (%s)", err, string(out))
		}
	}

	uploadShare := func(dirPath, fileName string, body []byte) int {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("path", dirPath)
		fw, _ := mw.CreateFormFile("file", fileName)
		_, _ = fw.Write(body)
		_ = mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	deleteShare := func(p string) int {
		raw, _ := json.Marshal(map[string]string{"path": p})
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/delete", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	badPaths := []struct {
		name string
		path string
		// rawDownloadPath overrides URL-escaped download path when testing raw %2e%2e
		rawDownloadPath string
	}{
		{"backslash-dotdot", `..\x`, ""},
		{"percent-dotdot", `%2e%2e/`, `%2e%2e/secret.txt`},
		{"drive-letter", `C:x`, ""},
		{"unc-share", `\\host\share`, ""},
		{"ntfs-ads", `a.txt::$DATA`, ""},
		{"trailing-space-dotdot", `.. /x`, ""},
		{"trailing-dot-space", `x. `, ""},
		{"reserved-CON", `CON`, ""},
		{"reserved-nul-ext", `nul.txt`, ""},
	}
	if hasJunction {
		badPaths = append(badPaths,
			struct {
				name            string
				path            string
				rawDownloadPath string
			}{"windows-junction-dir", "ext-junc", "ext-junc/secret.txt"},
		)
	}

	for _, tc := range badPaths {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Anonymous list -> must reject (400)
			listURL := ts.URL + "/api/share/list?path=" + url.QueryEscape(tc.path)
			if tc.name == "percent-dotdot" {
				listURL = ts.URL + "/api/share/list?path=%2e%2e/"
			}
			rList, err := http.Get(listURL)
			if err != nil {
				t.Fatal(err)
			}
			bodyList, _ := io.ReadAll(rList.Body)
			rList.Body.Close()
			if rList.StatusCode != http.StatusBadRequest {
				t.Errorf("list(%q) = %d (%s), want 400", tc.path, rList.StatusCode, string(bodyList))
			}

			// 2. Anonymous download -> must reject (400 or 404/301 from mux clean, never 200!)
			dlTarget := tc.rawDownloadPath
			if dlTarget == "" {
				dlTarget = url.PathEscape(tc.path)
			}
			noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			rDl, err := noRedirect.Get(ts.URL + "/share-raw/" + dlTarget)
			if err != nil {
				t.Fatal(err)
			}
			dlBody, _ := io.ReadAll(rDl.Body)
			rDl.Body.Close()
			if rDl.StatusCode == http.StatusOK || strings.Contains(string(dlBody), "TOP-SECRET-OUTSIDE") {
				t.Errorf("download(%q) leaked or returned 200: status=%d body=%q", tc.path, rDl.StatusCode, string(dlBody))
			}

			// 3. Upload -> must reject (400)
			if code := uploadShare(tc.path, "demo.txt", []byte("hi")); code != http.StatusBadRequest {
				t.Errorf("upload(dir=%q) = %d, want 400", tc.path, code)
			}
			if !strings.ContainsAny(tc.path, `/\`) && tc.name != "windows-junction-dir" {
				if code := uploadShare("", tc.path, []byte("hi")); code != http.StatusBadRequest {
					t.Errorf("upload(file=%q) = %d, want 400", tc.path, code)
				}
			}

			// 4. Delete -> must reject (400)
			if code := deleteShare(tc.path); code != http.StatusBadRequest {
				t.Errorf("delete(%q) = %d, want 400", tc.path, code)
			}
		})
	}

	// Verify outside secret file is completely untouched after all attempts.
	if b, err := os.ReadFile(filepath.Join(outsideDir, "secret.txt")); err != nil || string(b) != "TOP-SECRET-OUTSIDE" {
		t.Fatalf("outside secret was modified or removed: err=%v body=%q", err, string(b))
	}
}

// TestRC6B6_ShareConcurrentUploadQuotaAndCache verifies P2-1 (concurrent uploads
// serialized by shareWriteMu cannot bypass quota) and P2-2 (cached usage stays accurate).
func TestRC6B6_ShareConcurrentUploadQuotaAndCache(t *testing.T) {
	srv, _, cleanup := newShareTestServer(t)
	defer cleanup()
	// Set tight quota = 4096 bytes.
	if err := srv.setShareQuota(4096); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminClient, adminCSRF := loginTestUser(t, ts.URL, "admin", "AdminPass123!")

	payload := bytes.Repeat([]byte("A"), 2500) // 2500B each -> only 1 of 4 concurrent uploads may fit in 4096B!
	var wg sync.WaitGroup
	var mu sync.Mutex
	okCount := 0
	tooLargeCount := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("path", "")
			fw, _ := mw.CreateFormFile("file", fmt.Sprintf("f%d.bin", idx))
			_, _ = fw.Write(payload)
			_ = mw.Close()
			req, _ := http.NewRequest("POST", ts.URL+"/api/share/upload", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.Header.Set("X-CSRF-Token", adminCSRF)
			req.Header.Set("Origin", ts.URL)
			resp, err := adminClient.Do(req)
			if err != nil {
				t.Errorf("upload %d err: %v", idx, err)
				return
			}
			resp.Body.Close()
			mu.Lock()
			if resp.StatusCode == http.StatusOK {
				okCount++
			} else if resp.StatusCode == http.StatusRequestEntityTooLarge {
				tooLargeCount++
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if okCount != 1 || tooLargeCount != 3 {
		t.Fatalf("concurrent quota race: ok=%d tooLarge=%d, want ok=1 tooLarge=3", okCount, tooLargeCount)
	}
	if got := srv.shareUsedBytes(); got != 2500 {
		t.Fatalf("cached shareUsedBytes() = %d, want 2500", got)
	}
}
