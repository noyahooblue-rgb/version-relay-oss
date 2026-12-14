package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

func TestRC6B5_LegacyP2_ErrorAndProxyFilter(t *testing.T) {
	// P2-1/2: upload.ErrMoveRollbackFailed sentinel must exist
	if upload.ErrMoveRollbackFailed == nil {
		t.Fatal("upload.ErrMoveRollbackFailed must be non-nil")
	}

	// P2-3: task.diag proxy flag must be hidden from non-admin users, kept for admin
	task := &jfrog.Task{
		ID: "t1",
		Diag: &jfrog.SpeedDiag{
			ViaProxy: true,
		},
	}
	nonAdmin := sanitizeTaskForRole(task, false)
	if nonAdmin.Diag == nil {
		t.Fatal("expected Diag non-nil")
	}
	if nonAdmin.Diag.ViaProxy {
		t.Fatalf("non-admin saw task.Diag.ViaProxy = true, want false")
	}
	adm := sanitizeTaskForRole(task, true)
	if !adm.Diag.ViaProxy {
		t.Fatalf("admin should keep task.Diag.ViaProxy = true")
	}

	// P2-1: seal.Store.MarkAbnormal method must exist (compile-time check)
	var _ func(*seal.Store, string, string) error = func(st *seal.Store, rel, reason string) error {
		return st.MarkAbnormal(rel, reason)
	}
}

// TestRC6B5_P2_4_OrdinaryDeleteRollbackFailMarksAbnormalAndBlocksReseal
// fault-injects upload.ErrMoveRollbackFailed into ordinary delete (handleDeleteVersion
// in an UnsealDelete window) and verifies:
// (1) layer transitions to StateAbnormal ("需要处理"),
// (2) reseal is rejected, and
// (3) checkGuard also blocks reseal when target is half-moved (digest changed).
func TestRC6B5_P2_4_OrdinaryDeleteRollbackFailMarksAbnormalAndBlocksReseal(t *testing.T) {
	srv, cfg, cleanup := newShareTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminClient, adminCSRF := loginTestUser(t, ts.URL, "admin", "AdminPass123!")

	layerRel := "P1/DEMO/正式版本"
	verRel := layerRel + "/DEMO-1.0.0"
	verDir := filepath.Join(cfg.Storage.Root, filepath.FromSlash(verRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "app.jar"), []byte("jar-bytes-v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seal the layer and open an UnsealDelete window targeting DEMO-1.0.0.
	if _, _, err := srv.seals.SealLayer(layerRel, "admin"); err != nil {
		t.Fatalf("initial SealLayer failed: %v", err)
	}
	if err := srv.seals.UnsealLayerMode(layerRel, users.Operator{}, seal.UnsealDelete, "DEMO-1.0.0"); err != nil {
		t.Fatalf("UnsealLayerMode(delete) failed: %v", err)
	}

	// Inject ErrMoveRollbackFailed and simulate partial corruption on disk.
	origMove := moveIntoTrashSession
	moveIntoTrashSession = func(trashDir, session, srcAbs, rel string) (string, error) {
		_ = os.WriteFile(filepath.Join(srcAbs, "app.jar"), []byte("half-moved-corrupt"), 0o644)
		return "", fmt.Errorf("simulated cross-volume fail: %w", upload.ErrMoveRollbackFailed)
	}
	defer func() { moveIntoTrashSession = origMove }()

	postJSON := func(endpoint string, payload any) *http.Response {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", ts.URL+endpoint, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Prepare delete confirmation token for DEMO-1.0.0, then execute delete.
	rPrep := postJSON("/api/delete/prepare", map[string]string{"path": verRel})
	var prep struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(rPrep.Body).Decode(&prep)
	rPrep.Body.Close()
	if rPrep.StatusCode != http.StatusOK || prep.Token == "" {
		t.Fatalf("delete/prepare = %d token=%q", rPrep.StatusCode, prep.Token)
	}

	rDel := postJSON("/api/delete", map[string]string{
		"path":         verRel,
		"token":        prep.Token,
		"confirm_name": "DEMO-1.0.0",
		"reason":       "test-rollback-fail",
	})
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on ErrMoveRollbackFailed, got %d", rDel.StatusCode)
	}

	// Layer must now be in StateAbnormal ("需要处理").
	lr := srv.seals.LayerRecordOf(layerRel)
	if lr == nil || lr.State != seal.StateAbnormal {
		t.Fatalf("layer state after ErrMoveRollbackFailed = %+v, want StateAbnormal", lr)
	}

	// Attempting to reseal must be rejected!
	if _, _, err := srv.seals.SealLayer(layerRel, "admin"); err == nil {
		t.Fatalf("SealLayer unexpectedly succeeded after ErrMoveRollbackFailed")
	}
}
