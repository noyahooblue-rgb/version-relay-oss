package web

// 0.8.4 batch, server items:
//   - Item 3: the anonymous publish page's card preview reads
//     the server's preview_files, embedded in the page as
//     data-preview-files — the front end no longer calls
//     /api/list once per card. A folder without files carries
//     no attribute: no preview, no error.
//   - Item 4's wire pin lives in stage1c + the jfrog package
//     tests (folder_status rows carry status_key/status_text
//     only); the static half is pinned here: app.js's preview
//     block must not fetch /api/list.

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV084AnonLayerPageEmbedsPreviewFiles(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	verAbs := filepath.Join(root, filepath.FromSlash(versionRel))
	write := func(rel string, size int) {
		t.Helper()
		abs := filepath.Join(verAbs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(strings.Repeat("x", size)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("big.zip", 3000)
	write("sub/deep.dat", 2500) // nested: the server preview is recursive
	write("mid.bin", 2000)
	write("small.txt", 100) // 4th largest: must be cut

	emptyAbs := filepath.Join(root, filepath.FromSlash(layerRelOf), "V0.0.0-empty")
	if err := os.MkdirAll(emptyAbs, 0o755); err != nil {
		t.Fatal(err)
	}

	rec := doReq(t, srv, http.MethodGet, "/browse/"+escaped(layerRelOf), nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("anon layer page = %d: %s", rec.Code, rec.Body.String()[:200])
	}
	body := rec.Body.String()

	if strings.Contains(body, "data-preview-of") {
		t.Fatalf("page still carries the dropped data-preview-of attribute")
	}
	// Exactly one card carries preview data: the demo folder.
	// The empty sibling's card must have no attribute at all
	// (missing field → no preview, no error).
	if n := strings.Count(body, "data-preview-files="); n != 1 {
		t.Fatalf("data-preview-files attributes = %d, want 1; body: %s", n, body)
	}
	start := strings.Index(body, "data-preview-files=\"") + len("data-preview-files=\"")
	seg := body[start:]
	seg = seg[:strings.Index(seg, "\"")]
	// Largest first, recursive (the nested file the old
	// top-level /api/list read could never see), cut at 3.
	iBig := strings.Index(seg, "big.zip")
	iDeep := strings.Index(seg, "sub/deep.dat")
	iMid := strings.Index(seg, "mid.bin")
	if iBig < 0 || iDeep < 0 || iMid < 0 {
		t.Fatalf("preview segment lacks an expected file: %s", seg)
	}
	if !(iBig < iDeep && iDeep < iMid) {
		t.Fatalf("preview order is not size-descending: %s", seg)
	}
	if strings.Contains(seg, "small.txt") {
		t.Fatalf("preview segment carries the cut 4th file: %s", seg)
	}
	for _, size := range []string{"3000", "2500", "2000"} {
		if !strings.Contains(seg, size) {
			t.Errorf("preview segment lacks size %s: %s", size, seg)
		}
	}
}

// The static half of item 3, in the static-gate style: the
// preview block of app.js renders the embedded attribute and
// never fetches /api/list; the template emits the new
// attribute and not the old one.
func TestV084PreviewStaticPin(t *testing.T) {
	staticDir, templateDir := webAssetDirs(t)
	appJS, err := os.ReadFile(filepath.Join(staticDir, "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(appJS)
	start := strings.Index(body, "version-folder card file preview")
	end := strings.Index(body, "self-service password change")
	if start < 0 || end < 0 || end < start {
		t.Fatalf("cannot locate the preview block in app.js")
	}
	block := body[start:end]
	// Comment lines may quote the old shape when documenting
	// the rule (the static-gate convention); only code counts.
	for _, ln := range strings.Split(block, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "//") {
			continue
		}
		if strings.Contains(ln, "/api/list") {
			t.Errorf("app.js preview block still calls /api/list: %s", ln)
		}
		if strings.Contains(ln, "data-preview-of") {
			t.Errorf("app.js preview block still reads data-preview-of: %s", ln)
		}
	}
	if !strings.Contains(block, "data-preview-files") {
		t.Errorf("app.js preview block does not read data-preview-files")
	}

	tmpl, err := os.ReadFile(filepath.Join(templateDir, "browse.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(tmpl), "data-preview-of") {
		t.Errorf("browse.html still emits data-preview-of")
	}
	if !strings.Contains(string(tmpl), "data-preview-files") {
		t.Errorf("browse.html does not emit data-preview-files")
	}
}
