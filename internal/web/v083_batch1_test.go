package web

// 0.8.3 batch 1, #7: an UNSEALED layer's
// layer-status must carry the header statistics — file_count /
// total_size in the seal record's 口径 (version folders + root
// loose files) — so the publish page's 总文件数 / 总大小 render
// before sealing too. Pre-fix the handler only set them from a
// seal record, leaving both absent (blank hero, and the folder
// cards' sizes rendered from a wrong field name as 「0 B」).

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV083UnsealedLayerStatusCarriesTotals(t *testing.T) {
	srv, root, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	layerStatus := func() map[string]any {
		t.Helper()
		rec := authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
			fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("layer-status = %d: %s", rec.Code, rec.Body.String())
		}
		return decodeJSON(t, rec)
	}

	// Fixture: layer 正式版本 holds one version folder
	// V1.0.0-demo with 3 files / 33 bytes in total.
	resp := layerStatus()
	if resp["state"] != "unsealed" {
		t.Fatalf("state = %v, want unsealed", resp["state"])
	}
	if got := resp["file_count"]; got != float64(3) {
		t.Fatalf("unsealed file_count = %v, want 3", got)
	}
	if got := resp["total_size"]; got != float64(33) {
		t.Fatalf("unsealed total_size = %v, want 33", got)
	}
	folders, ok := resp["folders"].([]any)
	if !ok || len(folders) != 1 {
		t.Fatalf("folders = %v, want the one disk folder", resp["folders"])
	}
	f0 := folders[0].(map[string]any)
	if f0["name"] != "V1.0.0-demo" || f0["file_count"] != float64(3) || f0["total_size"] != float64(33) {
		t.Fatalf("folder digest = %v, want V1.0.0-demo 3 files / 33 bytes (the card renders total_size)", f0)
	}

	// A root loose file counts toward the layer totals — the
	// seal record's 口径 (summarize includes tree.Root) — while
	// the folder digests stay folder-scoped.
	layerAbs := filepath.Join(root, filepath.FromSlash(layerRelOf))
	if err := os.WriteFile(filepath.Join(layerAbs, "loose.txt"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp = layerStatus()
	if got := resp["file_count"]; got != float64(4) {
		t.Fatalf("file_count with root file = %v, want 4", got)
	}
	if got := resp["total_size"]; got != float64(38) {
		t.Fatalf("total_size with root file = %v, want 38", got)
	}
}
