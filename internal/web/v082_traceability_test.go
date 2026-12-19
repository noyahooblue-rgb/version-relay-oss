package web

// 0.8.2 traceability closure batch: assertion-only coverage for
// registry items S15-2, PP-3, N-09, N-08 (restore half), S14-06,
// YF-6, UI-8 and UI-9. Nothing here changes product behavior —
// each test pins behavior or registrations that already exist,
// so the auto-generated traceability table can see the coverage.
// (N-01's assertion in this batch exposed a real topbar bug and
// N-08's exposed a missing deleter record; both were registered
// unfixed here and fixed by the 0.8.2 defect-fix batch — see
// v082_defect_fix_test.go.)

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------- §13.9 N-01: topbar user menu ----------
//
// The closure batch's distinct-display-name assertion EXPOSED A
// REAL BUG here: pages.go chrome() filled the chip's DisplayName
// from u.Name (the LOGIN name) instead of the account's display
// name, so after an admin renamed an account the topbar kept
// showing the login while every other §13.9 position showed the
// name. All fixtures use display name == login, which is why no
// earlier test or walk saw it. The closure batch (tests and
// registrations only) pinned no test and registered the defect;
// the 0.8.2 defect-fix batch fixed chrome() and pins the
// behavior in TestN01TopbarChipShowsDisplayName
// (v082_defect_fix_test.go).

// ---------- §15 S15-2, superseded by rc5 §14 (zero-copy downloads) ----------

// 0.8.2 §15.2 hid the *os.File from http.ServeContent so that
// sendfile/TransmitFile could not bypass the stream accounting. rc5
// §14 turns zero-copy on and keeps the accounting instead: every
// wrapper passes ReadFrom on (statusWriter counts the bytes, the
// progress writer hands the file over in segments and pushes the
// write deadline out after each), the download slot is held until
// ServeContent returns. This gate now pins that: every ServeContent
// call goes through the progress writer, and the wrappers keep
// ReadFrom. TestRC5B8DownloadReachesSendfile checks the behaviour.
func TestS152DownloadNeverServesRawOSFile(t *testing.T) {
	data, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n") // Windows checkouts use CRLF
	i := strings.Index(src, "func (s *Server) serveFile(")
	if i < 0 {
		t.Fatal("serveFile moved; re-pin this gate")
	}
	body := src[i:]
	body = body[:strings.Index(body, "\n}\n")]
	pw := strings.Index(body, "w = s.progressWriter(w)")
	sc := strings.Index(body, "http.ServeContent(")
	if pw < 0 || sc < 0 || pw > sc {
		t.Fatal("serveFile must wrap w in the progress writer before http.ServeContent (rc5 §14)")
	}
	var (
		_ io.ReaderFrom = (*statusWriter)(nil)
		_ io.ReaderFrom = (*sanitizingWriter)(nil)
		_ io.ReaderFrom = (*progressWriter)(nil)
	)
	f, err := os.Open("server.go")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}
	n, err := sw.ReadFrom(&io.LimitedReader{R: f, N: 1000})
	if err != nil || n != 1000 || sw.bytes != 1000 || sw.status != 200 {
		t.Fatalf("statusWriter.ReadFrom: n=%d bytes=%d status=%d err=%v", n, sw.bytes, sw.status, err)
	}
}

// ---------- permPublic PP-3: expand leaks nothing sensitive ----------

// Beyond PP-2's converged field set: the anonymous expand
// response must carry no operator identity, no credential
// material and no URL — the web layer holds no JFrog credentials
// at all (they live in the CLI home under the data dir, whose
// path must not leak either).
func TestPP3ExpandLeaksNoOperatorNameURLOrSecret(t *testing.T) {
	srv, _, dataDir := newM4ScriptServer(t)
	const marker = "绝密操作员名"
	if err := srv.Users().SetDisplayName(m2User, marker); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec := get(t, srv, "/api/jfrog/targets/expand?path="+url.QueryEscape(layerRelOf))
	if rec.Code != http.StatusOK {
		t.Fatalf("expand = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, banned := range []string{marker, dataDir, filepath.Join(dataDir, "jfrog-cli-home"), "://"} {
		if strings.Contains(body, banned) {
			t.Fatalf("expand response leaks %q (permPublic PP-3)", banned)
		}
	}
}

// ---------- §13.9 N-09: admin change records carry the name ----------

// An account created in the admin page lands in the audit viewer
// with the operator's display name as primary (§13.9 position 9).
func TestN09AdminChangeRecordCarriesOperatorName(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	if err := srv.Users().SetDisplayName(m2User, "管理操作员"); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rec := postJSON(t, srv, "/api/admin/users/create",
		`{"display_name":"被建账号","login":"newbie","password":"newbie-pass-1","role":"manager","ips":[{"value":"198.18.9.9"}]}`,
		cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("create user = %d: %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, srv, "/api/admin/audit/list", `{"action":"账号管理"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit list = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Entries []struct {
			Login  string `json:"login"`
			Name   string `json:"name"`
			Object string `json:"object"`
		} `json:"entries"`
	}
	decodeBody(t, rec, &resp)
	found := false
	for _, e := range resp.Entries {
		if e.Object == "newbie" {
			found = true
			if e.Name != "管理操作员" || e.Login != m2User {
				t.Fatalf("audit entry = %+v, want operator name 管理操作员 + login %s (§13.9 N-09)", e, m2User)
			}
		}
	}
	if !found {
		t.Fatal("no 账号管理 audit entry for the created account")
	}
}

// ---------- §13.9 N-08: trash / restore name display ----------

// The restore half of position 8: restoring a trash item writes
// an audit line carrying the operator's display name. (The other
// half — the trash list's deleted_by — was at closure time only
// populated by the space-page scope deletes; the browse-page
// /api/fs/delete path recorded no deleter. That gap was found by
// this batch and registered; the 0.8.2 defect-fix batch closed
// it — the deleter now rides the trash index for the fs/delete,
// version-delete and replacement paths — pinned by
// TestN08FsDeleteTrashListCarriesDeletedBy and
// TestN08VersionDeleteTrashListCarriesDeletedBy in
// v082_defect_fix_test.go.)
func TestN08TrashRestoreAuditCarriesOperatorName(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	if err := srv.Users().SetDisplayName(m2User, "删除操作员"); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rel := versionRel + "/待删文件.txt"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, rel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash list = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []struct {
			Session string `json:"session"`
			Rel     string `json:"rel"`
		} `json:"items"`
	}
	decodeBody(t, rec, &resp)
	session := ""
	for _, it := range resp.Items {
		if it.Rel == rel {
			session = it.Session
		}
	}
	if session == "" {
		t.Fatal("deleted file not found in the trash list")
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(srv.auditDir, "audit-"+time.Now().Format("2006-01-02")+".log"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "回收区恢复") && strings.Contains(line, rel) {
			found = true
			if !strings.Contains(line, "删除操作员") {
				t.Fatalf("restore audit line lacks the operator name: %s", line)
			}
		}
	}
	if !found {
		t.Fatal("no 回收区恢复 audit line for the restored file")
	}
}

// ---------- §14 S14-06: received bytes never exceed the declaration ----------

// Three layers enforce it; this test pins the two HTTP-visible
// ones (the space package pins the landed conversion): an init
// declaring more than its reservation is refused, and a chunk
// longer than the session's declared remainder is refused, so
// nothing can land beyond the declared size.
func TestS1406OverDeclaredRefusedAtInitAndChunk(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/s1406.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":100}]}`, target), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sessionID := decodeJSON(t, rec)["session_id"].(string)

	content := bytes.Repeat([]byte("s"), 100)
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":200,"sha256":%q,"space_session":%q}`, target, sha, sessionID), cookie, csrf)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "上传大小超过预留声明大小") {
		t.Fatalf("over-declared init = %d: %s, want 400 上传大小超过预留声明大小", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":100,"sha256":%q,"space_session":%q}`, target, sha, sessionID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("declared init = %d: %s", rec.Code, rec.Body.String())
	}
	uploadID := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, "/api/upload/chunk?id="+uploadID+"&index=0",
		bytes.NewReader(bytes.Repeat([]byte("s"), 101)), cookie, writeHeaders(cookie, csrf))
	if rec.Code == http.StatusOK {
		t.Fatal("oversized chunk accepted — received bytes can exceed the declared size (§14 S14-06)")
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(target))); !os.IsNotExist(err) {
		t.Fatal("oversized upload landed a file")
	}
	if got := srv.space.ReservedOutstanding(); got != 100 {
		t.Fatalf("reservation after the refused chunk = %d, want the declared 100 still outstanding", got)
	}
	rec = post(t, srv, "/api/upload/complete", fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie, csrf)
	if rec.Code == http.StatusOK {
		t.Fatal("complete succeeded for a session whose only chunk was refused")
	}
	post(t, srv, "/api/upload/abort", fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie, csrf)
}

// ---------- YF-6: CI trigger wiring ----------

// The original decision: unit tests + Windows CI on every push; the
// real E2E + screenshot comparison on PRs to main, version tags and
// a nightly run. The windows-ci trigger was REVISED on 2026-12-02
// (CI minute-saving): pull requests only,
// PRs touching only docs/markdown skipped via paths-ignore, plus
// workflow_dispatch for manual release verification.
// 0.8.5 final review (2026-12-03) confirmed updating this
// test's expectation to the revised wiring. This pins the trigger
// wiring of both workflow files. (The e2e-nightly jobs stay gated
// on vars.VR_E2E_ENABLED until the runner-side Artifactory/golden
// tooling lands — the sandbox E2E is the executed gate meanwhile;
// that is why the registry keeps this item partial.)
func TestYF6CITriggerWiring(t *testing.T) {
	root := filepath.Join("..", "..")
	win, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "windows-ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	// 2026-12-19: the repository is public (standard runners are free) and windows-ci is a
	// required check on main, so it runs on every PR and on main pushes. paths-ignore is
	// banned: a required check skipped by it never reports and blocks doc-only PRs.
	for _, want := range []string{"pull_request:", "push:", "branches: [main]", "workflow_dispatch:"} {
		if !strings.Contains(string(win), want) {
			t.Fatalf("windows-ci trigger wiring lost %q (every PR + main pushes)", want)
		}
	}
	if strings.Contains(string(win), "paths-ignore:") {
		t.Fatal("windows-ci must not use paths-ignore: it is a required check on main")
	}
	e2e, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "e2e-nightly.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pull_request:", "branches: [main]", "tags:", "cron:"} {
		if !strings.Contains(string(e2e), want) {
			t.Fatalf("e2e-nightly trigger wiring lost %q (CI 口径)", want)
		}
	}
}

// ---------- UI-8 / UI-9: registration anchors ----------

// UI-8: the commons boundary document (the 定版 of the shared
// interface layer) must exist and keep its two load-bearing
// anchors: the shared-file list and the change-request rule.
func TestUI8CommonsBoundaryDocAnchors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "ui-commons-boundary-0.8.2.md"))
	if os.IsNotExist(err) {
		t.Skip("ui-commons-boundary-0.8.2.md is kept in the maintainers' private archive, not shipped in this repository")
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"公共文件清单", "公共部分变更请求", "tokens.css", "app.css", "app.js", "partials.html"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("ui-commons-boundary-0.8.2.md lost its %q anchor (UI-8)", want)
		}
	}
}

// ZB-5: a documentation deliverable, closed by text check (per
// the traceability gap disposition). The 0.8.2 upgrade
// notes must state that the two field folders carrying the
// 0-byte file judge as uploaded after one recheck, with no
// re-upload. The repo keeps an archived copy of the notes
// (docs/0.8.2升级说明.md; wording neutralized for publication);
// this guard pins the load-bearing sentences so a later edit
// cannot silently drop them.
func TestZB5UpgradeNotesNoReupload(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "0.8.2升级说明.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"总体设计说明书不涉及.txt", "重新检查", "不用重传", "已上传"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("0.8.2升级说明.md lost its %q anchor (ZB-5)", want)
		}
	}
}

// UI-9: the design-consistency pass's registrations must stay
// in the repo — the roadmap's registration section and the
// pending login-wording decision item in decisions-pending.
func TestUI9ConsistencyRegistrationsPresent(t *testing.T) {
	roadmap, err := os.ReadFile(filepath.Join("..", "..", "docs", "roadmap-0.8.2.md"))
	if os.IsNotExist(err) {
		t.Skip("roadmap-0.8.2.md and decisions-pending.md are kept in the maintainers' private archive, not shipped in this repository")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(roadmap), "设计一致性检查登记") {
		t.Fatal("roadmap lost the 设计一致性检查登记 section (UI-9)")
	}
	pending, err := os.ReadFile(filepath.Join("..", "..", "docs", "decisions-pending.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pending), "G-15 + D-4") {
		t.Fatal("decisions-pending lost the G-15 + D-4 login-wording item (UI-9)")
	}
}
