package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

// Redesign v2 D2/D3: share deletes go to a restorable trash and a
// same-name upload never silently replaces the old file.

type shareEnv struct {
	t    *testing.T
	srv  *Server
	ts   *httptest.Server
	cfg  *config.Config
	c    *http.Client
	csrf string
}

func newShareEnv(t *testing.T) *shareEnv { return newShareEnvWith(t, nil) }

// newShareEnvWith builds the env; prep (optional) may edit the config
// and the freshly written users.json before the store is reopened.
func newShareEnvWith(t *testing.T, prep func(cfg *config.Config, usersJSON string)) *shareEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Storage.Root = filepath.Join(dir, "storage")
	cfg.Storage.DataDir = filepath.Join(dir, "data")
	cfg.Storage.TmpDir = filepath.Join(dir, "tmp")
	cfg.Storage.TrashRetentionDays = 30
	cfg.Share.Root = filepath.Join(dir, "share")
	cfg.Share.QuotaGB = 1
	cfg.Download.MaxStreams = 8
	cfg.Session.TTLHours = 12
	cfg.Session.IdleTimeoutHours = 2
	cfg.Login.MaxFailures = 5
	cfg.Login.LockMinutes = 15
	cfg.Login.PasswordMinLength = 6
	cfg.Upload.ChunkSizeMB = 4
	cfg.Upload.SessionExpireHours = 24
	if err := os.MkdirAll(cfg.Storage.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-share-trash")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	if err := srv.users.Add("demo-user", "Pass1234!", 6); err != nil {
		t.Fatal(err)
	}
	if prep != nil {
		uPath := filepath.Join(cfg.Storage.DataDir, "users.json")
		prep(cfg, uPath)
		var err error
		if srv.users, err = users.Open(uPath); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	e := &shareEnv{t: t, srv: srv, ts: ts, cfg: cfg}
	jar, _ := cookiejar.New(nil)
	e.c = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader("username=demo-user&password=Pass1234!"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ts.URL)
	r, err := e.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	r2, err := e.c.Get(ts.URL + "/share")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	s := string(b2)
	i := strings.Index(s, `data-csrf="`)
	if i < 0 {
		t.Fatal("no csrf")
	}
	rest := s[i+len(`data-csrf="`):]
	e.csrf = rest[:strings.IndexByte(rest, '"')]
	return e
}

func (e *shareEnv) upload(dir, name, content string, overwrite bool) (int, map[string]any) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", dir)
	if overwrite {
		_ = mw.WriteField("overwrite", "1")
	}
	fw, _ := mw.CreateFormFile("file", name)
	_, _ = fw.Write([]byte(content))
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/share/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-CSRF-Token", e.csrf)
	req.Header.Set("Origin", e.ts.URL)
	return e.do(req)
}

func (e *shareEnv) post(path, body string) (int, map[string]any) {
	req, _ := http.NewRequest("POST", e.ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", e.csrf)
	req.Header.Set("Origin", e.ts.URL)
	return e.do(req)
}

func (e *shareEnv) do(req *http.Request) (int, map[string]any) {
	e.t.Helper()
	r, err := e.c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Body.Close()
	m := map[string]any{}
	_ = json.NewDecoder(r.Body).Decode(&m)
	return r.StatusCode, m
}

func (e *shareEnv) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(e.cfg.Share.Root, filepath.FromSlash(rel)))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func (e *shareEnv) trashItems() []any {
	code, m := e.post("/api/share/trash/list", `{}`)
	if code != 200 {
		e.t.Fatalf("trash list = %d %v", code, m)
	}
	items, _ := m["items"].([]any)
	return items
}

func TestRedesignD3SameNameUploadNeverSilentlyReplaces(t *testing.T) {
	e := newShareEnv(t)
	if code, m := e.upload("docs", "a.txt", "v1", false); code != 200 {
		t.Fatalf("first upload = %d %v", code, m)
	}
	code, m := e.upload("docs", "a.txt", "v2", false)
	if code != http.StatusConflict || m["code"] != "exists" {
		t.Fatalf("same-name upload without overwrite = %d %v, want 409 exists", code, m)
	}
	if got := e.read("docs/a.txt"); got != "v1" {
		t.Fatalf("refused upload changed the file: %q", got)
	}
	if code, m := e.upload("docs", "a.txt", "v2", true); code != 200 {
		t.Fatalf("confirmed replace = %d %v", code, m)
	}
	if got := e.read("docs/a.txt"); got != "v2" {
		t.Fatalf("replace did not land: %q", got)
	}
	items := e.trashItems()
	if len(items) != 1 || items[0].(map[string]any)["kind"] != shareTrashReplaced {
		t.Fatalf("the replaced file must be in the share trash: %v", items)
	}
	sess := items[0].(map[string]any)["session"].(string)
	old, err := os.ReadFile(filepath.Join(e.srv.shareTrashDir(), sess, "docs", "a.txt"))
	if err != nil || string(old) != "v1" {
		t.Fatalf("replaced content not kept: %q %v", old, err)
	}
}

func TestRedesignD2ShareDeleteGoesToTrashAndRestores(t *testing.T) {
	e := newShareEnv(t)
	if code, _ := e.upload("docs", "a.txt", "keep-me", false); code != 200 {
		t.Fatal("upload")
	}
	code, m := e.post("/api/share/delete", `{"path":"docs"}`)
	if code != 200 || m["trashed"] != true {
		t.Fatalf("delete = %d %v", code, m)
	}
	if got := e.read("docs/a.txt"); got != "<missing>" {
		t.Fatal("deleted folder still in place")
	}
	// The trash is invisible and unreachable through share routes.
	_, lm := e.post("/api/share/delete", `{"path":".vr-trash"}`)
	if r, _ := http.Get(e.ts.URL + "/share-raw/.vr-trash/x"); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("trash reachable via download: %d", r.StatusCode)
	}
	_ = lm
	lr, _ := http.Get(e.ts.URL + "/api/share/list")
	lb, _ := io.ReadAll(lr.Body)
	lr.Body.Close()
	if strings.Contains(string(lb), ".vr-trash") {
		t.Fatalf("listing shows the trash: %s", lb)
	}
	items := e.trashItems()
	if len(items) != 1 {
		t.Fatalf("trash items = %v", items)
	}
	sess := items[0].(map[string]any)["session"].(string)
	if code, m := e.post("/api/share/trash/restore", `{"session":"`+sess+`"}`); code != 200 {
		t.Fatalf("restore = %d %v", code, m)
	}
	if got := e.read("docs/a.txt"); got != "keep-me" {
		t.Fatalf("restored content = %q", got)
	}
	if len(e.trashItems()) != 0 {
		t.Fatal("restored item still listed")
	}
}

func TestRedesignD2RestoreRefusesOccupiedTarget(t *testing.T) {
	e := newShareEnv(t)
	e.upload("", "a.txt", "old", false)
	e.post("/api/share/delete", `{"path":"a.txt"}`)
	e.upload("", "a.txt", "new", false)
	sess := e.trashItems()[0].(map[string]any)["session"].(string)
	if code, m := e.post("/api/share/trash/restore", `{"session":"`+sess+`"}`); code != http.StatusConflict {
		t.Fatalf("restore over an occupied path = %d %v, want 409", code, m)
	}
	if e.read("a.txt") != "new" {
		t.Fatal("refused restore touched the live file")
	}
}

func TestRedesignD5ShareRetentionRemovesOnlyIndexedExpired(t *testing.T) {
	e := newShareEnv(t)
	e.upload("", "a.txt", "x", false)
	e.post("/api/share/delete", `{"path":"a.txt"}`)
	// An orphan session folder nobody recorded: must survive retention.
	orphan := filepath.Join(e.srv.shareTrashDir(), "20000101-000000-delete")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if n := e.srv.purgeShareTrash(time.Now()); n != 0 {
		t.Fatalf("fresh item purged: %d", n)
	}
	if n := e.srv.purgeShareTrash(time.Now().Add(31 * 24 * time.Hour)); n != 1 {
		t.Fatalf("expired indexed item not purged: %d", n)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("unindexed session folder was removed: %v", err)
	}
	if len(e.trashItems()) != 0 {
		t.Fatal("purged item still listed")
	}
}

// Review P1-1: when the final rename of a replacement fails, the old
// file goes back to its place and leaves no trash record behind.
func TestRedesignD3ReplaceFailureRestoresOldFile(t *testing.T) {
	e := newShareEnv(t)
	if code, _ := e.upload("", "a.txt", "old", false); code != http.StatusOK {
		t.Fatalf("first upload = %d", code)
	}
	orig := shareCommitRename
	shareCommitRename = func(string, string) error { return os.ErrPermission }
	defer func() { shareCommitRename = orig }()
	code, body := e.upload("", "a.txt", "new", true)
	if code != http.StatusInternalServerError || !strings.Contains(fmt.Sprint(body["error"]), "旧文件已放回原位") {
		t.Fatalf("failed replace = %d %v", code, body)
	}
	got, err := os.ReadFile(filepath.Join(e.cfg.Share.Root, "a.txt"))
	if err != nil || string(got) != "old" {
		t.Fatalf("old file not back in place: %q %v", got, err)
	}
	idx, err := e.srv.loadShareTrash()
	if err != nil || len(idx.Items) != 0 {
		t.Fatalf("trash still lists the undone replacement: %+v %v", idx.Items, err)
	}
}

// Review P2-1/P2-4: retention removes a session holding a read-only
// file; session names with a trailing dot or space are refused.
func TestRedesignD5PurgeReadOnlyAndSessionNames(t *testing.T) {
	e := newShareEnv(t)
	if code, _ := e.upload("", "ro.txt", "x", false); code != http.StatusOK {
		t.Fatal(code)
	}
	if err := os.Chmod(filepath.Join(e.cfg.Share.Root, "ro.txt"), 0o444); err != nil {
		t.Fatal(err)
	}
	if code, body := e.post("/api/share/delete", `{"path":"ro.txt"}`); code != http.StatusOK {
		t.Fatalf("delete = %d %v", code, body)
	}
	if n := e.srv.purgeShareTrash(time.Now().Add(40 * 24 * time.Hour)); n != 1 {
		t.Fatalf("purge removed %d, want 1", n)
	}
	for _, bad := range []string{"x.", "x ", "..", "a/b", `a\b`, "c:x"} {
		if isSafeTrashSession(bad) {
			t.Fatalf("isSafeTrashSession(%q) = true", bad)
		}
	}
}
