package web

// 0.8.2 backend batch, web layer: F4 delete preview, F5 audit
// viewer, Q3 unfinished-upload list. All fixtures are fictional.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func postJSON(t *testing.T, srv *Server, path, body string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	return adminCall(t, srv, path, body, cookie, csrf)
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("response is not JSON: %v (body %q)", err, rec.Body.String())
	}
}

// ---------- F5: audit viewer ----------

func TestF5V082AdminAuditList(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// Seed two audit lines by hand (fictional users/paths); the
	// timestamps must fall inside the viewer's default 7-day window.
	now := time.Now()
	lines := fmt.Sprintf("%s alice DEMO-USER-A 192.0.2.10 封版 DEMO-演示项目/20261016/功能版本 成功\n%s bob DEMO-USER-B 192.0.2.11 解封 DEMO-演示项目/20261016/功能版本 成功\n",
		now.Add(-time.Hour).Format(time.RFC3339),
		now.Add(-30*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(srv.auditDir, "audit-"+now.Format("2006-01-02")+".log"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	// No filter: the seeded lines come back (plus the login line
	// the fixture login itself wrote — filtered out below).
	rec := postJSON(t, srv, "/api/admin/audit/list", `{"action":"封版"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit list = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Entries []struct {
			Login  string `json:"login"`
			Name   string `json:"name"`
			Action string `json:"action"`
			Object string `json:"object"`
			Result string `json:"result"`
		} `json:"entries"`
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	decodeBody(t, rec, &resp)
	if resp.Total != 1 || len(resp.Entries) != 1 {
		t.Fatalf("action=封版: total = %d entries = %d, want 1/1", resp.Total, len(resp.Entries))
	}
	e := resp.Entries[0]
	if e.Login != "alice" || e.Name != "DEMO-USER-A" || e.Action != "封版" || e.Object != "DEMO-演示项目/20261016/功能版本" || e.Result != "成功" {
		t.Fatalf("audit entry = %+v, want the seeded 封版 line", e)
	}
	if resp.Truncated {
		t.Fatal("truncated must be false for a 1-row page")
	}

	// User filter.
	rec = postJSON(t, srv, "/api/admin/audit/list", `{"user":"bob"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit list user=bob = %d: %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec, &resp)
	if resp.Total != 1 || resp.Entries[0].Login != "bob" {
		t.Fatalf("user=bob: total = %d, want the single bob line", resp.Total)
	}

	// A version manager (not sysadmin) is refused.
	srv2, _, _ := newM2Server(t, "")
	cookie2 := login(t, srv2)
	csrf2 := csrfFor(t, srv2, cookie2)
	rec = postJSON(t, srv2, "/api/admin/audit/list", `{}`, cookie2, csrf2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager audit list = %d, want 403", rec.Code)
	}

	// Anonymous is refused.
	rec = doReq(t, srv, http.MethodPost, "/api/admin/audit/list", strings.NewReader(`{}`),
		map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous audit list = %d, want 401", rec.Code)
	}
}

// ---------- F4: delete preview ----------

func TestS1411V082SpaceDeletePreview(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := postJSON(t, srv, "/api/space/delete-preview", `{"batches":["DEMO-演示项目/DEMO-BATCH-001"]}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete preview = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Batches []struct {
			Rel       string   `json:"rel"`
			SizeBytes int64    `json:"size_bytes"`
			Layers    []string `json:"layers"`
			Blocker   string   `json:"blocker"`
		} `json:"batches"`
		TotalBytes int64 `json:"total_bytes"`
		QuotaBytes int64 `json:"quota_bytes"`
		QuotaSet   bool  `json:"quota_set"`
	}
	decodeBody(t, rec, &resp)
	if len(resp.Batches) != 1 {
		t.Fatalf("batches = %d, want 1", len(resp.Batches))
	}
	b := resp.Batches[0]
	if b.SizeBytes < 7 {
		t.Fatalf("batch size = %d, want >= 7 (the fixture 说明.txt)", b.SizeBytes)
	}
	if len(b.Layers) != 1 || b.Layers[0] != "DEMO-演示项目/DEMO-BATCH-001/正式版本" {
		t.Fatalf("layers = %v, want the single 正式版本 layer", b.Layers)
	}
	if b.Blocker != "" {
		t.Fatalf("blocker = %q, want empty (nothing blocks this fixture batch)", b.Blocker)
	}
	if resp.TotalBytes != b.SizeBytes {
		t.Fatalf("total_bytes = %d, want %d", resp.TotalBytes, b.SizeBytes)
	}
	if resp.QuotaSet {
		t.Fatal("quota_set must be false: the fixture sets no storage limit")
	}

	// An illegal path (here: deeper than a type layer) previews
	// as blocked, never as deletable. (A 1-segment project path
	// is NOT illegal since the p3 integration — it previews as
	// a project row; see TestV082P3DeletePreviewLayerAndProject.)
	rec = postJSON(t, srv, "/api/space/delete-preview", `{"batches":["DEMO-演示项目/DEMO-BATCH-001/正式版本/多余层级"]}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete preview (illegal) = %d: %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec, &resp)
	if len(resp.Batches) != 1 || resp.Batches[0].Blocker == "" {
		t.Fatalf("illegal batch must preview with a blocker: %+v", resp.Batches)
	}

	// Empty selection is a 400.
	rec = postJSON(t, srv, "/api/space/delete-preview", `{"batches":[]}`, cookie, csrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty delete preview = %d, want 400", rec.Code)
	}
}

// ---------- Q3: unfinished uploads ----------

func TestV082UploadUnfinished(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// No sessions yet.
	rec := postJSON(t, srv, "/api/upload/unfinished", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("unfinished (empty) = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Sessions []struct {
			UploadID string `json:"upload_id"`
			Target   string `json:"target"`
			State    string `json:"state"`
		} `json:"sessions"`
		Count int `json:"count"`
	}
	decodeBody(t, rec, &resp)
	if resp.Count != 0 || len(resp.Sessions) != 0 {
		t.Fatalf("unfinished (empty) = %+v, want count 0", resp)
	}

	// Open one session (implicit reservation, no space session).
	target := versionRel + "/new.bin"
	rec = postJSON(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":100,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}`, target),
		cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload init = %d: %s", rec.Code, rec.Body.String())
	}
	var initResp struct {
		UploadID string `json:"upload_id"`
	}
	decodeBody(t, rec, &initResp)
	if initResp.UploadID == "" {
		t.Fatal("upload init returned no upload_id")
	}

	rec = postJSON(t, srv, "/api/upload/unfinished", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("unfinished = %d: %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec, &resp)
	if resp.Count != 1 || len(resp.Sessions) != 1 {
		t.Fatalf("unfinished = %+v, want exactly the one open session", resp)
	}
	if resp.Sessions[0].UploadID != initResp.UploadID || resp.Sessions[0].Target != target || resp.Sessions[0].State != "active" {
		t.Fatalf("unfinished session = %+v, want the init session", resp.Sessions[0])
	}

	// Aborting drops it from the list.
	rec = postJSON(t, srv, "/api/upload/abort", fmt.Sprintf(`{"upload_id":%q}`, initResp.UploadID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload abort = %d: %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, srv, "/api/upload/unfinished", `{}`, cookie, csrf)
	decodeBody(t, rec, &resp)
	if resp.Count != 0 {
		t.Fatalf("unfinished after abort = %d, want 0", resp.Count)
	}
}
