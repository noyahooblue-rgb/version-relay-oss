package web

// M5 walk P0 regression gate: the frontend assembly convention.
//
// Root cause of the walk's P0: page scripts loaded BEFORE app.js
// and bound the core namespace by snapshot — `var C =
// window.VRC || {}` (a detached empty object) or `var C =
// window.VRC;` (undefined) — so every click-time call to
// C.api / C.esc / C.confirm / C.toast threw and the upload
// queue, delete, mkdir, admin list, space page and JFrog
// settings save were all dead in a real browser while every
// API test stayed green.
//
// The convention this gate pins:
//   - app.js is the only definition site of window.VRC.
//   - Every page script binds the LIVE namespace with exactly
//     `window.VRC || (window.VRC = {})` — the identical object
//     app.js augments, never a copy.
//   - In every template, the inline window.__VR* config comes
//     first, then /static/app.js, then any page script.
//
// The scanners are pure functions over a directory / byte body
// so the negative-control test can plant violating files in a
// temp dir and prove the gate actually bites.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

const (
	// vrcCanonical is the only permitted way for a page script
	// to bind the shared namespace.
	vrcCanonical = "window.VRC || (window.VRC = {})"
	// vrcDefinition is app.js's own definition line.
	vrcDefinition = "window.VRC = window.VRC || {}"
)

// vrcViolations scans one JS source body for window.VRC uses
// that are neither the canonical live binding nor (in app.js)
// the definition. Comment lines may quote the forbidden forms
// when documenting the rule, so they are exempt.
func vrcViolations(name string, body []byte) []string {
	var out []string
	for i, ln := range strings.Split(string(body), "\n") {
		if !strings.Contains(ln, "window.VRC") {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(ln), "//") {
			continue
		}
		if strings.Contains(ln, vrcCanonical) {
			continue
		}
		if name == "app.js" && strings.Contains(ln, vrcDefinition) {
			continue
		}
		out = append(out, fmt.Sprintf(
			"%s:%d binds window.VRC by snapshot — page scripts must use the live binding `%s`",
			name, i+1, "var C = "+vrcCanonical+";"))
	}
	return out
}

// scanStaticDir applies vrcViolations to every .js file in dir.
func scanStaticDir(dir string) []string {
	files, err := os.ReadDir(dir)
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".js") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			out = append(out, err.Error())
			continue
		}
		out = append(out, vrcViolations(f.Name(), body)...)
	}
	return out
}

var (
	scriptSrcRe = regexp.MustCompile(`<script src="/static/([A-Za-z0-9.-]+\.js)"></script>`)
	inlineCfgRe = regexp.MustCompile(`window\.__VR[A-Z_]*\s*=`)
)

// templateViolations checks one template body against the
// assembly order: inline __VR* config first, app.js before
// every other external script.
func templateViolations(name string, body []byte) []string {
	text := string(body)
	srcs := scriptSrcRe.FindAllStringSubmatchIndex(text, -1)
	if len(srcs) == 0 {
		return nil
	}
	var out []string
	appAt := -1
	for _, m := range srcs {
		if text[m[2]:m[3]] == "app.js" {
			appAt = m[0]
			break
		}
	}
	if appAt < 0 {
		return []string{fmt.Sprintf("%s loads page scripts but never loads /static/app.js", name)}
	}
	for _, m := range srcs {
		if m[0] < appAt && text[m[2]:m[3]] != "app.js" {
			out = append(out, fmt.Sprintf(
				"%s loads /static/%s before /static/app.js — app.js (the VRC definition) must come first",
				name, text[m[2]:m[3]]))
		}
	}
	for _, m := range inlineCfgRe.FindAllStringIndex(text, -1) {
		if m[0] > appAt {
			out = append(out, fmt.Sprintf(
				"%s assigns a window.__VR* config after /static/app.js — app.js reads the config at load time, so config must come first",
				name))
		}
	}
	return out
}

// scanTemplateDir applies templateViolations to every .html
// file in dir.
func scanTemplateDir(dir string) []string {
	files, err := os.ReadDir(dir)
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".html") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			out = append(out, err.Error())
			continue
		}
		out = append(out, templateViolations(f.Name(), body)...)
	}
	return out
}

func webAssetDirs(t *testing.T) (staticDir, templateDir string) {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file")
	}
	root := filepath.Join(filepath.Dir(thisFile), "..", "..", "web")
	return filepath.Join(root, "static"), filepath.Join(root, "templates")
}

// TestStaticNamespaceGate is the gate itself: the shipped
// static scripts and templates must follow the convention.
func TestStaticNamespaceGate(t *testing.T) {
	staticDir, templateDir := webAssetDirs(t)
	if v := scanStaticDir(staticDir); len(v) > 0 {
		t.Fatalf("static namespace violations:\n%s", strings.Join(v, "\n"))
	}
	if v := scanTemplateDir(templateDir); len(v) > 0 {
		t.Fatalf("template assembly violations:\n%s", strings.Join(v, "\n"))
	}
}

// TestStaticNamespaceGateNegativeControl plants violating
// files in a temp dir and proves the scanners catch each
// forbidden shape (and pass a compliant file).
func TestStaticNamespaceGateNegativeControl(t *testing.T) {
	dir := t.TempDir()
	plant := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plant("good.js", "(function () {\n  var C = "+vrcCanonical+";\n})();\n")
	plant("snap-empty.js", "(function () {\n  var C = window.VRC || {};\n})();\n")
	plant("snap-bare.js", "(function () {\n  var C = window.VRC;\n})();\n")
	plant("snap-late.js", "var x = 1;\nvar y = window.VRC.toast;\n")
	got := scanStaticDir(dir)
	joined := strings.Join(got, "\n")
	for _, want := range []string{"snap-empty.js:2", "snap-bare.js:2", "snap-late.js:2"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("gate missed planted violation %s; got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "good.js") {
		t.Fatalf("gate flagged a compliant file:\n%s", joined)
	}

	tmpl := map[string]string{
		"bad-order.html":   `<script src="/static/page.js"></script><script src="/static/app.js"></script>`,
		"bad-missing.html": `<script src="/static/page.js"></script>`,
		"bad-config.html":  `<script src="/static/app.js"></script><script>window.__VR__ = { csrf: "x" };</script><script src="/static/page.js"></script>`,
		"good.html":        `<script>window.__VR__ = { csrf: "x" };</script><script src="/static/app.js"></script><script src="/static/page.js"></script>`,
	}
	for name, body := range tmpl {
		plant(name, body)
	}
	got = scanTemplateDir(dir)
	joined = strings.Join(got, "\n")
	for _, want := range []string{"bad-order.html", "bad-missing.html", "bad-config.html"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("gate missed planted template violation %s; got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "good.html") {
		t.Fatalf("gate flagged a compliant template:\n%s", joined)
	}
}
