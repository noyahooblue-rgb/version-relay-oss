package diffstore

import (
	"strings"

	"version-relay/internal/textenc"
)

// Snapshots taken before 0.9.2 hold GBK names from zip archives as raw
// bytes, which the JSON file turned into U+FFFD. The first comparison
// after the upgrade would report each such file as deleted and added, so
// a garbled name takes the readable one of the other side. Names of the
// same length garble alike; then the content decides, and what is still
// unclear stays as it is.
func alignLegacyNames(a, b *Snapshot) (*Snapshot, *Snapshot) {
	return withNamesOf(a, b), withNamesOf(b, a)
}

type named struct{ name, tag string }

func withNamesOf(from, names *Snapshot) *Snapshot {
	out := *from
	if fix := matchGarbled(fileNames(from), fileNames(names)); len(fix) > 0 {
		out.Files = append([]FileRecord(nil), from.Files...)
		for i, n := range fix {
			out.Files[i].Path = n
		}
	}
	mine := moduleNames(from)
	if fix := matchGarbled(mine, moduleNames(names)); len(fix) > 0 {
		readable := map[string]string{}
		for i, n := range fix {
			readable[mine[i].name] = n
		}
		out.SQLEntries = append([]SQLEntry(nil), from.SQLEntries...)
		for i := range out.SQLEntries {
			if n, ok := readable[out.SQLEntries[i].Module]; ok {
				out.SQLEntries[i].Module = n
			}
		}
	}
	return &out
}

func fileNames(s *Snapshot) []named {
	out := make([]named, len(s.Files))
	for i, f := range s.Files {
		out[i] = named{f.Path, f.SHA256}
	}
	return out
}

func moduleNames(s *Snapshot) (out []named) {
	seen := map[string]bool{}
	for _, e := range s.SQLEntries {
		if !seen[e.Module] {
			seen[e.Module] = true
			out = append(out, named{name: e.Module})
		}
	}
	return out
}

// matchGarbled returns the readable name for each garbled entry of from
// that has exactly one counterpart, by index.
func matchGarbled(from, to []named) map[int]string {
	have := map[string]bool{}
	var bad []int
	for i, n := range from {
		have[n.name] = true
		if strings.ContainsRune(n.name, '\uFFFD') {
			bad = append(bad, i)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	var good []int
	for i, n := range to {
		if !have[n.name] && !strings.ContainsRune(n.name, '\uFFFD') {
			good = append(good, i)
		}
	}
	out := map[int]string{}
	used := map[int]bool{}
	for _, byContent := range []bool{false, true} {
		group := func(list []named, idx []int) map[string][]int {
			m := map[string][]int{}
			for _, i := range idx {
				k := garbledKey(list[i].name)
				if byContent {
					k += "\x00" + list[i].tag
				}
				m[k] = append(m[k], i)
			}
			return m
		}
		left, right := group(from, bad), group(to, good)
		bad, good = nil, nil
		for k, is := range left {
			if js := right[k]; len(is) == 1 && len(js) == 1 {
				out[is[0]] = to[js[0]].name
				used[js[0]] = true
			} else {
				bad = append(bad, is...)
			}
		}
		for _, js := range right {
			for _, j := range js {
				if !used[j] {
					good = append(good, j)
				}
			}
		}
	}
	return out
}

// garbledKey garbles every archive level that is still readable: the
// levels of one path come from different archives.
func garbledKey(p string) string {
	segs := strings.Split(p, "!/")
	for i, s := range segs {
		if !strings.ContainsRune(s, '\uFFFD') {
			segs[i] = textenc.Mangled(s)
		}
	}
	return strings.Join(segs, "!/")
}
