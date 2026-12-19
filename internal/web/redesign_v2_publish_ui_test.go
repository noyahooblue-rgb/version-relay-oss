package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 发布页 (Depth 3 layer page / publish.css) — UI/CSS
// only, NEVER touching jfrog.js/seal.js/upload.js business logic. Brings
// publish.css onto docs/design-system.md (zero hardcoded hex colors, token-only
// .vf-diff-bar, styled .drop-hint and .br-footer on Depth 3, tabular stats,
// responsive <=520px). Fails on pre-redesign publish.css, passes after pass.
func TestRedesignV2PublishUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	cssRec := doAuthGET(t, srv, "/static/publish.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/publish.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()

	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("publish.css must use tokens.css vars only, found hardcoded color %q", m)
	}
	for _, want := range []string{
		`.drop-hint`,
		`.br-footer`,
		`tabular-nums`,
		`@media (max-width: 520px)`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("publish.css lacks %q", want)
		}
	}

	// Verify jfrog.js still served intact (high-risk upload logic untouched).
	jsRec := doAuthGET(t, srv, "/static/jfrog.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/jfrog.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	for _, hook := range []string{`jfrog-detail`, `jfrog-sheet`, `layer-steps`} {
		if !strings.Contains(js, hook) {
			t.Fatalf("jfrog.js missing expected hook %q", hook)
		}
	}
}
