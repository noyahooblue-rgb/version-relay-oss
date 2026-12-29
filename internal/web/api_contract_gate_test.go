package web

// M5 rewalk regression gate: the frontend ↔ backend API path
// contract.
//
// Root cause of the rewalk's N1–N4: four page scripts called
// API paths that were never registered — admin.js posted the
// admin list to /api/admin/users (registered:
// /api/admin/users/list), upload.js pre-checked against
// /api/fs/precheck (registered: /api/upload/precheck, so the
// queue's 「已拦截」 branch and the precheck-triggered R4 batch
// confirmation were unreachable and only the complete-time
// 409 fallback ever fired), browse.js created folders via
// /api/fs/mkdir (registered: /api/mkdir) and space.js
// recalibrated via /api/space/calibrate (registered:
// /api/space/recalibrate). The handlers were all correct; the
// registry gate tests only proved the registry consistent
// with itself, never that the strings the frontend actually
// sends exist in it.
//
// The contract this gate pins: every "/api/..." string literal
// in web/static/*.js names a route registered in the route
// registry (routes.go), method included. Method treatment:
// almost every JS API helper in web/static issues POST —
// VR.api in app.js hardcodes POST, the page-local api()
// wrappers delegate to it, and upload.js's postJSON / raw
// api() calls pass method:"POST" — so literals are asserted
// as POST calls by default. The one GET-issuing helper,
// VR.getJSON (0.8.2 UI p2, contract §2.1: the uploader column
// reads GET /api/list), is told apart by the extractor: a
// literal on a line that calls getJSON( is a GET call site
// (the recommended Option 1, adopted at p2 integration).
//
// Extraction rules (mirroring the rewalk's manual cross-check
// of 41 unique paths / 45 call sites):
//   - Double-quoted literals only (the codebase's sole form).
//   - A literal that continues into a query string by
//     concatenation ("/api/upload/chunk?id=" + id) is cut at
//     the '?' — the path part is the full registered path.
//   - Comment lines are exempt, as in the namespace gate.
//   - Registered /api patterns are all literal today; a call
//     a wildcard pattern would serve cannot match exactly and
//     must go through the whitelist below with its reason.
//
// The scanners are pure functions over a directory / sets so
// the negative-control test can plant violating files in a
// temp dir and prove the gate actually bites.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// apiCallWhitelist names JS-called paths the registry cannot
// express exactly, each with the reason it is legitimate.
// Expected EMPTY: every endpoint the frontend calls is
// registered. The gate fails on an entry with no reason, on
// an entry no call site uses any more (stale), and on an
// entry that IS registered (registering it makes the entry
// wrong — delete it instead).
var apiCallWhitelist = map[string]string{
	// path: reason — no entries; see above.
}

// apiCallSite is one extracted "/api/..." literal occurrence.
type apiCallSite struct {
	file   string
	line   int
	method string // "GET" for getJSON( call lines, else "POST"
	path   string // query string cut off
}

var apiLiteralRe = regexp.MustCompile(`"(/api/[^"\s]*)"`)

// getJSONCallRe marks a GET call line: getJSON( in the page scripts,
// getJSON<T>( in the TypeScript sources (redesign v2 batch 6).
var getJSONCallRe = regexp.MustCompile(`getJSON(<[^>()]*>)?\(`)

// extractAPICalls pulls every API path literal out of one JS
// source body, in source order.
func extractAPICalls(name string, body []byte) []apiCallSite {
	var out []apiCallSite
	for i, ln := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "//") {
			continue
		}
		method := "POST"
		if getJSONCallRe.MatchString(ln) {
			method = "GET"
		}
		for _, m := range apiLiteralRe.FindAllStringSubmatch(ln, -1) {
			p := m[1]
			if cut := strings.IndexAny(p, "?#"); cut >= 0 {
				p = p[:cut]
			}
			out = append(out, apiCallSite{file: name, line: i + 1, method: method, path: p})
		}
	}
	return out
}

// scanAPICallDir extracts the call sites of every .js file in
// dir.
func scanAPICallDir(dir string) ([]apiCallSite, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []apiCallSite
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".js") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, extractAPICalls(f.Name(), body)...)
	}
	return out, nil
}

// scanAPICallTree extracts the call sites of every .ts/.tsx file under
// dir (redesign v2 batch 6: the TypeScript sources in web/src; their
// bundle in web/static/dist is generated and not scanned).
func scanAPICallTree(dir string) ([]apiCallSite, error) {
	var out []apiCallSite
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !(strings.HasSuffix(p, ".ts") || strings.HasSuffix(p, ".tsx")) {
			return nil
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, extractAPICalls(filepath.ToSlash(rel), body)...)
		return nil
	})
	return out, err
}

// apiContractViolations asserts every call site is a
// registered route with the site's method, or a whitelisted
// path. registered holds "METHOD pattern" keys, exactly as
// Routes() yields them.
func apiContractViolations(sites []apiCallSite, registered map[string]bool, whitelist map[string]string) []string {
	var out []string
	for _, s := range sites {
		if registered[s.method+" "+s.path] {
			continue
		}
		if _, ok := whitelist[s.path]; ok {
			continue
		}
		out = append(out, fmt.Sprintf(
			"%s:%d calls %s %s, which is not in the route registry — fix the JS string to the registered path (the registry in routes.go is the contract), or whitelist it here with a reason",
			s.file, s.line, s.method, s.path))
	}
	return out
}

// TestStaticAPIContractGate is the gate itself: every API
// path the shipped frontend calls must be registered.
func TestStaticAPIContractGate(t *testing.T) {
	staticDir, _ := webAssetDirs(t)
	sites, err := scanAPICallDir(staticDir)
	if err != nil {
		t.Fatal(err)
	}
	tsSites, err := scanAPICallTree(filepath.Join(filepath.Dir(staticDir), "src"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tsSites) == 0 {
		t.Fatal("no API calls found in web/src — the TypeScript sources moved or the extractor broke")
	}
	sites = append(sites, tsSites...)
	// Coverage assertion (reshaped per the M5 incremental
	// confirmation): the UNIQUE PATH count is the contract
	// number — pinned at exactly 41, the rewalk's cross-check.
	// Any change, growth or shrinkage, means the frontend's
	// API surface moved and the pin must be updated deliberately
	// in the same commit; shrinkage additionally means the
	// extractor stopped seeing calls it used to see. The call
	// SITE count is no longer a floor: legitimate refactors
	// merge or split call sites without changing the surface
	// (the M5 condition C7① merged two /api/jfrog/recheck
	// sites into one recheckOne() — 45 -> 44 sites, surface
	// unchanged). It keeps only a loose sanity bound (>= 30)
	// against catastrophic extractor breakage, and is not a
	// contract number. Every site is still registry-verified
	// below, and the negative control still catches a planted
	// bad path.
	//
	// Pin history: 41 (M5 rewalk cross-check) -> 43 (rc2 final-acceptance B1: upload.js gained /api/space/reserve
	// for the §14.3 batch reservation and /api/upload/abort for
	// releasing a failed item's declared bytes — both already
	// registered server-side, so this is the frontend catching
	// up with the registry, not new surface) -> 45 (rc3, rc2
	// incremental review items 1+2: upload.js gained
	// /api/space/reserve/drop — release one never-started file's
	// declaration — and /api/space/reserve/touch — hashing
	// keep-alive; both endpoints are NEW server surface this
	// time, registered alongside in routes.go) -> 47 (0.8.2 UI
	// p1, frontend: jfrog.js
	// gained /api/seal/layer-status (Hero counts per the §0.5
	// H1-5 manifest basis) and seal.js gained /api/seal/history
	// (§1.4); both are long-registered POST routes in routes.go,
	// so again the frontend catching up, not new surface) -> 47
	// still (0.8.2 UI p2: app.js's uploader column calls the
	// already-counted /api/list, now via GET — the surface did
	// not move, but the extractor learned to tell GET call
	// sites apart, see the header comment) -> 49 (0.8.2 UI p2
	// integration fix,: browse.js gained /api/delete and
	// /api/delete/prepare — the §2.3 version-folder delete
	// token flow wired into the type-layer row actions per
	// both are long-registered POST
	// routes in routes.go, so again the frontend catching up,
	// not new surface) -> 50 (0.8.2 UI p3: space.js gained
	// /api/space/delete-preview — the §5.2 F4 multi-select
	// preview; long-registered POST route in routes.go, so
	// again the frontend catching up, not new surface) -> 52
	// (0.8.2 UI g1, frontend:
	// browse.js gained /api/space/delete-project (the §3 G1-3
	// project-level delete entry; registered server-side since
	// that batch) and audit.js gained
	// /api/admin/audit/list (the §8 audit viewer; registered
	// server-side since the 0.8.2 step-1 backend batch) — both
	// long-registered POST routes in routes.go, so again the
	// frontend catching up, not new surface; sites 67 -> 72) ->
	// 53 (0.8.2 UI g2, frontend
	// settings-jfrog.js gained /api/jfrog/targets/get —
	// the §6.1 revision-conflict refresh; long-registered POST
	// route in routes.go (permUser), so again the frontend
	// catching up, not new surface; sites 72 -> 73).
	unique := map[string]bool{}
	for _, s := range sites {
		unique[s.path] = true
	}
	// 0.9 Batch 2 (N9-04 + N9-16): +6 frontend API endpoints
	// (/api/pkg/status, /api/pkg/tree, /api/pkg/search, /api/pkg/preview,
	// /api/admin/access/get, /api/admin/access/set) -> 71 (0.9 batches 3-5
	// frontend catch-up) -> 74 (0.9.1 publish scope: admin.js gained
	// /api/admin/tokens/list, /api/admin/tokens/create,
	// /api/admin/tokens/revoke — registered routes, token admin UI)
	// -> 75 (rc5 batch 2 §12.3: diff.js gained /api/diff/migrate-retry,
	// the sysadmin's retry of a failed diff-data migration; permAdmin)
	// -> 76 (rc5 P1c UI: seal.js gained /api/seal/clear-abnormal,
	// the sysadmin's clear-abnormal action; permAdmin).
	// -> 79 (rc6 B2: /api/feature-cleanup, /api/feature-cleanup/preview,
	// /api/trash/release).
	// -> 84 (rc6 B6: share.js gained /api/share/list, /api/share/upload,
	// /api/share/mkdir, /api/share/delete, /api/share/quota).
	// -> 86 (redesign D2: share.js gained /api/share/trash/list and
	// /api/share/trash/restore — the share trash card and undo toast;
	// both registered permUser routes in routes.go).
	// -> 85 (redesign batch 2: the IP restriction is gone, so admin.js
	// lost /api/admin/users/rejected-logins — route removed too).
	// (redesign batch 6: the share calls moved from share.js to
	// web/src/share/main.tsx, scanned too; the surface is unchanged.)
	// -> 86 (audit plan C2: web/src/lib/transfer gained /api/upload/known,
	// which zip members an earlier build already has; permUser).
	// -> 87 (0.9.0: the naming-rule page gained
	// /api/admin/version-rule/preview; read-only, permAdmin).
	// -> 90 (0.9.4: the 比对 page gained /api/diff/plan and /api/diff/jobs,
	// read-only, and /api/admin/diff/own-modules, permAdmin).
	if len(unique) != 90 {
		t.Fatalf("API surface moved: %d unique paths extracted, pin is 90 — if the frontend gained or lost an endpoint, update the pin deliberately; if not, the extractor is missing calls (%d sites)", len(unique), len(sites))
	}
	if len(sites) < 30 {
		t.Fatalf("API call extraction collapsed: only %d sites — the extractor is broken, not the surface", len(sites))
	}

	srv, _ := newTestServer(t)
	registered := map[string]bool{}
	for _, e := range srv.Routes() {
		registered[e.Method+" "+e.Pattern] = true
	}
	if v := apiContractViolations(sites, registered, apiCallWhitelist); len(v) > 0 {
		t.Fatalf("frontend API calls outside the route registry:\n%s", strings.Join(v, "\n"))
	}

	// Whitelist hygiene: a reason on every entry, no stale
	// entries, no entry the registry already covers.
	keys := make([]string, 0, len(apiCallWhitelist))
	for p := range apiCallWhitelist {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		if strings.TrimSpace(apiCallWhitelist[p]) == "" {
			t.Fatalf("apiCallWhitelist[%q] has no reason — an unregistered call is only legitimate with its reason recorded", p)
		}
		if registered["POST "+p] || registered["GET "+p] {
			t.Fatalf("apiCallWhitelist[%q] is registered as %s — remove the whitelist entry", p, p)
		}
		if !unique[p] {
			t.Fatalf("apiCallWhitelist[%q] is stale — no JS call site uses it any more", p)
		}
	}
}

// TestStaticAPIContractGateNegativeControl plants violating
// files in a temp dir and proves the checker catches a fake
// path (and a near-miss prefix), passes compliant files —
// including the query-concatenation form — and honours the
// whitelist only with a reason.
func TestStaticAPIContractGateNegativeControl(t *testing.T) {
	dir := t.TempDir()
	plant := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plant("good.js", "(function () {\n  C.api(\"/api/seal\", {});\n  api(\"/api/upload/chunk?id=\" + id, { method: \"POST\" });\n})();\n")
	plant("fake.js", "(function () {\n  C.api(\"/api/definitely/not-registered\", {});\n})();\n")
	plant("near-miss.js", "var x = 1;\nvar y = 2;\n  postJSON(\"/api/upload/precheckx\", {});\n")
	// GET discrimination (0.8.2 UI p2): a getJSON( line's
	// literal is checked against GET registrations — a
	// registered GET passes, a getJSON call to a POST-only
	// path is a violation naming the GET method.
	plant("getgood.js", "(function () {\n  VR.getJSON(\"/api/list?path=\" + encodeURIComponent(p));\n})();\n")
	plant("getbad.js", "(function () {\n  VR.getJSON(\"/api/seal\", {});\n})();\n")
	// TypeScript form (batch 6): a type argument between the name
	// and the parenthesis is still a GET call.
	plant("getgood_ts.js", "  const d = await getJSON<ShareList>(\"/api/list?path=\" + p);\n")
	registered := map[string]bool{
		"POST /api/seal":         true,
		"POST /api/upload/chunk": true,
		"GET /api/list":          true,
	}
	sites, err := scanAPICallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(apiContractViolations(sites, registered, nil), "\n")
	for _, want := range []string{"fake.js:2", "/api/definitely/not-registered", "near-miss.js:3", "/api/upload/precheckx", "getbad.js:2", "calls GET /api/seal"} {
		if !strings.Contains(got, want) {
			t.Fatalf("gate missed planted violation %q; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "good.js") {
		t.Fatalf("gate flagged a compliant file:\n%s", got)
	}
	if strings.Contains(got, "getgood.js") || strings.Contains(got, "getgood_ts.js") {
		t.Fatalf("gate flagged a compliant GET call:\n%s", got)
	}

	// Whitelist: a reasoned entry covers its call; a
	// reason-less one is not the checker's business (the
	// gate's hygiene check rejects it) — but an entry for a
	// DIFFERENT path must not cover the fake call.
	plant("legacy.js", "  C.api(\"/api/legacy/thing\", {});\n")
	sites, err = scanAPICallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	wl := map[string]string{"/api/legacy/thing": "planted control: legacy path kept for the control case"}
	got = strings.Join(apiContractViolations(sites, registered, wl), "\n")
	if strings.Contains(got, "legacy.js") {
		t.Fatalf("whitelisted call still flagged:\n%s", got)
	}
	if !strings.Contains(got, "fake.js:2") {
		t.Fatalf("whitelist leaked onto an unrelated call:\n%s", got)
	}
}
