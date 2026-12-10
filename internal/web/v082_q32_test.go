package web

// 0.8.2 Q3-2 + closing confirmations:
//   - POST /api/upload/unfinished rows carry resumable/reason
//     (contract §2.4 Q3-2): resumable, layer sealed / sealing /
//     abnormal, batch deleted, reservation expired, temp file
//     cleaned. (Session expiry is covered at the manager level
//     by TestV082ListUnfinished in internal/upload: an expired
//     session never reaches this list at all — Q3-1.)
//   - Batch-delete move phase: each moved batch is audited
//     individually, a project move audits every batch under it,
//     a failed move audits a failure line, and the space
//     counters drop exactly the batches actually moved.
//
// All fixtures are fictional.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const q32SHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

type q32Row struct {
	UploadID   string `json:"upload_id"`
	Target     string `json:"target"`
	LastActive string `json:"last_active"`
	Resumable  bool   `json:"resumable"`
	Reason     string `json:"reason"`
}

func q32Init(t *testing.T, srv *Server, cookie *http.Cookie, csrf, target string) string {
	t.Helper()
	rec := postJSON(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":100,"sha256":%q}`, target, q32SHA), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload init %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	var resp struct {
		UploadID string `json:"upload_id"`
	}
	decodeBody(t, rec, &resp)
	if resp.UploadID == "" {
		t.Fatal("upload init returned no upload_id")
	}
	return resp.UploadID
}

func q32Unfinished(t *testing.T, srv *Server, cookie *http.Cookie, csrf string) []q32Row {
	t.Helper()
	rec := postJSON(t, srv, "/api/upload/unfinished", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("unfinished = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Sessions []q32Row `json:"sessions"`
		Count    int      `json:"count"`
	}
	decodeBody(t, rec, &resp)
	if resp.Count != len(resp.Sessions) {
		t.Fatalf("unfinished count = %d but %d rows", resp.Count, len(resp.Sessions))
	}
	return resp.Sessions
}

func q32RowFor(t *testing.T, rows []q32Row, target string) q32Row {
	t.Helper()
	for _, r := range rows {
		if r.Target == target {
			return r
		}
	}
	t.Fatalf("no unfinished row for %s in %+v", target, rows)
	return q32Row{}
}

// ---------- Q3-2: resumable / reason ----------

func TestV082Q32UnfinishedResumableSealedAbnormal(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/续传测试.bin"
	q32Init(t, srv, cookie, csrf, target)

	// Fresh session on an unsealed layer: resumable, no reason,
	// last_active present.
	row := q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if !row.Resumable || row.Reason != "" {
		t.Fatalf("fresh session = %+v, want resumable with empty reason", row)
	}
	if row.LastActive == "" {
		t.Fatal("unfinished row carries no last_active")
	}

	// Seal the governing layer: the still-open session becomes
	// non-resumable with the sealed reason.
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	row = q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if row.Resumable || row.Reason != "目标层已封版" {
		t.Fatalf("sealed-layer session = %+v, want 目标层已封版", row)
	}

	// Drive the layer abnormal (tamper + failed verify): the
	// reason switches to the abnormal one.
	fixture := filepath.Join(root, filepath.FromSlash(versionRel), "说明.txt")
	fi, err := os.Stat(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fixture, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture, []byte("被动过手脚的内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fixture, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/verify", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("verify start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollSealTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" || done["diff"].(map[string]any)["ok"] == true {
		t.Fatalf("verify = %v, want a failed (tamper) verify", done)
	}
	if st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf); st["state"] != "abnormal" {
		t.Fatalf("layer state = %v, want abnormal", st["state"])
	}
	row = q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if row.Resumable || row.Reason != "目标层封版异常" {
		t.Fatalf("abnormal-layer session = %+v, want 目标层封版异常", row)
	}
}

func TestV082Q32UnfinishedSealingReason(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/封版中测试.bin"
	q32Init(t, srv, cookie, csrf, target)

	// Hold the seal inside its hash pass so the layer sits in
	// the sealing state while we ask (pattern from
	// TestM3SealingRefusesCommit).
	hashing := make(chan struct{})
	release := make(chan struct{})
	var hashOnce, relOnce sync.Once
	releaseHook := func() { relOnce.Do(func() { close(release) }) }
	defer releaseHook()
	srv.Seals().SetHashHook(func() {
		hashOnce.Do(func() { close(hashing) })
		<-release
	})
	defer srv.Seals().SetHashHook(nil)

	rec := authedReq(t, srv, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("seal start = %d: %s", rec.Code, rec.Body.String())
	}
	taskID := decodeJSON(t, rec)["task_id"].(string)
	select {
	case <-hashing:
	case <-time.After(30 * time.Second):
		t.Fatal("seal never reached the hash pass")
	}
	if st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf); st["state"] != "sealing" {
		t.Fatalf("layer state mid-hash = %v, want sealing", st["state"])
	}
	row := q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if row.Resumable || row.Reason != "目标层封版中" {
		t.Fatalf("sealing-layer session = %+v, want 目标层封版中", row)
	}
	releaseHook()
	if done := pollSealTask(t, srv, cookie, csrf, taskID); done["state"] != "done" {
		t.Fatalf("seal task after release = %v", done)
	}
}

func TestV082Q32UnfinishedBatchDeleted(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)
	target := freeBatch + "/正式版本/V2.0.0-demo/x.bin"
	q32Init(t, srv, cookie, csrf, target)
	if row := q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target); !row.Resumable {
		t.Fatalf("session before batch removal = %+v, want resumable", row)
	}
	// The batch directory vanishes out of band (in-band deletes
	// are blocked by the live session itself).
	if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(freeBatch))); err != nil {
		t.Fatal(err)
	}
	row := q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if row.Resumable || row.Reason != "目标批次已删除" {
		t.Fatalf("batch-deleted session = %+v, want 目标批次已删除", row)
	}
}

func TestV082Q32UnfinishedReservationExpired(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/预留过期测试.bin"
	id := q32Init(t, srv, cookie, csrf, target)
	meta, err := srv.uploads.Status(id, m2User)
	if err != nil {
		t.Fatal(err)
	}
	if meta.SpaceID == "" {
		t.Fatal("init session carries no space reservation id")
	}
	// Drop ONLY the reservation record (the production expiry
	// path also aborts the session — Q3-1 — so this constructs
	// the belt-and-braces case of a meta outliving it).
	srv.space.AbortReservation(meta.SpaceID)
	row := q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if row.Resumable || row.Reason != "预留已过期" {
		t.Fatalf("reservation-expired session = %+v, want 预留已过期", row)
	}
}

func TestV082Q32UnfinishedTempCleaned(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/临时文件测试.bin"
	q32Init(t, srv, cookie, csrf, target)
	parts, _ := filepath.Glob(filepath.Join(srv.cfg.Storage.TmpDir, "*.part"))
	if len(parts) != 1 {
		t.Fatalf("part files = %v, want exactly the one session temp", parts)
	}
	// The live session holds its .part open by design (the
	// handle is the session's working file), and on Windows an
	// open handle blocks deletion outright — unlinking an open
	// file only works on Linux. Release the handles the way
	// shutdown does (Manager.Close keeps every session and its
	// meta; only the handles go), then remove the file out from
	// under the surviving session.
	srv.uploads.Close()
	if err := os.Remove(parts[0]); err != nil {
		t.Fatal(err)
	}
	row := q32RowFor(t, q32Unfinished(t, srv, cookie, csrf), target)
	if row.Resumable || row.Reason != "临时文件已清除" {
		t.Fatalf("temp-cleaned session = %+v, want 临时文件已清除", row)
	}
}

// ---------- move phase: per-batch audit + quota ----------

func q32AuditEntries(t *testing.T, srv *Server) []map[string]any {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(srv.auditDir, "audit-*.log"))
	var out []map[string]any
	for _, p := range logs {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var e map[string]any
			if err := json.Unmarshal([]byte(line), &e); err == nil {
				out = append(out, e)
			}
		}
	}
	return out
}

func q32CountAudit(entries []map[string]any, action, object, resultPart string) int {
	n := 0
	for _, e := range entries {
		if e["action"] == action && e["object"] == object &&
			strings.Contains(fmt.Sprint(e["result"]), resultPart) {
			n++
		}
	}
	return n
}

func q32DirSize(t *testing.T, root, rel string) int64 {
	t.Helper()
	size, err := dirSize(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return size
}

func TestV082Q32DeleteBatchesPerBatchAuditAndQuota(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)
	sizeA := q32DirSize(t, root, batchRel)
	sizeB := q32DirSize(t, root, freeBatch)
	// The seeded batch was written straight to disk after
	// startup; put its bytes on the space books so the quota
	// arithmetic below is exact.
	srv.space.AddUsage(freeBatch, sizeB)
	used0 := srv.space.Used()

	rec := postJSON(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q,%q],"confirm":"删除"}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-batches = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results map[string]string `json:"results"`
	}
	decodeBody(t, rec, &resp)
	if resp.Results[batchRel] != "ok" || resp.Results[freeBatch] != "ok" {
		t.Fatalf("results = %v, want both ok", resp.Results)
	}
	// One success audit line per batch, naming that batch.
	entries := q32AuditEntries(t, srv)
	if n := q32CountAudit(entries, "删除批次", batchRel, "成功"); n != 1 {
		t.Fatalf("audit 删除批次/%s success lines = %d, want 1", batchRel, n)
	}
	if n := q32CountAudit(entries, "删除批次", freeBatch, "成功"); n != 1 {
		t.Fatalf("audit 删除批次/%s success lines = %d, want 1", freeBatch, n)
	}
	// Quota drops by exactly the two moved batches' walked sizes.
	if got := srv.space.Used(); got != used0-sizeA-sizeB {
		t.Fatalf("used after delete = %d, want %d (drop = moved batches only)", got, used0-sizeA-sizeB)
	}
	for _, bs := range srv.space.Batches() {
		if bs.Rel == batchRel || bs.Rel == freeBatch {
			t.Fatalf("batch counter survived its delete: %+v", bs)
		}
	}
}

func TestV082Q32DeleteBatchesMoveFailureAuditAndQuota(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)
	used0 := srv.space.Used()

	// Break the trash area so every move fails (same trick as
	// TestM3LegacyReleaseCountInDeleteFailure).
	broken := filepath.Join(t.TempDir(), "trash-is-a-file")
	if err := os.WriteFile(broken, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.trashDir = broken

	rec := postJSON(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q,%q],"confirm":"删除"}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-batches = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results map[string]string `json:"results"`
	}
	decodeBody(t, rec, &resp)
	for _, b := range []string{batchRel, freeBatch} {
		if resp.Results[b] == "" || resp.Results[b] == "ok" {
			t.Fatalf("results[%s] = %q, want a move failure", b, resp.Results[b])
		}
	}
	// Each failed batch still gets its own audit line (失败）,
	// and no success line exists.
	entries := q32AuditEntries(t, srv)
	for _, b := range []string{batchRel, freeBatch} {
		if n := q32CountAudit(entries, "删除批次", b, "失败"); n != 1 {
			t.Fatalf("audit 删除批次/%s failure lines = %d, want 1", b, n)
		}
		if n := q32CountAudit(entries, "删除批次", b, "成功"); n != 0 {
			t.Fatalf("audit 删除批次/%s success lines = %d, want 0", b, n)
		}
	}
	// Nothing moved: quota untouched, directories intact.
	if got := srv.space.Used(); got != used0 {
		t.Fatalf("used after failed delete = %d, want unchanged %d", got, used0)
	}
	for _, b := range []string{batchRel, freeBatch} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(b))); err != nil {
			t.Fatalf("batch dir vanished despite the failed move: %v", err)
		}
	}
}

func TestV082Q32DeleteProjectPerBatchAuditAndQuota(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)
	sizeA := q32DirSize(t, root, batchRel)
	sizeB := q32DirSize(t, root, freeBatch)
	srv.space.AddUsage(freeBatch, sizeB)
	used0 := srv.space.Used()
	projectRel := "DEMO-演示项目"

	rec := post(t, srv, "/api/space/delete-project",
		fmt.Sprintf(`{"path":%q,"confirm":%q}`, projectRel, projectRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-project = %d: %s", rec.Code, rec.Body.String())
	}
	entries := q32AuditEntries(t, srv)
	if n := q32CountAudit(entries, "删除项目", projectRel, "成功"); n != 1 {
		t.Fatalf("audit 删除项目 success lines = %d, want 1", n)
	}
	// The one project move still audits every batch under it.
	for _, b := range []string{batchRel, freeBatch} {
		if n := q32CountAudit(entries, "删除批次", b, "随项目删除"); n != 1 {
			t.Fatalf("audit 删除批次/%s (随项目删除） lines = %d, want 1", b, n)
		}
	}
	if got := srv.space.Used(); got != used0-sizeA-sizeB {
		t.Fatalf("used after project delete = %d, want %d", got, used0-sizeA-sizeB)
	}
}
