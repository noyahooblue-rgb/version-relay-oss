package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/diffstore"
)

// rc5 batch 3c (design-rc5-field-fixes §2.2(1), §2.3-1/2/8/10/11).

// The tests drive each pass themselves (processPendingCaptures); the
// background loop is exercised against the real exe by vrstress
// trashrace in windows-ci.
func init() { pendingManual.Store(true) }

func b3cVer(t *testing.T, root, rel, body string) string {
	t.Helper()
	d := filepath.Join(root, filepath.FromSlash(rel))
	d = filepath.Join(d, "demo-a", "BOOT-INF", "classes")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "a.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return rel
}

func b3cSnaps(srv *Server, rel string) []diffstore.SnapshotMeta {
	var out []diffstore.SnapshotMeta
	for _, m := range srv.DiffStore().ListSnapshotsAll("", true) {
		if m.VersionRel == rel {
			out = append(out, m)
		}
	}
	return out
}

func b3cMustPost(t *testing.T, srv *Server, path, body string, ck *http.Cookie, csrf string) map[string]any {
	t.Helper()
	rec := post(t, srv, path, body, ck, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s = %d: %s", path, body, rec.Code, rec.Body.String())
	}
	return decodeJSON(t, rec)
}

func b3cDeleteVersion(t *testing.T, srv *Server, rel string, ck *http.Cookie, csrf string) {
	t.Helper()
	tok := b3cMustPost(t, srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, rel), ck, csrf)["token"]
	b3cMustPost(t, srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 删除原因"}`, rel, tok, filepath.Base(rel)), ck, csrf)
}

// §2.3-10: every way out of the storage root registers the deleted
// version folders, and the service captures each one (source
// pre_delete) from the trash copy, marking the source deleted.
func TestRC5B3cPreDeleteAllEntrances(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	v := "DEMO-G-APP_V01.1Y_B44.01"
	vDel := b3cVer(t, root, "DEMO-P1/DEMO-D1/正式版本/"+v, "d1")
	vFS := b3cVer(t, root, "DEMO-P1/DEMO-D2/正式版本/"+v, "d2")
	_ = os.WriteFile(filepath.Join(root, filepath.FromSlash(vFS), "b.txt"), []byte("x"), 0o644)
	vLayer := b3cVer(t, root, "DEMO-P1/DEMO-D3/正式版本/"+v, "d3")
	vBatch := b3cVer(t, root, "DEMO-P1/DEMO-D4/正式版本/"+v, "d4")
	vProj := b3cVer(t, root, "DEMO-P5/DEMO-D5/正式版本/"+v, "d5")

	b3cDeleteVersion(t, srv, vDel, ck, csrf)
	// /api/fs/delete never moves a version folder (or anything above
	// one) out of the root: it refuses them, and a file inside a
	// version leaves the version in place, so nothing is registered.
	for _, p := range []string{"DEMO-P1/DEMO-D2", vFS} {
		if rec := post(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q,"confirm_name":%q}`, p, filepath.Base(p)), ck, csrf); rec.Code != http.StatusBadRequest {
			t.Fatalf("fs/delete %s = %d, want 400", p, rec.Code)
		}
	}
	b3cMustPost(t, srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, vFS+"/b.txt"), ck, csrf)
	b3cMustPost(t, srv, "/api/space/delete-layer", `{"path":"DEMO-P1/DEMO-D3/正式版本","confirm":"正式版本"}`, ck, csrf)
	b3cMustPost(t, srv, "/api/space/delete-batches", `{"batches":["DEMO-P1/DEMO-D4"],"confirm":"DEMO-D4"}`, ck, csrf)
	b3cMustPost(t, srv, "/api/space/delete-project", `{"path":"DEMO-P5","confirm":"DEMO-P5"}`, ck, csrf)

	if n := len(srv.DiffStore().PendingCaptures()); n != 4 {
		t.Fatalf("%d pending captures registered, want 4", n)
	}
	srv.processPendingCaptures()
	if ss := b3cSnaps(srv, vFS); len(ss) != 0 {
		t.Fatalf("a file delete inside a version captured it: %+v", ss)
	}
	for _, rel := range []string{vDel, vLayer, vBatch, vProj} {
		ss := b3cSnaps(srv, rel)
		if len(ss) != 1 || ss[0].Source != "pre_delete" || ss[0].SourceDeletedAt == 0 {
			t.Errorf("%s: snapshots %+v, want one pre_delete snapshot marked source-deleted", rel, ss)
		}
	}
	if n := len(srv.DiffStore().PendingCaptures()); n != 0 {
		t.Fatalf("%d pending captures left after processing", n)
	}
}

// §2.3-1 (the field sequence): B44.01 uploaded, never sealed, deleted;
// B44.02 uploaded and sealed -> it can still be compared with B44.01.
// §2.3-2: a sealed, unchanged version gets no second snapshot.
func TestRC5B3cFieldSequence(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	layer := "DEMO-P1/DEMO-B44/正式版本"
	v1 := b3cVer(t, root, layer+"/DEMO-G-APP_V01.1Y_B44.01", "one")
	b3cDeleteVersion(t, srv, v1, ck, csrf)
	srv.processPendingCaptures()
	pre := b3cSnaps(srv, v1)
	if len(pre) != 1 || pre[0].Source != "pre_delete" {
		t.Fatalf("B44.01 snapshots %+v, want one pre_delete", pre)
	}
	v2 := b3cVer(t, root, layer+"/DEMO-G-APP_V01.1Y_B44.02", "two")
	captureAndCompare(t, srv, v2, filepath.Join(root, filepath.FromSlash(v2)))
	cs := waitForCardReady(t, srv, v2)
	if cs.BaselineID != pre[0].ID || cs.ReportID == "" {
		t.Fatalf("B44.02 card %+v, want a report against B44.01's pre_delete snapshot", cs)
	}

	v3 := b3cVer(t, root, layer+"/DEMO-G-APP_V01.1Y_B44.03", "three")
	captureAndCompare(t, srv, v3, filepath.Join(root, filepath.FromSlash(v3)))
	waitForCardReady(t, srv, v3)
	b3cDeleteVersion(t, srv, v3, ck, csrf)
	srv.processPendingCaptures()
	ss := b3cSnaps(srv, v3)
	if len(ss) != 1 || ss[0].Source != "seal" || ss[0].SourceDeletedAt == 0 {
		t.Fatalf("sealed B44.03 after delete: %+v, want its one seal snapshot marked source-deleted", ss)
	}
}

// §2.3-11: emptying the trash (and the retention purge) skips a
// session whose capture is pending and says so; after the capture it
// empties. Three failed captures release the session with an audit.
func TestRC5B3cTrashBusy(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	v1 := b3cVer(t, root, "DEMO-P1/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B44.01", "one")
	b3cDeleteVersion(t, srv, v1, ck, csrf)
	pend := srv.DiffStore().PendingCaptures()
	if len(pend) != 1 {
		t.Fatalf("pending captures after a version delete = %+v, want 1", pend)
	}
	sess := pend[0].Session

	out := b3cMustPost(t, srv, "/api/trash/empty", `{"confirm":"删除"}`, ck, csrf)
	if out["busy"] != float64(1) || !strings.Contains(fmt.Sprint(out["message"]), "正在建比对快照") {
		t.Fatalf("empty while busy = %v, want busy 1 and a message", out)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "trash", sess)); err != nil {
		t.Fatal("busy session removed by emptying the trash")
	}
	if n := srv.purgeTrashRetention(time.Now().AddDate(1, 0, 0)); n != 0 {
		t.Fatal("retention purge removed a busy session")
	}
	srv.processPendingCaptures()
	if out := b3cMustPost(t, srv, "/api/trash/empty", `{"confirm":"删除"}`, ck, csrf); out["emptied"] != float64(1) {
		t.Fatalf("empty after capture = %v, want 1", out)
	}

	// Failure path.
	old := preDeleteCapture
	preDeleteCapture = func(*Server, string, string) error { return errors.New("DEMO-injected") }
	t.Cleanup(func() { preDeleteCapture = old })
	v2 := b3cVer(t, root, "DEMO-P1/DEMO-B2/正式版本/DEMO-G-APP_V01.1Y_B44.01", "two")
	b3cDeleteVersion(t, srv, v2, ck, csrf)
	for i := 0; i < diffstore.PendingMaxAttempts; i++ {
		if len(srv.DiffStore().PendingCaptures()) != 1 {
			t.Fatalf("released after %d failures", i)
		}
		srv.processPendingCaptures()
	}
	if len(srv.DiffStore().PendingCaptures()) != 0 {
		t.Fatal("not released after 3 failures")
	}
	if cs, ok := srv.DiffStore().GetCardSummary(v2); !ok || !strings.Contains(cs.Error, "删除前未能建快照") {
		t.Fatalf("card after failed pre-delete capture = %+v", cs)
	}
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	var all string
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		all += string(b)
	}
	if !strings.Contains(all, "删除前补拍失败") {
		t.Fatal("no audit record for the failed pre-delete capture")
	}
	if out := b3cMustPost(t, srv, "/api/trash/empty", `{"confirm":"删除"}`, ck, csrf); out["emptied"] != float64(1) {
		t.Fatalf("empty after release = %v, want 1", out)
	}
}

// §2.3-8: a version restored after its snapshot was recycled is
// captured again (source restore) and can be compared again; a
// restore also clears the source-deleted mark.
func TestRC5B3cRestoreCapture(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	layer := "DEMO-P1/DEMO-B44/正式版本"
	v1 := b3cVer(t, root, layer+"/DEMO-G-APP_V01.1Y_B44.01", "one")
	v2 := b3cVer(t, root, layer+"/DEMO-G-APP_V01.1Y_B44.02", "two")
	for _, v := range []string{v1, v2} {
		captureAndCompare(t, srv, v, filepath.Join(root, filepath.FromSlash(v)))
		waitForCardReady(t, srv, v)
	}
	v3 := b3cVer(t, root, layer+"/DEMO-G-APP_V01.1Y_B44.03", "three") // the last two releases of a module are kept
	captureAndCompare(t, srv, v3, filepath.Join(root, filepath.FromSlash(v3)))
	b3cDeleteVersion(t, srv, v1, ck, csrf)
	srv.processPendingCaptures()
	sess := ""
	for _, it := range decodeJSON(t, post(t, srv, "/api/trash/list", `{}`, ck, csrf))["items"].([]any) {
		if m := it.(map[string]any); m["rel"] == v1 {
			sess = m["session"].(string)
		}
	}
	cfg := srv.DiffStore().Config()
	cfg.GraceDays = 0
	if err := srv.DiffStore().SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	srv.DiffStore().RunRetention()
	srv.DiffStore().RunRetention()
	if srv.DiffStore().HasLiveSnapshot(v1) {
		t.Fatal("setup: B44.01's snapshot was not recycled")
	}
	b3cMustPost(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, sess), ck, csrf)
	deadline := time.Now().Add(10 * time.Second)
	for !srv.DiffStore().HasLiveSnapshot(v1) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	var ss []diffstore.SnapshotMeta // live ones; the recycled row stays as history
	for _, m := range b3cSnaps(srv, v1) {
		if !m.Superseded && m.RetainState != diffstore.RetainRecycled {
			ss = append(ss, m)
		}
	}
	if len(ss) != 1 || ss[0].Source != "restore" || ss[0].SourceDeletedAt != 0 {
		t.Fatalf("B44.01 after restore: %+v, want one live restore snapshot, not marked deleted", ss)
	}
	if _, err := srv.DiffStore().Compare(ss[0].ID, b3cSnaps(srv, v2)[0].ID, "manual"); err != nil {
		t.Fatalf("restored snapshot cannot be compared: %v", err)
	}
}
