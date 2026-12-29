package diffstore

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

const (
	// DefaultVersionPattern parses fictional/standard names like DEMO-G-APP_V01.1Y_B44.10
	// into named groups: region, app, ver, build. Version names are parsed only, never rejected.
	// A product with other names sets its own rule (versionrule.go); region is
	// optional there, and an optional group "sub" names the sub-version.
	DefaultVersionPattern = `^(?P<region>[A-Za-z0-9]+)-(?P<app>[A-Za-z0-9_-]+)_V(?P<ver>[0-9A-Za-z.]+)_B(?P<build>[0-9]+(?:\.[0-9]+)?)$`

	// NoRegion stands in for the region of a name that has none.
	NoRegion = "DEFAULT"

	// DefaultMaxSpaceBytes is the 5 GiB snapshot retention cap (N9-05).
	DefaultMaxSpaceBytes int64 = 5 << 30
)

// Config holds configurable N9-05 version parsing, self-developed jar prefixes,
// and snapshot space cap settings.
type Config struct {
	VersionPattern string   `json:"version_pattern"`
	OwnJarPrefixes []string `json:"own_jar_prefixes"`
	// OwnModules lists our own jars by name, without version (0.9.4). Once
	// saved it replaces OwnJarPrefixes: nil means it never was, an empty
	// list means that no jar under lib is ours.
	OwnModules    []string `json:"own_modules"`
	MaxSpaceBytes int64    `json:"max_space_bytes"`
	// GraceDays: days a snapshot no baseline needs is kept before it is
	// recycled (rc5 §2.2(4); 0 recycles at the next pass).
	GraceDays int `json:"grace_days"`
	// SQLExcludePackages: package-name patterns (path.Match, case
	// insensitive) left out of the SQL list (rc5 §4.3(1)).
	SQLExcludePackages []string `json:"sql_exclude_packages"`

	names *namer // set by forRelease
}

// DefaultConfig returns N9-05 default settings (G3 compliant: demo- prefix).
func DefaultConfig() Config {
	return Config{
		VersionPattern: DefaultVersionPattern,
		OwnJarPrefixes: []string{"demo-"},
		MaxSpaceBytes:  DefaultMaxSpaceBytes,
		GraceDays:      DefaultGraceDays,

		SQLExcludePackages: []string{"database-*.zip"},
	}
}

// Validate checks config fields before saving.
func (c Config) Validate() error {
	pat := strings.TrimSpace(c.VersionPattern)
	if pat == "" {
		return fmt.Errorf("版本解析规则不能为空")
	}
	if _, err := regexp.Compile(pat); err != nil {
		return fmt.Errorf("版本解析正则无效: %v", err)
	}
	if c.MaxSpaceBytes < 1<<20 {
		return fmt.Errorf("快照空间上限不能小于 1 MB")
	}
	if c.GraceDays < 0 || c.GraceDays > 365 {
		return fmt.Errorf("快照宽限期须在 0–365 天之间")
	}
	for _, p := range c.SQLExcludePackages {
		if _, err := path.Match(strings.TrimSpace(p), "x"); err != nil {
			return fmt.Errorf("SQL 清单排除包规则无效: %q", p)
		}
	}
	return nil
}

// ParsedVersion holds parsed metadata for a version folder name.
// Unmatched names set Unrecognized=true and are NEVER rejected.
type ParsedVersion struct {
	Region       string
	App          string
	Ver          string
	SubVersion   string // group "sub", else the trailing letter of Ver ("Y" / "O" / "M"); "" = none
	Build        string
	Unrecognized bool

	dotted bool // Build follows Ver after a single dot (2.3.18)
}

// extractSubVersion extracts the trailing uppercase ASCII letter from a version
// segment (e.g. "01.1Y" -> "Y", "01.1O" -> "O", "01.1M" -> "M").
func extractSubVersion(ver string) string {
	v := strings.TrimSpace(ver)
	if v == "" {
		return ""
	}
	last := v[len(v)-1]
	if last >= 'a' && last <= 'z' {
		last = last - 'a' + 'A'
	}
	if last >= 'A' && last <= 'Z' {
		return string(last)
	}
	return ""
}

// ParseVersionName applies pattern to a version folder name.
func ParseVersionName(pattern, name string) ParsedVersion {
	re := compileRule(pattern)
	if re == nil {
		return ParsedVersion{Unrecognized: true}
	}
	name = strings.TrimSpace(name)
	m := re.FindStringSubmatch(name)
	if m == nil {
		return ParsedVersion{Unrecognized: true}
	}
	pv := ParsedVersion{}
	hasSub := false
	for i, gn := range re.SubexpNames() {
		if i == 0 || gn == "" || i >= len(m) {
			continue
		}
		switch gn {
		case "region":
			pv.Region = m[i]
		case "app":
			pv.App = m[i]
		case "ver":
			pv.Ver = m[i]
		case "build":
			pv.Build = m[i]
		case "sub":
			pv.SubVersion, hasSub = m[i], true
		}
	}
	if pv.Region == "" {
		pv.Region = NoRegion
	}
	if !hasSub {
		pv.SubVersion = extractSubVersion(pv.Ver)
	}
	at := re.FindStringSubmatchIndex(name)
	if v, b := re.SubexpIndex("ver"), re.SubexpIndex("build"); v > 0 && b > 0 && at[2*v] >= 0 && at[2*b] >= 0 {
		pv.dotted = at[2*b] == at[2*v+1]+1 && name[at[2*v+1]] == '.'
	}
	return pv
}

// ParseLayerFromVersionRel extracts (project, batch, layerType, versionName) from
// a relative version folder path like "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10".
func ParseLayerFromVersionRel(rel string) (project, batch, layerType, versionName string) {
	rel = strings.Trim(strings.ReplaceAll(rel, "\\", "/"), "/")
	parts := strings.Split(rel, "/")
	if len(parts) >= 4 {
		return parts[0], parts[1], parts[2], parts[3]
	}
	if len(parts) > 0 {
		versionName = parts[len(parts)-1]
	}
	if len(parts) >= 2 {
		layerType = parts[len(parts)-2]
	}
	if len(parts) >= 3 {
		batch = parts[len(parts)-3]
	}
	return project, batch, layerType, versionName
}

// MakeChainKey builds the N9-05 / v1.6 chain identifier:
//   - Formal releases ("正式版本") group across batches by project + layerType + region + app + subVersion.
//   - Feature releases ("功能版本") and others stay isolated within the same batch + region + app + subVersion.
//
// Subversions (Y/O/M) are always separated so distinct subversions never compare against each other.
func MakeChainKey(project, batch, layerType, region, app, subVersion string) string {
	if region == "" {
		return ""
	}
	if layerType == "正式版本" {
		return strings.Join([]string{project, layerType, region, app, subVersion}, "|")
	}
	return strings.Join([]string{project, batch, layerType, region, app, subVersion}, "|")
}

// IsOwnJar reports whether a jar is one of our own: its name is on the
// list, or, as long as no list was saved, starts with one of the prefixes.
func (c Config) IsOwnJar(jarName string) bool {
	file := path.Base(strings.ReplaceAll(jarName, "\\", "/"))
	base := strings.ToLower(file)
	if !strings.HasSuffix(base, ".jar") {
		return false
	}
	if c.OwnModules != nil {
		name, _ := ParseJarNameVersion(base)
		short := name
		if c.names != nil { // the release's own name may be in it
			short = c.names.artifact(file)
		}
		return slices.ContainsFunc(c.OwnModules, func(m string) bool {
			return strings.EqualFold(m, name) || strings.EqualFold(m, short)
		})
	}
	for _, p := range c.OwnJarPrefixes {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// isDeployJar reports a jar that is no dependency: it does not sit in a
// lib folder. With a list of our own jars the names of the deployed
// modules are not on it, yet what is in them is ours.
func (c Config) isDeployJar(fullPath string) bool {
	if c.OwnModules == nil || underLib(fullPath) {
		return false
	}
	low := strings.ToLower(fullPath)
	return strings.HasSuffix(low, ".jar") || strings.HasSuffix(low, ".war")
}

// underLib reports whether the last archive of the path lies in a lib folder.
func underLib(fullPath string) bool {
	p := strings.ReplaceAll(fullPath, "\\", "/")
	if i := strings.LastIndex(p, "!/"); i >= 0 {
		p = p[i+2:]
	}
	return strings.HasPrefix(p, "lib/") || strings.Contains(p, "/lib/")
}

// cleanOwnModules drops versions, blanks and repeats from a list of jar names.
func cleanOwnModules(list []string) []string {
	if list == nil {
		return nil
	}
	out := []string{}
	for _, n := range list {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		n, _ = ParseJarNameVersion(n)
		if !slices.ContainsFunc(out, func(m string) bool { return strings.EqualFold(m, n) }) {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return out
}
