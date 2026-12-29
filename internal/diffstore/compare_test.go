package diffstore

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// savedCompare stores two snapshots a test has changed, and compares them.
func savedCompare(t *testing.T, st *Store, old, now *Snapshot) *Report {
	t.Helper()
	for _, s := range []*Snapshot{old, now} {
		if _, err := st.saveSnapshotFile(s); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := st.Compare(old.Meta.ID, now.Meta.ID, "demo-user")
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

type files map[string]string

func (f files) zip(t *testing.T) string {
	t.Helper()
	names := make([]string, 0, len(f))
	for n := range f {
		names = append(names, n)
	}
	slices.Sort(names)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(f[n]))
	}
	_ = zw.Close()
	return buf.String()
}

// module is one deployed module: files of its own code (under
// BOOT-INF/classes) and jars (under BOOT-INF/lib).
type module struct {
	code files
	libs map[string]files
}

// build makes the module's jar. The build tool writes some files anew each
// time, here with the version in them.
func (m module) build(t *testing.T, tag string) string {
	out := files{"META-INF/MANIFEST.MF": "Built-For: " + tag, "BOOT-INF/classes/git.properties": tag}
	for n, b := range m.code {
		out["BOOT-INF/classes/"+n] = b
	}
	for n, jar := range m.libs {
		in := files{"META-INF/MANIFEST.MF": "Built-For: " + tag}
		if n != "demo-core-1.0.jar" {
			in = files{}
		}
		for f, b := range jar {
			in[f] = b
		}
		out["BOOT-INF/lib/"+n] = in.zip(t)
	}
	return out.zip(t)
}

// release puts a 正式版本 together the way it is really shipped:
// exe/tsf_<version>.zip -> one folder per module -> its jar.
func release(t *testing.T, s *Store, batch, tag string, mods map[string]module, more files) SnapshotMeta {
	t.Helper()
	name := "DEMO-G-APP_V01.1Y_" + tag
	pack := files{}
	for n, m := range mods {
		pack[n+"/"+n+"-1.0."+strings.Trim(tag, "SPTF")+".jar"] = m.build(t, tag)
	}
	all := map[string][]byte{"reldoc/安装手册.doc": []byte(tag)}
	if len(pack) > 0 {
		all["exe/tsf_"+name+".zip"] = []byte(pack.zip(t))
	}
	for n, b := range more {
		all[n] = []byte(b)
	}
	snap := capture(t, s, "DEMO-PROJ/"+batch+"/正式版本/"+name, all)
	if err := s.Captured(snap.Meta); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct sealed_at
	return snap.Meta
}

// newStore recognises SP and PTF names, as the site is set up.
func newStore(t *testing.T) *Store {
	t.Helper()
	s := openTest(t)
	c := s.Config()
	c.VersionPattern = strings.Replace(c.VersionPattern, "_B(?P<build>", "_(?:B|SP|PTF)(?P<build>", 1)
	c.OwnModules = []string{"demo-core"}
	if err := s.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	return s
}

func suggested(t *testing.T, s *Store, m SnapshotMeta) *Report {
	t.Helper()
	return compareAs(t, s, CompareRequest{NewID: m.ID, Pick: PickSuggested, By: "demo-user"})
}

func compareAs(t *testing.T, s *Store, r CompareRequest) *Report {
	t.Helper()
	rep, err := s.CompareRelease(r)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func partOf(t *testing.T, r *Report, name string) ReportPart {
	t.Helper()
	i := slices.IndexFunc(r.Parts, func(p ReportPart) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("no part %q in %+v", name, r.Parts)
	}
	return r.Parts[i]
}

func rels(list []FileDiff) []string {
	var out []string
	for _, f := range list {
		out = append(out, strings.Join(f.Modules, "+")+" "+f.Rel)
	}
	slices.Sort(out)
	return out
}

const thirdJar = "thirdparty-json-2.1.jar"

func plain(name, fix string) module {
	return module{
		code: files{"demo/" + name + "/Main.class": "main", "demo/" + name + "/fix.txt": fix},
		libs: map[string]files{"demo-core-1.0.jar": {"demo/core/core.txt": "core"}, thirdJar: {"x.class": "x"}},
	}
}

// The report of the field: everything read as new and deleted, because the
// outer package has the version in its name.
func TestOnlyTheVersionNumberChanged(t *testing.T) {
	s := newStore(t)
	mods := map[string]module{"demo-order": plain("order", "0"), "demo-pay": plain("pay", "0")}
	release(t, s, "P2612", "SP32", mods, files{"exe/config/DEMO-G-APP_V01.1Y_B50.01/app.yml": "port: 1"})
	now := release(t, s, "P2701", "SP33", mods, files{"exe/config/DEMO-G-APP_V01.1Y_B51.03/app.yml": "port: 1"})
	r := suggested(t, s, now)
	if n := len(r.Added) + len(r.Modified) + len(r.Deleted) + len(r.ThirdPartyJars) + len(r.Reverted) + len(r.JarSplits); n != 0 {
		t.Fatalf("%d changes: +%v ~%v -%v %+v", n, rels(r.Added), rels(r.Modified), rels(r.Deleted), r)
	}
	if want := "比 DEMO-G-APP_V01.1Y_SP32：无变化"; r.SummaryText != want {
		t.Errorf("summary %q, want %q", r.SummaryText, want)
	}
	if p := partOf(t, r, "demo-order"); p.Status != PartCompared || p.BuildInfo == 0 {
		t.Errorf("%+v", p)
	}
}

// SP32 ships everything, PTF30 only a fix of demo-order, SP33 everything
// again: each module is held against the release that last shipped it.
func TestEachModuleHasItsOwnBaseline(t *testing.T) {
	s := newStore(t)
	all := func(fix string) map[string]module {
		return map[string]module{"demo-order": plain("order", fix), "demo-pay": plain("pay", "0"), "demo-user": plain("user", "0")}
	}
	sp32 := release(t, s, "20261205", "SP32", all("0"), nil)
	ptf := release(t, s, "20261215", "PTF30", map[string]module{"demo-order": plain("order", "fixed")}, nil)
	r := suggested(t, s, ptf)
	if got := rels(r.Modified); !slices.Equal(got, []string{"demo-order BOOT-INF/classes/demo/order/fix.txt"}) || len(r.Added)+len(r.Deleted) != 0 {
		t.Fatalf("PTF30: %v +%v -%v", got, rels(r.Added), rels(r.Deleted))
	}
	if len(r.Absent) != 2 || r.Absent[0].Name != "demo-pay" || r.Absent[0].Last.ID != sp32.ID {
		t.Errorf("not shipped: %+v", r.Absent)
	}

	// The fix is there: no change.
	good := release(t, s, "20261220", "SP33", all("fixed"), nil)
	r = suggested(t, s, good)
	if p := partOf(t, r, "demo-order"); p.Base.ID != ptf.ID || p.Modified != 0 {
		t.Errorf("demo-order %+v", p)
	}
	if p := partOf(t, r, "demo-pay"); p.Base.ID != sp32.ID || p.Modified != 0 {
		t.Errorf("demo-pay %+v", p)
	}
	if len(r.Reverted) != 0 || r.Label != "按模块比上一版" {
		t.Errorf("label %q, reverted %+v", r.Label, r.Reverted)
	}
}

// SP33 without the fix of PTF30 is as SP32 was. Held against SP32 by hand
// nothing differs, and the missing fix is reported all the same.
func TestLostFixIsReportedWhateverTheBaseline(t *testing.T) {
	s := newStore(t)
	sp32 := release(t, s, "20261205", "SP32", map[string]module{"demo-order": plain("order", "0")}, nil)
	fixed := plain("order", "fixed")
	fixed.code["demo/order/Added.class"] = "new in PTF30"
	release(t, s, "20261215", "PTF30", map[string]module{"demo-order": fixed}, nil)
	sp33 := release(t, s, "20261220", "SP33", map[string]module{"demo-order": plain("order", "0")}, nil)
	for _, req := range []CompareRequest{
		{NewID: sp33.ID, Pick: PickSuggested},
		{NewID: sp33.ID, Pick: PickRelease, BaseID: sp32.ID},
	} {
		r := compareAs(t, s, req)
		var got []string
		for _, v := range r.Reverted {
			got = append(got, v.What+" "+v.Rel)
		}
		slices.Sort(got)
		if !slices.Equal(got, []string{"content BOOT-INF/classes/demo/order/fix.txt", "gone BOOT-INF/classes/demo/order/Added.class"}) {
			t.Errorf("%s: reverted %v", req.Pick, got)
		}
		p := partOf(t, r, "demo-order")
		if req.Pick == PickRelease && (p.Modified+p.Deleted != 0 || !slices.Equal(p.Between, []string{"DEMO-G-APP_V01.1Y_PTF30"})) {
			t.Errorf("against SP32: %+v", p)
		}
		if !strings.Contains(r.SummaryText, "2 处可能退回") {
			t.Errorf("summary %q", r.SummaryText)
		}
	}

	// A third content is a new change, not a step back.
	sp34 := release(t, s, "20261222", "SP34", map[string]module{"demo-order": plain("order", "other")}, nil)
	if r := suggested(t, s, sp34); len(r.Reverted) != 0 {
		t.Errorf("%+v", r.Reverted)
	}
}

func TestChosenReleaseLacksModule(t *testing.T) {
	s := newStore(t)
	release(t, s, "20261205", "SP32", map[string]module{"demo-order": plain("order", "0"), "demo-pay": plain("pay", "0")}, nil)
	ptf := release(t, s, "20261215", "PTF30", map[string]module{"demo-order": plain("order", "1")}, nil)
	now := release(t, s, "20261220", "SP33", map[string]module{"demo-order": plain("order", "2"), "demo-pay": plain("pay", "1"), "demo-new": plain("new", "0")}, nil)
	r := compareAs(t, s, CompareRequest{NewID: now.ID, Pick: PickRelease, BaseID: ptf.ID})
	for name, want := range map[string]string{"demo-order": PartCompared, "demo-pay": PartNotInBase, "demo-new": PartNotInBase} {
		if p := partOf(t, r, name); p.Status != want {
			t.Errorf("%s: %+v, want %s", name, p, want)
		}
	}
	if len(r.Added)+len(r.Deleted) != 0 || len(r.Modified) != 1 {
		t.Errorf("+%v ~%v -%v", rels(r.Added), rels(r.Modified), rels(r.Deleted))
	}
	r = suggested(t, s, now)
	if p := partOf(t, r, "demo-new"); p.Status != PartFirst {
		t.Errorf("%+v", p)
	}
	// One module by hand, the others as suggested.
	key := ""
	plan, err := s.Plan(now.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan.Parts {
		if p.Name == "demo-order" {
			key = p.Key
		}
	}
	sp32 := plan.Releases[1].ID
	r = compareAs(t, s, CompareRequest{NewID: now.ID, Pick: PickSuggested, Parts: map[string]string{key: sp32}})
	if p := partOf(t, r, "demo-order"); p.Base.ID != sp32 || len(p.Between) != 1 {
		t.Errorf("%+v", p)
	}
}

// One change of a shared jar of ours is one line with its modules; what
// the modules carry differently, or still have as it was, is said.
func TestOwnAndThirdPartyJars(t *testing.T) {
	s := newStore(t)
	mod := func(name, core string, third map[string]files) module {
		m := plain(name, "0")
		m.libs = map[string]files{"demo-core-1.0.jar": {"demo/core/core.txt": core}}
		for n, f := range third {
			m.libs[n] = f
		}
		return m
	}
	old := map[string]files{thirdJar: {"x.class": "x"}, "thirdparty-old-1.0.jar": {"o.class": "o"}, "demo-core-ext-1.0.jar": {"e.class": "e"}}
	release(t, s, "20261205", "SP32", map[string]module{"demo-order": mod("order", "1", old), "demo-pay": mod("pay", "1", old), "demo-user": mod("user", "1", old), "demo-msg": mod("msg", "1", old)}, nil)
	third := map[string]files{"thirdparty-json-2.2.jar": {"x.class": "y"}, "thirdparty-new-1.0.jar": {"n.class": "n"}, "demo-core-ext-1.0.jar": {"e.class": "changed"}}
	now := release(t, s, "20261220", "SP33", map[string]module{"demo-order": mod("order", "2", third), "demo-pay": mod("pay", "2", third), "demo-user": mod("user", "3", old)}, nil)
	r := suggested(t, s, now)
	if len(r.Modified) != 2 || r.Modified[0].Jar == "" || !slices.Equal(r.Modified[0].Modules, []string{"demo-order", "demo-pay"}) {
		t.Fatalf("%+v", r.Modified)
	}
	got := map[string]string{}
	for _, j := range r.ThirdPartyJars {
		got[j.Artifact] = j.ChangeType
		if len(j.Modules) != 2 {
			t.Errorf("%s: modules %v", j.Name, j.Modules)
		}
	}
	// demo-core-ext is not on the list: a name that begins alike is not ours.
	for name, want := range map[string]string{"thirdparty-json": "upgraded", "thirdparty-new": "added", "thirdparty-old": "deleted", "demo-core-ext": "modified"} {
		if got[name] != want {
			t.Errorf("%s: %q, want %q (%v)", name, got[name], want, got)
		}
	}
	if len(r.JarSplits) != 1 || len(r.JarSplits[0].Groups) != 2 || len(r.JarSplits[0].Behind) != 1 || !strings.Contains(r.JarSplits[0].Behind[0], "demo-msg") {
		t.Errorf("%+v", r.JarSplits)
	}
}

func TestOwnModulesList(t *testing.T) {
	c := DefaultConfig()
	c.OwnJarPrefixes = []string{"demo-"}
	for _, x := range []struct {
		list []string
		jar  string
		want bool
	}{
		{nil, "demo-core-1.0.jar", true},                      // never saved: the old prefixes
		{[]string{}, "demo-core-1.0.jar", false},              // saved empty: none is ours
		{[]string{"DEMO-Core"}, "demo-core-1.0.jar", true},    // case
		{[]string{"demo-core"}, "demo-core-ext-1.jar", false}, // the whole name
		{[]string{"demo-core"}, "demo-core.jar", true},
	} {
		c.OwnModules = x.list
		if got := c.IsOwnJar("a.jar!/BOOT-INF/lib/" + x.jar); got != x.want {
			t.Errorf("%v %s: %v", x.list, x.jar, got)
		}
	}
	s := newStore(t)
	cfg := s.Config()
	cfg.OwnModules = []string{" demo-core-1.2.3.jar ", "Demo-Core", "", "demo-util"}
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := s.Config().OwnModules; !slices.Equal(got, []string{"demo-core", "demo-util"}) {
		t.Errorf("saved %q", got)
	}
}

func TestOwnCandidates(t *testing.T) {
	s := newStore(t)
	m := module{code: files{"com/demo/order/A.class": "a"}, libs: map[string]files{
		"core-1.0.jar": {"com/demo/core/C.class": "c"}, "thirdparty-x-1.0.jar": {"org/x/X.class": "x"}}}
	release(t, s, "20261205", "SP32", map[string]module{"demo-order": m, "demo-pay": m}, nil)
	got := map[string]OwnCandidate{}
	for _, c := range s.OwnCandidates() {
		got[c.Name] = c
	}
	if c := got["core"]; !c.Suggest || c.Modules != 2 {
		t.Errorf("core: %+v", c)
	}
	if c, ok := got["thirdparty-x"]; !ok || c.Suggest {
		t.Errorf("thirdparty-x: %+v", c)
	}
}

// Issued again within the batch, and database scripts.
func TestReissueAndScripts(t *testing.T) {
	s := newStore(t)
	sql := func(kv ...string) files {
		in := files{}
		for i := 0; i < len(kv); i += 2 {
			in[kv[i]] = kv[i+1]
		}
		return files{"exe/script/DEMO-database.zip": in.zip(t)}
	}
	sp32 := release(t, s, "20261205", "SP32", map[string]module{"demo-order": plain("order", "0")}, sql("a.sql", "A", "b.sql", "B"))
	first := release(t, s, "20261220", "SP33", map[string]module{"demo-order": plain("order", "1")}, sql("a.sql", "A", "b.sql", "B2", "c.sql", "C", "d.sql", "D"))
	r := suggested(t, s, first)
	check := func(r *Report, want map[string]string) {
		t.Helper()
		got := map[string]string{}
		for _, c := range r.Scripts {
			got[c.Name] = c.Status
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("scripts %v, want %v", got, want)
		}
	}
	check(r, map[string]string{"a.sql": "repeated", "b.sql": "changed", "c.sql": "new", "d.sql": "new"})

	again := release(t, s, "20261220", "SP33.01", map[string]module{"demo-order": plain("order", "2")}, sql("c.sql", "C"))
	r = suggested(t, s, again)
	if p := partOf(t, r, "demo-order"); p.Base.ID != first.ID || !p.Base.SameBatch {
		t.Errorf("suggested %+v", p.Base)
	}
	check(r, map[string]string{"c.sql": "reissued", "a.sql": "missing", "b.sql": "missing", "d.sql": "missing"})
	r = compareAs(t, s, CompareRequest{NewID: again.ID, Pick: PickOutside})
	if p := partOf(t, r, "demo-order"); p.Base.ID != sp32.ID {
		t.Errorf("before the batch: %+v", p.Base)
	}
}

func TestRecycledBaselines(t *testing.T) {
	s, clk := b3RetainStore(t)
	mods := func(fix string) map[string]module { return map[string]module{"demo-order": plain("order", fix)} }
	one := release(t, s, "20261201", "B1", mods("0"), nil)
	release(t, s, "20261202", "B2", map[string]module{"demo-pay": plain("pay", "0")}, nil)
	release(t, s, "20261203", "B3", map[string]module{"demo-pay": plain("pay", "0")}, nil)
	gone := func(parts bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range s.state.Snapshots {
			if m := &s.state.Snapshots[i]; m.ID == one.ID {
				m.RetainState = RetainRecycled
				if !parts {
					m.Parts, m.PartsRules = nil, ""
				}
			}
		}
	}
	_ = clk
	gone(true)
	for tag, fix := range map[string]string{"B4": "0", "B5": "1"} {
		now := release(t, s, "20261204", tag, mods(fix), nil)
		r := compareAs(t, s, CompareRequest{NewID: now.ID, Pick: PickRelease, BaseID: one.ID})
		if p := partOf(t, r, "demo-order"); p.Status != PartRecycled || p.Same == nil || *p.Same != (fix == "0") {
			t.Errorf("fix %s: %+v", fix, p)
		}
	}
	// Recycled before 0.9.4: nothing is known, which is not "first time".
	gone(false)
	now := release(t, s, "20261130", "B0", map[string]module{"demo-msg": plain("msg", "0")}, nil)
	if p := partOf(t, suggested(t, s, now), "demo-msg"); p.Status != PartFirst { // B1 is later than B0
		t.Errorf("%+v", p)
	}
	now = release(t, s, "20261210", "B6", map[string]module{"demo-msg2": plain("msg", "0")}, nil)
	if p := partOf(t, suggested(t, s, now), "demo-msg2"); p.Status != PartUnknown {
		t.Errorf("%+v", p)
	}
}

// Without the right to see SQL neither the list, nor the scripts, nor their
// counts are left.
func TestReportAndCardWithoutSQL(t *testing.T) {
	s := newStore(t)
	mod := func(sql string) map[string]module {
		m := plain("order", "0")
		m.code["mapper/o.xml"] = `<mapper namespace="demo.O"><select id="q">` + sql + `</select></mapper>`
		return map[string]module{"demo-order": m}
	}
	script := files{"exe/script/DEMO-database.zip": files{"secret_name.sql": "drop"}.zip(t)}
	release(t, s, "20261205", "SP32", mod("select 1 from a"), script)
	now := release(t, s, "20261220", "SP33", mod("select 2 from a"), script)
	r := suggested(t, s, now)
	if len(r.SQLChanges) != 1 || partOf(t, r, "demo-order").SQL != 1 || len(r.Scripts) != 1 || !strings.Contains(r.SummaryText, "SQL 变化 1 条") {
		t.Fatalf("%+v %+v %q", r.SQLChanges, r.Scripts, r.SummaryText)
	}
	w := r.WithoutSQL()
	if len(w.SQLChanges)+len(w.SQLGroups)+len(w.Scripts)+len(w.SQLModules) != 0 || partOf(t, w, "demo-order").SQL != 0 || strings.Contains(w.SummaryText, "SQL") || strings.Contains(w.SummaryText, "留意") {
		t.Errorf("%+v", w)
	}
	if len(r.Scripts) != 1 {
		t.Error("the stored report was changed")
	}
	if err := s.EndCompare(now, r, ""); err != nil {
		t.Fatal(err)
	}
	c, _ := s.GetCardSummary(now.VersionRel)
	if c.State != CardReady || c.SQLChangeCount != 1 || c.Warnings != 1 {
		t.Fatalf("%+v", c)
	}
	if w := c.WithoutSQL(); w.SQLChangeCount != 0 || strings.Contains(w.SummaryText, "SQL") || strings.Contains(w.SummaryText, "留意") {
		t.Errorf("%+v", w)
	}
}

// A release that goes live in between, sealed late.
func TestCardSaysWhatCameInBetween(t *testing.T) {
	s := newStore(t)
	mods := func(fix string) map[string]module { return map[string]module{"demo-order": plain("order", fix)} }
	release(t, s, "20261205", "SP32", mods("0"), nil)
	now := release(t, s, "20261220", "SP33", mods("1"), nil)
	if err := s.EndCompare(now, suggested(t, s, now), ""); err != nil {
		t.Fatal(err)
	}
	later := func() string {
		c, _ := s.GetCardSummary(now.VersionRel)
		s.CardNotes(map[string]*CardSummary{now.VersionRel: c})
		return c.Later
	}
	release(t, s, "20261225", "SP34", mods("2"), nil)
	if got := later(); got != "" {
		t.Errorf("a later release: %q", got)
	}
	release(t, s, "20261215", "PTF30", mods("fixed"), nil)
	if got := later(); got != "DEMO-G-APP_V01.1Y_PTF30" {
		t.Errorf("later = %q", got)
	}
}

// A module jar that does not fit in memory is opened through a file.
func TestLargeModuleIsOpened(t *testing.T) {
	defer func(n int) { maxSnapInMemZipBytes = n }(maxSnapInMemZipBytes)
	maxSnapInMemZipBytes = 200
	s := newStore(t)
	release(t, s, "20261205", "SP32", map[string]module{"demo-order": plain("order", "0")}, nil)
	now := release(t, s, "20261220", "SP33", map[string]module{"demo-order": plain("order", "1")}, nil)
	r := suggested(t, s, now)
	if got := rels(r.Modified); len(got) != 1 || len(r.Unopened) != 0 {
		t.Fatalf("%v, unopened %v", got, r.Unopened)
	}
	if left, _ := filepath.Glob(filepath.Join(s.dir, "*.tmp")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// Snapshots of 0.9.2 have no list of parts; it is worked out at start.
func TestUpgradeWorksOutParts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "diff")
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	mods := func(fix string) map[string]module { return map[string]module{"demo-order": plain("order", fix)} }
	old := release(t, s, "20261205", "B1", mods("0"), nil)
	now := release(t, s, "20261220", "B2", mods("1"), nil)
	s.mu.Lock()
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		m.Parts, m.PartsRules, m.FirstSealedAt, m.CaptureVersion = nil, "", 0, 0
	}
	s.state.Cards[now.VersionRel] = &CardSummary{VersionRel: now.VersionRel, SnapshotID: now.ID, State: CardReady,
		ReportID: "old1", SummaryText: "比上批次：新增 85", SameBatchReportID: "old2"}
	err = s.saveStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.WaitReconcile()
	r := suggested(t, s, now)
	if p := partOf(t, r, "demo-order"); p.Base == nil || p.Base.ID != old.ID || p.Modified != 1 {
		t.Fatalf("%+v", p)
	}
	if c, _ := s.GetCardSummary(now.VersionRel); c.ReportID != "old1" || c.Rules != 0 {
		t.Errorf("old result: %+v", c)
	}
	if err := s.EndCompare(now, r, ""); err != nil {
		t.Fatal(err)
	}
	c, _ := s.GetCardSummary(now.VersionRel)
	if c.ReportID != r.ID || c.Rules != cardRules || len(c.History) != 2 || !c.History[0].OldRules {
		t.Errorf("%+v", c)
	}
	// Not compared, and a comparison the stop of the service cut short.
	if err := s.BeginCompare(old, "demo-user"); err != nil {
		t.Fatal(err)
	}
	s.ReconcileLegacyChains()
	s.WaitReconcile()
	if c, _ := s.GetCardSummary(old.VersionRel); c.State != CardNotCompared || c.Job != JobCut {
		t.Errorf("%+v", c)
	}
}

func TestOnlyConfigurationShipped(t *testing.T) {
	s := newStore(t)
	release(t, s, "20261205", "SP32", nil, files{"exe/config/a.yml": "a: 1", "exe/config/b.yml": "b: 1"})
	now := release(t, s, "20261220", "SP33", nil, files{"exe/config/a.yml": "a: 2", "exe/config/c.yml": "c: 1"})
	r := suggested(t, s, now)
	if len(r.Modified) != 1 || len(r.Added) != 1 || len(r.Deleted) != 0 {
		t.Fatalf("~%v +%v -%v", rels(r.Modified), rels(r.Added), rels(r.Deleted))
	}
	if len(r.Modified[0].LineDiff) == 0 {
		t.Error("no lines")
	}
}

func TestOrderReleases(t *testing.T) {
	at := func(s string) int64 {
		x, err := time.ParseInLocation("20060102 15", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return x.UnixNano()
	}
	for name, c := range map[string]struct {
		in   []Release
		want string
	}{
		// 0123 is pushed first, P2701 next, 0105 last: held pair by pair
		// these three would go in a circle.
		"circle": {[]Release{
			{Rel: "0105", Batch: "20270105", Pushed: at("20270104 12")},
			{Rel: "P2701", Batch: "P2701", Pushed: at("20270103 12")},
			{Rel: "0123", Batch: "20270123", Pushed: at("20270102 12")},
		}, "0105 0123 P2701"},
		"year": {[]Release{
			{Rel: "P2701", Batch: "P2701", Sealed: at("20261220 12")}, {Rel: "P2612", Batch: "P2612", Sealed: at("20261225 12")},
			{Rel: "1228", Batch: "20261228", Sealed: at("20261226 12")},
		}, "P2612 1228 P2701"},
		"no such month": {[]Release{
			{Rel: "P2713", Batch: "P2713", Sealed: at("20270110 12")}, {Rel: "0105", Batch: "20270105"}, {Rel: "0120", Batch: "20270120"},
		}, "0105 P2713 0120"},
		"letters": {[]Release{
			{Rel: "b", Batch: "20270105B", Sealed: at("20270103 12")}, {Rel: "a", Batch: "20270105A", Sealed: at("20270102 12")}, {Rel: "c", Batch: "20270104", Sealed: at("20270104 12")},
		}, "c a b"},
		"pushed before sealed": {[]Release{
			{Rel: "a", Batch: "20270105", Pushed: at("20270104 12"), Sealed: at("20270101 12")}, {Rel: "b", Batch: "20270105", Pushed: at("20270103 12"), Sealed: at("20270102 12")},
		}, "b a"},
	} {
		// However they come in, they go out alike.
		for i := range c.in {
			in := append(slices.Clone(c.in[i:]), c.in[:i]...)
			OrderReleases(in)
			var got []string
			for _, r := range in {
				got = append(got, r.Rel)
			}
			if strings.Join(got, " ") != c.want {
				t.Errorf("%s (from %d): %v, want %s", name, i, got, c.want)
			}
		}
	}
}

func TestRankVersions(t *testing.T) {
	s := newStore(t)
	mods := map[string]module{"demo-order": plain("order", "0")}
	a := release(t, s, "20261228", "PTF30", mods, nil)
	b := release(t, s, "20261215", "SP33", mods, nil) // sealed later, goes live earlier
	unsealed := "DEMO-PROJ/20270105/正式版本/DEMO-G-APP_V01.1Y_SP34"
	got := s.RankVersions([]string{b.VersionRel, a.VersionRel, unsealed}, map[string]int64{unsealed: 1})
	if !slices.Equal(got, []string{unsealed, a.VersionRel, b.VersionRel}) {
		t.Errorf("%v", got)
	}
}

func TestReportSurvivesRestart(t *testing.T) {
	s := newStore(t)
	mods := map[string]module{"demo-order": plain("order", "0")}
	release(t, s, "20261205", "SP32", mods, nil)
	r := suggested(t, s, release(t, s, "20261220", "SP33", mods, nil))
	back, err := s.LoadReport(r.ID)
	if err != nil || back.By != "demo-user" || len(back.Parts) != len(r.Parts) {
		t.Fatalf("%+v, %v", back, err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "reports")); err != nil {
		t.Fatal(err)
	}
}
