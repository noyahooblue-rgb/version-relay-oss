package web

import (
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"version-relay/internal/diffstore"
	"version-relay/internal/filehold"
)

func holdFile(t *testing.T, p string) func() {
	t.Helper()
	release, err := filehold.Hold(p)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// A file of the version is held while its data is prepared. Once it is let
// go the service makes up for it, by itself or at the next start.
func TestFailedCaptureIsMadeUpFor(t *testing.T) {
	root, data := b10Dirs(t)
	srv := b10ServerOn(t, root, data, "", "")
	defer func() { srv.Close() }()
	fail := func(batch string) (string, func()) {
		t.Helper()
		layer := "DEMO-PROJ/" + batch + "/正式版本"
		rel := layer + "/DEMO-G-APP_V01.1Y_B" + batch[6:]
		b3cVer(t, root, rel, batch)
		if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
			t.Fatal(err)
		}
		release := holdFile(t, filepath.Join(root, filepath.FromSlash(rel), "demo-a", "BOOT-INF", "classes", "a.txt"))
		srv.triggerSealedLayerDiffs(layer)
		c := waitForCardReady(t, srv, rel)
		if c.State != diffstore.CardFailed || !strings.Contains(c.Error, "自动再试") {
			t.Fatalf("%+v", c)
		}
		if runtime.GOOS == "windows" && !strings.Contains(c.Error, "“a.txt”正被别的程序占用") {
			t.Errorf("%q", c.Error)
		}
		return rel, release
	}

	rel, release := fail("20261220")
	release()
	srv.retryCaptures(time.Now()) // too early
	if c, _ := srv.DiffStore().GetCardSummary(rel); c.State != diffstore.CardFailed {
		t.Errorf("%+v", c)
	}
	srv.retryCaptures(time.Now().Add(2 * time.Minute))
	wantCaptured := func(rel string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if c, _ := srv.DiffStore().GetCardSummary(rel); c.State == diffstore.CardNotCompared {
				return
			} else if time.Now().After(end) {
				t.Fatalf("not made up for: %+v", c)
			}
		}
	}
	wantCaptured(rel)
	if len(srv.retries) != 0 {
		t.Error("it goes on trying")
	}

	rel, release = fail("20261221")
	release()
	srv.Close()
	srv = b10ServerOn(t, root, data, "", "")
	wantCaptured(rel)
}

func TestCaptureRetryBacksOff(t *testing.T) {
	s := &Server{}
	if !s.captureFailed("v") || s.captureFailed("v") {
		t.Error("the first failure in a row goes into the log, the others do not")
	}
	if w := s.retries["v"].wait; w != 2*retryFirst {
		t.Error(w)
	}
	for range 20 {
		s.captureFailed("v")
	}
	if w := s.retries["v"].wait; w != retryMax {
		t.Error(w)
	}
}

// config.json is held at the start: the settings page neither shows nor
// takes anything, and nothing is captured under the default rule. The
// service goes on by itself once the file can be read.
func TestHeldConfigAtStart(t *testing.T) {
	root, data := b10Dirs(t)
	srv := b10ServerOn(t, root, data, "", "")
	defer func() { srv.Close() }()
	if err := srv.Users().Add(m2User, m2Pass, 8); err != nil {
		t.Fatal(err)
	}
	c := srv.DiffStore().Config()
	c.VersionPattern = strings.Replace(c.VersionPattern, "_B(?P<build>", "_(?:B|SP|PTF)(?P<build>", 1)
	c.OwnModules = []string{"demo-core"}
	if err := srv.DiffStore().SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	layer := "DEMO-PROJ/20261220/正式版本"
	rel := layer + "/DEMO-G-APP_V01.1Y_SP33"
	b3cVer(t, root, rel, "1")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	srv.triggerSealedLayerDiffs(layer)
	id := waitForCardReady(t, srv, rel).SnapshotID
	srv.Close()

	release := holdFile(t, filepath.Join(data, "diff", "config.json"))
	srv = b10ServerOn(t, root, data, "", "")
	ck, csrf := loginAdminForTest(t, srv)
	for _, call := range [][2]string{{"get", "{}"}, {"set", `{"own_modules":["demo-util"]}`}} {
		if rec := doAuthPOST(t, srv, "/api/admin/diff/config/"+call[0], call[1], ck, csrf); rec.Code != 503 || !strings.Contains(rec.Body.String(), "config.json") {
			t.Errorf("%s: %d %s", call[0], rec.Code, rec.Body)
		}
	}
	if rec := doAuthPOST(t, srv, "/api/admin/version-rule/preview", `{"names":[]}`, ck, csrf); rec.Code != 503 {
		t.Errorf("the default rule passes for the one in force: %d", rec.Code)
	}
	if _, err := srv.cleanableIn(layer); err == nil {
		t.Error("old versions are picked for deletion by the default rule")
	}
	page := doAuthGET(t, srv, "/diff", ck, "").Body.String()
	if !strings.Contains(page, "比对设置读不出来") || strings.Contains(page, "重试迁移") || strings.Contains(page, data) {
		t.Error("the page does not say so")
	}
	srv.recoverConfig()
	if m, _ := srv.DiffStore().FindSnapshotByVersionRel(rel); srv.DiffStore().ConfigUnread() == nil || m.ID != id || m.Unrecognized {
		t.Errorf("%+v", m)
	}
	release()
	srv.recoverConfig()
	if got := srv.DiffStore().Config(); got.VersionPattern != c.VersionPattern || len(got.OwnModules) != 1 || got.OwnModules[0] != "demo-core" {
		t.Errorf("%+v", got)
	}
	if rec := doAuthPOST(t, srv, "/api/admin/diff/config/set", `{"own_modules":["demo-util"]}`, ck, csrf); rec.Code != 200 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// The latest comparison came to nothing while an earlier result is there:
// the card must not pass the old result off as the new one.
func TestCardTellsOfUnfinishedComparison(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/20261220/正式版本"
	rel := layer + "/DEMO-G-APP_V01.1Y_B33"
	b3cVer(t, root, rel, "1")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	srv.triggerSealedLayerDiffs(layer)
	waitForCardReady(t, srv, rel)
	captureAndCompare(t, srv, rel, "")
	m, _ := srv.DiffStore().FindSnapshotByVersionRel(rel)
	pol := srv.AccessPolicy().Policy()
	pol.DevCIDRs = []string{"198.19.5.0/24"}
	if _, err := srv.AccessPolicy().Set(pol); err != nil {
		t.Fatal(err)
	}
	page := func() string {
		return doAuthGET(t, srv, "/browse/DEMO-PROJ/20261220/"+url.PathEscape("正式版本"), nil, "198.19.5.42:12345").Body.String()
	}
	if err := srv.DiffStore().BeginCompare(m, m2User); err != nil {
		t.Fatal(err)
	}
	if b := page(); !strings.Contains(b, "正在重新比") {
		t.Error("running: not said")
	}
	if err := srv.DiffStore().EndCompare(m, nil, "x"); err != nil {
		t.Fatal(err)
	}
	if b := page(); !strings.Contains(b, "最近一次比对没有完成") || !strings.Contains(b, `data-diff-state="ready"`) {
		t.Error("failed: not said")
	}
}

// The publishing settings are written at every start, so a held file must
// stop that.
func TestHeldPublishConfigAtStart(t *testing.T) {
	root, data := b10Dirs(t)
	srv := b10ServerOn(t, root, data, "", "")
	defer func() { srv.Close() }()
	c := srv.JFrog().PublishConfig()
	c.AutoPublish = true
	if err := srv.JFrog().SetPublishConfig(c); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	p := filepath.Join(data, "jfrog-tasks", "publish_config.json")
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	release := holdFile(t, p)
	srv = b10ServerOn(t, root, data, "", "")
	if srv.JFrog().SetPublishConfig(c) == nil {
		t.Error("saved over a file nobody could read")
	}
	srv.Close()
	release()
	srv = b10ServerOn(t, root, data, "", "")
	if got := srv.JFrog().PublishConfig(); !got.AutoPublish {
		t.Errorf("the setting is gone: %+v", got)
	}
}
