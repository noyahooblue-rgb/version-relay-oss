package web

// 0.8.2 UI p3 integration fixes, from p3
// delivery report:
//   a (N1) batch_blocked rows carry the stable code and the
//     FULL blocker list, not only the first reason text.
//   b (N2) trash restore refusals carry the registry's
//     specific codes: quota_exceeded / disk_unknown /
//     disk_insufficient (the disk-probe failure in particular
//     was answered 507 with a generic code before).
//   c (N5) /api/space/delete-preview also serves type-layer
//     and project rows, so those deletes preview on the same
//     terms as the batch flow.
//   e (N3) emptying the trash validates the typed 「删除」
//     confirmation server-side, like every other §14.4
//     heavy-confirm flow.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// (a) A whole-batch refusal names the blocked item with its
// code and full blocker list alongside the legacy reason.
func TestV082P3BatchBlockedCarriesCodeAndBlockers(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)
	blockBatchWithReservation(t, srv, cookie, csrf)

	rec := post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q,%q],"confirm":"删除"}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete-batches = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["code"] != "batch_blocked" {
		t.Fatalf("refusal code = %v, want batch_blocked", body["code"])
	}
	blocked := body["blocked"].([]any)
	if len(blocked) != 1 {
		t.Fatalf("blocked = %v, want exactly the reserved batch", blocked)
	}
	item := blocked[0].(map[string]any)
	if item["path"] != batchRel {
		t.Fatalf("blocked path = %v, want %s", item["path"], batchRel)
	}
	if item["code"] != "delete_blocked" {
		t.Fatalf("blocked code = %v, want delete_blocked: %v", item["code"], item)
	}
	list, ok := item["blockers"].([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("blocked item lacks the full blockers list: %v", item)
	}
	first := list[0].(map[string]any)
	if first["code"] != item["code"] || first["text"] != item["reason"] {
		t.Fatalf("blockers[0] = %v must mirror code/reason of %v", first, item)
	}
}

// (a) An unparseable selection is refused with the bad_request
// code, in the list and on the item.
func TestV082P3BatchBlockedBadPathCode(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/space/delete-batches",
		`{"batches":["DEMO-演示项目"],"confirm":"DEMO-演示项目"}`, cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete-batches (project path) = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	blocked := decodeJSON(t, rec)["blocked"].([]any)
	if len(blocked) != 1 {
		t.Fatalf("blocked = %v, want the single illegal entry", blocked)
	}
	item := blocked[0].(map[string]any)
	if item["code"] != "bad_request" {
		t.Fatalf("blocked code = %v, want bad_request: %v", item["code"], item)
	}
	list := item["blockers"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["code"] != "bad_request" {
		t.Fatalf("blocked blockers = %v, want one bad_request entry", list)
	}
}

// (c) The delete preview serves layer and project rows with
// the same unified fields as batch rows.
func TestV082P3DeletePreviewLayerAndProject(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	layerRel := batchRel + "/正式版本"
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	rec := post(t, srv, "/api/space/delete-preview",
		fmt.Sprintf(`{"batches":[%q,%q]}`, layerRel, "DEMO-演示项目"), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-preview = %d: %s", rec.Code, rec.Body.String())
	}
	rows := map[string]map[string]any{}
	for _, r := range decodeJSON(t, rec)["batches"].([]any) {
		m := r.(map[string]any)
		rows[m["rel"].(string)] = m
	}
	layer := rows[layerRel]
	if layer == nil {
		t.Fatalf("no layer row in %v", rows)
	}
	if layer["type"] != "类型层" || layer["name"] != "正式版本" {
		t.Fatalf("layer row identity = %v", layer)
	}
	if got := layer["layers"].([]any); len(got) != 1 || got[0] != layerRel {
		t.Fatalf("layer row layers = %v, want itself", got)
	}
	// The fixture layer is sealed, so the row counts it and
	// still previews as deletable (the §14.4 whole-scope
	// exception: sealed layers do not block).
	if got := int(layer["sealed_layers"].(float64)); got != 1 {
		t.Fatalf("layer row sealed_layers = %d, want 1", got)
	}
	if len(layer["blockers"].([]any)) != 0 {
		t.Fatalf("layer row unexpectedly blocked: %v", layer)
	}
	if b, _ := layer["blocker"].(string); b != "" {
		t.Fatalf("layer row blocker = %q, want empty", b)
	}
	proj := rows["DEMO-演示项目"]
	if proj == nil {
		t.Fatalf("no project row in %v", rows)
	}
	if proj["type"] != "项目" || proj["name"] != "DEMO-演示项目" {
		t.Fatalf("project row identity = %v", proj)
	}
	if got := proj["layers"].([]any); len(got) != 1 || got[0] != layerRel {
		t.Fatalf("project row layers = %v, want the fixture layer", got)
	}
	if got := int(proj["sealed_layers"].(float64)); got != 1 {
		t.Fatalf("project row sealed_layers = %d, want 1", got)
	}
}

// (b) A failed disk probe refuses a trash restore with
// disk_unknown / 503 (not the old 507 generic answer).
func TestV082P3TrashRestoreDiskUnknownCode(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rel := versionRel + "/待恢复探针.bin"
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, []byte("probe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.space.Calibrate(); err != nil {
		t.Fatal(err)
	}
	rec := post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, rel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("fs delete = %d: %s", rec.Code, rec.Body.String())
	}
	session := decodeJSON(t, rec)["trash_session"].(string)

	srv.space.FreeBytes = func() (uint64, error) { return 0, errors.New("statfs down") }
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("restore with dead probe = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if code := decodeJSON(t, rec)["code"]; code != "disk_unknown" {
		t.Fatalf("restore refusal code = %v, want disk_unknown", code)
	}
	// The item is still in the trash (nothing was restored).
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatal("file restored despite the refused probe")
	}
}

// (e) Emptying the trash requires the typed confirmation
// server-side: missing or wrong text refuses, 「删除」 passes.
func TestV082P3TrashEmptyRequiresServerConfirm(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	promoteTestAdmin(t, srv)

	for _, body := range []string{`{}`, `{"confirm":"清空"}`, `{"confirm":""}`} {
		rec := post(t, srv, "/api/trash/empty", body, cookie, csrf)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty trash %s = %d, want 400: %s", body, rec.Code, rec.Body.String())
		}
		if code := decodeJSON(t, rec)["code"]; code != "confirm_mismatch" {
			t.Fatalf("empty trash %s code = %v, want confirm_mismatch", body, code)
		}
	}
	rec := post(t, srv, "/api/trash/empty", `{"confirm":"删除"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty trash with confirm = %d: %s", rec.Code, rec.Body.String())
	}
}
