package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/users"
)

func p1cGetHTML(t *testing.T, srv *Server, path string, cookie *http.Cookie, ip string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = ip + ":12345"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestRC5P1cBrowseHidesDeleteAndLegacyForVersionManager(t *testing.T) {
	srv, _, _ := newM5StopServer(t)
	if err := srv.Users().SetRole("bob1", users.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	vmCk := loginAsIP(t, srv, "alice1", "alice-password-42", "192.0.2.1")
	admCk := loginAsIP(t, srv, "bob1", "bob-password-42", "192.0.2.2")

	// Depth 0: project cards
	vmRoot := p1cGetHTML(t, srv, "/browse/", vmCk, "192.0.2.1")
	if strings.Contains(vmRoot, `data-space-del="project"`) {
		t.Errorf("version manager root page still exposes project delete button")
	}
	admRoot := p1cGetHTML(t, srv, "/browse/", admCk, "192.0.2.2")
	if !strings.Contains(admRoot, `data-space-del="project"`) {
		t.Errorf("admin root page missing project delete button")
	}

	// Depth 3: layer publish page (unsealed)
	layerURL := "/browse/" + layerRelOf
	vmLayer := p1cGetHTML(t, srv, layerURL, vmCk, "192.0.2.1")
	for _, forbidden := range []string{`id="btn-delete-layer"`, `id="btn-legacy-all"`} {
		if strings.Contains(vmLayer, forbidden) {
			t.Errorf("version manager layer page still exposes %s", forbidden)
		}
	}
	if !strings.Contains(vmLayer, "isAdmin: false") {
		t.Errorf("version manager layer page missing isAdmin: false in window.__VR__")
	}
	admLayer := p1cGetHTML(t, srv, layerURL, admCk, "192.0.2.2")
	for _, required := range []string{`id="btn-delete-layer"`, `id="btn-legacy-all"`, "isAdmin: true"} {
		if !strings.Contains(admLayer, required) {
			t.Errorf("admin layer page missing %s", required)
		}
	}

	// Depth 4: version folder page (unsealed)
	verURL := "/browse/" + layerRelOf + "/V1.0.0-demo"
	vmVer := p1cGetHTML(t, srv, verURL, vmCk, "192.0.2.1")
	if strings.Contains(vmVer, `data-del-path=`) {
		t.Errorf("version manager version page still exposes row delete button")
	}
	admVer := p1cGetHTML(t, srv, verURL, admCk, "192.0.2.2")
	if !strings.Contains(admVer, `data-del-path=`) {
		t.Errorf("admin version page missing row delete button")
	}
}

func TestRC5P1cAbnormalClearEntryAdminOnly(t *testing.T) {
	srv, root, _ := newM5StopServer(t)
	if err := srv.Users().SetRole("bob1", users.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	vmCk := loginAsIP(t, srv, "alice1", "alice-password-42", "192.0.2.1")
	admCk := loginAsIP(t, srv, "bob1", "bob-password-42", "192.0.2.2")

	seedLayerSeal(t, srv, layerRelOf)
	targetAbs := filepath.Join(root, filepath.FromSlash(layerRelOf+"/V1.0.0-demo/a.txt"))
	_ = os.Chmod(targetAbs, 0o644)
	if err := os.WriteFile(targetAbs, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.seals.VerifyLayer(layerRelOf); err != nil {
		t.Fatalf("seals.Verify: %v", err)
	}

	layerURL := "/browse/" + layerRelOf
	vmHTML := p1cGetHTML(t, srv, layerURL, vmCk, "192.0.2.1")
	if strings.Contains(vmHTML, `data-clear-abnormal`) || strings.Contains(vmHTML, `id="btn-clear-abnormal"`) {
		t.Errorf("version manager abnormal layer page must not expose clear-abnormal button")
	}

	admHTML := p1cGetHTML(t, srv, layerURL, admCk, "192.0.2.2")
	if !strings.Contains(admHTML, `data-clear-abnormal`) || !strings.Contains(admHTML, "清除需要处理") {
		t.Errorf("admin abnormal layer page missing clear-abnormal entry/copy")
	}
}

func TestRC5P1cStaticJSContracts(t *testing.T) {
	checkFile := func(rel string, mustContain []string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		s := string(raw)
		for _, sub := range mustContain {
			if !strings.Contains(s, sub) {
				t.Errorf("%s missing expected contract snippet %q", rel, sub)
			}
		}
	}
	checkFile("web/static/seal.js", []string{"/api/seal/clear-abnormal", `mode: "delete"`, "data-clear-abnormal"})
	checkFile("web/static/dist/diff.js", []string{"撤销已上生产", "标为已上生产", "isAdmin"})
	checkFile("web/static/jfrog.js", []string{`J.admin && (lst === "unsealed" || lst === "sealed")`, "vr-delete-reason", "reason: res.reason"})
	checkFile("web/src/browse/main.tsx", []string{"vr-delete-reason", "reason: res.reason"})
	checkFile("web/src/space/main.tsx", []string{"if (!cfg.isAdmin ||"})
	checkFile("web/static/dist/space.js", []string{"isAdmin"})
}
