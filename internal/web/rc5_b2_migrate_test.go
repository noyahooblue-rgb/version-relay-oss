package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/diffstore"
)

// rc5 §12.3: a failed diff-data migration degrades only the diff
// feature: the page shows a banner, an administrator can retry, layers
// sealed meanwhile are captured once the retry succeeds, and every
// step is audited.
func TestRC5B2DegradedDiffBannerRetryAndCatchUp(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)

	// Swap in a store whose legacy state.json does not parse.
	dataDir := t.TempDir()
	diffDir := filepath.Join(dataDir, "diff")
	_ = os.MkdirAll(diffDir, 0o755)
	_ = os.WriteFile(filepath.Join(diffDir, "state.json"), []byte(`{"snapshots": [`), 0o644)
	ds, err := diffstore.Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()
	_ = srv.diffs.Close() // the server's own store; Windows cannot clean up an open vr.db
	srv.diffs = ds
	srv.auditDiffMigration()

	page := doAuthGET(t, srv, "/diff", ck, "").Body.String()
	if !strings.Contains(page, `id="diff-paused"`) || !strings.Contains(page, "比对数据迁移失败") || !strings.Contains(page, `id="diff-migrate-retry"`) {
		t.Fatal("/diff: no degraded banner with the administrator's retry button")
	}

	// A layer sealed while paused is remembered, not lost.
	layerRel := "DEMO-PROJ/DEMO-BATCH/正式版本"
	verRel := layerRel + "/DEMO-G-APP_V01.1Y_B47"
	_ = os.MkdirAll(filepath.Join(root, filepath.FromSlash(verRel)), 0o755)
	_ = os.WriteFile(filepath.Join(root, filepath.FromSlash(verRel), "a.txt"), []byte("demo"), 0o644)
	srv.triggerSealedLayerDiffs(layerRel)

	// Retry while the cause persists: refused, still degraded.
	if rec := doAuthPOST(t, srv, "/api/diff/migrate-retry", "{}", ck, csrf); rec.Code == 200 {
		t.Fatalf("retry with a still-corrupt state.json = 200: %s", rec.Body.String())
	}
	// Fix the cause, retry: back to normal, the paused layer is captured.
	_ = os.WriteFile(filepath.Join(diffDir, "state.json"), []byte(`{"next_seq": 0}`), 0o644)
	if rec := doAuthPOST(t, srv, "/api/diff/migrate-retry", "{}", ck, csrf); rec.Code != 200 {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body.String())
	}
	if deg, _ := ds.Degraded(); deg {
		t.Fatal("still degraded after the retry")
	}
	if cs := waitForCardReady(t, srv, verRel); cs.SnapshotID == "" {
		t.Fatalf("paused layer not captured after the retry: %+v", cs)
	}
	if page := doAuthGET(t, srv, "/diff", ck, "").Body.String(); strings.Contains(page, `id="diff-paused"`) {
		t.Fatal("banner still shown after recovery")
	}
	audit := readAllAudit(t, srv)
	for _, want := range []string{"比对数据迁移失败", "比对数据迁移完成", "比对数据补拍"} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit has no %q entry", want)
		}
	}
}

func readAllAudit(t *testing.T, srv *Server) string {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(srv.auditDir, "audit-*.log"))
	var b strings.Builder
	for _, l := range logs {
		raw, _ := os.ReadFile(l)
		b.Write(raw)
	}
	return b.String()
}
