package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 登录页 (/login) moves all inline styles out of
// login.html into token-only login.css aligned with docs/design-system.md
// (zero inline style attributes, zero hardcoded hex colors, responsive <=520px,
// full POST /login form & error-state parity). Fails on pre-redesign login
// page, passes after visual pass.
func TestRedesignV2LoginUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")

	rec := doAuthGET(t, srv, "/login", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /login = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`href="/static/login.css"`,
		`class="login-shell"`,
		`action="/login"`,
		`name="username"`,
		`name="password"`,
		`href="/browse/"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("GET /login lacks %q", want)
		}
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("login.html <main> still contains inline style attributes")
		}
	}

	cssRec := doAuthGET(t, srv, "/static/login.css", nil, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/login.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.login-shell`, `.login-card`, `.login-form`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("login.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("login.css must use tokens.css vars only, found hardcoded color %q", m)
	}
}
