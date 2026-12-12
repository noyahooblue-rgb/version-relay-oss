package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rc5 batch 3b (§2.2(4)(6)): the report API says when a snapshot of
// the report was recycled; the snapshot list carries the retention
// state and reason; the grace period is an administrator setting.
func TestRC5B3RetentionInAPI(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	layer := "DEMO-PROJ/DEMO-B3R/正式版本" // rc6: only 正式版本 compare
	var rels []string
	for _, v := range []string{"DEMO-G-APP_V01.1Y_B44.01", "DEMO-G-APP_V01.1Y_B44.02"} {
		rel := layer + "/" + v
		d := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "a.txt"), []byte(v), 0o644)
		srv.captureAndDiffVersionFolder(rel, d)
		rels = append(rels, rel)
	}
	cs := waitForCardReady(t, srv, rels[1])

	rec := doAuthPOST(t, srv, "/api/admin/diff/config/set", `{"version_pattern":"`+jsonEsc(srv.DiffStore().Config().VersionPattern)+`","own_jar_prefixes":["demo-"],"max_space_bytes":5368709120,"grace_days":0}`, ck, csrf)
	if rec.Code != 200 {
		t.Fatalf("config set grace_days=0: %d %s", rec.Code, rec.Body.String())
	}
	if g := srv.DiffStore().Config().GraceDays; g != 0 {
		t.Fatalf("grace_days = %d after set 0", g)
	}
	// B44.01's folder is deleted: it is only B44.02's old baseline now.
	_ = os.RemoveAll(filepath.Join(root, filepath.FromSlash(rels[0])))
	srv.DiffStore().RunRetention()
	srv.DiffStore().RunRetention()

	var list struct {
		Snapshots []struct {
			VersionRel   string `json:"version_rel"`
			RetainState  string `json:"retain_state"`
			RetainReason string `json:"retain_reason"`
		} `json:"snapshots"`
	}
	_ = json.Unmarshal(doAuthGET(t, srv, "/api/diff/snapshots", ck, "").Body.Bytes(), &list)
	if len(list.Snapshots) != 1 || list.Snapshots[0].VersionRel != rels[1] || list.Snapshots[0].RetainState != "keep" || list.Snapshots[0].RetainReason == "" {
		t.Fatalf("snapshot list after recycling = %+v, want only B44.02 kept with a reason", list.Snapshots)
	}
	body := doAuthGET(t, srv, "/api/diff/report?id="+cs.SameBatchReportID, ck, "").Body.String()
	if !strings.Contains(body, `"snapshot_recycled":true`) {
		t.Fatalf("report API does not flag the recycled snapshot: %.300s", body)
	}
}

func jsonEsc(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}
