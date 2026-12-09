package web

// 0.8.3 batch 3 follow-ups (backend, after the
// frontend landed):
//   - #5 closure: humanSize now renders with the frontend
//     VR.fmtSize caliber (GB/MB/KB labels, 1024 scaling), so
//     server-rendered size strings match JS-rendered ones.
//   - #19 data: the settings page's __VR_SETTINGS__ carries
//     adminNames — system administrators' DISPLAY names only.
//   - #12 data: layer-status folders carry preview_files —
//     each version folder's 3 largest files, recursive.

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV083HumanSizeMatchesFrontendCaliber(t *testing.T) {
	// Expected values follow VR.fmtSize in web/static/app.js:
	// <1024 → "N B"; scaled value >= 100 → rounded integer;
	// otherwise one decimal; units KB/MB/GB/TB (no "i").
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{100 * 1024, "100 KB"},
		{150 * 1024 * 1024, "150 MB"},
		{3 * 1024 * 1024 / 2, "1.5 MB"},
		{2 * 1024 * 1024 * 1024, "2.0 GB"},
		{5 * 1024 * 1024 * 1024 * 1024, "5.0 TB"},
		{2000 * 1024 * 1024 * 1024 * 1024, "2000 TB"}, // capped at TB like the JS
	}
	for _, c := range cases {
		if got := humanSize(c.n); got != c.want {
			t.Errorf("humanSize(%d) = %q, want %q", c.n, got, c.want)
		}
		if strings.Contains(humanSize(c.n), "iB") {
			t.Errorf("humanSize(%d) = %q still carries the i-unit", c.n, humanSize(c.n))
		}
	}
}

func TestV083SettingsPageCarriesAdminNames(t *testing.T) {
	srv, _ := newM25Server(t)
	cookie, _ := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	rec := doReq(t, srv, http.MethodGet, "/settings/jfrog", nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if rec.Code != http.StatusOK {
		t.Fatalf("settings page = %d", rec.Code)
	}
	body := rec.Body.String()
	// DEMO-USER-A is the M25 sysadmin's display name; the manager DEMO-USER-B
	// must NOT be listed, and no login name may appear in the
	// array. (The handler reads DisplayName directly, never the
	// Display() login-name fallback, so legacy accounts without
	// a display name are omitted rather than leaked by login.)
	want := `adminNames: ["DEMO-USER-A"]`
	if !strings.Contains(body, want) {
		t.Fatalf("settings page lacks %q; body script section: %s", want, body[strings.Index(body, "__VR_SETTINGS__"):])
	}
	seg := body[strings.Index(body, "adminNames:"):]
	seg = seg[:strings.Index(seg, "]")+1]
	for _, banned := range []string{"admin1", "DEMO-USER-B", "worker1"} {
		if strings.Contains(seg, banned) {
			t.Errorf("adminNames segment %q must not contain %q", seg, banned)
		}
	}
}

func TestV083LayerStatusFoldersCarryPreviewFiles(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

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
	write("sub/deep.dat", 2500) // nested: the preview is recursive
	write("mid.bin", 2000)
	write("small.txt", 100) // 4th largest: must be cut

	// An empty sibling version folder: preview_files present, empty.
	emptyAbs := filepath.Join(root, filepath.FromSlash(layerRelOf), "V0.0.0-empty")
	if err := os.MkdirAll(emptyAbs, 0o755); err != nil {
		t.Fatal(err)
	}

	st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	folders, _ := st["folders"].([]any)
	if len(folders) == 0 {
		t.Fatalf("layer-status has no folders: %v", st)
	}
	byName := map[string]map[string]any{}
	for _, f := range folders {
		fm := f.(map[string]any)
		byName[fm["name"].(string)] = fm
	}
	main := byName["V1.0.0-demo"]
	if main == nil {
		t.Fatalf("folders lack V1.0.0-demo: %v", byName)
	}
	pf, _ := main["preview_files"].([]any)
	want := []struct {
		name string
		size float64
	}{
		{"big.zip", 3000},
		{"sub/deep.dat", 2500}, // folder-relative path for nested files
		{"mid.bin", 2000},
	}
	if len(pf) != len(want) {
		t.Fatalf("preview_files = %v, want %d entries", pf, len(want))
	}
	for i, w := range want {
		got := pf[i].(map[string]any)
		if got["name"] != w.name || got["size"] != w.size {
			t.Errorf("preview_files[%d] = %v, want {%s %v}", i, got, w.name, w.size)
		}
	}
	empty := byName["V0.0.0-empty"]
	if empty == nil {
		t.Fatalf("folders lack the empty folder: %v", byName)
	}
	if epf, ok := empty["preview_files"].([]any); !ok || len(epf) != 0 {
		t.Fatalf("empty folder preview_files = %v, want present empty array", empty["preview_files"])
	}
}
