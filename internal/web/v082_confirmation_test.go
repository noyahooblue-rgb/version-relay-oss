package web

// 0.8.2 confirmation batch — the two walkthrough
// confirmations (4-1 delete-preview blockers, 5-1 project
// delete) plus the audit field unification. All fixtures are
// fictional.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// blockerCodes extracts the code set from a decoded preview's
// blockers array.
func blockerCodes(t *testing.T, pv map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, b := range pv["blockers"].([]any) {
		m := b.(map[string]any)
		code, _ := m["code"].(string)
		text, _ := m["text"].(string)
		if code == "" || text == "" {
			t.Fatalf("blocker lacks code/text: %v", m)
		}
		if _, ok := errorCodes[code]; !ok {
			t.Fatalf("blocker code %q is not in the errcodes registry", code)
		}
		out[code] = text
	}
	return out
}

// 4-1: the unified delete preview carries the frozen-layer
// single-item class for BOTH a version folder and a plain file
// inside a sealed layer, coded "sealed" — and the real fs
// delete answers the same code (403 sealed), so the preview and
// the delete agree.
func TestYF2V082ConfirmFrozenLayerPreviewBlockers(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	// Version folder prepare: redesign v2 D7 — a plainly sealed layer
	// is no blocker for a whole version folder (the delete reseals
	// itself); the preview says so instead.
	rec := post(t, srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, versionRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("version prepare = %d: %s", rec.Code, rec.Body.String())
	}
	pv := decodeJSON(t, rec)["preview"].(map[string]any)
	codes := blockerCodes(t, pv)
	if _, ok := codes["sealed"]; ok || pv["reseal_note"] == nil {
		t.Fatalf("version preview in a sealed layer = %v, want no sealed blocker and a reseal note", pv)
	}

	// Plain file inside the sealed layer: fs prepare preview
	// carries the frozen-layer blocker with code "sealed".
	fileRel := versionRel + "/说明.txt"
	rec = post(t, srv, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, fileRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("fs prepare = %d: %s", rec.Code, rec.Body.String())
	}
	pv = decodeJSON(t, rec)["preview"].(map[string]any)
	codes = blockerCodes(t, pv)
	if _, ok := codes["sealed"]; !ok {
		t.Fatalf("fs file preview blockers = %v, want a sealed-coded frozen-layer blocker", pv["blockers"])
	}

	// The real delete agrees: 403 with code "sealed".
	rec = post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, fileRel), cookie, csrf)
	if rec.Code != http.StatusForbidden || decodeJSON(t, rec)["code"] != "sealed" {
		t.Fatalf("real fs delete in frozen layer = %d: %s, want 403 sealed", rec.Code, rec.Body.String())
	}

	// Control: the same file in an UNsealed layer previews with
	// no blockers at all.
	srv2, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv2)
	cookie2 := login(t, srv2)
	csrf2 := csrfFor(t, srv2, cookie2)
	rec = post(t, srv2, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, fileRel), cookie2, csrf2)
	pv = decodeJSON(t, rec)["preview"].(map[string]any)
	if len(pv["blockers"].([]any)) != 0 {
		t.Fatalf("unsealed file preview blockers = %v, want none", pv["blockers"])
	}
}

// 5-2 test 1 + S5-4: the space preview marks the blocked batch
// (blockers carry the delete_blocked code), size_bytes is the
// logical size (sum of file content bytes from a live walk),
// and total_bytes / used_after_bytes count ONLY deletable items.
func TestV082ConfirmDeletePreviewTotalsDeletableOnly(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root) // one 1-byte file
	blockBatchWithReservation(t, srv, cookie, csrf)

	rec := post(t, srv, "/api/space/delete-preview",
		fmt.Sprintf(`{"batches":[%q,%q]}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-preview = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	rows := map[string]map[string]any{}
	for _, r := range body["batches"].([]any) {
		m := r.(map[string]any)
		rows[m["rel"].(string)] = m
	}
	blockedRow := rows[batchRel]
	if len(blockedRow["blockers"].([]any)) == 0 {
		t.Fatalf("blocked batch row has no blockers: %v", blockedRow)
	}
	if c := blockerCodes(t, blockedRow); c["delete_blocked"] == "" {
		t.Fatalf("blocked batch blockers = %v, want a delete_blocked-coded entry", blockedRow["blockers"])
	}
	// Logical size: the free batch holds exactly one 1-byte file.
	if got := int64(rows[freeBatch]["size_bytes"].(float64)); got != 1 {
		t.Fatalf("free batch size_bytes = %d, want 1 (logical bytes)", got)
	}
	// The headline total counts only the deletable batch.
	if got := int64(body["total_bytes"].(float64)); got != 1 {
		t.Fatalf("total_bytes = %d, want 1 (deletable items only)", got)
	}
	used := int64(body["used_bytes"].(float64))
	after := int64(body["used_after_bytes"].(float64))
	if after != used-1 {
		t.Fatalf("used_after_bytes = %d, want used(%d) - 1", after, used)
	}
}

// 5-1②: the blocker judgment is re-run inside the lock
// manager's critical section — calling the move directly (past
// the handler's pre-flight check) with a live reservation under
// the project still refuses, and the project stays put.
func TestV082ConfirmDeleteProjectRecheckInsideCriticalSection(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	blockBatchWithReservation(t, srv, cookie, csrf)

	ac := &authContext{User: "direct-tester", Name: "直接调用（示例）"}
	err := srv.moveBatchOrLayerToTrash(ac, "192.0.2.1", "DEMO-演示项目", "project")
	if err == nil || !strings.Contains(err.Error(), "上传会话") {
		t.Fatalf("direct move under a live reservation = %v, want the in-lock blocker refusal", err)
	}
	if _, serr := os.Stat(filepath.Join(root, "DEMO-演示项目")); serr != nil {
		t.Fatal("project directory moved despite the in-lock refusal")
	}
}

// 5-1①: delete-project takes the same guardWrite permission as
// delete-batches — a system administrator (not only the version
// manager fixture login) can delete a project.
func TestV082ConfirmDeleteProjectAdminRole(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	projectRel := "DEMO-演示项目"
	rec := post(t, srv, "/api/space/delete-project",
		fmt.Sprintf(`{"path":%q,"confirm":%q}`, projectRel, projectRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin delete-project = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(projectRel))); !os.IsNotExist(err) {
		t.Fatal("project dir still present after admin delete")
	}
}

// 5-1④ (restore side): restoring a deleted project while a
// same-name project exists at the original location is refused
// (409); once the occupant is gone the restore succeeds and
// the layer comes back unsealed. (The restore's quota and disk
// gates are covered by space.TestCheckRestoreShortfall,
// space.TestCheckRestoreDiskWatermark and
// TestM3R5RestoreDiskCheckAndManagerRole.)
func TestV082ConfirmRestoreRefusesSameName(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	projectRel := "DEMO-演示项目"

	rec := post(t, srv, "/api/space/delete-project",
		fmt.Sprintf(`{"path":%q,"confirm":%q}`, projectRel, projectRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-project = %d: %s", rec.Code, rec.Body.String())
	}
	// A new same-name project appears at the original location.
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(projectRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	items := decodeJSON(t, rec)["items"].([]any)
	var session string
	for _, it := range items {
		if m := it.(map[string]any); m["rel"] == projectRel {
			session = m["session"].(string)
		}
	}
	if session == "" {
		t.Fatalf("project not in trash: %v", items)
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "已存在同名") {
		t.Fatalf("restore over same-name occupant = %d: %s, want 409 naming the conflict", rec.Code, rec.Body.String())
	}
	// Remove the occupant; the restore now succeeds.
	if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(projectRel))); err != nil {
		t.Fatal(err)
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore after clearing the occupant = %d: %s", rec.Code, rec.Body.String())
	}
	if st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf); st["state"] == "sealed" {
		t.Fatal("restored project's layer must be unsealed")
	}
}

// Audit field unification: the list response names the entry
// fields login / object — the same names the JSON log line
// carries — and no longer emits user / path.
func TestV082ConfirmAuditListFieldNames(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	now := time.Now()
	line := fmt.Sprintf("{\"time\":%q,\"login\":\"carol\",\"name\":\"卡罗（示例）\",\"ip\":\"192.0.2.12\",\"action\":\"封版\",\"object\":\"DEMO-演示项目/20261016/功能版本\",\"result\":\"成功\"}\n",
		now.Add(-time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(srv.auditDir, "audit-"+now.Format("2006-01-02")+".log"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/admin/audit/list", `{"action":"封版"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit list = %d: %s", rec.Code, rec.Body.String())
	}
	entries := decodeJSON(t, rec)["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("entries = %v, want the seeded JSON line only", entries)
	}
	e := entries[0].(map[string]any)
	if e["login"] != "carol" || e["object"] != "DEMO-演示项目/20261016/功能版本" {
		t.Fatalf("entry fields = %v, want login/object populated", e)
	}
	if _, bad := e["user"]; bad {
		t.Fatalf("entry still carries the old \"user\" field: %v", e)
	}
	if _, bad := e["path"]; bad {
		t.Fatalf("entry still carries the old \"path\" field: %v", e)
	}
}
