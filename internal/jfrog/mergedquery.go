package jfrog

// rc5 §16.1 remote query: the execution precheck of a task fetches
// the remote state of ALL selected folders at once. The folders'
// target prefixes are de-duplicated; when they share a common prefix
// at least as deep as <repo>/<first level>/ it is searched ONCE and
// split per folder, otherwise each prefix is searched on its own. The
// repository root is never searched. Pagination is SearchPrefix's
// (pages until an empty one, offset by items returned, a path seen on
// two pages fails the search) — unchanged.

import (
	"context"
	"sort"
	"strings"
)

// prefixSnapshot is one target prefix's slice of a merged query.
type prefixSnapshot struct {
	remote map[string]remoteEntry // folder-relative
	err    error
}

// commonSearchPrefix returns the longest segment-bounded common
// prefix of the (trailing-slash) prefixes, and whether it is deep
// enough to search: <repo>/<dir>/ at least, i.e. two segments.
func commonSearchPrefix(prefixes []string) (string, bool) {
	if len(prefixes) == 0 {
		return "", false
	}
	common := prefixes[0]
	for _, p := range prefixes[1:] {
		n := 0
		for n < len(common) && n < len(p) && common[n] == p[n] {
			n++
		}
		common = common[:n]
	}
	// Cut back to a segment boundary.
	if i := strings.LastIndex(common, "/"); i >= 0 {
		common = common[:i+1]
	} else {
		common = ""
	}
	return common, strings.Count(common, "/") >= 2
}

// uniquePrefixes de-duplicates and sorts prefixes.
func uniquePrefixes(prefixes []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range prefixes {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// snapshotPrefixes fetches the remote state of every prefix, merged
// into one paged search when commonSearchPrefix allows. A prefix's
// slice keeps exactly what a separate snapshotFolder would have
// returned (every remote file under it, folder-relative), including
// nested prefixes.
func (m *Manager) snapshotPrefixes(ctx context.Context, prefixes []string) map[string]prefixSnapshot {
	out := map[string]prefixSnapshot{}
	uniq := uniquePrefixes(prefixes)
	common, ok := commonSearchPrefix(uniq)
	if len(uniq) < 2 || !ok {
		for _, p := range uniq {
			remote, err := m.snapshotFolder(ctx, p)
			out[p] = prefixSnapshot{remote: remote, err: err}
			if ctx.Err() != nil {
				break
			}
		}
		return out
	}
	files, err := m.cli.SearchPrefix(ctx, common)
	for _, p := range uniq {
		if err != nil {
			out[p] = prefixSnapshot{err: err}
			continue
		}
		byRel := map[string]remoteEntry{}
		for _, rf := range files {
			if strings.HasPrefix(rf.Path, p) {
				byRel[strings.TrimPrefix(rf.Path, p)] = remoteEntry{SHA1: rf.SHA1, MD5: rf.MD5, Size: rf.Size}
			}
		}
		out[p] = prefixSnapshot{remote: byRel}
	}
	return out
}
