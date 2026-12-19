package web

// 0.8.3 batch 3 (backend):
//   - #10: /api/space/status layer rows carry legacy_seal_count —
//     the count LayerStatus already computes (and layer-status
//     already exposes as the legacy_seals list) but the space
//     handler dropped, leaving the browse page's batch-card type
//     rows nothing to render 「旧版封版（N 个）」 from.
//   - #14: the §13.6 save-time self-IP gate already exists in
//     handleAdminUsersUpdate (409 self_ip_warning before anything
//     is written; confirm_self_ip saves). These tests pin the
//     parts TestM25SelfIPWarning does not: the refused save
//     leaves the stored bindings untouched, the gate is
//     self-only, and a self-edit that keeps the current IP
//     needs no confirmation.

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// spaceLayerRow finds one batch's one layer row in a
// /api/space/status payload.
func spaceLayerRow(t *testing.T, st map[string]any, batchRel, layerName string) map[string]any {
	t.Helper()
	for _, b := range st["batches"].([]any) {
		bm := b.(map[string]any)
		if bm["rel"] != batchRel {
			continue
		}
		for _, l := range bm["layers"].([]any) {
			lm := l.(map[string]any)
			if lm["name"] == layerName {
				return lm
			}
		}
	}
	t.Fatalf("no layer row %s in batch %s: %v", layerName, batchRel, st["batches"])
	return nil
}

func TestV083SpaceStatusCarriesLegacySealCount(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := loginAs(t, srv, m2User, m2Pass)
	csrf := csrfFor(t, srv, cookie)

	status := func() map[string]any {
		t.Helper()
		rec := post(t, srv, "/api/space/status", `{}`, cookie, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("space/status = %d: %s", rec.Code, rec.Body.String())
		}
		return decodeJSON(t, rec)
	}

	// No legacy seals anywhere: the count is present and 0.
	row := spaceLayerRow(t, status(), batchRel, "正式版本")
	if got := row["legacy_seal_count"]; got != float64(0) {
		t.Fatalf("legacy_seal_count before seeding = %v, want 0", got)
	}

	// One 0.7.0 folder seal below the layer → count 1, matching
	// the legacy_seals list length layer-status reports.
	seedFolderSealV1(t, srv, versionRel)
	row = spaceLayerRow(t, status(), batchRel, "正式版本")
	if got := row["legacy_seal_count"]; got != float64(1) {
		t.Fatalf("legacy_seal_count after one v1 seal = %v, want 1", got)
	}
	st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if legacy, _ := st["legacy_seals"].([]any); len(legacy) != 1 {
		t.Fatalf("layer-status legacy_seals = %v, want the same 1 the count reports", st["legacy_seals"])
	}

	// A second legacy-sealed folder → count 2.
	second := layerRelOf + "/V1.1.0-demo"
	abs := filepath.Join(root, filepath.FromSlash(second))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "tool.exe"), []byte("BBBB"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedFolderSealV1(t, srv, second)
	row = spaceLayerRow(t, status(), batchRel, "正式版本")
	if got := row["legacy_seal_count"]; got != float64(2) {
		t.Fatalf("legacy_seal_count after two v1 seals = %v, want 2", got)
	}
}

// storedBindings renders one account's stored binding values for
// exact comparison.
func storedBindings(t *testing.T, srv *Server, login string) string {
	t.Helper()
	u, ok := srv.Users().Get(login)
	if !ok {
		t.Fatalf("account %s missing", login)
	}
	var vals []string
	for _, b := range u.AllowedIPs {
		vals = append(vals, b.Value)
	}
	return strings.Join(vals, ",")
}
