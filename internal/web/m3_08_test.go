// plan-0.8.0 M3 HTTP tests: §3 file management, §14 space backend,
// S1/S2 audit hardening and the self-password follow-up.
package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/audit"
)

const batchRel = "DEMO-演示项目/DEMO-BATCH-001"

func post(t *testing.T, srv *Server, path, body string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	return authedReq(t, srv, path, strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
}

// §3: mkdir at any level; level-3 whitelist; freeze interception.
func TestM3MkdirLevelsWhitelistAndFreeze(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// New project directly under the root, then a batch under it.
	rec := post(t, srv, "/api/mkdir", `{"path":"新项目"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("mkdir project = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/mkdir", `{"path":"新项目/B2026"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("mkdir batch = %d: %s", rec.Code, rec.Body.String())
	}
	// Level-3 creation obeys the type-name whitelist.
	rec = post(t, srv, "/api/mkdir", `{"path":"新项目/B2026/测试版本"}`, cookie, csrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mkdir bad type = %d, want 400", rec.Code)
	}
	rec = post(t, srv, "/api/mkdir", `{"path":"新项目/B2026/功能版本"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("mkdir type = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "新项目", "B2026", "功能版本")); err != nil {
		t.Fatal("created tree missing on disk")
	}
	// Case-variant sibling is a Windows-rules collision.
	rec = post(t, srv, "/api/mkdir", `{"path":"新项目/b2026"}`, cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("mkdir case-variant = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	// Inside a sealed layer, mkdir is freeze-refused.
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec = post(t, srv, "/api/mkdir", fmt.Sprintf(`{"path":%q}`, versionRel+"/新子目录"), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("mkdir in sealed layer = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

// §3: single-file delete (light confirmation) → trash → restore,
// with usage accounting moving both ways.
func TestFB2M3FSDeleteFileTrashRestore(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rel := versionRel + "/待删文件.bin"
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, bytes.Repeat([]byte("x"), 1234), 0o644); err != nil {
		t.Fatal(err)
	}
	// The startup calibration predates the file; recalibrate so the
	// usage baseline includes it.
	if err := srv.space.Calibrate(); err != nil {
		t.Fatal(err)
	}
	used0 := srv.space.Used()

	rec := post(t, srv, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, rel), cookie, csrf)
	prep := decodeJSON(t, rec)
	if prep["file_count"].(float64) != 1 || prep["total_size"].(float64) != 1234 {
		t.Fatalf("prepare = %v", prep)
	}
	rec = post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, rel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("fs delete = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatal("file still at original path after delete")
	}
	if got := srv.space.Used(); got != used0-1234 {
		t.Fatalf("used after delete = %d, want %d", got, used0-1234)
	}
	// It is listed in the trash and restores to the same path.
	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	items := decodeJSON(t, rec)["items"].([]any)
	var session string
	for _, it := range items {
		m := it.(map[string]any)
		if m["rel"] == rel {
			session = m["session"].(string)
		}
	}
	if session == "" {
		t.Fatalf("deleted file not in trash list: %v", items)
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatal("file not restored")
	}
	if got := srv.space.Used(); got != used0 {
		t.Fatalf("used after restore = %d, want %d", got, used0)
	}
}

// §3 boundaries: batch paths are refused here (space endpoints own
// them); a file inside a sealed layer stays undeletable.
func TestM3FSDeleteBoundaries(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q,"confirm_name":"DEMO-BATCH-001"}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("fs delete batch = %d, want 400 (route to space mgmt)", rec.Code)
	}
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec = post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, versionRel+"/说明.txt"), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("fs delete inside sealed layer = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

// §3/§9: the queue pre-flight flags existing files, intra-list
// Windows collisions and the reserved manifest name.
func TestM3UploadPrecheck(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	body := fmt.Sprintf(`{"targets":[%q,%q,%q,%q]}`,
		versionRel+"/说明.txt",         // exists
		versionRel+"/App.bin",        // clean
		versionRel+"/app.BIN",        // collides with the previous in-list
		versionRel+"/SHA256SUMS.txt") // reserved manifest name
	rec := post(t, srv, "/api/upload/precheck", body, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck = %d: %s", rec.Code, rec.Body.String())
	}
	items := decodeJSON(t, rec)["items"].([]any)
	if len(items) != 4 {
		t.Fatalf("items = %v", items)
	}
	m := map[string]map[string]any{}
	for _, it := range items {
		im := it.(map[string]any)
		m[im["target"].(string)] = im
	}
	if m[versionRel+"/说明.txt"]["exists"] != true || m[versionRel+"/说明.txt"]["conflict"] == nil {
		t.Fatalf("existing file not flagged: %v", m[versionRel+"/说明.txt"])
	}
	if m[versionRel+"/App.bin"]["ok"] != true {
		t.Fatalf("clean target flagged: %v", m[versionRel+"/App.bin"])
	}
	if m[versionRel+"/app.BIN"]["ok"] != false {
		t.Fatalf("in-list case collision not flagged: %v", m[versionRel+"/app.BIN"])
	}
	if m[versionRel+"/SHA256SUMS.txt"]["ok"] != false {
		t.Fatalf("manifest name not flagged: %v", m[versionRel+"/SHA256SUMS.txt"])
	}

	// R4-7 (traceability closure): a target that IS an existing
	// directory is reported per-item as blocked, and a case-variant
	// of an on-disk sibling is flagged too — the batch precheck
	// covers every conflict class item by item.
	body = fmt.Sprintf(`{"targets":[%q,%q]}`, versionRel, versionRel+"/说明.TXT")
	rec = post(t, srv, "/api/upload/precheck", body, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck (dir targets) = %d: %s", rec.Code, rec.Body.String())
	}
	items = decodeJSON(t, rec)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	m = map[string]map[string]any{}
	for _, it := range items {
		im := it.(map[string]any)
		m[im["target"].(string)] = im
	}
	dirItem := m[versionRel]
	if dirItem["ok"] != false || dirItem["state"] != "blocked" ||
		!strings.Contains(fmt.Sprint(dirItem["conflict"]), "同名文件夹") {
		t.Fatalf("existing-directory target not blocked per item (R4-7): %v", dirItem)
	}
	// The case-variant item must come back blocked with the
	// collision reason on EVERY platform: the commit path
	// refuses it (upload.checkCaseCollisions /
	// TestCaseCollisionRejected), so a "replaceable" verdict
	// here would promise a flow the commit then refuses. This
	// assertion failed on Windows CI before the precheck
	// fix: os.Stat resolved 说明.TXT to the on-disk 说明.txt
	// (case-insensitive filesystem) and short-circuited the
	// sibling scan — see the CI section of the defect-fix
	// report.
	txtItem := m[versionRel+"/说明.TXT"]
	if txtItem["ok"] != false || txtItem["state"] != "blocked" ||
		!strings.Contains(fmt.Sprint(txtItem["conflict"]), "说明.txt") {
		t.Fatalf("on-disk sibling case collision not flagged (R4-7): %v", txtItem)
	}
}

// §14.3/§14.6: reservation flow end to end — second reservation
// over the limit refused with numbers; a client bypassing the
// reservation is refused ad hoc; the reserved upload lands and
// converts.
func TestM3ReserveUploadFlowAndQuota(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	used0 := srv.space.Used()
	if _, _, err := srv.space.SetLimit(used0+1000, true); err != nil {
		t.Fatal(err)
	}
	target := versionRel + "/配额内.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":800}]}`, target), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sessionID := decodeJSON(t, rec)["session_id"].(string)

	// Second reservation (300 more) exceeds used+800+300 > +1000.
	rec = post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":300}]}`, versionRel+"/第二.bin"), cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("over-limit reserve = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if nums, _ := decodeJSON(t, rec)["numbers"].(map[string]any); nums == nil || nums["reserved"].(float64) != 800 {
		t.Fatalf("refusal numbers = %v", decodeJSON(t, rec))
	}
	// Ad-hoc (bypass) init of a 300-byte file is refused too.
	sha := fmt.Sprintf("%x", sha256.Sum256(bytes.Repeat([]byte("y"), 300)))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":300,"sha256":%q}`, versionRel+"/绕行.bin", sha), cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("ad-hoc over-limit init = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	// The reserved upload runs the normal chunk protocol and lands.
	content := bytes.Repeat([]byte("z"), 800)
	sha = fmt.Sprintf("%x", sha256.Sum256(content))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":800,"sha256":%q,"space_session":%q}`, target, sha, sessionID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserved init = %d: %s", rec.Code, rec.Body.String())
	}
	meta := decodeJSON(t, rec)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", meta["upload_id"]),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/upload/complete",
		fmt.Sprintf(`{"upload_id":%q}`, meta["upload_id"]), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.Used(); got != used0+800 {
		t.Fatalf("used after landed = %d, want %d", got, used0+800)
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("reservation not settled: %d", got)
	}
}

// §14.1: the limit endpoint is admin-only at the handler too, and
// saving below current usage succeeds with the warning flag.
func TestS1401M3SpaceLimitAdminAndBelowUsageWarning(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/space/limit", `{"limit_gb": 10}`, cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager setting limit = %d, want 403", rec.Code)
	}
	promoteTestAdmin(t, srv)
	rec = post(t, srv, "/api/space/limit", `{"limit_gb": 0.000000001}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin setting tiny limit = %d: %s", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["below_usage"] != true {
		t.Fatalf("below-usage warning missing: %s", rec.Body.String())
	}
	rec = post(t, srv, "/api/space/status", `{}`, cookie, csrf)
	st := decodeJSON(t, rec)
	if st["alert"] != "over" || st["limit_set"] != true {
		t.Fatalf("status after tiny limit = %v", st)
	}
}

// §14.4 (sealed-layer exception): a batch containing a SEALED layer
// deletes fine; its archive record is kept; restore brings the
// layer back UNSEALED with history intact.
func TestM3DeleteBatchWithSealedLayerAndRestore(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec := post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q],"confirm":"DEMO-BATCH-001"}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-batches = %d: %s", rec.Code, rec.Body.String())
	}
	if res := decodeJSON(t, rec)["results"].(map[string]any); res[batchRel] != "ok" {
		t.Fatalf("delete results = %v", res)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(batchRel))); !os.IsNotExist(err) {
		t.Fatal("batch dir still present after delete")
	}
	// Archive record present in the status payload.
	rec = post(t, srv, "/api/space/status", `{}`, cookie, csrf)
	archives := decodeJSON(t, rec)["archives"].([]any)
	if len(archives) != 1 || archives[0].(map[string]any)["kind"] != "batch" {
		t.Fatalf("archives = %v", archives)
	}
	// Restore: the layer comes back unsealed, history preserved.
	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	items := decodeJSON(t, rec)["items"].([]any)
	var session string
	for _, it := range items {
		m := it.(map[string]any)
		if m["rel"] == batchRel {
			session = m["session"].(string)
		}
	}
	if session == "" {
		t.Fatalf("batch not in trash: %v", items)
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore batch = %d: %s", rec.Code, rec.Body.String())
	}
	st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if st["state"] == "sealed" {
		t.Fatalf("restored layer must be unsealed, got %v", st["state"])
	}
	rec = post(t, srv, "/api/seal/history", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
	hist := decodeJSON(t, rec)["history"].([]any)
	if len(hist) < 2 {
		t.Fatalf("history after restore = %v, want seal + voided events kept", hist)
	}
}

// §14.4: a live reservation pointing at the batch blocks deletion.
// (Expectation updated in the 0.8.2 confirmation batch: decision
// replaced the per-item results answer with the
// whole-batch refusal — 409 batch_blocked carrying the blocked
// list; the batch is not deleted.)
func TestS1414M3DeleteBatchBlockedByReservation(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":10}]}`, versionRel+"/进行中.bin"), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q],"confirm":"DEMO-BATCH-001"}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete with live reservation = %d, want 409 batch_blocked: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["code"] != "batch_blocked" {
		t.Fatalf("refusal code = %v, want batch_blocked", body["code"])
	}
	blocked := body["blocked"].([]any)
	if len(blocked) != 1 || blocked[0].(map[string]any)["path"] != batchRel ||
		!strings.Contains(blocked[0].(map[string]any)["reason"].(string), "上传会话") {
		t.Fatalf("blocked list = %v, want the batch with the upload-session reason", blocked)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(batchRel))); err != nil {
		t.Fatal("batch vanished despite the refusal")
	}
}

// §14.4: single-layer delete with heavy confirmation; sealed layer
// included via the same exception.
func TestS1415M3DeleteSealedLayer(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec := post(t, srv, "/api/space/delete-layer",
		fmt.Sprintf(`{"path":%q,"confirm":"错的"}`, layerRelOf), cookie, csrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete-layer wrong confirm = %d, want 400", rec.Code)
	}
	rec = post(t, srv, "/api/space/delete-layer",
		fmt.Sprintf(`{"path":%q,"confirm":"正式版本"}`, layerRelOf), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-layer = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(layerRelOf))); !os.IsNotExist(err) {
		t.Fatal("sealed layer still present after delete")
	}
}

// §13.5.1: trash empty is sysadmin-only.
func TestPM08M3TrashEmptyAdminOnly(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rec := post(t, srv, "/api/trash/empty", `{}`, cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager empty trash = %d, want 403", rec.Code)
	}
	promoteTestAdmin(t, srv)
	rec = post(t, srv, "/api/trash/empty", `{"confirm":"删除"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin empty trash = %d: %s", rec.Code, rec.Body.String())
	}
}

// follow-up: 5 consecutive wrong current passwords on the
// self-service change destroy the session (only that session).
func TestM3SelfPasswordSessionRateLimit(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	for i := 1; i <= 5; i++ {
		rec := post(t, srv, "/api/account/password",
			`{"current_password":"错错错错错错错错","new_password":"新密码-password-1"}`, cookie, csrf)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong current #%d = %d: %s", i, rec.Code, rec.Body.String())
		}
		if i == 5 && !strings.Contains(rec.Body.String(), "会话已失效") {
			t.Fatalf("5th wrong current must kill the session: %s", rec.Body.String())
		}
	}
	// The session is dead: a guarded call now 401s.
	rec := post(t, srv, "/api/space/status", `{}`, cookie, csrf)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("call after session kill = %d, want 401", rec.Code)
	}
}

// S1: a display name containing a space cannot shift the audit
// fields. (0.8.2, S8-1 /: audit lines are JSON
// now, so the name rides verbatim in its own field — the old
// backslash-escaping assertion is replaced by a structural one:
// the record parses, its name field is exactly 李 四, and the
// reader returns it intact.)
func TestN12M3AuditNameEscaping(t *testing.T) {
	srv, _, dataDir := newM2Server(t, "")
	// Give the fixture account a display name containing a space
	// (names are frozen into the audit line at action time).
	if err := srv.Users().SetDisplayName(m2User, "李 四"); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rec := post(t, srv, "/api/mkdir", `{"path":"DEMO-USER-B的项目"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("mkdir by demo-user-b = %d: %s", rec.Code, rec.Body.String())
	}
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	if len(logs) == 0 {
		t.Fatal("no audit log")
	}
	data, _ := os.ReadFile(logs[0])
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var rec struct {
			Login string `json:"login"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err == nil &&
			rec.Login == m2User && rec.Name == "李 四" {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit log carries no JSON record with the spaced name intact:\n%s", data)
	}
	entries, total, err := audit.ReadEntries(filepath.Join(dataDir, "logs"), audit.Filter{})
	if err != nil || total == 0 {
		t.Fatalf("read back audit: total=%d err=%v", total, err)
	}
	roundTrip := false
	for _, e := range entries {
		if e.Name == "李 四" && !e.Legacy {
			roundTrip = true
		}
	}
	if !roundTrip {
		t.Fatalf("reader does not return the spaced name intact: %+v", entries)
	}
}

// S2: after the per-source limiter kicks in, suppressed login
// rejections aggregate into ONE summary line per flush window.
func TestM3RejectAuditAggregation(t *testing.T) {
	srv, _, dataDir := newM2Server(t, "")
	// 25 failed logins from the default test IP with distinct
	// unknown usernames: the source threshold (20) blocks the IP,
	// the remaining 5 attempts are audit-suppressed.
	for i := 0; i < 25; i++ {
		loginFrom(t, srv, fmt.Sprintf("ghost%02d", i), "wrong-password", "192.0.2.1")
	}
	srv.flushRejectAgg()
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	if len(logs) == 0 {
		t.Fatal("no audit log")
	}
	data, _ := os.ReadFile(logs[0])
	summaries := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "登录失败汇总") {
			summaries++
			if !strings.Contains(line, "共 5 次") {
				t.Fatalf("summary line lacks the aggregated count: %q", line)
			}
		}
	}
	if summaries != 1 {
		t.Fatalf("summary lines = %d, want exactly 1:\n%s", summaries, data)
	}
}
