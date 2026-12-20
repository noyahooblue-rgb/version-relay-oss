package web

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRC2Field_JSNoUndefinedCVRSha256(t *testing.T) {
	checks := []struct {
		file string
		bad  *regexp.Regexp
		desc string
	}{
		{"../../web/static/app.js", regexp.MustCompile(`\bC\.closeAllMenus\b`), "app.js uses undefined C instead of VR"},
		{"../../web/src/diff/main.tsx", regexp.MustCompile(`\bVR\.getJSON\b|\bwindow\.VR\b`), "diff main.tsx uses undefined VR/window.VR instead of C/window.VRC"},
		{"../../web/static/jfrog.js", regexp.MustCompile(`\bVR\.(getJSON|api)\b|\bwindow\.VR\b`), "jfrog.js uses undefined VR/window.VR instead of C/window.VRC"},
		{"../../web/static/upload.js", regexp.MustCompile(`new\s+Sha256\(`), "upload.js uses bare Sha256 instead of window.Sha256"},
	}
	for _, tc := range checks {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		if tc.bad.Match(data) {
			t.Errorf("%s: %s", tc.file, tc.desc)
		}
	}
}

func TestRC2Field_BookmarkTrailingSlashBrowseAndLatest(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	if err := os.MkdirAll(filepath.Join(root, "demo", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	layerRel := "DEMO-PROJ/DEMO-BATCH/正式版本"
	v1Rel := layerRel + "/DEMO-G-APP_V01.1Y_B44.01"
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(v1Rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(v1Rel), "demo.jar"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Direct trailing-slash browse URLs must return 200 without empty-segment error.
	for _, p := range []string{"/browse/demo/", "/browse/demo/sub/"} {
		rec := doAuthGET(t, srv, p, nil, "")
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200; body=%s", p, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "路径段为空") {
			t.Errorf("GET %s returned empty-segment error page", p)
		}
	}

	// 2. Following /latest/demo/ must redirect to a working 200 browse page.
	lDemo := doAuthGET(t, srv, "/latest/demo/", nil, "")
	if lDemo.Code != http.StatusFound {
		t.Errorf("GET /latest/demo/ = %d, want 302; body=%s", lDemo.Code, lDemo.Body.String())
	} else {
		loc := lDemo.Header().Get("Location")
		follow := doAuthGET(t, srv, loc, nil, "")
		if follow.Code != http.StatusOK {
			t.Errorf("follow %s = %d, want 200; body=%s", loc, follow.Code, follow.Body.String())
		}
	}

	// 3. Following /p/<ver_rel> redirect (/browse/<ver_rel>/) must return 200.
	pRec := doAuthGET(t, srv, "/p/"+v1Rel, nil, "")
	if pRec.Code != http.StatusFound {
		t.Fatalf("GET /p/%s = %d, want 302", v1Rel, pRec.Code)
	}
	follow := doAuthGET(t, srv, pRec.Header().Get("Location"), nil, "")
	if follow.Code != http.StatusOK {
		t.Errorf("follow %s = %d, want 200; body=%s", pRec.Header().Get("Location"), follow.Code, follow.Body.String())
	}
}

// /settings/access must wire window.__VR_ACCESS__.csrf into VR.csrf
// so /api/admin/access/get succeeds with 200 (not 403), and toast must receive
// options objects rather than bare "ok"/"err" strings.
func TestRC2Field_SettingsAccessCSRFAndToastOptions(t *testing.T) {
	appJS, err := os.ReadFile("../../web/static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	if !strings.Contains(string(appJS), "__VR_ACCESS__") {
		t.Errorf("app.js VR.csrf does not read window.__VR_ACCESS__.csrf (causes /settings/access 403)")
	}
	badToast := regexp.MustCompile(`(?:C\.)?toast\([^)]*,\s*["'](ok|err)["']\s*\)`)
	for _, f := range []string{"../../web/src/settings-access/main.tsx", "../../web/static/pkgview.js"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if badToast.Match(b) {
			t.Errorf("%s passes bare string ok/err to toast instead of options object", f)
		}
	}

	// Live HTTP check: GET /settings/access renders __VR_ACCESS__.csrf and POST /api/admin/access/get returns 200.
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)
	pageRec := doAuthGET(t, srv, "/settings/access", ck, "")
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /settings/access = %d, want 200", pageRec.Code)
	}
	reCSRF := regexp.MustCompile(`window\.__VR_ACCESS__\s*=\s*\{\s*csrf:\s*"([^"]+)"`)
	m := reCSRF.FindStringSubmatch(pageRec.Body.String())
	if len(m) < 2 || m[1] == "" {
		t.Fatalf("/settings/access missing window.__VR_ACCESS__.csrf")
	}
	apiRec := doAuthPOST(t, srv, "/api/admin/access/get", `{}`, ck, m[1])
	if apiRec.Code != http.StatusOK {
		t.Fatalf("POST /api/admin/access/get with __VR_ACCESS__.csrf = %d, want 200; body=%s", apiRec.Code, apiRec.Body.String())
	}
}

// RED: Remove remaining time / ETA from jfrog.js;
// per-second live progress must show current file, file index (第 N/M 个), and elapsed time.
func TestRC2Field_LiveProgressNoETAPerSecondFileIndex(t *testing.T) {
	b, err := os.ReadFile("../../web/static/jfrog.js")
	if err != nil {
		t.Fatalf("read jfrog.js: %v", err)
	}
	// Run against both native LF and simulated Windows CRLF checkouts.
	for _, tc := range []struct {
		name string
		text string
	}{
		{"LF", string(b)},
		{"CRLF", strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n", "\r\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkLiveProgressNoETA(t, tc.text)
		})
	}
}

func checkLiveProgressNoETA(t *testing.T, s string) {
	t.Helper()
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if strings.Contains(s, "task.eta") || strings.Contains(s, "约剩") {
		t.Errorf("web/static/jfrog.js still references task.eta or 约剩")
	}
	if !strings.Contains(s, `fr.file_count`) || !strings.Contains(s, `"个文件"`) && !strings.Contains(s, `个文件"`) {
		t.Errorf("web/static/jfrog.js live progress missing file index (第 N/M 个文件)")
	}
	if !strings.Contains(s, `C.elapsedHTML(fr.current_file_started_at, fr.current_file_elapsed_ms)`) {
		t.Errorf("web/static/jfrog.js missing per-second elapsed ticker C.elapsedHTML")
	}
	// Specifically check liveLineHTML contains file index formatting.
	idx := strings.Index(s, "function liveLineHTML(")
	if idx < 0 {
		t.Fatalf("liveLineHTML not found in jfrog.js")
	}
	end := strings.Index(s[idx:], "\n  }\n")
	if end < 0 {
		t.Fatalf("liveLineHTML end not found")
	}
	fn := s[idx : idx+end]
	if !strings.Contains(fn, "fr.file_count") {
		t.Errorf("liveLineHTML does not render file index using fr.file_count:\n%s", fn)
	}
}

// RED: Home page LatestChains TopFiles links must NOT emit /dl//<file>
// (double-slash empty segment) and every /dl/... link on /browse/ must return 200 OK.
func TestRC2Field_HomeLatestChainTopFileDownloadLinksNoEmptySegment(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	verRel := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01"
	verDir := filepath.Join(root, filepath.FromSlash(verRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "demo.jar"), []byte("demo-jar-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	// rc5 §6.1: a folder copied in by hand is indexed by the reconcile.
	srv.reconcileSearch()

	rec := doAuthGET(t, srv, "/browse/", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /browse/ = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, `href="/dl//`) {
		t.Errorf("GET /browse/ rendered double-slash download link /dl//: found in LatestChains HTML")
	}

	reDL := regexp.MustCompile(`href="(/dl/[^"]+)"`)
	matches := reDL.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		t.Fatalf("GET /browse/ rendered zero /dl/ links in LatestChains")
	}
	var foundJar bool
	for _, m := range matches {
		href := m[1]
		if strings.HasSuffix(href, "/demo.jar") {
			foundJar = true
		}
		dlRec := doAuthGET(t, srv, href, nil, "")
		if dlRec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", href, dlRec.Code)
		}
	}
	if !foundJar {
		t.Errorf("expected a /dl/.../demo.jar link on /browse/, got %v", matches)
	}
}
