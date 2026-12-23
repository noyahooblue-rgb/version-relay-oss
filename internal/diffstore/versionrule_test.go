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
