package diffstore

import (
	"slices"
	"strings"

	"version-relay/internal/textenc"
)

// Snapshots taken before 0.9.2 hold GBK names from zip archives as raw
// bytes, which the JSON file turned into U+FFFD. The first comparison
// after the upgrade would report each such file as deleted and added, so
// a garbled name takes the readable one of the other side. Different
// names of the same length garble alike, so the content has to be the
// same too. A changed file is matched only when files next to it have
// proved what its folders are called; otherwise it stays deleted and
// added, which hides nothing.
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
	proved := map[string]bool{} // garbled path + readable path, for every folder on the way
	pair := func(key func(named) string, ok func(old, new string) bool) {
		group := func(list []named, idx []int) map[string][]int {
			m := map[string][]int{}
			for _, i := range idx {
				k := key(list[i])
				m[k] = append(m[k], i)
			}
			return m
		}
		right := group(to, good)
		for k, is := range group(from, bad) {
			if js := right[k]; len(is) == 1 && len(js) == 1 && ok(from[is[0]].name, to[js[0]].name) {
				out[is[0]] = to[js[0]].name
			}
		}
	}
	pair(func(n named) string { return garbledKey(n.name) + "\x00" + n.tag }, func(string, string) bool { return true })
	used := map[string]bool{}
	for i, n := range out {
		used[n] = true
		eachPrefix(from[i].name, n, func(p string, _ bool) bool { proved[p] = true; return true })
	}
	bad = slices.DeleteFunc(bad, func(i int) bool { return out[i] != "" })
	good = slices.DeleteFunc(good, func(i int) bool { return used[to[i].name] })
	pair(func(n named) string { return garbledKey(n.name) }, func(old, new string) bool {
		return eachPrefix(old, new, func(p string, garbled bool) bool { return !garbled || proved[p] })
	})
	return out
}

// eachPrefix walks two paths side by side, folder by folder and the whole
// path last. garbled says that the step itself has a garbled name.
func eachPrefix(old, new string, f func(pair string, garbled bool) bool) bool {
	a, b := strings.Split(old, "/"), strings.Split(new, "/")
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := strings.Join(a[:i+1], "/"), strings.Join(b[:i+1], "/")
		// "x.zip" is the archive and "x.zip!" the folder inside it.
		p := strings.TrimSuffix(x, "!") + "\x00" + strings.TrimSuffix(y, "!")
		if !f(p, strings.ContainsRune(a[i], '\uFFFD')) {
			return false
		}
	}
	return true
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
