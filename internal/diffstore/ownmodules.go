package diffstore

import (
	"cmp"
	"slices"
	"strings"
)

// OwnCandidate is one jar name found under lib in the 正式版本 on record,
// for the settings page where a person says which ones are ours.
type OwnCandidate struct {
	Name     string   `json:"name"`
	Modules  int      `json:"modules"`  // deployed modules that carry it
	Versions []string `json:"versions"` // the versions seen, at most a few
	// Suggest: it looks like one of ours. Why says what gave it away.
	Suggest bool   `json:"suggest"`
	Why     string `json:"why,omitempty"`
}

// packageRoot is the first two parts of a class's package.
func packageRoot(class string) string {
	p := strings.SplitN(class, "/", 4)
	if len(p) < 3 {
		return ""
	}
	return p[0] + "/" + p[1]
}

// OwnCandidates lists every jar under lib. A jar looks like ours when the
// old prefix setting says so, or when its classes or its Maven group are
// those of the deployed modules themselves.
func (s *Store) OwnCandidates() []OwnCandidate {
	type found struct {
		OwnCandidate
		mods, vers, roots, groups map[string]bool
	}
	jars := map[string]*found{}
	roots := map[string]map[string]int{} // module -> package root of its own classes -> how many
	groups := map[string]bool{}
	cfg := s.Config()
	for _, m := range s.ListSnapshots("") {
		if m.LayerType != LayerFormal {
			continue
		}
		s.maybeYield()
		snap, err := s.LoadSnapshot(m.ID)
		if err != nil {
			continue
		}
		n := &namer{pattern: cfg.VersionPattern, version: m.VersionName, cache: map[string]string{}}
		for _, f := range snap.Files {
			root, ok := moduleRoot(f.Path)
			if !ok {
				if i := strings.Index(f.Path, "!/META-INF/maven/"); i > 0 && !underLib(f.Path[:i]) {
					g, _, _ := strings.Cut(f.Path[i+len("!/META-INF/maven/"):], "/")
					groups[g] = true
				}
				continue
			}
			mod := n.artifact(root)
			rel := strings.TrimPrefix(strings.TrimPrefix(f.Path[len(root):], "!"), "/")
			if _, class, own := strings.Cut(rel, "-INF/classes/"); own {
				if r := packageRoot(class); r != "" && strings.HasSuffix(class, ".class") {
					if roots[mod] == nil {
						roots[mod] = map[string]int{}
					}
					roots[mod][r]++
				}
				continue
			}
			jar, inner, _ := strings.Cut(rel, "!/")
			if !underLib(jar) || !strings.HasSuffix(strings.ToLower(jar), ".jar") {
				continue
			}
			name, version := ParseJarNameVersion(jar)
			j := jars[strings.ToLower(name)]
			if j == nil {
				j = &found{OwnCandidate: OwnCandidate{Name: name}, mods: map[string]bool{}, vers: map[string]bool{}, roots: map[string]bool{}, groups: map[string]bool{}}
				jars[strings.ToLower(name)] = j
			}
			j.mods[mod] = true
			if version != "" {
				j.vers[version] = true
			}
			if g, ok := strings.CutPrefix(inner, "META-INF/maven/"); ok {
				g, _, _ = strings.Cut(g, "/")
				j.groups[g] = true
			} else if strings.HasSuffix(inner, ".class") {
				j.roots[packageRoot(inner)] = true
			}
		}
	}
	// A class of someone else's package now and then lies among a module's
	// own ones, to replace it. Only the packages a module mostly has count.
	mine := map[string]bool{}
	for _, by := range roots {
		total := 0
		for _, k := range by {
			total += k
		}
		for r, k := range by {
			if k*5 >= total {
				mine[r] = true
			}
		}
	}
	old := cfg
	old.OwnModules = nil
	out := make([]OwnCandidate, 0, len(jars))
	for _, j := range jars {
		switch {
		case old.IsOwnJar(j.Name + ".jar"):
			j.Suggest, j.Why = true, "名字以原来设的前缀开头"
		case shares(j.groups, groups):
			j.Suggest, j.Why = true, "Maven 组和部署模块相同"
		case shares(j.roots, mine):
			j.Suggest, j.Why = true, "包名和部署模块相同"
		}
		j.Modules = len(j.mods)
		for v := range j.vers {
			j.Versions = append(j.Versions, v)
		}
		slices.SortFunc(j.Versions, func(a, b string) int { return CompareJarVersion(b, a) })
		if len(j.Versions) > 3 {
			j.Versions = j.Versions[:3]
		}
		out = append(out, j.OwnCandidate)
	}
	slices.SortFunc(out, func(a, b OwnCandidate) int {
		if a.Suggest != b.Suggest {
			if a.Suggest {
				return -1
			}
			return 1
		}
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

func shares(a, b map[string]bool) bool {
	for k := range a {
		if k != "" && b[k] {
			return true
		}
	}
	return false
}
