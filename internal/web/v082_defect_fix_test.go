package web

// 0.8.2 defect-fix batch: the two product defects the
// traceability closure batch's assertions exposed (and, per its
// red line, registered without fixing):
//
//   ① N-01 — pages.go chrome() filled the top-bar chip's
//      DisplayName from u.Name (the LOGIN name), so a renamed
//      account kept showing its login in the chip while every
//      other §13.9 position showed the display name.
//   ② N-08 — the browse-page /api/fs/delete path (and the
//      version-folder delete and upload-replacement paths)
//      recorded no deleter, so the trash list's deleted_by was
//      empty for those items; only the space-page scope deletes
//      populated it (via the space archive). The deleter now
//      rides the trash index — the deletion-time record — as a
//      frozen users.Operator in the same caliber as
//      space.Archive.DeletedBy. (filemeta.ToTrash deliberately
//      keeps its signature: filemeta entries are the frozen
//      UPLOADER identities of §13.9 item 7 and must not be
//      overwritten by the deleter — a restore would otherwise
//      resurrect the deleter as the uploader.)

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// getPageHTML fetches one server-rendered page as the logged-in
// fixture user and returns its HTML.
func getPageHTML(t *testing.T, srv *Server, target string, cookie *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// ---------- §13.9 N-01: topbar shows the display name ----------

func TestN01TopbarChipShowsDisplayName(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	const disp = "顶栏显示名甲"
	if err := srv.Users().SetDisplayName(m2User, disp); err != nil {
		t.Fatal(err)
	}
	// Login-flow regression: the DISPLAY name is not a login
	// credential — authentication still keys on the login name
	// only (§13.2). The attempt must fail with no session.
	form := url.Values{"username": {disp}, "password": {m2Pass}, "next": {"/browse/"}}
	rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       "http://example.com",
	})
	if rec.Code == http.StatusFound {
		t.Fatalf("login with the display name succeeded (302) — login must key on the login name only")
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			t.Fatal("login with the display name issued a session cookie")
		}
	}
	// …and the login name still logs in (the login() helper
	// fatals otherwise).
	cookie := login(t, srv)

	// The chip and the menu's main name show the display name;
	// the avatar initial is its first rune. Checked on two
	// chrome() consumers (browse page + space page shell).
	for _, target := range []string{"/browse/", "/settings/space"} {
		html := getPageHTML(t, srv, target, cookie)
		if !strings.Contains(html, `<span class="user-name">`+disp+`</span>`) {
			t.Fatalf("%s: topbar chip does not show the display name %q", target, disp)
		}
		if !strings.Contains(html, `<span class="n">`+disp+`</span>`) {
			t.Fatalf("%s: user-menu main name does not show the display name %q", target, disp)
		}
		if !strings.Contains(html, `<span class="avatar" aria-hidden="true">顶</span>`) {
			t.Fatalf("%s: avatar initial is not the display name's first rune", target)
		}
		if strings.Contains(html, `<span class="user-name">`+m2User+`</span>`) ||
			strings.Contains(html, `<span class="n">`+m2User+`</span>`) {
			t.Fatalf("%s: a name position still renders the LOGIN name %q as the person's name", target, m2User)
		}
		// Per the N-01 criteria the EXPANDED menu still shows
		// 「登录名 · 来自 IP」 as the account line — the login
		// name belongs there, as a labeled identifier.
		if !strings.Contains(html, m2User+" · ") {
			t.Fatalf("%s: expanded menu lost the 「登录名 · IP」 account line", target)
		}
	}
}

// ---------- §13.9 N-08: fs/delete records the deleter ----------

func TestN08FsDeleteTrashListCarriesDeletedBy(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	const disp = "删除操作员甲"
	if err := srv.Users().SetDisplayName(m2User, disp); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// One plain file and one ordinary folder (with a file in it)
	// inside the version folder — both go through /api/fs/delete.
	fileRel := versionRel + "/待删文件甲.txt"
	folderRel := versionRel + "/待删子夹"
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(folderRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range map[string]string{
		fileRel:               "x",
		folderRel + "/内.txt": "y",
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{fileRel, folderRel} {
		rec := post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, rel), cookie, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("delete %s = %d: %s", rel, rec.Code, rec.Body.String())
		}
	}

	rec := postJSON(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash list = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []struct {
			Rel       string `json:"rel"`
			DeletedBy string `json:"deleted_by"`
		} `json:"items"`
	}
	decodeBody(t, rec, &resp)
	byRel := map[string]string{}
	for _, it := range resp.Items {
		byRel[it.Rel] = it.DeletedBy
	}
	for _, rel := range []string{fileRel, folderRel} {
		got, ok := byRel[rel]
		if !ok {
			t.Fatalf("trash list lacks %s (items: %v)", rel, byRel)
		}
		if got != disp {
			t.Fatalf("trash deleted_by for %s = %q, want the operator display name %q (§13.9 N-08)", rel, got, disp)
		}
	}

	// Audit regression: the audit viewer's entry for the delete
	// still carries the LOGIN name in its login field and the
	// display name as the primary name (§13.9: audit records key
	// on the login, display shows the name).
	rec = postJSON(t, srv, "/api/admin/audit/list", `{"action":"删除文件"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit list = %d: %s", rec.Code, rec.Body.String())
	}
	var aresp struct {
		Entries []struct {
			Login  string `json:"login"`
			Name   string `json:"name"`
			Object string `json:"object"`
		} `json:"entries"`
	}
	decodeBody(t, rec, &aresp)
	found := false
	for _, e := range aresp.Entries {
		if e.Object == fileRel {
			found = true
			if e.Login != m2User || e.Name != disp {
				t.Fatalf("audit entry = %+v, want login %q + name %q", e, m2User, disp)
			}
		}
	}
	if !found {
		t.Fatal("no 删除文件 audit entry for the deleted file")
	}
}

// ---------- §13.9 N-08: version-folder delete records it too ----------

func TestN08VersionDeleteTrashListCarriesDeletedBy(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	const disp = "删版操作员"
	if err := srv.Users().SetDisplayName(m2User, disp); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, versionRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("prepare = %d: %s", rec.Code, rec.Body.String())
	}
	tok, _ := decodeJSON(t, rec)["token"].(string)
	if tok == "" {
		t.Fatalf("prepare returned no token: %s", rec.Body.String())
	}
	rec = post(t, srv, "/api/delete", fmt.Sprintf(
		`{"path":%q,"token":%q,"confirm_name":"V1.0.0-demo","reason":"DEMO 删除原因"}`, versionRel, tok), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}

	rec = postJSON(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash list = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []struct {
			Rel       string `json:"rel"`
			DeletedBy string `json:"deleted_by"`
		} `json:"items"`
	}
	decodeBody(t, rec, &resp)
	for _, it := range resp.Items {
		if it.Rel == versionRel {
			if it.DeletedBy != disp {
				t.Fatalf("version trash deleted_by = %q, want %q (§13.9 N-08)", it.DeletedBy, disp)
			}
			return
		}
	}
	t.Fatalf("trash list lacks the deleted version folder %s", versionRel)
}
