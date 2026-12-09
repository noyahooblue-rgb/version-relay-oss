package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"version-relay/internal/config"
)

var (
	reAssertWinDrive = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])[A-Za-z]:[\\/]`)
	reAssertUNC      = regexp.MustCompile(`\\\\[^\\\s]+\\[^\\\s]+`)
)

// assertNoServerAbsPath asserts G2 / N9-02: a public HTTP response body
// contains no Windows drive-letter path, no UNC path, and none of the
// configured storage.root / storage.data_dir / storage.tmp_dir prefixes.
func assertNoServerAbsPath(t *testing.T, label, body string, roots ...string) {
	t.Helper()
	if m := reAssertWinDrive.FindString(body); m != "" {
		t.Errorf("%s: response leaked Windows drive path %q in body:\n%s", label, m, body)
	}
	if m := reAssertUNC.FindString(body); m != "" {
		t.Errorf("%s: response leaked UNC path %q in body:\n%s", label, m, body)
	}
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		for _, form := range []string{
			filepath.Clean(r),
			filepath.ToSlash(filepath.Clean(r)),
			strings.ReplaceAll(filepath.Clean(r), "/", `\`),
		} {
			if form == "" || form == "." || form == "/" {
				continue
			}
			if strings.Contains(body, form) {
				t.Errorf("%s: response leaked configured directory prefix %q in body:\n%s", label, form, body)
			}
			// Also check JSON-escaped backslash form.
			if esc := strings.ReplaceAll(form, `\`, `\\`); esc != form && strings.Contains(body, esc) {
				t.Errorf("%s: response leaked JSON-escaped directory prefix %q in body:\n%s", label, esc, body)
			}
		}
	}
}

func TestN9_02_PathSanitizerUnit(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.Root = `C:\vr-install\storage`
	cfg.Storage.DataDir = `C:\vr-install\data`
	cfg.Storage.TmpDir = `C:\vr-install\data\tmp`
	cfg.JFrog.CLIPath = `D:\tools\jfrog\jfrog.exe`

	ps := newPathSanitizer(cfg)
	cases := []struct {
		name      string
		in        string
		wantSub   string
		forbidSub []string
	}{
		{
			name:      "data_dir sidecar read error",
			in:        `远端查询失败，无法判定：读取封版附属数据失败: read C:\vr-install\data\seals\abcdef.checks.json: is a directory`,
			wantSub:   `seals/abcdef.checks.json`,
			forbidSub: []string{`C:\`, `vr-install`, `C:/`},
		},
		{
			name:      "storage_root relative preserved",
			in:        `打开失败: open C:\vr-install\storage\DEMO-G-APP_V01.1Y_B44.10\demo-core.jar: access is denied`,
			wantSub:   `DEMO-G-APP_V01.1Y_B44.10/demo-core.jar`,
			forbidSub: []string{`C:\`, `vr-install`},
		},
		{
			name:      "unc path scrubbed",
			in:        `open \\fileserver\share\vr\secret.json: network path not found`,
			wantSub:   `secret.json`,
			forbidSub: []string{`\\fileserver`, `share`},
		},
		{
			name:      "arbitrary drive path with spaces scrubbed",
			in:        `open E:\Program Files\Other App\config.yaml: permission denied`,
			wantSub:   `config.yaml`,
			forbidSub: []string{`E:\`, `Program Files`},
		},
		{
			name:      "unix os path scrubbed but web route preserved",
			in:        `POST /api/jfrog/plan failed: open /var/lib/vr/seals/x.json: permission denied`,
			wantSub:   `/api/jfrog/plan`,
			forbidSub: []string{`/var/lib/vr`},
		},
		{
			name:    "http url preserved",
			in:      `连接 http://127.0.0.1:18099/api/health 正常`,
			wantSub: `http://127.0.0.1:18099/api/health`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ps.Sanitize(tc.in)
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Errorf("Sanitize(%q) = %q, want substring %q", tc.in, got, tc.wantSub)
			}
			for _, f := range tc.forbidSub {
				if strings.Contains(got, f) {
					t.Errorf("Sanitize(%q) = %q, still contains forbidden %q", tc.in, got, f)
				}
			}
			assertNoServerAbsPath(t, tc.name, got, cfg.Storage.Root, cfg.Storage.DataDir, cfg.Storage.TmpDir)
		})
	}

	// SanitizeJSON must unescape JSON backslashes, scrub paths, and keep valid JSON.
	raw, err := json.Marshal(map[string]any{
		"code":  "internal_error",
		"error": `读取封版附属数据失败: open C:\vr-install\data\seals\abc.checks.json: access denied`,
		"unc":   `\\srv\share\file.bin`,
		"ok":    true,
		"count": 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	cleaned := ps.SanitizeJSON(raw)
	assertNoServerAbsPath(t, "SanitizeJSON", string(cleaned), cfg.Storage.Root, cfg.Storage.DataDir, cfg.Storage.TmpDir)
	var decoded map[string]any
	if err := json.Unmarshal(cleaned, &decoded); err != nil {
		t.Fatalf("SanitizeJSON produced invalid JSON: %v\n%s", err, cleaned)
	}
	if decoded["count"] != float64(3) || decoded["ok"] != true {
		t.Errorf("SanitizeJSON altered non-string fields: %+v", decoded)
	}
}

// TestN9_02_NoDirectHTTPErrorInWeb enforces the unified error exit:
// production files in internal/web must call writePlainError (or
// writeCodedError / writeJSONError), never http.Error directly.
func TestN9_02_NoDirectHTTPErrorInWeb(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "sanitize.go" {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "http.Error(") {
			t.Errorf("%s calls http.Error directly; use writePlainError to enforce G2/N9-02", name)
		}
	}
}

// TestN9_02_PublicResponsesNeverLeakServerPaths covers N9-02 acceptance
// criteria 1 (not found, permission/unreadable, disk full/quota, hash
// mismatch, corrupt archive/metadata, bad API params) and 2
// (Minor ① exact reproduction: sidecar read failure surfaced in /api/jfrog/plan).
func TestN9_02_PublicResponsesNeverLeakServerPaths(t *testing.T) {
	srv, root, dataDir := newM4Server(t)
	tmpDir := srv.cfg.Storage.TmpDir
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	roots := []string{root, dataDir, tmpDir}

	// 1. Not found across page, download, zip, manifest, hash, JSON API.
	for _, u := range []string{
		"/browse/DEMO-MISSING/B44/正式版本",
		"/dl/DEMO-MISSING/B44/正式版本/demo-app.jar",
		"/zip/DEMO-MISSING/B44/正式版本",
		"/api/manifest?path=DEMO-MISSING/B44/正式版本",
		"/api/hash?path=DEMO-MISSING/B44/正式版本/demo-app.jar",
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		assertNoServerAbsPath(t, "not-found "+u, rec.Body.String(), roots...)
	}

	// 2. Bad API parameters (malformed JSON, traversal, Windows drive path, UNC path).
	badPayloads := []struct {
		endpoint string
		body     string
	}{
		{"/api/mkdir", `{not-json`},
		{"/api/mkdir", `{"path":"../escape"}`},
		{"/api/mkdir", `{"path":"C:\\Windows\\System32\\evil"}`},
		{"/api/mkdir", `{"path":"\\\\server\\share\\evil"}`},
		{"/api/seal", `{"path":"C:/Windows/win.ini"}`},
		{"/api/jfrog/plan", `{"path":"DEMO-MISSING/B44/正式版本"}`},
		{"/api/admin/audit/list", `{"from":"not-a-time"}`},
	}
	for _, bp := range badPayloads {
		rec := authedReq(t, srv, bp.endpoint, strings.NewReader(bp.body), cookie, writeHeaders(cookie, csrf))
		assertNoServerAbsPath(t, "bad-param "+bp.endpoint, rec.Body.String(), roots...)
	}

	// 3. Disk full / quota exceeded (huge upload init).
	hugeBody := fmt.Sprintf(`{"target":"%s/DEMO-G-APP_V01.1Y_B44.10/demo-huge.bin","size":%d,"sha256":"%s"}`,
		layerRelOf, int64(1)<<60, strings.Repeat("0", 64))
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(hugeBody), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusInsufficientStorage && rec.Code != http.StatusConflict {
		t.Logf("huge upload init status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoServerAbsPath(t, "disk-full upload/init", rec.Body.String(), roots...)

	// 4. Hash mismatch on upload complete.
	payload := []byte("fictional-demo-payload")
	wrongSHA := strings.Repeat("a", 64)
	initBody := fmt.Sprintf(`{"target":"%s/DEMO-G-APP_V01.1Y_B44.10/demo-mismatch.txt","size":%d,"sha256":%q}`,
		layerRelOf, len(payload), wrongSHA)
	// Ensure target parent directory exists.
	_ = authedReq(t, srv, "/api/mkdir", strings.NewReader(
		fmt.Sprintf(`{"path":"%s/DEMO-G-APP_V01.1Y_B44.10"}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	initRec := authedReq(t, srv, "/api/upload/init", strings.NewReader(initBody), cookie, writeHeaders(cookie, csrf))
	assertNoServerAbsPath(t, "hash-mismatch init", initRec.Body.String(), roots...)
	if initRec.Code == http.StatusOK {
		m := decodeJSON(t, initRec)
		uid, _ := m["upload_id"].(string)
		chunkRec := authedReq(t, srv, "/api/upload/chunk?id="+uid+"&index=0", bytes.NewReader(payload), cookie, writeHeaders(cookie, csrf))
		assertNoServerAbsPath(t, "hash-mismatch chunk", chunkRec.Body.String(), roots...)

		compRec := authedReq(t, srv, "/api/upload/complete",
			strings.NewReader(fmt.Sprintf(`{"upload_id":%q}`, uid)), cookie, writeHeaders(cookie, csrf))
		if compRec.Code != http.StatusUnprocessableEntity {
			t.Errorf("hash mismatch complete = %d, want 422: %s", compRec.Code, compRec.Body.String())
		}
		assertNoServerAbsPath(t, "hash-mismatch complete", compRec.Body.String(), roots...)
	}

	// 5. Minor ① exact reproduction + permission/unreadable error:
	// Seal the layer, then replace its sidecar file (<data_dir>/seals/<sha256>.checks.json)
	// with a directory so os.ReadFile fails with *os.PathError carrying the full data_dir path.
	seedLayerSeal(t, srv, layerRelOf)
	layerSum := sha256.Sum256([]byte(layerRelOf))
	sidecarPath := filepath.Join(dataDir, "seals", hex.EncodeToString(layerSum[:])+".checks.json")
	if err := os.Remove(sidecarPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(sidecarPath, 0o755); err != nil {
		t.Fatal(err)
	}
	planRec := authedReq(t, srv, "/api/jfrog/plan",
		strings.NewReader(fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if planRec.Code != http.StatusOK {
		t.Fatalf("plan with unreadable sidecar = %d: %s", planRec.Code, planRec.Body.String())
	}
	planBody := planRec.Body.String()
	if !strings.Contains(planBody, "远端查询失败") {
		t.Errorf("expected precheck failure note in plan body, got: %s", planBody)
	}
	assertNoServerAbsPath(t, "Minor1 sidecar-unreadable /api/jfrog/plan", planBody, roots...)

	// 6. Corrupt sidecar JSON + corrupt settings file (compressed/metadata corruption).
	if err := os.Remove(sidecarPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecarPath, []byte("{corrupt-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptPlanRec := authedReq(t, srv, "/api/jfrog/plan",
		strings.NewReader(fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	assertNoServerAbsPath(t, "corrupt-sidecar /api/jfrog/plan", corruptPlanRec.Body.String(), roots...)

	// Corrupt jfrog-targets.json so /settings/jfrog returns 500 plain-text error.
	targetsPath := filepath.Join(dataDir, "jfrog-targets.json")
	if err := os.WriteFile(targetsPath, []byte("{bad-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	settingsRec := doReq(t, srv, http.MethodGet, "/settings/jfrog", nil, map[string]string{"Cookie": cookie.String()})
	assertNoServerAbsPath(t, "corrupt-targets /settings/jfrog", settingsRec.Body.String(), roots...)
}
