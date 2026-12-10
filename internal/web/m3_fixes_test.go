package web

// Evidence and fix tests for the M3 review (2026-11-26,
// conditional pass): R1 upload-commit vs seal-freeze race, R2 audit
// path-field escaping, R4 same-name commit race, R5 trash-restore
// disk check + role, item 6 (v1 legacy seals voided with batch /
// layer deletion), the folder-confirmation alignment, and the
// S2/S5 follow-up checks. Each test names the review item it
// answers.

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
	"sync"
	"testing"
	"time"

	"version-relay/internal/audit"
)

// uploadOneViaHTTP drives init + one chunk + complete for a small
// file and returns the complete response recorder.
func uploadOneViaHTTP(t *testing.T, srv *Server, cookie *http.Cookie, csrf, target string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec := post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), sha), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("init %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	return post(t, srv, "/api/upload/complete",
		fmt.Sprintf(`{"upload_id":%q}`, id), cookie, csrf)
}

// R1①: a file whose commit lands AFTER sealing started is
// freeze-refused; its reservation entry is released and its temp
// file deleted (§3/§14.3).
func TestS1408M3R1CommitAfterSealReleasesReservationAndTemp(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	target := versionRel + "/在途预留.bin"
	content := []byte("封版开始后才提交的文件内容")
	sha := fmt.Sprintf("%x", sha256.Sum256(content))

	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":%d}]}`, target, len(content)), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	spaceID := decodeJSON(t, rec)["session_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != int64(len(content)) {
		t.Fatalf("outstanding after reserve = %d, want %d", got, len(content))
	}
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q,"space_session":%q}`,
			target, len(content), sha, spaceID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d: %s", rec.Code, rec.Body.String())
	}
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
	}

	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	rec = post(t, srv, "/api/upload/complete",
		fmt.Sprintf(`{"upload_id":%q}`, id), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("complete after seal = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after freeze refusal = %d, want 0 (reservation released)", got)
	}
	if _, err := srv.uploads.Status(id, m2User); err == nil {
		t.Fatal("upload session survived the freeze refusal (temp file must be dropped)")
	}
	parts, _ := filepath.Glob(filepath.Join(srv.cfg.Storage.TmpDir, "*.part"))
	if len(parts) != 0 {
		t.Fatalf("temp files left after freeze refusal: %v", parts)
	}
}

// R1②: opening a reservation against a sealed or abnormal type
// layer is refused and creates NO reservation. (The sealing state
// shares the same LayerFrozen judgement — seal/layer.go — and the
// same refuseIfLayerFrozen path exercised here.)
func TestM3R1ReserveRefusedOnFrozenLayers(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":10}]}`, versionRel+"/封版层预留.bin"), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reserve on sealed layer = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding = %d, want 0 (no reservation created)", got)
	}
	// Upload-session init against the sealed layer is refused too.
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":1,"sha256":%q}`, versionRel+"/封版层新文件.bin", sha), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("upload init on sealed layer = %d, want 403: %s", rec.Code, rec.Body.String())
	}

	// Drive the layer into 封版异常 (tamper + failed verify), then
	// the same refusal must hold.
	target := filepath.Join(root, filepath.FromSlash(versionRel), "说明.txt")
	fi, _ := os.Stat(target)
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("被动过手脚的内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	rec = post(t, srv, "/api/verify", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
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
	rec = post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":10}]}`, versionRel+"/异常层预留.bin"), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reserve on abnormal layer = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding = %d, want 0 (no reservation created)", got)
	}
}

// R1 (M3 incremental follow-up): the SEALING state itself —
// not only sealed / abnormal — refuses a commit landing inside
// the hash window. The freeze mechanism is a DISK record state,
// not a lock-manager registration: SealLayerBy saves the layer
// record with State=sealing BEFORE the hash pass
// (internal/seal/layer.go) and LayerFrozen reads that record, so
// the whole hash computation runs frozen. This test holds the
// seal mid-hash via the seal store's hash hook and commits into
// the window; the commit is refused, the reservation released and
// the temp file deleted, exactly as after a completed seal.
func TestM3R1CommitDuringSealingRefused(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	target := versionRel + "/封版中提交.bin"
	content := []byte("封版进行中才提交的文件内容")
	sha := fmt.Sprintf("%x", sha256.Sum256(content))

	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":%d}]}`, target, len(content)), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	spaceID := decodeJSON(t, rec)["session_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != int64(len(content)) {
		t.Fatalf("outstanding after reserve = %d, want %d", got, len(content))
	}
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q,"space_session":%q}`,
			target, len(content), sha, spaceID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d: %s", rec.Code, rec.Body.String())
	}
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
	}

	// Hold the seal inside its hash pass: the hook fires after
	// the sealing record is on disk and in-flight commits have
	// drained, immediately before hashing starts.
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

	rec = authedReq(t, srv, "/api/seal", strings.NewReader(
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

	rec = post(t, srv, "/api/upload/complete",
		fmt.Sprintf(`{"upload_id":%q}`, id), cookie, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("complete during sealing = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after sealing refusal = %d, want 0 (reservation released)", got)
	}
	if _, err := srv.uploads.Status(id, m2User); err == nil {
		t.Fatal("upload session survived the sealing refusal (temp file must be dropped)")
	}
	parts, _ := filepath.Glob(filepath.Join(srv.cfg.Storage.TmpDir, "*.part"))
	if len(parts) != 0 {
		t.Fatalf("temp files left after sealing refusal: %v", parts)
	}

	releaseHook()
	done := pollSealTask(t, srv, cookie, csrf, taskID)
	if done["state"] != "done" {
		t.Fatalf("seal task after release = %v", done)
	}
}

// Item 6 wording (M3 incremental): when the trash move
// fails AFTER the scope's legacy seals were already voided, the
// deletion error must say the legacy seals are released — the
// admin must not be left believing nothing happened.
func TestM3LegacyReleaseCountInDeleteFailure(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	seedFolderSealV1(t, srv, versionRel)
	if !srv.Seals().HasLegacySeal(versionRel) {
		t.Fatal("seeded v1 legacy seal not visible")
	}
	// Break the trash area so the move fails after the release:
	// point the server at a regular file as its trash dir.
	broken := filepath.Join(t.TempDir(), "trash-is-a-file")
	if err := os.WriteFile(broken, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.trashDir = broken

	rec := post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q],"confirm":"DEMO-BATCH-001"}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-batches = %d: %s", rec.Code, rec.Body.String())
	}
	res := decodeJSON(t, rec)["results"].(map[string]any)
	msg, _ := res[batchRel].(string)
	if msg == "ok" || !strings.Contains(msg, "其下 1 个旧版封版已经解除") {
		t.Fatalf("delete result = %q, want a failure naming the released legacy seal", msg)
	}
	// The batch itself was NOT deleted; the legacy seal IS gone.
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(batchRel))); err != nil {
		t.Fatal("batch directory vanished despite the failed move")
	}
	if srv.Seals().HasLegacySeal(versionRel) {
		t.Fatal("legacy seal still live after the release-then-fail sequence")
	}
}

// R1③: a reservation-only session (nothing written, no upload
// session) does NOT block sealing the layer (§14.3: reservations
// never enter the op-lock).
func TestM3R1ReservationAloneDoesNotBlockSeal(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":10}]}`, versionRel+"/仅预留.bin"), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	spaceID := decodeJSON(t, rec)["session_id"].(string)
	done := sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if done["state"] != "done" {
		t.Fatalf("seal with a dangling reservation = %v", done)
	}
	// Clean up the dangling reservation.
	rec = post(t, srv, "/api/space/reserve/abort",
		fmt.Sprintf(`{"session_id":%q}`, spaceID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve abort = %d: %s", rec.Code, rec.Body.String())
	}
}

// R2: a folder name carrying spaces and fake audit fields cannot
// shift the audit line's columns or forge a result — the path
// field is fully escaped like the identity fields.
func TestM3R2AuditPathEscaping(t *testing.T) {
	srv, _, dataDir := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	evil := "伪造 项目 成功"
	rec := post(t, srv, "/api/mkdir", fmt.Sprintf(`{"path":%q}`, evil), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("mkdir = %d: %s", rec.Code, rec.Body.String())
	}
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	if len(logs) == 0 {
		t.Fatal("no audit log")
	}
	data, _ := os.ReadFile(logs[0])
	var line string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.Contains(l, "新建目录") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("mkdir audit line not found:\n%s", data)
	}
	// S8-1: audit lines are JSON now — the
	// space-forgery class is closed structurally. The object
	// rides verbatim in its own JSON field (no escaping scheme
	// to defeat), and the reader returns it as ONE object, with
	// the real result in the result field.
	var arec struct {
		Object string `json:"object"`
		Result string `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &arec); err != nil {
		t.Fatalf("mkdir audit line is not a JSON record: %v: %q", err, line)
	}
	if arec.Object != evil || arec.Result != "成功" {
		t.Fatalf("audit record = %+v, want object %q result 成功", arec, evil)
	}
	entries, _, err := audit.ReadEntries(filepath.Join(dataDir, "logs"), audit.Filter{Action: "新建目录"})
	if err != nil || len(entries) != 1 {
		t.Fatalf("read back: n=%d err=%v", len(entries), err)
	}
	if entries[0].Object != evil || entries[0].Legacy {
		t.Fatalf("reader entry = %+v, want the object intact, not legacy", entries[0])
	}
}

// R4 (web layer): two sessions commit the same not-yet-existing
// path concurrently — exactly one lands, the loser is refused with
// a collision, its reservation is released, its temp file dropped,
// and the winner's bytes are never overwritten.
func TestM3R4TwoSessionsSameNewFile(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	target := versionRel + "/同名竞速.bin"
	contentA := bytes.Repeat([]byte("A"), 100)
	contentB := bytes.Repeat([]byte("B"), 120)

	open := func(content []byte) (uploadID, spaceID string) {
		sha := fmt.Sprintf("%x", sha256.Sum256(content))
		rec := post(t, srv, "/api/space/reserve",
			fmt.Sprintf(`{"files":[{"target":%q,"size":%d}]}`, target, len(content)), cookie, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
		}
		spaceID = decodeJSON(t, rec)["session_id"].(string)
		rec = post(t, srv, "/api/upload/init",
			fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q,"space_session":%q}`,
				target, len(content), sha, spaceID), cookie, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("init = %d: %s", rec.Code, rec.Body.String())
		}
		uploadID = decodeJSON(t, rec)["upload_id"].(string)
		rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", uploadID),
			bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
		}
		return uploadID, spaceID
	}
	idA, _ := open(contentA)
	idB, _ := open(contentB)

	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i, id := range []string{idA, idB} {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			rec := post(t, srv, "/api/upload/complete",
				fmt.Sprintf(`{"upload_id":%q}`, id), cookie, csrf)
			codes[i] = rec.Code
		}(i, id)
	}
	wg.Wait()

	winner := -1
	for i, c := range codes {
		if c == http.StatusOK {
			if winner >= 0 {
				t.Fatalf("both completes succeeded: %v", codes)
			}
			winner = i
		} else if c != http.StatusConflict {
			t.Fatalf("complete codes = %v, want one 200 and one 409", codes)
		}
	}
	if winner < 0 {
		t.Fatalf("no complete succeeded: %v", codes)
	}
	want := contentA
	loserID := idB
	if winner == 1 {
		want = contentB
		loserID = idA
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(target)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("landed file is not the winner's content (loser overwrote?)")
	}
	if out := srv.space.ReservedOutstanding(); out != 0 {
		t.Fatalf("outstanding = %d, want 0 (winner converted, loser released)", out)
	}
	if _, err := srv.uploads.Status(loserID, m2User); err == nil {
		t.Fatal("loser upload session survived (its temp file must be dropped)")
	}
}

// R5 (web layer): trash restore passes the §14.3 disk watermark
// (free − outstanding reservations − safety margin), and a
// version admin (not only a sysadmin) may restore — the §13.5.1
// matrix row this file pins down.
func TestM3R5RestoreDiskCheckAndManagerRole(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rel := versionRel + "/待恢复.bin"
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, bytes.Repeat([]byte("z"), 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.space.Calibrate(); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, rel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("fs delete = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	items := decodeJSON(t, rec)["items"].([]any)
	var session string
	for _, it := range items {
		if m := it.(map[string]any); m["rel"] == rel {
			session = m["session"].(string)
		}
	}
	if session == "" {
		t.Fatalf("deleted file not in trash list: %v", items)
	}

	// Disk nearly full: restore must be refused 507 and the item
	// must stay in the trash.
	srv.space.FreeBytes = func() (uint64, error) { return 10, nil }
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("restore on a full disk = %d, want 507: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "磁盘空间不足") {
		t.Fatalf("restore refusal lacks the disk reason: %s", rec.Body.String())
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatal("file restored despite the disk refusal")
	}

	// With room again, the SAME version-admin account restores it
	// (both roles may restore; only emptying the trash is
	// sysadmin-only).
	srv.space.FreeBytes = func() (uint64, error) { return 1 << 40, nil }
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore by version admin = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatal("file not restored")
	}
}

// Item 6 (Required test): a batch containing a v1 legacy
// seal is deleted — the legacy seal is voided in the same
// processing — and restored: the layer comes back unsealed with
// no legacy markers and can be sealed directly.
func TestM3LegacySealVoidedOnBatchDeleteRestore(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	seedFolderSealV1(t, srv, versionRel)
	if !srv.Seals().HasLegacySeal(versionRel) {
		t.Fatal("seeded v1 legacy seal not visible")
	}
	manifestAbs := filepath.Join(root, filepath.FromSlash(versionRel), "SHA256SUMS.txt")
	if _, err := os.Stat(manifestAbs); err != nil {
		t.Fatalf("legacy manifest missing before delete: %v", err)
	}

	rec := post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q],"confirm":"DEMO-BATCH-001"}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-batches = %d: %s", rec.Code, rec.Body.String())
	}
	if res := decodeJSON(t, rec)["results"].(map[string]any); res[batchRel] != "ok" {
		t.Fatalf("delete results = %v", res)
	}
	if srv.Seals().HasLegacySeal(versionRel) {
		t.Fatal("legacy seal record still live after batch delete")
	}

	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	items := decodeJSON(t, rec)["items"].([]any)
	var session string
	for _, it := range items {
		if m := it.(map[string]any); m["rel"] == batchRel {
			session = m["session"].(string)
		}
	}
	if session == "" {
		t.Fatalf("deleted batch not in trash list: %v", items)
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}

	st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if st["state"] != "unsealed" {
		t.Fatalf("restored layer state = %v, want unsealed", st["state"])
	}
	if legacy, _ := st["legacy_seals"].([]any); len(legacy) != 0 {
		t.Fatalf("restored layer legacy_seals = %v, want none", legacy)
	}
	if srv.Seals().HasLegacySeal(versionRel) {
		t.Fatal("legacy seal resurrected by the restore")
	}
	if _, err := os.Stat(manifestAbs); !os.IsNotExist(err) {
		t.Fatal("legacy manifest travelled back with the restore (it must stay archived out)")
	}
	// Directly re-sealable.
	done := sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if done["state"] != "done" {
		t.Fatalf("re-seal after restore = %v", done)
	}
}

// Confirmation item: a layer in 封版异常 does NOT block
// whole-batch deletion (only sealing-in-progress, non-terminal
// JFrog tasks and live upload sessions do, §14.4). Legacy seals
// not blocking is covered by the item-6 test above.
func TestS1413M3AbnormalLayerDoesNotBlockBatchDelete(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	target := filepath.Join(root, filepath.FromSlash(versionRel), "说明.txt")
	fi, _ := os.Stat(target)
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("被动过手脚的内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/verify", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
	done := pollSealTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" || done["diff"].(map[string]any)["ok"] == true {
		t.Fatalf("verify = %v, want a failed (tamper) verify", done)
	}
	if st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf); st["state"] != "abnormal" {
		t.Fatalf("layer state = %v, want abnormal", st["state"])
	}
	rec = post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q],"confirm":"DEMO-BATCH-001"}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-batches with abnormal layer = %d: %s", rec.Code, rec.Body.String())
	}
	if res := decodeJSON(t, rec)["results"].(map[string]any); res[batchRel] != "ok" {
		t.Fatalf("delete results = %v", res)
	}
}

// Small item (component-spec alignment): deleting an ordinary
// folder uses the mid-level confirmation — the prepare step shows
// the file count and NO typed name is required. (Version folders
// keep the typed name; batch/layer deletion keeps §14.4 heavy
// confirmation.)
func TestM3FSDeleteFolderMidConfirm(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	folder := versionRel + "/普通子目录"
	abs := filepath.Join(root, filepath.FromSlash(folder))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, folder), cookie, csrf)
	if got := decodeJSON(t, rec)["file_count"].(float64); got != 1 {
		t.Fatalf("prepare file_count = %v, want 1", got)
	}
	rec = post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, folder), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("folder delete without typed name = %d, want 200 (mid-level): %s",
			rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatal("folder still present after delete")
	}
}

// S2 follow-up: the suppressed-login summary is per WINDOW, not
// one line per whole suppression period — a second flush after a
// second batch of blocked attempts writes a second line carrying
// only that window's count.
func TestM3S2SummaryPerWindow(t *testing.T) {
	srv, _, dataDir := newM2Server(t, "")
	for i := 0; i < 25; i++ {
		loginFrom(t, srv, fmt.Sprintf("ghost%02d", i), "wrong-password", "192.0.2.1")
	}
	srv.flushRejectAgg()
	for i := 0; i < 25; i++ {
		loginFrom(t, srv, fmt.Sprintf("ghostB%02d", i), "wrong-password", "192.0.2.1")
	}
	srv.flushRejectAgg()

	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	if len(logs) == 0 {
		t.Fatal("no audit log")
	}
	data, _ := os.ReadFile(logs[0])
	var summaries []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "登录失败汇总") {
			summaries = append(summaries, line)
		}
	}
	if len(summaries) != 2 {
		t.Fatalf("summary lines = %d, want 2 (one per window):\n%s", len(summaries), data)
	}
	if !strings.Contains(summaries[0], "共 5 次") {
		t.Fatalf("window 1 summary = %q, want 共 5 次", summaries[0])
	}
	if !strings.Contains(summaries[1], "共 25 次") {
		t.Fatalf("window 2 summary = %q, want 共 25 次 (not cumulative)", summaries[1])
	}
}

// S5 follow-up (web layer): calibration prunes filemeta entries
// whose file no longer exists (deleted out-of-band), while entries
// for existing files survive.
func TestS1403M3CalibratePrunesFilemetaOrphans(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	orphanRel := versionRel + "/将被外部删除.bin"
	keptRel := versionRel + "/保留.bin"
	if rec := uploadOneViaHTTP(t, srv, cookie, csrf, orphanRel, []byte("orphan")); rec.Code != http.StatusOK {
		t.Fatalf("upload orphan-to-be = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := uploadOneViaHTTP(t, srv, cookie, csrf, keptRel, []byte("kept")); rec.Code != http.StatusOK {
		t.Fatalf("upload kept = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := srv.filemeta.Get(orphanRel); !ok {
		t.Fatal("no filemeta entry recorded for the uploaded file")
	}
	// Delete one file out-of-band (Explorer-style), then run the
	// calibration path the recalibrate endpoint uses.
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(orphanRel))); err != nil {
		t.Fatal(err)
	}
	promoteTestAdmin(t, srv)
	rec := post(t, srv, "/api/space/recalibrate", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("recalibrate = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := srv.filemeta.Get(orphanRel); ok {
		t.Fatal("orphan filemeta entry survived calibration")
	}
	if _, ok := srv.filemeta.Get(keptRel); !ok {
		t.Fatal("filemeta entry for an existing file was pruned")
	}
}
