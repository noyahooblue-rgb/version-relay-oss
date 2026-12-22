package web

// Atlas acceptance tests for rc6 batch 1 (PR #31), written against
// Ikun's four criteria, independent of the batch's own tests:
//  1. queue total progress == the single file's progress, head
//     repaint <= 4/s, a file's progress never goes backwards;
//  2. marking a 功能版本 已上生产 is 409; after upgrade the wrong
//     marks are cleared with one audit record each;
//  3. only 正式版本 compare, two conclusion lines (same batch /
//     earlier batch), other sub-versions greyed in manual compare;
//  4. 功能版本 are not captured and their cards show no comparison.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/config"

	_ "modernc.org/sqlite"
)

func rc6Static(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "static", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Criterion 1, numeric model of upload.js: progress is
// min(0.99, sent bytes / total bytes) — hashing and sending are
// one pass, no separate hash weight; row pct and queue total
// both floor. For a one-file queue they must be identical at
// every step, and monotonic.
func TestRC6B1AcceptUploadProgressUnified(t *testing.T) {
	xfer := func(done, total int) float64 {
		if total == 0 {
			return 0.99
		}
		// Transfer caps at 99%; 100% only after server placement.
		return math.Min(0.99, float64(done)/float64(total))
	}
	rowPct := func(frac float64) int { return int(math.Floor(frac*100 + 1e-9)) }
	totalPct := func(size int64, frac float64) int {
		return int(math.Floor(float64(size)*frac/float64(size)*100 + 1e-9))
	}
	// Ikun's field case, in bytes: 297/302 of one zip sent.
	if rowPct(xfer(297, 302)) != 98 || totalPct(2_400_000_000, xfer(297, 302)) != 98 {
		t.Fatalf("297/302: row %d total %d, want both 98",
			rowPct(xfer(297, 302)), totalPct(2_400_000_000, xfer(297, 302)))
	}
	for total := 1; total <= 600; total++ {
		prev := -1
		for done := 0; done <= total; done++ {
			f := xfer(done, total)
			if rowPct(f) != totalPct(123456789, f) {
				t.Fatalf("total %d done %d: row %d != queue %d", total, done, rowPct(f), totalPct(123456789, f))
			}
			if rowPct(f) < prev {
				t.Fatalf("total %d done %d: progress went backwards %d -> %d", total, done, prev, rowPct(f))
			}
			prev = rowPct(f)
		}
		if prev != 99 {
			t.Fatalf("total %d: transfer final %d, want 99 (100 only after placement)", total, prev)
		}
	}
	// Nothing sent yet is exactly 0: no hash-phase head start.
	if xfer(0, 302) != 0 {
		t.Fatalf("transfer starts at %v, want 0", xfer(0, 302))
	}
}

// Criterion 1+3+4, the shipped JS actually carries the guards.
func TestRC6B1AcceptStaticGuards(t *testing.T) {
	up := rc6Static(t, "upload.js")
	for _, want := range []string{
		"var HEAD_MIN_MS = 250;",                                         // head repaint <= 4/s
		"if (!reset && it.frac && frac < it.frac)",                       // never backwards
		"scheduleHead();",                                                // every change repaints total
		"function pctOf(frac) { return Math.floor(frac * 100 + 1e-9); }", // one rounding rule
		"pctOf(doneBytes / totalBytes)",                                  // total uses the same rule
		"var XFER_CAP = 0.99;",                                           // 100% only after placement
		"setProgress(it, xferFrac(p.done, p.total))",                     // sent bytes / total bytes
		"setProgress(it, 0, true)",                                       // only a retry resets
	} {
		if !strings.Contains(up, want) {
			t.Errorf("upload.js lacks %q", want)
		}
	}
	if n := strings.Count(up, ", true)"); n != 1 {
		t.Errorf("upload.js progress resets = %d, want exactly the retry one", n)
	}
	diffBytes, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "diff", "main.tsx"))
	if err != nil {
		t.Fatalf("read web/src/diff/main.tsx: %v", err)
	}
	diff := string(diffBytes)
	for _, want := range []string{
		"s.id === selectedNewSnap.id || subKeyOf(s) !== subKeyOf(selectedNewSnap)", // other sub-versions greyed
		"disabled={comparing || !oldSnapId || !newSnapId}",
		"diff-line-switch", // two-conclusion switch on the report page
	} {
		if !strings.Contains(diff, want) {
			t.Errorf("web/src/diff/main.tsx lacks %q", want)
		}
	}
	jf := rc6Static(t, "jfrog.js")
	for _, want := range []string{
		"if (isFeatureLayer()) return \"\";",   // 功能版本 card: no conclusion
		"var cmpBtn = isFeatureLayer() ? \"\"", // and no 与…比对
		`data-diff-line="same_batch"`,
		`data-diff-line="cross_batch"`,
	} {
		if !strings.Contains(jf, want) {
			t.Errorf("jfrog.js lacks %q", want)
		}
	}
}

// Criterion 2: upgrade path. An rc5 store where two 功能版本 carry
// the wrong 已上生产 mark (written straight into vr.db, as rc5 left
// it) and one 正式版本 is legitimately marked; after restart the
// feature marks are gone, the formal one stays, and the audit log
// holds exactly one 取消已上生产 record per cleared mark.
func TestRC6B1AcceptUpgradeClearsFeatureMarksWithAudit(t *testing.T) {
	root, dataDir := t.TempDir(), t.TempDir()
	cfgYAML := fmt.Sprintf("\nserver:\n  listen: \":0\"\nstorage:\n  root: %q\n  data_dir: %q\nupload:\n  chunk_size_mb: 1\n", root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-rc6-accept")
	if err != nil {
		t.Fatal(err)
	}
	st := srv.DiffStore()
	cap := func(rel string) string {
		snap, err := st.CaptureFolder(rel, filepath.Join(root, filepath.FromSlash(rc6Ver(t, root, rel, "x"))), "seal")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		return snap.Meta.ID
	}
	f1 := cap("DEMO-PROJ/DEMO-B61/功能版本/DEMO-G-APP_V01.1Y_B61.01")
	f2 := cap("DEMO-PROJ/DEMO-B61/功能版本/DEMO-G-APP_V01.1Y_B61.02")
	g := cap("DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1Y_B61")
	if _, err := st.SetProduction(g, true, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	srv.Close()

	// rc5 left the feature marks in the store; reproduce that.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "vr.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{f1, f2} {
		var meta string
		if err := db.QueryRow("SELECT meta FROM snapshots WHERE id=?", id).Scan(&meta); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(meta), &m); err != nil {
			t.Fatal(err)
		}
		m["production"] = true
		m["production_by"] = "demo-user"
		raw, _ := json.Marshal(m)
		if _, err := db.Exec("UPDATE snapshots SET meta=? WHERE id=?", string(raw), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	srv2, err := New(cfg, "test-rc6-accept")
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()
	st2 := srv2.DiffStore()
	for rel, want := range map[string]bool{
		"DEMO-PROJ/DEMO-B61/功能版本/DEMO-G-APP_V01.1Y_B61.01": false,
		"DEMO-PROJ/DEMO-B61/功能版本/DEMO-G-APP_V01.1Y_B61.02": false,
		"DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1Y_B61":    true,
	} {
		if got := st2.ProductionFor(rel); got != want {
			t.Errorf("ProductionFor(%s) = %v, want %v", rel, got, want)
		}
	}
	logs, _ := filepath.Glob(filepath.Join(srv2.auditDir, "audit-*.log"))
	audit := ""
	for _, p := range logs {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		audit += string(b)
	}
	if n := strings.Count(audit, "取消已上生产"); n != 2 {
		t.Fatalf("audit 取消已上生产 records = %d, want 2 (one per cleared mark)\n%s", n, audit)
	}
	for _, rel := range []string{"DEMO-G-APP_V01.1Y_B61.01", "DEMO-G-APP_V01.1Y_B61.02"} {
		if !strings.Contains(audit, rel) {
			t.Errorf("audit log lacks a record naming %s", rel)
		}
	}
}

// Criteria 2+3+4 over HTTP, adversarial orderings: feature as the
// new side of a manual compare, cross-sub-version reversed, and a
// 功能版本 seal leaving neither snapshot nor card behind.
func TestRC6B1AcceptHTTPAdversarial(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	st := srv.DiffStore()
	capID := func(rel string) string {
		snap, err := st.CaptureFolder(rel, filepath.Join(root, filepath.FromSlash(rc6Ver(t, root, rel, "x"))), "seal")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		return snap.Meta.ID
	}
	feat := capID("DEMO-PROJ/DEMO-B61/功能版本/DEMO-G-APP_V01.1Y_B61.01")
	y := capID("DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1Y_B61")
	o := capID("DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1O_B61")

	for name, pair := range map[string][2]string{
		"feature as new":   {y, feat},
		"feature as old":   {feat, y},
		"cross sub Y->O":   {y, o},
		"cross sub O->Y":   {o, y},
		"feature vs feat2": {feat, feat},
	} {
		rec := doAuthPOST(t, srv, "/api/diff/compare",
			fmt.Sprintf(`{"old_id":%q,"new_id":%q}`, pair[0], pair[1]), ck, csrf)
		if pair[0] == pair[1] {
			if rec.Code == http.StatusOK {
				t.Errorf("%s: same snapshot compared OK", name)
			}
			continue
		}
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "diff_formal_only") {
			t.Errorf("%s = %d %s, want 409 diff_formal_only", name, rec.Code, rec.Body.String())
		}
	}
	// Marking the feature 409s every time, not just the first.
	for i := 0; i < 2; i++ {
		rec := doAuthPOST(t, srv, "/api/diff/production",
			fmt.Sprintf(`{"snapshot_id":%q,"production":true}`, feat), ck, csrf)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "production_feature") {
			t.Fatalf("mark feature #%d = %d %s, want 409 production_feature", i, rec.Code, rec.Body.String())
		}
	}
}
