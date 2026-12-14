package diffstore

import (
	"path"
	"sort"
	"strconv"
	"strings"
)

// rc6 batch 4: third-party jar diff by (artifact name + version) and
// DML-only SQL changes grouped by project.

// ParseJarNameVersion splits a jar filename (or path) into its artifact
// name and version string. Unversioned jars return (baseWithoutExt, "").
// Handles artifacts containing digits such as "log4j-1.2-api-2.17.1.jar"
// by locating the rightmost version-starting "-<digit>" boundary (stepping
// left over chained numeric tokens like Maven timestamped snapshots).
func ParseJarNameVersion(name string) (artifact, version string) {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	if strings.EqualFold(path.Ext(base), ".jar") {
		base = base[:len(base)-4]
	}
	parts := strings.Split(base, "-")
	if len(parts) < 2 {
		return base, ""
	}
	verIdx := -1
	for i := len(parts) - 1; i >= 1; i-- {
		if len(parts[i]) > 0 && parts[i][0] >= '0' && parts[i][0] <= '9' {
			verIdx = i
			// Step left over immediately preceding numeric segments
			// (e.g. "foo-1.0.0-20231201.123456-1" -> version starts at "1.0.0").
			for verIdx > 1 && len(parts[verIdx-1]) > 0 && parts[verIdx-1][0] >= '0' && parts[verIdx-1][0] <= '9' {
				verIdx--
			}
			break
		}
	}
	if verIdx <= 0 {
		return base, ""
	}
	return strings.Join(parts[:verIdx], "-"), strings.Join(parts[verIdx:], "-")
}

// CompareJarVersion compares two version strings semantically.
// Returns -1 if a < b, 0 if equal, +1 if a > b.
func CompareJarVersion(a, b string) int {
	if a == b {
		return 0
	}
	ta := splitVersionTokens(a)
	tb := splitVersionTokens(b)
	n := len(ta)
	if len(tb) > n {
		n = len(tb)
	}
	for i := 0; i < n; i++ {
		var sa, sb string
		if i < len(ta) {
			sa = ta[i]
		}
		if i < len(tb) {
			sb = tb[i]
		}
		if sa == sb {
			continue
		}
		na, e1 := strconv.Atoi(sa)
		nb, e2 := strconv.Atoi(sb)
		if e1 == nil && e2 == nil {
			if na < nb {
				return -1
			}
			if na > nb {
				return 1
			}
			continue
		}
		qa, qb := qualifierRank(sa), qualifierRank(sb)
		if qa != qb {
			if qa < qb {
				return -1
			}
			return 1
		}
		if sa < sb {
			return -1
		}
		return 1
	}
	return 0
}

func splitVersionTokens(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool {
		return r == '.' || r == '-' || r == '_'
	})
}

func qualifierRank(tok string) int {
	switch strings.ToLower(tok) {
	case "snapshot":
		return 1
	case "alpha", "a":
		return 2
	case "beta", "b":
		return 3
	case "milestone", "m":
		return 4
	case "rc", "cr":
		return 5
	case "", "final", "release", "ga", "jre", "sp":
		return 6
	default:
		return 7
	}
}

// jarScopeAndProject normalizes a jar's parent path by stripping version
// numbers from outer containers so jars inside demo-order-1.0.jar!/BOOT-INF/lib
// match demo-order-1.1.jar!/BOOT-INF/lib.
func jarScopeAndProject(fullPath string) (scope, project string) {
	p := strings.ReplaceAll(fullPath, "\\", "/")
	segs := strings.Split(p, "!/")
	if len(segs) >= 2 {
		project = stripVersion(segs[0])
		var normContainers []string
		for _, s := range segs[:len(segs)-1] {
			normContainers = append(normContainers, stripVersion(s))
		}
		innerDir := path.Dir(segs[len(segs)-1])
		if innerDir == "." {
			innerDir = ""
		}
		return strings.Join(normContainers, "!/") + "!/" + innerDir, project
	}
	dir := path.Dir(p)
	if dir == "." {
		dir = ""
	}
	return dir, dir
}

// DiffThirdPartyJars matches third-party jars by (normalized scope, artifact name)
// and classifies each change as added, deleted, upgraded, downgraded, or modified.
func DiffThirdPartyJars(oldFiles, newFiles []FileRecord) []JarDiff {
	type jarRec struct {
		rec      FileRecord
		artifact string
		version  string
		scope    string
		project  string
	}
	index := func(files []FileRecord) map[string][]jarRec {
		m := map[string][]jarRec{}
		for _, f := range files {
			if !f.IsThirdPartyJar {
				continue
			}
			art, ver := ParseJarNameVersion(f.Path)
			sc, proj := jarScopeAndProject(f.Path)
			key := sc + "|" + strings.ToLower(art)
			m[key] = append(m[key], jarRec{rec: f, artifact: art, version: ver, scope: sc, project: proj})
		}
		return m
	}

	oldIdx := index(oldFiles)
	newIdx := index(newFiles)
	seen := map[string]bool{}
	var out []JarDiff

	for key, newList := range newIdx {
		seen[key] = true
		oldList := oldIdx[key]
		if len(oldList) == 0 {
			for _, nr := range newList {
				out = append(out, JarDiff{
					Path:       nr.rec.Path,
					Name:       path.Base(nr.rec.Path),
					Artifact:   nr.artifact,
					NewVersion: nr.version,
					Project:    nr.project,
					ChangeType: "added",
					NewSize:    nr.rec.Size,
					NewSHA256:  nr.rec.SHA256,
				})
			}
			continue
		}
		// Pair all jars sharing the same (scope, artifact) key so multiple jars
		// (classifiers, duplicates) are never silently dropped:
		// 1) Exact (path, version) match
		// 2) Exact version match
		// 3) Remaining sorted pairs -> upgraded / downgraded / modified
		// 4) Unmatched leftovers -> added / deleted
		oldUsed := make([]bool, len(oldList))
		newUsed := make([]bool, len(newList))

		emitPair := func(o, n jarRec) {
			if o.version == n.version {
				if o.rec.SHA256 != n.rec.SHA256 {
					out = append(out, JarDiff{
						Path:       n.rec.Path,
						OldPath:    o.rec.Path,
						Name:       path.Base(n.rec.Path),
						Artifact:   n.artifact,
						OldVersion: o.version,
						NewVersion: n.version,
						Project:    n.project,
						ChangeType: "modified",
						OldSize:    o.rec.Size,
						NewSize:    n.rec.Size,
						OldSHA256:  o.rec.SHA256,
						NewSHA256:  n.rec.SHA256,
					})
				}
				return
			}
			cmp := CompareJarVersion(o.version, n.version)
			ct := "upgraded"
			if cmp > 0 {
				ct = "downgraded"
			}
			out = append(out, JarDiff{
				Path:       n.rec.Path,
				OldPath:    o.rec.Path,
				Name:       path.Base(n.rec.Path),
				Artifact:   n.artifact,
				OldVersion: o.version,
				NewVersion: n.version,
				Project:    n.project,
				ChangeType: ct,
				OldSize:    o.rec.Size,
				NewSize:    n.rec.Size,
				OldSHA256:  o.rec.SHA256,
				NewSHA256:  n.rec.SHA256,
			})
		}

		// Pass 1: exact (path, version).
		for ni, n := range newList {
			for oi, o := range oldList {
				if !oldUsed[oi] && o.rec.Path == n.rec.Path && o.version == n.version {
					oldUsed[oi], newUsed[ni] = true, true
					emitPair(o, n)
					break
				}
			}
		}
		// Pass 2: exact version.
		for ni, n := range newList {
			if newUsed[ni] {
				continue
			}
			for oi, o := range oldList {
				if !oldUsed[oi] && o.version == n.version {
					oldUsed[oi], newUsed[ni] = true, true
					emitPair(o, n)
					break
				}
			}
		}
		// Pass 3: pair remaining sorted by (path, version).
		var remOld, remNew []jarRec
		for oi, o := range oldList {
			if !oldUsed[oi] {
				remOld = append(remOld, o)
			}
		}
		for ni, n := range newList {
			if !newUsed[ni] {
				remNew = append(remNew, n)
			}
		}
		sort.Slice(remOld, func(i, j int) bool {
			if remOld[i].rec.Path != remOld[j].rec.Path {
				return remOld[i].rec.Path < remOld[j].rec.Path
			}
			return CompareJarVersion(remOld[i].version, remOld[j].version) < 0
		})
		sort.Slice(remNew, func(i, j int) bool {
			if remNew[i].rec.Path != remNew[j].rec.Path {
				return remNew[i].rec.Path < remNew[j].rec.Path
			}
			return CompareJarVersion(remNew[i].version, remNew[j].version) < 0
		})
		pairN := len(remOld)
		if len(remNew) < pairN {
			pairN = len(remNew)
		}
		for i := 0; i < pairN; i++ {
			emitPair(remOld[i], remNew[i])
		}
		for _, o := range remOld[pairN:] {
			out = append(out, JarDiff{
				Path:       o.rec.Path,
				OldPath:    o.rec.Path,
				Name:       path.Base(o.rec.Path),
				Artifact:   o.artifact,
				OldVersion: o.version,
				Project:    o.project,
				ChangeType: "deleted",
				OldSize:    o.rec.Size,
				OldSHA256:  o.rec.SHA256,
			})
		}
		for _, n := range remNew[pairN:] {
			out = append(out, JarDiff{
				Path:       n.rec.Path,
				Name:       path.Base(n.rec.Path),
				Artifact:   n.artifact,
				NewVersion: n.version,
				Project:    n.project,
				ChangeType: "added",
				NewSize:    n.rec.Size,
				NewSHA256:  n.rec.SHA256,
			})
		}
	}

	for key, oldList := range oldIdx {
		if seen[key] {
			continue
		}
		for _, or := range oldList {
			out = append(out, JarDiff{
				Path:       or.rec.Path,
				OldPath:    or.rec.Path,
				Name:       path.Base(or.rec.Path),
				Artifact:   or.artifact,
				OldVersion: or.version,
				Project:    or.project,
				ChangeType: "deleted",
				OldSize:    or.rec.Size,
				OldSHA256:  or.rec.SHA256,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		if out[i].Artifact != out[j].Artifact {
			return out[i].Artifact < out[j].Artifact
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// SQLProjectGroup groups DML SQL changes by top-level deployable project.
type SQLProjectGroup struct {
	Project  string      `json:"project"`
	Added    int         `json:"added"`
	Modified int         `json:"modified"`
	Deleted  int         `json:"deleted"`
	Changes  []SQLChange `json:"changes"`
}

// IsDMLStmtType reports whether stmtType is a DML statement (SELECT/INSERT/UPDATE/DELETE/MERGE).
func IsDMLStmtType(stmtType string) bool {
	switch strings.ToLower(strings.TrimSpace(stmtType)) {
	case "query", "insert", "update", "delete", "merge":
		return true
	}
	return false
}

// FilterDMLSQL splits SQL changes into DML-only changes and non-DML (DDL/procedure/other).
func FilterDMLSQL(changes, existingNonDML []SQLChange) (dml, nonDML []SQLChange) {
	nonDML = append(nonDML, existingNonDML...)
	for _, c := range changes {
		if IsDMLStmtType(c.StmtType) {
			dml = append(dml, c)
		} else {
			nonDML = append(nonDML, c)
		}
	}
	return dml, nonDML
}

func sqlProjectOf(c SQLChange) string {
	if len(c.Modules) > 0 && strings.TrimSpace(c.Modules[0]) != "" {
		m := strings.TrimSpace(c.Modules[0])
		if i := strings.IndexByte(m, '/'); i > 0 {
			return m[:i]
		}
		return m
	}
	if i := strings.Index(c.Location, "!/"); i > 0 {
		return stripVersion(c.Location[:i])
	}
	return "未分组工程"
}

// GroupSQLByProject groups DML SQL changes by top-level project name, sorted by project.
func GroupSQLByProject(changes []SQLChange) []SQLProjectGroup {
	if len(changes) == 0 {
		return nil
	}
	byProj := map[string]*SQLProjectGroup{}
	for _, c := range changes {
		proj := sqlProjectOf(c)
		g := byProj[proj]
		if g == nil {
			g = &SQLProjectGroup{Project: proj}
			byProj[proj] = g
		}
		switch c.ChangeType {
		case "added":
			g.Added++
		case "modified":
			g.Modified++
		case "deleted":
			g.Deleted++
		}
		g.Changes = append(g.Changes, c)
	}
	out := make([]SQLProjectGroup, 0, len(byProj))
	for _, g := range byProj {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}
