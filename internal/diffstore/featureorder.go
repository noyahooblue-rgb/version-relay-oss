package diffstore

// rc6 batch 2 (design "删除旧功能版"): which 功能版本 folders of one type
// layer may be cleaned. A folder is cleanable when the layer holds a
// newer build of the same sub-version (region + app + Y/O/M); the
// newest of each sub-version never is. Names the version pattern
// does not recognise are never cleanable.

import (
	"strconv"
)

// featureOrder is the sort key of one recognised folder name: the
// numbers of its ver segment, then of its build.
type featureOrder struct {
	group string
	nums  []int
}

func featureOrderOf(pattern, name string) (featureOrder, bool) {
	p := ParseVersionName(pattern, name)
	if p.Unrecognized || p.Build == "" {
		return featureOrder{}, false
	}
	k := featureOrder{group: p.Region + "|" + p.App + "|" + p.SubVersion}
	for _, part := range []string{p.Ver, p.Build} {
		for _, d := range buildNums.FindAllString(part, -1) {
			n, _ := strconv.Atoi(d)
			k.nums = append(k.nums, n)
		}
	}
	return k, true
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

// VersionNumbers returns the numbers a recognised name sorts by (its
// version, then its build); nil for any other name.
func VersionNumbers(pattern, name string) []int {
	k, _ := featureOrderOf(pattern, name)
	return k.nums
}

// CompareVersionNumbers orders two VersionNumbers results: 1 when a is newer.
func CompareVersionNumbers(a, b []int) int { return cmpNums(a, b) }

// CleanableFeatures maps every cleanable folder name to the newest
// folder of its sub-version that supersedes it. Equal builds (the
// same number list) supersede nothing.
func CleanableFeatures(pattern string, names []string) map[string]string {
	keys := map[string]featureOrder{}
	newest := map[string]string{} // group -> name
	for _, n := range names {
		k, ok := featureOrderOf(pattern, n)
		if !ok {
			continue
		}
		keys[n] = k
		if cur, ok := newest[k.group]; !ok || cmpNums(keys[cur].nums, k.nums) < 0 {
			newest[k.group] = n
		}
	}
	out := map[string]string{}
	for n, k := range keys {
		top := newest[k.group]
		if top != n && cmpNums(k.nums, keys[top].nums) < 0 {
			out[n] = top
		}
	}
	return out
}
