package diffstore

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type versionNameCase struct {
	Preset, Pattern, Name, Product, Ver, Sub, Build string
	Unrecognized                                    bool
}

// TestVersionNamesSharedWithBrowser reads the fixture the browser test
// reads too, so both sides agree on every name.
func TestVersionNamesSharedWithBrowser(t *testing.T) {
	raw, err := os.ReadFile("testdata/version-names.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Cases []versionNameCase }
	if err := json.Unmarshal(raw, &fx); err != nil || len(fx.Cases) == 0 {
		t.Fatalf("fixture: %v, %d cases", err, len(fx.Cases))
	}
	presets := map[string]string{}
	for _, p := range VersionRulePresets() {
		presets[p.ID] = p.Pattern
		if err := CheckVersionRule(p.Pattern); err != nil {
			t.Errorf("preset %s refused: %v", p.ID, err)
		}
		if ParseVersionName(p.Pattern, p.Example).Unrecognized {
			t.Errorf("preset %s does not read its own example", p.ID)
		}
	}
	for _, c := range fx.Cases {
		pattern := c.Pattern
		if c.Preset != "" {
			pattern = presets[c.Preset]
		} else if err := CheckVersionRule(pattern); err != nil {
			t.Errorf("%s: rule refused: %v", c.Name, err)
		}
		p := ParseVersionName(pattern, c.Name)
		product := p.App
		if p.Region != "" && p.Region != NoRegion {
			product = p.Region + "-" + p.App
		}
		if p.Unrecognized != c.Unrecognized || product != c.Product || p.Ver != c.Ver || p.SubVersion != c.Sub || p.Build != c.Build {
			t.Errorf("%s = %+v, want %+v", c.Name, p, c)
		}
	}
}

// A product without sub-version letters: numbers compare as numbers, the
// version before the build.
func TestCleanableFeaturesNumericVersions(t *testing.T) {
	got := CleanableFeatures(DefaultVersionPattern, []string{
		"DEMO-O-DEMO_V2.3.18_B7.1", "DEMO-O-DEMO_V2.3.18_B7.10", "DEMO-O-DEMO_V2.3.9_B99", "DEMO-O-OTHER_V1.0.0_B1",
	})
	want := "DEMO-O-DEMO_V2.3.18_B7.10"
	if len(got) != 2 || got["DEMO-O-DEMO_V2.3.18_B7.1"] != want || got["DEMO-O-DEMO_V2.3.9_B99"] != want {
		t.Fatalf("cleanable = %v", got)
	}
}

func TestCheckVersionRuleRefuses(t *testing.T) {
	const ok = `(?P<app>[a-z]+)-(?P<ver>[0-9.]+)-(?P<build>[0-9]+)`
	if err := CheckVersionRule("^" + ok + "$"); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{
		"empty": " ", "broken": "(", "no build": `(?P<app>a)(?P<ver>b)`,
		"flags": `(?i)` + ok, `\z`: ok + `\z`, `\pL`: `\pL` + ok, "posix": `[[:alpha:]]` + ok, "posix later": `[a[:digit:]]` + ok,
		"leading ]": `[]a]` + ok, "leading ^]": `[^]a]` + ok, `\x escape`: `[x\x41]` + ok,
		"digit name": `(?P<1a>x)` + ok, "too long": ok + strings.Repeat("a", 600),
	} {
		if CheckVersionRule(p) == nil {
			t.Errorf("%s: %q accepted", name, p)
		}
	}
}

// A config.json written by an older version may hold a rule the settings
// page would refuse now. Loading it must keep it, and every other setting.
func TestOldRuleInConfigStillLoads(t *testing.T) {
	dir := t.TempDir()
	c := DefaultConfig()
	c.VersionPattern = `(?i)^(?P<app>.+)$`
	c.GraceDays = 42
	raw, _ := json.Marshal(c)
	if err := os.WriteFile(dir+"/config.json", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.Config(); got.GraceDays != 42 || got.VersionPattern != c.VersionPattern {
		t.Fatalf("config = %+v", got)
	}
}

// The browser's regexp engine backtracks: a repeated group that can be
// split in several ways would freeze every page on a long name.
func TestCheckVersionRuleRefusesSlowRepeats(t *testing.T) {
	const tail = `_V(?P<ver>[0-9.]+)_B(?P<build>[0-9]+)$`
	for _, app := range []string{`(?:[A-Za-z0-9]+[-_]?)+`, `(?:[a-z]+)*`, `(?:[a-z]+)+`, `(?:[a-z]*)*`, `(?:[a-z]*)+`, `(?:a|[ab])+`, `(?:-a?a?)+`, `(?:-(?:a|[ab]))+`, `(?:[a-z][a-z0-9]*)+`} {
		if CheckVersionRule(`^(?P<app>`+app+`)`+tail) == nil {
			t.Errorf("%s accepted", app)
		}
	}
	for _, app := range []string{`[a-z]+(?:-[a-z0-9]+)*`, `(?:[a-z])+`, `(?:demo-)?[a-z]+`, `[a-z]+(?:[-_][a-z]{1,8}){0,3}`} {
		if err := CheckVersionRule(`^(?P<app>` + app + `)` + tail); err != nil {
			t.Errorf("%s: %v", app, err)
		}
	}
	for _, p := range VersionRulePresets() {
		if err := CheckVersionRule(p.Pattern); err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
	}
}

// A snapshot taken while the rule changes is filed under the new rule.
func TestSnapshotDuringRuleChange(t *testing.T) {
	s, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/a.txt", []byte("demo"), 0o600); err != nil {
		t.Fatal(err)
	}
	testCaptureHook = func(string) {
		testCaptureHook = nil
		c := s.Config()
		c.VersionPattern = VersionRulePresets()[3].Pattern
		if err := s.SaveConfig(c); err != nil {
			t.Error(err)
		}
		s.ApplyVersionRule()
	}
	defer func() { testCaptureHook = nil }()
	snap, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/demo-app-2.3.18", dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Meta.Unrecognized || snap.Meta.App != "demo-app" || snap.Meta.ChainKey == "" {
		t.Fatalf("filed under the old rule: %+v", snap.Meta)
	}
}

// When a new rule merges two chains, the newer snapshot's manual baseline
// stays and the other one is reported for the audit log.
func TestMergedChainsKeepNewerBaseline(t *testing.T) {
	const split = `^(?P<app>[a-z]+)-(?P<ver>[0-9.]+)-(?P<sub>[a-z]*)-(?P<build>[0-9]+)$`
	const merged = `^(?P<app>[a-z]+)-(?P<ver>[0-9.]+)-[a-z]*(?P<sub>)-(?P<build>[0-9]+)$`
	for i := 0; i < 8; i++ { // map order is random
		s, err := Open(t.TempDir()+"/diff", nil)
		if err != nil {
			t.Fatal(err)
		}
		c := s.Config()
		c.VersionPattern = split
		if err := s.SaveConfig(c); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/a.txt", []byte("demo"), 0o600); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, name := range []string{"demo-1.2-east-5", "demo-1.2-west-6"} {
			snap, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/"+name, dir, "seal")
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			s.state.ChainBaselines[snap.Meta.ChainKey] = snap.Meta.ID
			s.mu.Unlock()
			ids = append(ids, snap.Meta.ID)
		}
		c.VersionPattern = merged
		if err := s.SaveConfig(c); err != nil {
			t.Fatal(err)
		}
		s.ApplyVersionRule()
		s.mu.Lock()
		var kept []string
		for _, id := range s.state.ChainBaselines {
			kept = append(kept, id)
		}
		s.mu.Unlock()
		dropped := s.TakeDroppedBaselines()
		s.Close()
		if len(kept) != 1 || kept[0] != ids[1] || len(dropped) != 1 || dropped[0].BaselineID != ids[0] {
			t.Fatalf("kept %v, dropped %+v, snapshots %v", kept, dropped, ids)
		}
	}
}

// Versions of different length in one product: the browser test reads the
// same lists, oldest name first.
func TestVersionOrderSharedWithBrowser(t *testing.T) {
	raw, err := os.ReadFile("testdata/version-names.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Orders []struct {
			Preset string
			Names  []string
		}
	}
	if err := json.Unmarshal(raw, &fx); err != nil || len(fx.Orders) == 0 {
		t.Fatalf("fixture: %v, %d orders", err, len(fx.Orders))
	}
	presets := map[string]string{}
	for _, p := range VersionRulePresets() {
		presets[p.ID] = p.Pattern
	}
	for _, o := range fx.Orders {
		pattern := presets[o.Preset]
		for i, older := range o.Names {
			for _, newer := range o.Names[i+1:] {
				got := CleanableFeatures(pattern, []string{newer, older})
				if len(got) != 1 || got[older] != newer {
					t.Errorf("%s: cleanable of %s and %s = %v, want only the first", o.Preset, older, newer, got)
				}
				if CompareVersionOrder(VersionOrderOf(pattern, newer), VersionOrderOf(pattern, older)) != 1 {
					t.Errorf("%s: %s must sort after %s", o.Preset, newer, older)
				}
			}
		}
	}
}

// When the name does not say which of two versions is newer, neither may be
// offered for cleanup because of the other.
func TestCleanableFeaturesUnknownMarks(t *testing.T) {
	noSub := `^(?P<app>[a-z]+)-(?P<ver>[0-9a-z.]+)(?P<sub>)-(?P<build>[0-9a-z]+)$`
	suffix := `^(?P<app>[a-z]+)-(?P<ver>[0-9.]+)\.(?P<build>[0-9]+)-r[0-9]+$`
	for _, c := range []struct {
		pattern string
		names   []string
		want    map[string]string
	}{
		{DefaultVersionPattern, []string{"DEMO-O-DEMO_V2.3.1alpha_B10", "DEMO-O-DEMO_V2.3.1beta_B1"}, nil},
		{DefaultVersionPattern, []string{"DEMO-O-DEMO_Vbeta2_B1", "DEMO-O-DEMO_V1.0_B5"}, nil},
		{DefaultVersionPattern, []string{"DEMO-O-DEMO_V2.3rc1_B10", "DEMO-O-DEMO_V2.3rc1_B12", "DEMO-O-DEMO_V2.3_B11", "DEMO-O-DEMO_V2.3rc2_B1"},
			map[string]string{"DEMO-O-DEMO_V2.3rc1_B10": "DEMO-O-DEMO_V2.3rc1_B12"}},
		{noSub, []string{"demo-1.2a-9", "demo-1.2b-1"}, nil},
		{noSub, []string{"demo-1.2-5", "demo-1.2-5rc1"}, nil},
		{noSub, []string{"demo-1.2a-9", "demo-1.2a-10"}, map[string]string{"demo-1.2a-9": "demo-1.2a-10"}},
		// The suffix repeats the build number.
		{suffix, []string{"demo-2.3.18-r18", "demo-2.10-r1"}, map[string]string{"demo-2.3.18-r18": "demo-2.10-r1"}},
	} {
		got := CleanableFeatures(c.pattern, c.names)
		if len(got) != len(c.want) {
			t.Errorf("%v: cleanable = %v, want %v", c.names, got, c.want)
		}
		for n, by := range c.want {
			if got[n] != by {
				t.Errorf("%v: cleanable = %v, want %v", c.names, got, c.want)
			}
		}
	}
}

// The browser cannot compile a rule that names two groups the same.
func TestCheckVersionRuleRefusesRepeatedGroupName(t *testing.T) {
	if err := CheckVersionRule(`^(?:(?P<app>a+)|(?P<app>b+))_V(?P<ver>[0-9.]+)_B(?P<build>[0-9]+)$`); err == nil {
		t.Error("accepted")
	}
}
