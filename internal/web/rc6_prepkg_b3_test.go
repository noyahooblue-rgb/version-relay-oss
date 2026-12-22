package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/seal"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

func readAllAuditLogs(t *testing.T, dataDir string) string {
	t.Helper()
	logsDir := filepath.Join(dataDir, "logs")
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		return ""
	}
	var sb strings.Builder
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "audit-") {
			b, rerr := os.ReadFile(filepath.Join(logsDir, e.Name()))
			if rerr == nil {
				sb.Write(b)
				sb.WriteByte('\n')
			}
		}
	}
	return sb.String()
}

// blockSealRecordWrites replaces every layer record file (and its .json.bak
// backup) inside <data_dir>/seals with a same-named directory, so
// seal.Store.MarkAbnormal can neither read nor write the record and reliably
// returns an error on both Linux and Windows. (Writing invalid JSON no
// longer works: PR #48 recovers a damaged record from the backup.)
func blockSealRecordWrites(t *testing.T, dataDir string) {
	t.Helper()
	sealsDir := filepath.Join(dataDir, "seals")
	var targets []string
	_ = filepath.WalkDir(sealsDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".json") || strings.HasSuffix(d.Name(), ".json.bak") {
			targets = append(targets, p)
		}
		return nil
	})
	if len(targets) == 0 {
		t.Fatalf("no seal record files under %s to block", sealsDir)
	}
	for _, p := range targets {
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove %s: %v", p, err)
		}
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
}

// TestDeleteVersionMarkAbnormalErrorAudited verifies b8w7qjwc #508 B3 (seal.go:1054):
// when trashMove returns ErrMoveRollbackFailed and MarkAbnormal fails, the
// MarkAbnormal error must be recorded in the audit log.
func TestDeleteVersionMarkAbnormalErrorAudited(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(verDir, "app.jar"), []byte("jar-v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := srv.seals.SealLayer(layerRel, "admin"); err != nil {
		t.Fatalf("SealLayer: %v", err)
	}
	if err := srv.seals.UnsealLayerMode(layerRel, users.Operator{}, seal.UnsealDelete, "DEMO-1.0.0"); err != nil {
		t.Fatalf("UnsealLayerMode: %v", err)
	}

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

	rPrep := postJSON("/api/delete/prepare", map[string]string{"path": verRel})
	var prep struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(rPrep.Body).Decode(&prep)
	rPrep.Body.Close()
	if rPrep.StatusCode != http.StatusOK || prep.Token == "" {
		t.Fatalf("delete/prepare = %d token=%q", rPrep.StatusCode, prep.Token)
	}

	origMove := moveIntoTrashSession
	moveIntoTrashSession = func(trashDir, session, srcAbs, rel string) (string, error) {
		blockSealRecordWrites(t, cfg.Storage.DataDir)
		return "", fmt.Errorf("simulated cross-volume fail: %w", upload.ErrMoveRollbackFailed)
	}
	defer func() { moveIntoTrashSession = origMove }()

	resp := postJSON("/api/delete", map[string]string{
		"path":         verRel,
		"token":        prep.Token,
		"confirm_name": "DEMO-1.0.0",
		"reason":       "test mark abnormal audit",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on ErrMoveRollbackFailed, got %d", resp.StatusCode)
	}

	logs := readAllAuditLogs(t, cfg.Storage.DataDir)
	if !strings.Contains(logs, "标记异常") {
		t.Fatalf("seal.go: expected audit log entry for MarkAbnormal failure (\"标记异常\"), got:\n%s", logs)
	}
}

// TestDeleteFSItemMarkAbnormalErrorAudited verifies b8w7qjwc #508 B3 (fs.go:287):
// when handleFSDelete encounters ErrMoveRollbackFailed and MarkAbnormal fails,
// the MarkAbnormal error must be recorded in the audit log.
func TestDeleteFSItemMarkAbnormalErrorAudited(t *testing.T) {
	srv, cfg, cleanup := newShareTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminClient, adminCSRF := loginTestUser(t, ts.URL, "admin", "AdminPass123!")

	layerRel := "P1/DEMO/正式版本"
	verDir := filepath.Join(cfg.Storage.Root, filepath.FromSlash(layerRel+"/DEMO-1.0.0"))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "app.jar"), []byte("jar-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileRel := layerRel + "/readme.txt"
	layerDir := filepath.Join(cfg.Storage.Root, filepath.FromSlash(layerRel))
	if err := os.WriteFile(filepath.Join(layerDir, "readme.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a seal record file and unseal so layer is writable, then block record writes during move.
	if _, _, err := srv.seals.SealLayer(layerRel, "admin"); err != nil {
		t.Fatalf("SealLayer: %v", err)
	}
	if err := srv.seals.UnsealLayer(layerRel, "admin"); err != nil {
		t.Fatalf("UnsealLayer: %v", err)
	}

	origMove := moveIntoTrashSession
	moveIntoTrashSession = func(trashDir, session, srcAbs, rel string) (string, error) {
		blockSealRecordWrites(t, cfg.Storage.DataDir)
		return "", fmt.Errorf("simulated cross-volume fail: %w", upload.ErrMoveRollbackFailed)
	}
	defer func() { moveIntoTrashSession = origMove }()

	body, _ := json.Marshal(map[string]any{
		"path": fileRel,
	})
	req, _ := http.NewRequest("POST", ts.URL+"/api/fs/delete", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", adminCSRF)
	req.Header.Set("Origin", ts.URL)
	resp, err := adminClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on ErrMoveRollbackFailed, got %d", resp.StatusCode)
	}

	logs := readAllAuditLogs(t, cfg.Storage.DataDir)
	if !strings.Contains(logs, "标记异常") {
		t.Fatalf("fs.go: expected audit log entry for MarkAbnormal failure (\"标记异常\"), got:\n%s", logs)
	}
}
