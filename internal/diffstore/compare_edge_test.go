package diffstore

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What the independent review of the comparison by module found: answers
// that said less, or more, than was known.

const mapperOf = `<?xml version="1.0"?><!DOCTYPE mapper PUBLIC "-//mybatis.org//DTD Mapper 3.0//EN" "http://mybatis.org/dtd/mybatis-3-mapper.dtd"><mapper namespace="demo.M"><select id="a">SELECT %s FROM demo_t</select></mapper>`

func only(name string, m module) map[string]module { return map[string]module{name: m} }

func order(body string) map[string]module { return only("demo-order", plain("order", body)) }

func compared(t *testing.T, s *Store, m SnapshotMeta) *Report {
	t.Helper()
	if err := s.BeginCompare(m, "demo-user"); err != nil {
		t.Fatal(err)
	}
	r := suggested(t, s, m)
	if err := s.EndCompare(m, r, ""); err != nil {
		t.Fatal(err)
	}
	return r
}

func cardOf(t *testing.T, s *Store, rel string) *CardSummary {
	t.Helper()
	c, ok := s.GetCardSummary(rel)
	if !ok {
		t.Fatalf("no card of %s", rel)
	}
	return c
}

func setOwn(t *testing.T, s *Store, names ...string) {
	t.Helper()
	c := s.Config()
	c.OwnModules = names
	if err := s.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRulesChanged(); err != nil {
		t.Fatal(err)
	}
	s.RefreshParts()
}

func recycleAs(s *Store, ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Snapshots {
		if m := &s.state.Snapshots[i]; slices.Contains(ids, m.ID) {
			m.RetainState = RetainRecycled
		}
	}
}

func says(t *testing.T, text string, want ...string) {
	t.Helper()
	if strings.Contains(text, "无变化") {
		t.Errorf("%q", text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%q does not say %q", text, w)
		}
	}
}

func TestConclusionTellsWhatWasNotCompared(t *testing.T) {
	s := newStore(t)
	mod := func(fix, third string) module {
		m := plain("order", fix)
		m.libs = map[string]files{"demo-core-1.0.jar": {"c.txt": "c"}, "thirdparty-json-" + third + ".jar": {"x.class": third}}
		if third == "2.2" {
			m.libs["thirdparty-new-1.0.jar"] = files{"n.class": "n"}
		}
		return m
	}
	a := release(t, s, "20261205", "SP32", only("demo-order", mod("0", "2.1")), nil)
	says(t, suggested(t, s, a).SummaryText, "没有更早的版本：1 个模块首次出现")
	b := release(t, s, "20261206", "SP33", only("demo-order", mod("0", "2.2")), nil)
	says(t, suggested(t, s, b).SummaryText, "第三方 JAR 变化 2 个（新引入 1 个）")
	c := release(t, s, "20261207", "PTF30", map[string]module{"demo-order": mod("1", "2.2"), "demo-pay": plain("pay", "0")}, nil)
	d := release(t, s, "20261208", "SP34", only("demo-user", plain("user", "0")), nil)
	says(t, compareAs(t, s, CompareRequest{NewID: d.ID, Pick: PickRelease, BaseID: c.ID}).SummaryText, "PTF30", "1 项所选版本没出，没比")

	recycleAs(s, a.ID, b.ID)
	says(t, suggested(t, s, c).SummaryText, "比 DEMO-G-APP_V01.1Y_SP33", "1 项内容不同，明细已清理", "1 个模块首次出现")

	// Everything compared and equal: only then nothing changed.
	e := release(t, s, "20261209", "SP35", only("demo-user", plain("user", "0")), nil)
	if r := suggested(t, s, e); r.SummaryText != "比 DEMO-G-APP_V01.1Y_SP34：无变化" {
		t.Error(r.SummaryText)
	}
}

// A release of configuration files alone has a baseline too.
func TestConclusionOfConfigOnlyRelease(t *testing.T) {
	s := newStore(t)
	release(t, s, "20261205", "SP32", nil, files{"exe/config/app.yml": "a: 1"})
	now := release(t, s, "20261220", "SP33", nil, files{"exe/config/app.yml": "a: 2"})
	if r := suggested(t, s, now); !strings.HasPrefix(r.SummaryText, "比 DEMO-G-APP_V01.1Y_SP32：新增 0、修改 1") {
		t.Error(r.SummaryText)
	}
}

// Without the permission for the SQL list a card has no SQL figure in any
// state it can be in.
func TestCardWithoutSQLInEveryState(t *testing.T) {
	s := newStore(t)
	mk := func(col string) map[string]module {
		m := plain("order", "0")
		m.code["mapper/A.xml"] = fmt.Sprintf(mapperOf, col)
		return only("demo-order", m)
	}
	release(t, s, "20261205", "SP32", mk("a"), files{"db/a.sql": "x"})
	now := release(t, s, "20261220", "SP33", mk("b"), files{"db/a.sql": "y"})
	compared(t, s, now)
	if c := cardOf(t, s, now.VersionRel); !strings.Contains(c.SummaryText, "SQL 变化 1 条") || c.Warnings != 1 {
		t.Fatalf("%+v", c)
	}
	check := func(state string) {
		t.Helper()
		c := cardOf(t, s, now.VersionRel)
		h := c.WithoutSQL()
		if c.State != state || strings.Contains(h.SummaryText, "SQL") || !strings.Contains(h.SummaryText, "修改 1") || h.Warnings+h.SQLWarnings+h.SQLChangeCount != 0 {
			t.Errorf("%s: %+v", state, h)
		}
	}
	check(CardReady)
	_ = s.BeginCapture(now.VersionRel)
	check(CardPending)
	_ = s.FailCapture(now.VersionRel, "x")
	check(CardFailed)
}

// A jar that came onto the list later is recorded by its directory only in
// a version whose folder is gone: no SQL, no content.
func TestJarListedLaterAgainstOldRecord(t *testing.T) {
	mk := func(bin, col string) map[string]module {
		m := plain("order", "0")
		m.libs = map[string]files{"demo-core-1.0.jar": {"data/x.bin": bin, "mapper/B.xml": fmt.Sprintf(mapperOf, col)}}
		return only("demo-order", m)
	}
	for _, c := range []struct {
		bin, col string
		noCRC    bool
		modified int
		unsure   int
		sqlNote  bool
	}{
		{"AAAA", "b", false, 0, 0, false},
		{"BBBB", "b", false, 1, 0, false},
		{"BBBB", "b", true, 0, 1, false}, // taken by an older program
		{"AAAA", "c", false, 1, 0, true},
	} {
		s := newStore(t)
		setOwn(t, s, "nothing")
		release(t, s, "20261205", "SP32", mk("AAAA", "b"), nil)
		setOwn(t, s, "demo-core")
		now := release(t, s, "20261220", "SP33", mk(c.bin, c.col), nil)
		if c.noCRC {
			snap, err := s.LoadSnapshot(now.ID)
			if err != nil {
				t.Fatal(err)
			}
			for i := range snap.Files {
				if !snap.Files[i].CDOnly {
					snap.Files[i].CRC32 = 0
				}
			}
			if _, err := s.saveSnapshotFile(snap); err != nil {
				t.Fatal(err)
			}
		}
		r := suggested(t, s, now)
		p := partOf(t, r, "demo-order")
		if len(r.Modified) != c.modified || len(r.Unsure) != c.unsure || p.Unsure != c.unsure {
			t.Errorf("%+v: modified %v, unsure %v", c, rels(r.Modified), r.Unsure)
		}
		if len(r.SQLChanges) != 0 || (p.SQLNote != "") != c.sqlNote || r.SQLPartial != c.sqlNote {
			t.Errorf("%+v: SQL %+v, note %q", c, r.SQLChanges, p.SQLNote)
		}
		if c.unsure > 0 {
			says(t, r.SummaryText, "1 个文件无法确认变没变")
		}
		if q := partOf(t, r.WithoutSQL(), "demo-order"); q.SQLNote != "" {
			t.Error("the note on SQL is shown to everyone")
		}
	}
}

// A module that could not be opened on one side has no SQL on record there.
func TestUnopenedModuleHasNoNewSQL(t *testing.T) {
	s := newStore(t)
	m := plain("order", "0")
	m.code["mapper/A.xml"] = fmt.Sprintf(mapperOf, "a")
	shut(t, s, func() { release(t, s, "20261205", "SP32", only("demo-order", m), nil) })
	r := suggested(t, s, release(t, s, "20261220", "SP33", only("demo-order", m), nil))
	if len(r.SQLChanges) != 0 || partOf(t, r, "demo-order").SQLNote == "" {
		t.Errorf("%+v", r.SQLChanges)
	}
}

// shut runs f while no nested package is small enough to be opened.
func shut(t *testing.T, s *Store, f func()) {
	t.Helper()
	was := maxSnapInMemZipBytes
	maxSnapInMemZipBytes = 10
	s.SetMaxNested(10)
	defer func() { maxSnapInMemZipBytes = was; s.SetMaxNested(0) }()
	f()
}

// The last release could not be opened, this one and the one before could:
// that alone reverts nothing.
func TestRevertedWithUnopenedLast(t *testing.T) {
	s := newStore(t)
	release(t, s, "20261205", "SP32", order("0"), nil)
	shut(t, s, func() { release(t, s, "20261215", "PTF30", order("0"), nil) })
	if r := suggested(t, s, release(t, s, "20261220", "SP33", order("0"), nil)); len(r.Reverted) != 0 {
		t.Errorf("%+v", r.Reverted)
	}
}

func TestListChangedWhileCapturing(t *testing.T) {
	s := newStore(t)
	done := false
	testCaptureHook = func(string) {
		if !done {
			done = true
			setOwn(t, s, "demo-core", "demo-util")
		}
	}
	defer func() { testCaptureHook = nil }()
	m := release(t, s, "20261205", "SP32", order("0"), nil)
	if m = metaByID(s, m.ID); !done || s.NeedsCapture(m, true) || m.Superseded {
		t.Errorf("hook %v, %+v", done, m)
	}
}

// A version whose large module an older program left shut is captured again
// though its files did not change; once is enough.
func TestOldCaptureOfLargeModuleIsNotReused(t *testing.T) {
	s := newStore(t)
	dir := b3Dir(t, map[string]string{"demo-a/BOOT-INF/classes/a.txt": "1"})
	rel := "DEMO-PROJ/20261205/正式版本/DEMO-G-APP_V01.1Y_SP32"
	digest, _ := ComputeFolderDigest(dir)
	old, _, err := s.CaptureFolderDigest(rel, dir, "seal", digest)
	if err != nil {
		t.Fatal(err)
	}
	old.SQLUnscanned = []SQLSkip{{Location: "x.jar", Reason: "嵌套包超过 64 MB，未展开扫描"}}
	_, _ = s.saveSnapshotFile(old)
	s.mu.Lock()
	s.state.Snapshots[0].CaptureVersion = 0
	s.mu.Unlock()
	for i, want := range []bool{false, true} {
		if _, reused, err := s.CaptureFolderDigest(rel, dir, "seal", digest); err != nil || reused != want {
			t.Errorf("capture %d: reused=%v %v", i+1, reused, err)
		}
	}
}

// The list changes, and the version is captured anew, while its comparison
// runs. Whichever ends first, the card is about the present snapshot and
// says that the list has changed.
func TestListChangedWhileComparing(t *testing.T) {
	for _, captureFirst := range []bool{true, false} {
		s := newStore(t)
		release(t, s, "20261205", "SP32", order("0"), nil)
		dir := b3Dir(t, map[string]string{"demo-order/BOOT-INF/classes/a.txt": "1"})
		rel := "DEMO-PROJ/20261220/正式版本/DEMO-G-APP_V01.1Y_SP33"
		first, _, err := s.CaptureFolderDigest(rel, dir, "seal", "same")
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Captured(first.Meta)
		_ = s.BeginCompare(first.Meta, "demo-user")
		rep := suggested(t, s, first.Meta)
		setOwn(t, s, "other")
		again, reused, err := s.CaptureFolderDigest(rel, dir, "seal", "same")
		if err != nil || reused {
			t.Fatal(reused, err)
		}
		steps := []func() error{
			func() error { return s.Captured(again.Meta) },
			func() error { return s.EndCompare(first.Meta, rep, "") },
		}
		if !captureFirst {
			slices.Reverse(steps)
		}
		for _, f := range steps {
			if err := f(); err != nil {
				t.Fatal(err)
			}
		}
		if c := cardOf(t, s, rel); c.SnapshotID != again.Meta.ID || !c.RulesChanged || c.ReportID != rep.ID || c.State != CardReady {
			t.Errorf("capture first %v: %+v", captureFirst, c)
		}
	}
}

func TestFailedRecaptureKeepsResult(t *testing.T) {
	s := newStore(t)
	release(t, s, "20261205", "SP32", order("0"), nil)
	now := release(t, s, "20261220", "SP33", order("1"), nil)
	rep := compared(t, s, now)
	if _, _, err := s.CaptureFolderDigest(now.VersionRel, filepath.Join(t.TempDir(), "gone"), "seal", "other"); err == nil {
		t.Fatal("captured")
	}
	_ = s.FailCapture(now.VersionRel, "x")
	if c := cardOf(t, s, now.VersionRel); c.State != CardReady || c.ReportID != rep.ID || c.Error != "" {
		t.Errorf("%+v", c)
	}
}

func TestOwnJarNamedAfterRelease(t *testing.T) {
	for _, sep := range []string{"-DEMO-G-APP_V01.1Y_", "-V01.1Y_", "_", "-1.0-"} {
		s := newStore(t)
		mod := func(tag, body string) map[string]module {
			m := plain("order", "0")
			m.libs = map[string]files{"demo-core" + sep + tag + ".jar": {"core.txt": body}}
			return only("demo-order", m)
		}
		release(t, s, "20261205", "SP32", mod("SP32", "1"), nil)
		r := suggested(t, s, release(t, s, "20261220", "SP33", mod("SP33", "2"), nil))
		if len(r.Modified) != 1 || r.Modified[0].Jar != "demo-core" || len(r.ThirdPartyJars) != 0 {
			t.Errorf("%q: %v, %+v", sep, rels(r.Modified), r.ThirdPartyJars)
		}
		names := []string{}
		for _, c := range s.OwnCandidates() {
			names = append(names, c.Name)
		}
		if !slices.Equal(names, []string{"demo-core"}) {
			t.Errorf("%q: offered %q", sep, names)
		}
	}
}

// Folders and jars named after the batch, or with something in the name
// that no rule knows.
func TestBatchInPathsAndNames(t *testing.T) {
	for _, c := range []struct{ old, now, jar string }{
		{"20261228", "20270123", "demo-order-%s.jar"},
		{"P2612", "P2701", "demo-order-%s.jar"},
		{"P2612", "P2701", "%s_demo-order_1.jar"},
		{"P2612", "P2701", "demo-order-build%.3s%[1]s.jar"},
	} {
		s := newStore(t)
		mk := func(batch, body string) files {
			m := plain("order", body)
			m.code["mapper/A.xml"] = fmt.Sprintf(mapperOf, "a"+body)
			return files{
				"exe/config/" + batch + "/app.yml": "port: " + body,
				"exe/pack_" + batch + ".zip":       files{"demo-order/" + fmt.Sprintf(c.jar, batch): m.build(t, batch)}.zip(t),
			}
		}
		release(t, s, c.old, "SP32", nil, mk(c.old, "1"))
		r := suggested(t, s, release(t, s, c.now, "SP33", nil, mk(c.now, "2")))
		for _, p := range r.Parts {
			if p.Kind != PartOther && (p.Status != PartCompared || p.Modified == 0) {
				t.Errorf("%+v: %+v", c, p)
			}
		}
		if len(r.SQLChanges) != 1 || r.SQLChanges[0].ChangeType != "modified" {
			t.Errorf("%+v: %+v", c, r.SQLChanges)
		}
	}
	// Two modules in one folder are not taken for one another.
	s := newStore(t)
	pack := func(jar string) files {
		return files{"exe/pack.zip": files{"app/" + jar: plain("x", "0").build(t, "x")}.zip(t)}
	}
	release(t, s, "20261205", "SP32", nil, pack("demo-a.jar"))
	if r := suggested(t, s, release(t, s, "20261220", "SP33", nil, pack("demo-b.jar"))); partOf(t, r, "demo-b").Status != PartFirst {
		t.Errorf("%+v", r.Parts)
	}
}

// A release between the two whose record is gone may have shipped the
// module as well.
func TestLostReleaseInBetween(t *testing.T) {
	s := newStore(t)
	first := release(t, s, "20261205", "SP32", order("0"), nil)
	mid := release(t, s, "20261215", "PTF30", order("1"), nil)
	now := release(t, s, "20261220", "SP33", order("0"), nil)
	recycleAs(s, mid.ID)
	s.mu.Lock()
	for i := range s.state.Snapshots {
		if m := &s.state.Snapshots[i]; m.ID == mid.ID {
			m.Parts, m.PartsRules = nil, ""
		}
	}
	s.mu.Unlock()
	for _, r := range []*Report{suggested(t, s, now), compareAs(t, s, CompareRequest{NewID: now.ID, Pick: PickRelease, BaseID: first.ID})} {
		if p := partOf(t, r, "demo-order"); p.Status != PartCompared || !strings.Contains(p.Note, "PTF30 记录已清理") {
			t.Errorf("%+v", p)
		}
	}
	p, err := s.Plan(now.ID)
	if err != nil || !slices.Equal(p.Parts[0].Lost, []string{mid.VersionName}) {
		t.Errorf("%v %+v", err, p.Parts)
	}
}

func TestRetentionWaitsForPartsAndComparisons(t *testing.T) {
	s := newStore(t)
	s.SetFolderExists(func(string) bool { return false })
	a := release(t, s, "20261201", "SP31", map[string]module{"demo-order": plain("order", "0"), "demo-pay": plain("pay", "0")}, nil)
	release(t, s, "20261205", "SP32", order("0"), nil)
	release(t, s, "20261206", "SP33", order("0"), nil)
	s.mu.Lock()
	for i := range s.state.Snapshots {
		s.state.Snapshots[i].Parts, s.state.Snapshots[i].PartsRules = nil, "" // as 0.9.3 left them
	}
	s.state.Snapshots[0].RetainState, s.state.Snapshots[0].RecyclableSince = RetainRecyclable, time.Now().Add(-8*24*time.Hour).Unix()
	s.mu.Unlock()
	if r := s.RunRetention(); slices.Contains(r.IDs, a.ID) {
		t.Error("the last release of demo-pay is gone")
	}

	s = newStore(t)
	s.SetFolderExists(func(string) bool { return false })
	var list []SnapshotMeta
	for i := range 4 {
		list = append(list, release(t, s, fmt.Sprint(20261201+i), fmt.Sprint("SP3", i), order(fmt.Sprint(i)), nil))
	}
	c := s.Config()
	c.GraceDays = 0
	_ = s.SaveConfig(c)
	_ = s.BeginCompare(list[3], "demo-user")
	if r := s.RunRetention(); r.Recycled != 0 {
		t.Errorf("recycled during a comparison: %v", r.IDs)
	}
	rep := compareAs(t, s, CompareRequest{NewID: list[3].ID, Pick: PickRelease, BaseID: list[0].ID})
	_ = s.EndCompare(list[3], rep, "")
	if r := s.RunRetention(); !slices.Contains(r.IDs, list[1].ID) {
		t.Errorf("kept for ever: %v", r.IDs)
	}
}

// Sealed again with other content: until its snapshot is there, only the
// old content could be compared, and the card must not forget to wait.
func TestNoComparisonWhileSnapshotIsOutdated(t *testing.T) {
	s := newStore(t)
	release(t, s, "20261205", "SP32", order("0"), nil)
	now := release(t, s, "20261220", "SP33", order("1"), nil)
	req := CompareRequest{NewID: now.ID, Pick: PickSuggested}
	refused := func(state string) {
		t.Helper()
		if s.CheckCompare(req) == nil || s.BeginCompare(now, "demo-user") == nil {
			t.Error(state + ": the content of before can be compared")
		}
		if c := cardOf(t, s, now.VersionRel); c.State != state || c.SnapshotID != "" {
			t.Errorf("%+v", c)
		}
	}
	// Sealed again while the comparison runs.
	_ = s.BeginCompare(now, "demo-user")
	rep := suggested(t, s, now)
	_ = s.BeginCapture(now.VersionRel)
	_ = s.EndCompare(now, rep, "")
	refused(CardPending)
	if l := s.UncapturedPendingCards(); !slices.Equal(l, []string{now.VersionRel}) {
		t.Errorf("a restart would not take the snapshot: %v", l)
	}
	_ = s.FailCapture(now.VersionRel, "x")
	refused(CardFailed)

	next := release(t, s, "20261220", "SP33", order("2"), nil)
	c := cardOf(t, s, now.VersionRel)
	if c.State != CardNotCompared || c.SnapshotID != next.ID || len(c.History) != 1 || c.History[0].ReportID != rep.ID {
		t.Errorf("%+v", c)
	}
	compared(t, s, next)
}

func TestRetentionDoesNotWaitForParts(t *testing.T) {
	s := newStore(t)
	s.partsMu.Lock()
	defer s.partsMu.Unlock()
	done := make(chan struct{})
	go func() { s.RunRetention(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("it waits")
	}
}
