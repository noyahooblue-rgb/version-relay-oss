package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 开放范围与功能开关 (/settings/access) conforms to
// docs/design-system.md — one working surface, Apple-style switch + segmented
// scope controls, .field with .suffix (no unstyled .input), skeleton + 401
// auth-expired recovery, and token-only CSS with zero hardcoded hex colors.
// Fails on the pre-redesign page (b4b0e9a), passes after the visual pass.
func TestRedesignV2AccessUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// 1. Admin HTML shell: unified page-head tile, dedicated stylesheet, no inline styles.
	rec := doAuthGET(t, srv, "/settings/access", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings/access = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<link rel="stylesheet" href="/static/settings-access.css">`,
		`class="tile tile-lg tile-solid"`,
		`<div id="access-app" data-csrf="`,
		`<script src="/static/dist/settings-access.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin /settings/access lacks %q", want)
		}
	}
	if mainStart, mainEnd := strings.Index(page, "<main"), strings.Index(page, "</main>"); mainStart >= 0 && mainEnd > mainStart {
		if strings.Contains(page[mainStart:mainEnd], `style="`) {
			t.Fatal("settings-access.html <main> still contains inline style attributes")
		}
	}

	// 2. Manager HTML shell: styled blank-state permission card, no admin bundle.
	if err := srv.users.Add("demo-mgr", "MgrPass123!", 6); err != nil {
		t.Fatalf("add manager: %v", err)
	}
	mgrCk := loginAs(t, srv, "demo-mgr", "MgrPass123!")
	mgrRec := doAuthGET(t, srv, "/settings/access", mgrCk, "")
	if mgrRec.Code != http.StatusOK {
		t.Fatalf("manager GET /settings/access = %d", mgrRec.Code)
	}
	mgrPage := mgrRec.Body.String()
	if !strings.Contains(mgrPage, `ac-blank`) {
		t.Fatal("manager /settings/access lacks redesigned ac-blank permission card")
	}
	if strings.Contains(mgrPage, `/static/dist/settings-access.js`) {
		t.Fatal("manager /settings/access must not load admin bundle")
	}

	// 3. Dedicated CSS: token-only (zero hardcoded hex colors), responsive <=520px.
	cssRec := doAuthGET(t, srv, "/static/settings-access.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/settings-access.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.ac-main`, `.ac-switch`, `.ac-table`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("settings-access.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("settings-access.css must use tokens.css vars only, found hardcoded color %q", m)
	}

	// 4. Compiled bundle: uses .field + switch + .seg + skeleton + 401 recovery, under 50KB.
	jsRec := doAuthGET(t, srv, "/static/dist/settings-access.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/settings-access.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 50*1024 {
		t.Fatalf("settings-access.js bundle too large: %d bytes (limit 50KB)", len(js))
	}
	for _, want := range []string{`ac-main`, `switch`, `ac-skeleton`, `/login?next=`, `ac-cidr-field`} {
		if !strings.Contains(js, want) {
			t.Fatalf("settings-access.js bundle lacks %q", want)
		}
	}
	if strings.Contains(js, `class:"input`) || strings.Contains(js, `access-scope`) {
		t.Fatal("settings-access.js still renders legacy unstyled .input/.access-scope controls")
	}
}
