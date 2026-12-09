package web

// F1 (into 0.8.1): the JFrog 仓库路径 settings
// page must not look editable to a version admin — §13.5 gives
// the change to the system administrator only, and the server
// refuses anyone else (targets/set is permAdmin). A version
// admin sees the current values plus a read-only notice naming
// who CAN change them; the system administrator keeps the full
// editing view.

import (
	"net/http"
	"strings"
	"testing"
)

func TestSettingsJFrogReadOnlyForVersionAdmin(t *testing.T) {
	srv, _ := newM25Server(t)

	// DEMO-USER-B = version admin (RoleManager).
	mgrCookie, _ := loginAsM25(t, srv, m25WorkerLogin, m25WorkerPass)
	rec := doReq(t, srv, http.MethodGet, "/settings/jfrog", nil,
		map[string]string{"Cookie": mgrCookie.Name + "=" + mgrCookie.Value})
	if rec.Code != http.StatusOK {
		t.Fatalf("version-admin settings page = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "只有系统管理员可以修改") {
		t.Fatal("version-admin view lacks the read-only notice")
	}
	for _, absent := range []string{`id="btn-save"`, `id="in-default"`, `id="btn-preview"`, "登录后可改"} {
		if strings.Contains(body, absent) {
			t.Fatalf("version-admin view must not contain %q", absent)
		}
	}
	// The current values stay visible — read-only is not hidden.
	if !strings.Contains(body, "当前生效值") {
		t.Fatal("version-admin view lost the current values section")
	}

	// DEMO-USER-A = system administrator: the editing view is unchanged.
	admCookie, _ := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	rec = doReq(t, srv, http.MethodGet, "/settings/jfrog", nil,
		map[string]string{"Cookie": admCookie.Name + "=" + admCookie.Value})
	if rec.Code != http.StatusOK {
		t.Fatalf("sysadmin settings page = %d", rec.Code)
	}
	body = rec.Body.String()
	// 0.8.2 UI g2: footer wording aligned to the site-wide term
	// 审计日志 (was 操作日志 in the pre-g2 template).
	for _, want := range []string{`id="btn-save"`, `id="in-default"`, "仅系统管理员可修改，修改会记入审计日志"} {
		if !strings.Contains(body, want) {
			t.Fatalf("sysadmin view missing %q", want)
		}
	}
}
