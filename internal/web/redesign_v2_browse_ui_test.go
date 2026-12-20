package web

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 版本库浏览 (/browse/ levels 0-2 & version folder level 4+)
// migrates browse.js to TS (/static/dist/browse.js) and brings browse.html +
// browse.css + version.css onto docs/design-system.md (single workspace surface,
// .field filter & inline new-folder creation, token-only CSS with zero hardcoded
// hex colors, no empty-cell dashes, no nested cards, 401 auth recovery).
// Fails on the pre-redesign browse page, passes after the visual pass.
func TestRedesignV2BrowseUI(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// Seed a project -> batch -> 正式版本 -> version folder with a file + subfolder.
	verDir := filepath.Join(root, "DEMO-PROJ", "DEMO-B01", "正式版本", "DEMO-APP_V1.0")
	subDir := filepath.Join(verDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "app.zip"), []byte("zipdata"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	// 1. Depth 0 (存储根): uses dist/browse.js, single workspace .br-main, .field filter, no retired browse.js.
	rec := doAuthGET(t, srv, "/browse/", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /browse/ = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<script src="/static/dist/browse.js"></script>`,
		`class="card br-main"`,
		`br-filter-field`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("GET /browse/ lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/browse.js"`) {
		t.Fatal("GET /browse/ still loads retired /static/browse.js")
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("GET /browse/ <main> still contains inline style attributes")
		}
	}

	// 2. Depth 3 anonymous publish page keeps app.js-only contract (no dist/browse.js).
	anonLayer := doAuthGET(t, srv, "/browse/DEMO-PROJ/DEMO-B01/%E6%AD%A3%E5%BC%8F%E7%89%88%E6%9C%AC/", nil, "")
	if anonLayer.Code != http.StatusOK {
		t.Fatalf("anon layer GET = %d", anonLayer.Code)
	}
	if strings.Contains(anonLayer.Body.String(), `/static/dist/browse.js`) || strings.Contains(anonLayer.Body.String(), `/static/browse.js`) {
		t.Fatal("anonymous depth-3 publish page must not load browse script")
	}

	// 3. Depth 4 version folder: dist/browse.js, clean table without inline style="text-align:right".
	verRec := doAuthGET(t, srv, "/browse/DEMO-PROJ/DEMO-B01/%E6%AD%A3%E5%BC%8F%E7%89%88%E6%9C%AC/DEMO-APP_V1.0/", ck, "")
	if verRec.Code != http.StatusOK {
		t.Fatalf("GET version dir = %d", verRec.Code)
	}
	verPage := verRec.Body.String()
	if !strings.Contains(verPage, `<script src="/static/dist/browse.js"></script>`) {
		t.Fatal("version folder page lacks /static/dist/browse.js")
	}
	if strings.Contains(verPage, `style="text-align:right"`) {
		t.Fatal("version folder table header still uses inline style=\"text-align:right\"")
	}

	// 4. browse.css & version.css: token-only (zero hardcoded hex colors), responsive <=520px.
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	for _, cssPath := range []string{"/static/browse.css", "/static/version.css"} {
		r := doAuthGET(t, srv, cssPath, ck, "")
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", cssPath, r.Code)
		}
		if m := hexRe.FindString(r.Body.String()); m != "" {
			t.Fatalf("%s must use tokens.css vars only, found hardcoded color %q", cssPath, m)
		}
	}
	bcss := doAuthGET(t, srv, "/static/browse.css", ck, "").Body.String()
	for _, want := range []string{`.br-main`, `.br-head`, `.br-newdir`, `@media (max-width: 520px)`} {
		if !strings.Contains(bcss, want) {
			t.Fatalf("browse.css lacks %q", want)
		}
	}

	// 5. Compiled bundle under 50KB with inline new-folder and 401 auth recovery.
	jsRec := doAuthGET(t, srv, "/static/dist/browse.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/browse.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 50*1024 {
		t.Fatalf("browse.js bundle too large: %d bytes (limit 50KB)", len(js))
	}
	for _, want := range []string{`br-newdir`, `/login?next=`, `/api/mkdir`, `/api/space/status`} {
		if !strings.Contains(js, want) {
			t.Fatalf("browse.js bundle lacks %q", want)
		}
	}
}
