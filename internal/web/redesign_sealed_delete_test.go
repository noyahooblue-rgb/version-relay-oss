package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// Redesign v2 D7: a system admin deletes a version folder inside a
// SEALED type layer in one step — the service runs 删除解封 → move to
// the trash → 重封 itself, the way 清理旧功能版 already does. Before,
// the preview said "请先整层解封" and the admin had to unseal the whole
// layer, delete and reseal by hand (one cause of "03 删不了").

func waitSealTaskDone(t *testing.T, s *Server, id string) *sealTask {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if tk, ok := s.sealTasks.get(id); ok && tk.State != "running" {
			return tk
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %s still running", id)
	return nil
}

// sealedDeleteSetup ingests two versions into the p1a layer and seals it.
func sealedDeleteSetup(t *testing.T) (*p1aEnv, string, string) {
	t.Helper()
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	v1 := p1aLayer + "/DEMO-G-APP_V01.1Y_B10.01"
	v2 := p1aLayer + "/DEMO-G-APP_V01.1Y_B10.02"
	e.ingest(tok, v1, "a.jar", "DEMO-V1")
	e.ingest(tok, v2, "b.jar", "DEMO-V2")
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	return e, v1, v2
}

func TestRedesignD7SealedLayerVersionDeleteOneStep(t *testing.T) {
	e, v1, v2 := sealedDeleteSetup(t)
	prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, v1), e.ck, e.csrf)
	body := decodeJSON(t, prep)
	if codes := previewCodes(t, body); len(codes) != 0 {
		t.Fatalf("a version in a sealed layer must be deletable in one step, got blockers %v (%s)", codes, prep.Body.String())
	}
	pv, _ := body["preview"].(map[string]any)
	if note, _ := pv["reseal_note"].(string); !strings.Contains(note, "重新封版") {
		t.Fatalf("preview must tell the admin the layer is resealed automatically, got %q", note)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("no token: %s", prep.Body.String())
	}
	rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 原因"}`, v1, tok, filepath.Base(v1)), e.ck, e.csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delete in a sealed layer: want 202 + task, got %d %s", rec.Code, rec.Body.String())
	}
	id, _ := decodeJSON(t, rec)["task_id"].(string)
	task := waitSealTaskDone(t, e.srv, id)
	if task.State != "done" {
		t.Fatalf("task ended %s: %s", task.State, task.Error)
	}
	if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v1))); !os.IsNotExist(err) {
		t.Fatalf("deleted version still in place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v2))); err != nil {
		t.Fatalf("other version gone: %v", err)
	}
	lr := e.srv.Seals().LayerRecordOf(p1aLayer)
	if lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("layer must end sealed with no open window, got %+v", lr)
	}
	// The deleted version is in the main trash index and restorable.
	found := false
	e.srv.trashIdx.mu.Lock()
	for _, rel := range e.srv.trashIdx.Items {
		if rel == v1 {
			found = true
		}
	}
	e.srv.trashIdx.mu.Unlock()
	if !found {
		t.Fatal("deleted version not booked in the trash index")
	}
	if _, err := os.Stat(e.srv.cleanupJournalPath(p1aLayer)); !os.IsNotExist(err) {
		t.Fatalf("journal left behind: %v", err)
	}
}

// A layer that is sealing, abnormal or inside an unseal window is NOT
// handled in one step: those stay blocked exactly as before.
func TestRedesignD7AbnormalLayerStillBlocks(t *testing.T) {
	e, v1, _ := sealedDeleteSetup(t)
	if err := e.srv.Seals().MarkAbnormal(p1aLayer, "DEMO 测试"); err != nil {
		t.Fatal(err)
	}
	prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, v1), e.ck, e.csrf)
	body := decodeJSON(t, prep)
	if codes := strings.Join(previewCodes(t, body), ","); !strings.Contains(codes, "sealed") || body["token"] != nil {
		t.Fatalf("abnormal layer: blockers %q token %v", codes, body["token"])
	}
}

// Single files inside a sealed layer still cannot be deleted alone:
// only whole version folders get the one-step path.
func TestRedesignD7FileInSealedLayerStillBlocks(t *testing.T) {
	e, v1, _ := sealedDeleteSetup(t)
	prep := doAuthPOST(t, e.srv, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, v1+"/a.jar"), e.ck, e.csrf)
	body := decodeJSON(t, prep)
	if codes := strings.Join(previewCodes(t, body), ","); !strings.Contains(codes, "sealed") || body["token"] != nil {
		t.Fatalf("file in sealed layer: blockers %q token %v", codes, body["token"])
	}
}

// A failed move leaves the version in place and the layer sealed again.
func TestRedesignD7MoveFailureResealsAndKeepsVersion(t *testing.T) {
	e, v1, _ := sealedDeleteSetup(t)
	orig := moveIntoTrashSession
	moveIntoTrashSession = func(trashDir, session, abs, rel string) (string, error) {
		return "", fmt.Errorf("DEMO 文件被占用")
	}
	t.Cleanup(func() { moveIntoTrashSession = orig })
	if err := e.srv.deleteVersionInSealedLayer(p1aLayer, filepath.Base(v1), "DEMO", "", e.adminOp()); err == nil {
		t.Fatal("want an error")
	}
	if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v1))); err != nil {
		t.Fatalf("version must stay in place: %v", err)
	}
	if lr := e.srv.Seals().LayerRecordOf(p1aLayer); lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("layer must be resealed, got %+v", lr)
	}
	if _, err := os.Stat(e.srv.cleanupJournalPath(p1aLayer)); !os.IsNotExist(err) {
		t.Fatalf("journal left behind: %v", err)
	}
}

// Killed after the move, before the booking: start-up recovery books
// the trash item and reseals the layer.
func TestRedesignD7RecoveryAfterKillBetweenMoveAndBooking(t *testing.T) {
	e, v1, _ := sealedDeleteSetup(t)
	folder := filepath.Base(v1)
	op := e.adminOp()
	abs := filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v1))
	j := &featureCleanupJournal{Kind: journalKindDelete, Layer: p1aLayer, Folder: folder, WasSealed: true, Reason: "DEMO", Op: op, At: time.Now(), Size: 7}
	if err := e.srv.saveCleanupJournal(j); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, op, seal.UnsealDelete, folder); err != nil {
		t.Fatal(err)
	}
	session, _, err := e.srv.trashMoveJournaled(abs, v1, func(s string) error {
		j.Session = s
		return e.srv.saveCleanupJournal(j)
	})
	if err != nil {
		t.Fatal(err)
	}
	// "kill": no booking, no reseal. Restart recovery:
	e.srv.recoverFeatureCleanups()
	if _, ok := e.srv.trashIdx.lookup(session); !ok {
		t.Fatal("recovery did not book the trash item")
	}
	if lr := e.srv.Seals().LayerRecordOf(p1aLayer); lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("recovery must reseal, got %+v", lr)
	}
	if _, err := os.Stat(e.srv.cleanupJournalPath(p1aLayer)); !os.IsNotExist(err) {
		t.Fatalf("journal left behind: %v", err)
	}
}

// Killed after the unseal, before the move: recovery reseals and the
// version is untouched.
func TestRedesignD7RecoveryAfterKillBeforeMove(t *testing.T) {
	e, v1, _ := sealedDeleteSetup(t)
	folder := filepath.Base(v1)
	op := e.adminOp()
	j := &featureCleanupJournal{Kind: journalKindDelete, Layer: p1aLayer, Folder: folder, WasSealed: true, Reason: "DEMO", Op: op, At: time.Now()}
	if err := e.srv.saveCleanupJournal(j); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, op, seal.UnsealDelete, folder); err != nil {
		t.Fatal(err)
	}
	e.srv.recoverFeatureCleanups()
	if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v1))); err != nil {
		t.Fatalf("version must be in place: %v", err)
	}
	if lr := e.srv.Seals().LayerRecordOf(p1aLayer); lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("recovery must reseal, got %+v", lr)
	}
}

func (e *p1aEnv) adminOp() users.Operator {
	return users.Operator{Login: "demo-admin", IP: "198.18.0.1"}
}
