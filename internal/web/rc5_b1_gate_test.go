package web

// rc5 batch 1 (design-rc5-field-fixes §1 and §5): static gates.
//
// §1.3 G-E: every var(--x) under web/static and web/templates,
// including the ones nested inside a fallback, must name a custom
// property that is defined. "Defined" means one of:
//   - declared in tokens.css (the design tokens);
//   - declared in the same file;
//   - a component-scoped property the frontend itself sets: declared
//     somewhere under web/ (`--x:` in a CSS rule or a style string)
//     or set from JS with setProperty("--x", …).
// The rc4 field defect (--sep / --surface) and the diff.css /
// publish.css / admin.js leftovers are names nobody defines, so they
// fail all three.
//
// §1.3: templates must not carry border / background inline styles.
//
// §5.3 G-E: every elapsedHTML( call passes the server's elapsed
// milliseconds as its second argument.
//
// The scanners are pure functions over a directory so the negative
// controls can plant violations and prove each gate bites.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	cssVarUseRe  = regexp.MustCompile(`var\(\s*(--[A-Za-z0-9_-]+)`)
	cssVarDeclRe = regexp.MustCompile(`(--[A-Za-z0-9_-]+)\s*:`)
	cssVarSetRe  = regexp.MustCompile(`setProperty\(\s*["'](--[A-Za-z0-9_-]+)["']`)
)

func isWebAsset(name string) bool {
	switch filepath.Ext(name) {
	case ".css", ".html", ".js":
		return true
	}
	return false
}

// cssVarViolations scans the asset directories. tokensPath names
// the tokens file; dirs are scanned non-recursively (web/static and
// web/templates are flat).
func cssVarViolations(tokensPath string, dirs ...string) []string {
	tokens := map[string]bool{}
	if b, err := os.ReadFile(tokensPath); err == nil {
		for _, m := range cssVarDeclRe.FindAllStringSubmatch(string(b), -1) {
			tokens[m[1]] = true
		}
	}
	type file struct {
		path string
		body string
	}
	var files []file
	global := map[string]bool{}
	for _, d := range dirs {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if e.IsDir() || !isWebAsset(e.Name()) {
				continue
			}
			p := filepath.Join(d, e.Name())
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			s := string(b)
			files = append(files, file{p, s})
			for _, m := range cssVarDeclRe.FindAllStringSubmatch(s, -1) {
				global[m[1]] = true
			}
			for _, m := range cssVarSetRe.FindAllStringSubmatch(s, -1) {
				global[m[1]] = true
			}
		}
	}
	var out []string
	for _, f := range files {
		local := map[string]bool{}
		for _, m := range cssVarDeclRe.FindAllStringSubmatch(f.body, -1) {
			local[m[1]] = true
		}
		for i, ln := range strings.Split(f.body, "\n") {
			for _, m := range cssVarUseRe.FindAllStringSubmatch(ln, -1) {
				n := m[1]
				if tokens[n] || local[n] || global[n] {
					continue
				}
				out = append(out, fmt.Sprintf("%s:%d: undefined CSS variable %s", filepath.Base(f.path), i+1, n))
			}
		}
	}
	sort.Strings(out)
	return out
}

var (
	styleAttrRe     = regexp.MustCompile(`style\s*=\s*"([^"]*)"`)
	visualInlineRe  = regexp.MustCompile(`(?i)(^|;)\s*(border|background)[a-z-]*\s*:`)
	elapsedCallRe   = regexp.MustCompile(`elapsedHTML\s*\(`)
	elapsedDefineRe = regexp.MustCompile(`elapsedHTML\s*=\s*function`)
)

// inlineVisualStyleViolations: style="…" attributes in templates that
// set a border or background (§1.3).
func inlineVisualStyleViolations(dir string) []string {
	var out []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.IsDir() || filepath.Ext(e.Name()) != ".html" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for i, ln := range strings.Split(string(b), "\n") {
			for _, m := range styleAttrRe.FindAllStringSubmatch(ln, -1) {
				if visualInlineRe.MatchString(m[1]) {
					out = append(out, fmt.Sprintf("%s:%d: inline border/background style", e.Name(), i+1))
				}
			}
		}
	}
	return out
}

// callArgCount counts the top-level arguments of the call whose
// opening parenthesis is at open. -1 when the call never closes.
func callArgCount(s string, open int) int {
	depth, args, empty := 0, 1, true
	var quote byte
	for i := open; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			quote = c
			empty = false
		case '(', '[', '{':
			depth++
			if depth > 1 {
				empty = false
			}
		case ')', ']', '}':
			depth--
			if depth == 0 {
				if empty {
					return 0
				}
				return args
			}
		case ',':
			if depth == 1 {
				args++
			}
		case ' ', '\t', '\n', '\r':
		default:
			empty = false
		}
	}
	return -1
}

// elapsedCallViolations: every elapsedHTML( call (not the definition,
// not a comment line) must pass two arguments (§5.3).
func elapsedCallViolations(dir string) []string {
	var out []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.IsDir() || filepath.Ext(e.Name()) != ".js" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		s := string(b)
		lines := strings.Split(s, "\n")
		for _, loc := range elapsedCallRe.FindAllStringIndex(s, -1) {
			line := strings.Count(s[:loc[0]], "\n")
			if strings.HasPrefix(strings.TrimSpace(lines[line]), "//") {
				continue
			}
			if elapsedDefineRe.MatchString(lines[line]) {
				continue
			}
			if n := callArgCount(s, loc[1]-1); n != 2 {
				out = append(out, fmt.Sprintf("%s:%d: elapsedHTML called with %d argument(s), want 2 (server elapsed ms)", e.Name(), line+1, n))
			}
		}
	}
	return out
}

func TestRC5CSSVariablesDefined(t *testing.T) {
	staticDir, templateDir := webAssetDirs(t)
	if v := cssVarViolations(filepath.Join(staticDir, "tokens.css"), staticDir, templateDir); len(v) > 0 {
		t.Fatalf("%d undefined CSS variable use(s):\n%s", len(v), strings.Join(v, "\n"))
	}
}

func TestRC5NoInlineVisualStyleInTemplates(t *testing.T) {
	_, templateDir := webAssetDirs(t)
	if v := inlineVisualStyleViolations(templateDir); len(v) > 0 {
		t.Fatalf("inline visual styles in templates:\n%s", strings.Join(v, "\n"))
	}
}

func TestRC5ElapsedHTMLPassesServerElapsed(t *testing.T) {
	staticDir, _ := webAssetDirs(t)
	if v := elapsedCallViolations(staticDir); len(v) > 0 {
		t.Fatalf("elapsedHTML calls without server elapsed ms:\n%s", strings.Join(v, "\n"))
	}
}

func TestRC5StaticGatesNegativeControl(t *testing.T) {
	dir := t.TempDir()
	plant := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plant("tokens.css", ":root { --line: #ccc; --bg-input: #fff; }\n")
	plant("ok.css", ".a { border: 1px solid var(--line); --_c: red; color: var(--_c); transform: scaleX(var(--v, 0)); }\n")
	plant("ok.js", "el.style.setProperty(\"--v\", \"1\");\nvar x = VR.elapsedHTML(a, b.c);\nVR.elapsedHTML = function (s, ms) {};\n// elapsedHTML(old)\n")
	plant("bad.css", ".b { background: var(--surface); }\n.c { color: var(--bg-elevated, var(--surface-2)); }\n")
	plant("bad.js", "var h = C.elapsedHTML(sp.started_at);\nvar g = C.elapsedHTML(f(a, b));\n")
	plant("bad.html", "<input style=\"flex:1;border:1px solid var(--sep)\">\n<b style=\"margin:0\"></b>\n<i style=\"padding:0; background-color:red\"></i>\n")

	vars := strings.Join(cssVarViolations(filepath.Join(dir, "tokens.css"), dir), "\n")
	for _, want := range []string{"bad.css:1: undefined CSS variable --surface", "bad.css:2: undefined CSS variable --bg-elevated", "bad.css:2: undefined CSS variable --surface-2", "bad.html:1: undefined CSS variable --sep"} {
		if !strings.Contains(vars, want) {
			t.Errorf("css var gate missed %q; got:\n%s", want, vars)
		}
	}
	if strings.Contains(vars, "ok.css") || strings.Contains(vars, "ok.js") {
		t.Errorf("css var gate flagged a compliant file:\n%s", vars)
	}

	inl := strings.Join(inlineVisualStyleViolations(dir), "\n")
	if !strings.Contains(inl, "bad.html:1") || !strings.Contains(inl, "bad.html:3") || strings.Contains(inl, "bad.html:2") {
		t.Errorf("inline style gate wrong; got:\n%s", inl)
	}

	el := strings.Join(elapsedCallViolations(dir), "\n")
	if !strings.Contains(el, "bad.js:1") || !strings.Contains(el, "bad.js:2") || strings.Contains(el, "ok.js") {
		t.Errorf("elapsedHTML gate wrong; got:\n%s", el)
	}
}

// antigravity P2-1 (PR #4 review, 12-10): the three gate bypasses.
func TestRC5StaticGatesBypasses(t *testing.T) {
	dir := t.TempDir()
	plant := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plant("tokens.css", ":root { --line: #ccc; }\n")
	plant("multi.css", ".a { color: var(\n  --nope-multi\n); }\n")
	plant("ghost.css", "/* --ghost: removed */\n.b { color: var(--ghost); }\n")
	plant("ghost.js", "console.log(\"--ghost2: missing\");\nel.style.color = \"var(--ghost2)\";\n")
	plant("single.html", "<i style='padding:0; border:1px solid red'></i>\n")

	vars := strings.Join(cssVarViolations(filepath.Join(dir, "tokens.css"), dir), "\n")
	for _, want := range []string{"multi.css:1: undefined CSS variable --nope-multi", "ghost.css:2: undefined CSS variable --ghost", "ghost.js:2: undefined CSS variable --ghost2"} {
		if !strings.Contains(vars, want) {
			t.Errorf("css var gate missed %q; got:\n%s", want, vars)
		}
	}
	if inl := strings.Join(inlineVisualStyleViolations(dir), "\n"); !strings.Contains(inl, "single.html:1") {
		t.Errorf("single-quoted style attribute not checked; got:\n%s", inl)
	}
}

// §1.2 / §1.4-1: every page with a topbar renders exactly ONE global
// search box, and it sits inside the topbar; the in-page filter stays
// in the list card header and reads 「筛选本页」.
func TestRC5TopbarSingleGlobalSearch(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck := login(t, srv)
	pages := []string{"/browse/", "/browse/" + versionRel + "/", "/diff", "/settings/space", "/settings/jfrog"}
	for _, p := range pages {
		rec := doAuthGET(t, srv, p, ck, "")
		if rec.Code != 200 {
			t.Errorf("GET %s = %d", p, rec.Code)
			continue
		}
		body := rec.Body.String()
		if n := strings.Count(body, `type="search"`); n < 1 {
			t.Errorf("%s: no search input at all", p)
		}
		if n := strings.Count(body, `id="vr-global-search"`); n != 1 {
			t.Errorf("%s: %d global search inputs, want exactly 1", p, n)
			continue
		}
		hdrEnd := strings.Index(body, "</header>")
		at := strings.Index(body, `id="vr-global-search"`)
		if hdrEnd < 0 || at > hdrEnd {
			t.Errorf("%s: global search is not inside the topbar", p)
		}
		if strings.Contains(body, "vr-search-wrap") {
			t.Errorf("%s: the rc4 in-page global search block is still rendered", p)
		}
		if i := strings.Index(body, `id="entry-filter"`); i >= 0 && i < hdrEnd {
			t.Errorf("%s: the page filter is rendered inside the topbar", p)
		}
	}
	rec := doAuthGET(t, srv, "/browse/", ck, "")
	if !strings.Contains(rec.Body.String(), `placeholder="筛选本页"`) {
		t.Errorf("/browse/: page filter must read 筛选本页")
	}
}

// §1.2: app.js no longer moves the page filter into the topbar slot.
func TestRC5AppJSDoesNotMoveFilterIntoTopbar(t *testing.T) {
	staticDir, _ := webAssetDirs(t)
	b, err := os.ReadFile(filepath.Join(staticDir, "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`sslot\.appendChild|搜索当前目录`).Match(b) {
		t.Fatal("app.js still moves #entry-filter into the topbar")
	}
}
