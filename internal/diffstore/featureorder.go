package diffstore

// rc6 batch 2 (design "删除旧功能版"): which 功能版本 folders of one type
// layer may be cleaned. A folder is cleanable when the layer holds a
// newer build of the same sub-version (region + app + Y/O/M); the
// newest of each sub-version never is. Names the version pattern
// does not recognise are never cleanable.

import (
	"regexp"
	"strconv"
	"strings"
)

// VersionOrder is what a recognised name sorts by: the numbers of its
// version, then those of its build. The two are kept apart, so that
// V2.3_B10 is older than V2.3.1_B1. web/static/app.js (VR.verParts)
// sorts the cards the same way; testdata/version-names.json holds both
// to it.
type VersionOrder struct {
	ver   []int
	build []int
}

// VersionOrderOf reads the sort key of a name; the zero value for a name
// the rule does not recognise.
func VersionOrderOf(pattern, name string) VersionOrder {
	return orderOf(ParseVersionName(pattern, name), name)
}

func orderOf(p ParsedVersion, name string) VersionOrder {
	if p.Unrecognized || p.Build == "" {
		return VersionOrder{}
	}
	// demo-2.3.18: the build is the last part of the version, not a
	// count of its own, so 2.10 is newer than 2.3.18.
	if at := strings.LastIndex(name, p.Build); at >= 0 && strings.HasSuffix(name[:at], p.Ver+".") {
		return VersionOrder{ver: versionNums(p.Ver + "." + p.Build)}
	}
	return VersionOrder{ver: versionNums(p.Ver), build: numsIn(p.Build)}
}

func numsIn(s string) []int {
	var out []int
	for _, d := range buildNums.FindAllString(s, -1) {
		n, _ := strconv.Atoi(d)
		out = append(out, n)
	}
	return out
}

// versionNums drops trailing zeros: 2.3 and 2.3.0 are the same version.
func versionNums(s string) []int {
	out := numsIn(s)
	for len(out) > 0 && out[len(out)-1] == 0 {
		out = out[:len(out)-1]
	}
	return out
}

// cmpNums compares two number lists element by element; a strict
// prefix is smaller. 0 means equal.
func cmpNums(a, b []int) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// CompareVersionOrder is 1 when a is newer, -1 when b is, else 0.
func CompareVersionOrder(a, b VersionOrder) int {
	if c := cmpNums(a.ver, b.ver); c != 0 {
		return c
	}
	return cmpNums(a.build, b.build)
}

// markedVersion is a version with letters between its numbers (2.3rc1).
// Whether that is older or newer than 2.3 cannot be told from the name.
var markedVersion = regexp.MustCompile(`[0-9].*[A-Za-z].*[0-9]`)

// CleanableFeatures maps every cleanable folder name to the newest
// folder of its sub-version that supersedes it. Equal builds (the
// same number list) supersede nothing, and a marked version is only
// compared with builds of that same version.
func CleanableFeatures(pattern string, names []string) map[string]string {
	type entry struct {
		group string
		order VersionOrder
	}
	keys := map[string]entry{}
	newest := map[string]string{} // group -> name
	for _, n := range names {
		p := ParseVersionName(pattern, n)
		if p.Unrecognized || p.Build == "" {
			continue
		}
		k := entry{p.Region + "|" + p.App + "|" + p.SubVersion, orderOf(p, n)}
		if markedVersion.MatchString(p.Ver) {
			k.group += "|" + p.Ver
		}
		keys[n] = k
		if cur, ok := newest[k.group]; !ok || CompareVersionOrder(keys[cur].order, k.order) < 0 {
			newest[k.group] = n
		}
	}
	out := map[string]string{}
	for n, k := range keys {
		top := newest[k.group]
		if top != n && CompareVersionOrder(k.order, keys[top].order) < 0 {
			out[n] = top
		}
	}
	return out
}
