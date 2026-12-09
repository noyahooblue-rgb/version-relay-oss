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
	"fmt"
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

func TestV083SelfIPGateRefusalLeavesBindingsUntouched(t *testing.T) {
	srv, _ := newM25Server(t)
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	if before := storedBindings(t, srv, m25AdminLogin); before != "192.0.2.0/24" {
		t.Fatalf("fixture bindings = %q, want 192.0.2.0/24", before)
	}
	// Self-edit dropping the current IP (testClientIP 192.0.2.1),
	// no confirmation → 409 self_ip_warning naming the current
	// IP, and NOTHING is written.
	rec := adminCall(t, srv, "/api/admin/users/update",
		`{"login":"admin1","ips":[{"value":"198.19.7.3"}]}`, ac, acsrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("unconfirmed self-lock update = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"self_ip_warning", "保存后你将无法从当前电脑登录", testClientIP} {
		if !strings.Contains(body, want) {
			t.Fatalf("409 body missing %q: %s", want, body)
		}
	}
	if after := storedBindings(t, srv, m25AdminLogin); after != "192.0.2.0/24" {
		t.Fatalf("bindings after refused save = %q, want unchanged 192.0.2.0/24", after)
	}
	// The same body WITH confirmation saves — the gate is a
	// confirmation, not a hard ban on self-locking.
	rec = adminCall(t, srv, "/api/admin/users/update",
		`{"login":"admin1","ips":[{"value":"198.19.7.3"}],"confirm_self_ip":true}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed self-lock update = %d: %s", rec.Code, rec.Body.String())
	}
	if after := storedBindings(t, srv, m25AdminLogin); after != "198.19.7.3" {
		t.Fatalf("bindings after confirmed save = %q, want 198.19.7.3", after)
	}
}

func TestV083SelfIPGateScopeAndKeepingCurrentIP(t *testing.T) {
	srv, _ := newM25Server(t)
	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)

	// Editing SOMEONE ELSE's IPs to a list without the editor's
	// own IP: no gate — saves directly without confirm_self_ip.
	rec := adminCall(t, srv, "/api/admin/users/update",
		fmt.Sprintf(`{"login":%q,"ips":[{"value":"198.19.8.4"}]}`, m25WorkerLogin), ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("other-account update = %d: %s", rec.Code, rec.Body.String())
	}
	if got := storedBindings(t, srv, m25WorkerLogin); got != "198.19.8.4" {
		t.Fatalf("worker bindings = %q, want 198.19.8.4", got)
	}

	// Self-edit whose new list still CONTAINS the current IP
	// (the fixture /24 kept, one unrelated entry added): no
	// confirmation needed, saves at once. (A single-IP binding
	// of 192.0.2.1 itself is not usable here — the M2 fixture
	// account owns that single IP, a §13.3 hard conflict
	// unrelated to this gate.)
	rec = adminCall(t, srv, "/api/admin/users/update",
		`{"login":"admin1","ips":[{"value":"192.0.2.0/24"},{"value":"198.19.12.9"}]}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("self update keeping current IP = %d: %s", rec.Code, rec.Body.String())
	}
	if got := storedBindings(t, srv, m25AdminLogin); got != "192.0.2.0/24,198.19.12.9" {
		t.Fatalf("admin bindings = %q, want 192.0.2.0/24,198.19.12.9", got)
	}
}
