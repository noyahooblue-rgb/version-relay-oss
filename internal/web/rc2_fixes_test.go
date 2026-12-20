package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRC2_B1_SiteWideDropdownMenusMutuallyExclusive(t *testing.T) {
	appBytes, err := os.ReadFile(filepath.Join("..", "..", "web", "static", "app.js"))
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	appJS := string(appBytes)
	if !strings.Contains(appJS, "VR.closeAllMenus = closeAllMenus;") {
		t.Fatal("app.js must export VR.closeAllMenus for site-wide dropdown exclusivity")
	}
	if !strings.Contains(appJS, "closeAllMenus(menu);") {
		t.Fatal("app.js .menu-wrap click handler must call closeAllMenus(menu) before toggling")
	}

	adminBytes, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "admin", "main.tsx"))
	if err != nil {
		t.Fatalf("read web/src/admin/main.tsx: %v", err)
	}
	adminJS := string(adminBytes)
	if !strings.Contains(adminJS, "vrc().closeAllMenus?.()") {
		t.Fatal("admin main.tsx row menu toggle must call vrc().closeAllMenus so topbar #user-menu closes too")
	}
}

func TestRC2_B2b_FrontendStopButtonDisablesAndShowsStopping(t *testing.T) {
	jfBytes, err := os.ReadFile(filepath.Join("..", "..", "web", "static", "jfrog.js"))
	if err != nil {
		t.Fatalf("read jfrog.js: %v", err)
	}
	jfJS := string(jfBytes)
	if !strings.Contains(jfJS, "var isStopping = stopping || !!task.stopping;") {
		t.Fatal("jfrog.js must derive isStopping from both local click state and backend task.stopping")
	}
	if !strings.Contains(jfJS, `disabled aria-busy="true"`) {
		t.Fatal("jfrog.js must disable #btn-jfrog-stop (grayed out) immediately while stopping")
	}
	if !strings.Contains(jfJS, "正在停止…") {
		t.Fatal("jfrog.js must display 「正在停止…」 while stopping")
	}
}
