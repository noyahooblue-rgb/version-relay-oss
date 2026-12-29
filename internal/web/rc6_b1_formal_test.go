package web

// rc6 batch 1: 功能版本 are not captured or compared and cannot be
// marked 已上生产 (409); manual comparisons are 正式版本 of one
// sub-version only (409).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rc6Ver(t *testing.T, root, rel, body string) string {
	t.Helper()
	d := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "a.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return rel
}

func TestRC6B1FeatureSealCapturesNothing(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B61/功能版本"
	v := rc6Ver(t, root, layer+"/DEMO-G-APP_V01.1Y_B61.01", "f")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	srv.triggerSealedLayerDiffs(layer)
	time.Sleep(300 * time.Millisecond)
	if srv.DiffStore().HasLiveSnapshot(v) {
		t.Fatal("a 功能版本 was captured at seal")
	}
	if cs, ok := srv.DiffStore().GetCardSummary(v); ok {
		t.Fatalf("a 功能版本 got a card: %+v", cs)
	}
	if err := preDeleteCapture(srv, v, filepath.Join(root, filepath.FromSlash(v))); err != nil {
		t.Fatalf("pre-delete of a 功能版本 must succeed without a capture: %v", err)
	}
	if srv.DiffStore().HasLiveSnapshot(v) {
		t.Fatal("a 功能版本 was captured before delete")
	}
}

func TestRC6B1ProductionAndManualRules(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	st := srv.DiffStore()
	capID := func(rel string) string {
		snap, err := st.CaptureFolder(rel, filepath.Join(root, filepath.FromSlash(rel)), "seal")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		return snap.Meta.ID
	}
	feat := capID(rc6Ver(t, root, "DEMO-PROJ/DEMO-B61/功能版本/DEMO-G-APP_V01.1Y_B61.01", "f"))
	y43 := capID(rc6Ver(t, root, "DEMO-PROJ/DEMO-B60/正式版本/DEMO-G-APP_V01.1Y_B60", "y60"))
	y44 := capID(rc6Ver(t, root, "DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1Y_B61", "y61"))
	o44 := capID(rc6Ver(t, root, "DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1O_B61", "o61"))

	codeOf := func(body string) string {
		var e struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal([]byte(body), &e)
		return e.Code
	}
	rec := doAuthPOST(t, srv, "/api/diff/production", fmt.Sprintf(`{"snapshot_id":%q,"production":true}`, feat), ck, csrf)
	if rec.Code != http.StatusConflict || codeOf(rec.Body.String()) != "production_feature" || !strings.Contains(rec.Body.String(), "功能版本不能标已上生产") {
		t.Fatalf("mark feature = %d %s, want 409 production_feature", rec.Code, rec.Body.String())
	}
	if rec := doAuthPOST(t, srv, "/api/diff/production", fmt.Sprintf(`{"snapshot_id":%q,"production":false}`, feat), ck, csrf); rec.Code != http.StatusOK {
		t.Fatalf("cancel on feature = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := doAuthPOST(t, srv, "/api/diff/production", fmt.Sprintf(`{"snapshot_id":%q,"production":true}`, y44), ck, csrf); rec.Code != http.StatusOK {
		t.Fatalf("mark formal = %d %s", rec.Code, rec.Body.String())
	}

	for _, pair := range [][2]string{{y43, o44}, {feat, y44}} {
		rec := doAuthPOST(t, srv, "/api/diff/compare", fmt.Sprintf(`{"old_id":%q,"new_id":%q}`, pair[0], pair[1]), ck, csrf)
		if rec.Code != http.StatusConflict || codeOf(rec.Body.String()) != "diff_formal_only" {
			t.Fatalf("compare %v = %d %s, want 409 diff_formal_only", pair, rec.Code, rec.Body.String())
		}
	}
	if rec := doAuthPOST(t, srv, "/api/diff/compare", fmt.Sprintf(`{"old_id":%q,"new_id":%q}`, y43, y44), ck, csrf); rec.Code != http.StatusOK {
		t.Fatalf("compare Y60 vs Y61 = %d %s", rec.Code, rec.Body.String())
	}

	// The snapshot list no longer offers 功能版本.
	var list struct {
		Snapshots []struct {
			ID string `json:"id"`
		} `json:"snapshots"`
	}
	_ = json.Unmarshal(doAuthGET(t, srv, "/api/diff/snapshots", ck, "").Body.Bytes(), &list)
	for _, s := range list.Snapshots {
		if s.ID == feat {
			t.Fatal("snapshot list still offers a 功能版本")
		}
	}
}

// The cards API says who compared a version with what; 功能版本 have none.
func TestRC6B1CardsAPI(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)
	a := b3cVer(t, root, "DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1Y_B61", "61a")
	b := b3cVer(t, root, "DEMO-PROJ/DEMO-B61/正式版本/DEMO-G-APP_V01.1Y_B61.02", "61b")
	for _, v := range []string{a, b} {
		srv.captureVersionFolder(v, filepath.Join(root, filepath.FromSlash(v)), "")
	}
	cards := func() string {
		return doAuthGET(t, srv, "/api/diff/cards?layer="+"DEMO-PROJ/DEMO-B61/正式版本", ck, "").Body.String()
	}
	if body := cards(); strings.Count(body, `"state":"not_compared"`) != 2 {
		t.Fatalf("nobody compared yet: %.400s", body)
	}
	captureAndCompare(t, srv, b, filepath.Join(root, filepath.FromSlash(b)))
	body := cards()
	for _, want := range []string{"比 DEMO-G-APP_V01.1Y_B61：新增 0、修改 1、删除 0 个文件", `"compared_by":"` + m2User + `"`, `"state":"not_compared"`} {
		if !strings.Contains(body, want) {
			t.Errorf("cards API lacks %q: %.400s", want, body)
		}
	}
	feat := doAuthGET(t, srv, "/api/diff/cards?layer="+"DEMO-PROJ/DEMO-B61/功能版本", ck, "").Body.String()
	if !strings.Contains(feat, `"cards":{}`) {
		t.Errorf("功能版本 layer cards = %s, want none", feat)
	}
}
