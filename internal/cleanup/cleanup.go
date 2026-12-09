// Package cleanup implements the version-folder cleanup scan of plan
// §8.6: the unit is the level-4 version folder
// (<root>/<业务线>/<批次>/<类型>/<版本号>). Scanning is read-only;
// selecting candidates is a pure function of the scan result; the CLI
// layer decides whether anything is actually moved (default dry-run,
// and even then only into the trash area — never a direct delete).
package cleanup

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"version-relay/internal/store"
)

// SealChecker reports whether a storage-relative version path is
// sealed (satisfied by seal.Store).
type SealChecker interface {
	IsSealed(rel string) bool
}

// sealTimer is the optional extension of SealChecker that also
// reports WHEN a version was sealed (satisfied by seal.Store).
// Scan uses it when available so sealed versions can be aged from
// their seal time (disposition D41).
type sealTimer interface {
	SealedAt(rel string) (time.Time, bool)
}

// VersionInfo describes one level-4 version folder.
type VersionInfo struct {
	Rel    string    // slash-separated path relative to the storage root
	Abs    string    // absolute filesystem path
	Group  string    // first three segments (业务线/批次/类型), slash form
	Latest time.Time // mtime of the newest file inside (dir mtime if empty)
	Size   int64     // total bytes of regular files inside
	Files  int       // number of regular files inside
	Sealed bool
	// SealedAt is when the version was sealed (zero when unsealed
	// or when the SealChecker cannot report it). A sealed version's
	// content is frozen, so Select ages it from here (D41).
	SealedAt time.Time

	// Reason is filled by Select for candidates ("" = not a candidate).
	Reason string
}

// AgeTime is the timestamp retention is judged by: the seal time
// for a sealed version (its content stopped changing the moment it
// was sealed — disposition D41), the newest file's mtime
// otherwise.
func (v VersionInfo) AgeTime() time.Time {
	if v.Sealed && !v.SealedAt.IsZero() {
		return v.SealedAt
	}
	return v.Latest
}

// Scan walks exactly four levels under root and returns every version
// folder with its newest-file mtime, size and sealed flag. Upper
// levels are organisation only (§8.0) and are never returned.
//
// Link-type directories (symlinks, Windows junctions and other
// reparse points) are excluded at EVERY level and reported in
// skipped (slash-form relative paths): enumeration reuses the
// store's reparse check (disposition D42) — DirEntry.IsDir() follows
// the target for junctions, so without the explicit check a
// junction would silently pull an outside tree into the cleanup
// scope (and into a trash move).
func Scan(root string, seals SealChecker) (versions []VersionInfo, skipped []string, err error) {
	l1, skipped1, err := readDirs(root, "")
	if err != nil {
		return nil, nil, fmt.Errorf("读取存储根 %s 失败: %w", root, err)
	}
	skipped = append(skipped, skipped1...)
	for _, a := range l1 {
		l2, sk, err := readDirs(filepath.Join(root, a), a)
		if err != nil {
			return nil, nil, err
		}
		skipped = append(skipped, sk...)
		for _, b := range l2 {
			l3, sk, err := readDirs(filepath.Join(root, a, b), a+"/"+b)
			if err != nil {
				return nil, nil, err
			}
			skipped = append(skipped, sk...)
			for _, c := range l3 {
				base := filepath.Join(root, a, b, c)
				l4, sk, err := readDirs(base, a+"/"+b+"/"+c)
				if err != nil {
					return nil, nil, err
				}
				skipped = append(skipped, sk...)
				for _, d := range l4 {
					abs := filepath.Join(base, d)
					rel := strings.Join([]string{a, b, c, d}, "/")
					v := VersionInfo{
						Rel:    rel,
						Abs:    abs,
						Group:  strings.Join([]string{a, b, c}, "/"),
						Sealed: seals != nil && seals.IsSealed(rel),
					}
					if v.Sealed {
						if timer, ok := seals.(sealTimer); ok {
							if at, sok := timer.SealedAt(rel); sok {
								v.SealedAt = at
							}
						}
					}
					if err := fillStats(&v); err != nil {
						return nil, nil, err
					}
					versions = append(versions, v)
				}
			}
		}
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].Rel < versions[j].Rel })
	sort.Strings(skipped)
	return versions, skipped, nil
}

// readDirs lists the real subdirectories of dir, excluding reparse
// points (see Scan). parentRel is dir's slash-form path relative to
// the storage root ("" for the root itself), used to build the
// skipped paths.
func readDirs(dir, parentRel string) (names []string, skipped []string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		fi, lerr := os.Lstat(filepath.Join(dir, e.Name()))
		if lerr != nil {
			continue // vanished mid-scan: not ours to report
		}
		if store.IsReparsePoint(fi) {
			rel := e.Name()
			if parentRel != "" {
				rel = parentRel + "/" + e.Name()
			}
			skipped = append(skipped, rel)
			continue
		}
		if fi.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, skipped, nil
}

// fillStats computes the newest file mtime and total size of a version
// folder. Symlinks and other non-regular entries are skipped (never
// followed out of the tree). Latest is the newest FILE mtime — the
// folder's own directory mtime must not mask it (it changes whenever
// an entry is added or removed); only a folder with no files at all
// falls back to its directory mtime.
func fillStats(v *VersionInfo) error {
	var latest time.Time
	err := filepath.WalkDir(v.Abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip, never abort the scan
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		v.Files++
		v.Size += info.Size()
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if v.Files == 0 {
		if fi, serr := os.Stat(v.Abs); serr == nil {
			latest = fi.ModTime()
		}
	}
	v.Latest = latest
	return nil
}

// Select marks cleanup candidates. A version folder is a candidate
// when its age timestamp is older than keepDays (when keepDays > 0),
// or when it falls beyond the newest keepCount folders of its group
// (when keepCount > 0). The age timestamp is AgeTime(): the seal
// time for sealed versions, the newest file's mtime otherwise —
// both rules (days and per-group ordering) judge by it (D41). Both
// rules may apply; Reason records why. The returned slice preserves
// the input's path order.
func Select(versions []VersionInfo, keepDays, keepCount int, now time.Time) []VersionInfo {
	beyond := map[string]bool{}
	if keepCount > 0 {
		groups := map[string][]VersionInfo{}
		for _, v := range versions {
			groups[v.Group] = append(groups[v.Group], v)
		}
		for _, g := range groups {
			sort.Slice(g, func(i, j int) bool {
				if !g[i].AgeTime().Equal(g[j].AgeTime()) {
					return g[i].AgeTime().After(g[j].AgeTime())
				}
				return g[i].Rel < g[j].Rel
			})
			for i, v := range g {
				if i >= keepCount {
					beyond[v.Rel] = true
				}
			}
		}
	}
	var out []VersionInfo
	for _, v := range versions {
		var reasons []string
		if keepDays > 0 && now.Sub(v.AgeTime()) > time.Duration(keepDays)*24*time.Hour {
			if v.Sealed && !v.SealedAt.IsZero() {
				reasons = append(reasons, fmt.Sprintf("封版时间已超过 %d 天", keepDays))
			} else {
				reasons = append(reasons, fmt.Sprintf("最新文件已超过 %d 天", keepDays))
			}
		}
		if beyond[v.Rel] {
			reasons = append(reasons, fmt.Sprintf("同组保留最近 %d 个之外", keepCount))
		}
		if len(reasons) == 0 {
			continue
		}
		v.Reason = strings.Join(reasons, "；")
		out = append(out, v)
	}
	return out
}

// EmptyParentsHint returns the level-3 (类型) and level-2 (批次)
// directories that would become empty if every candidate in removed
// were moved away (§8.6: report only — parents are never deleted
// automatically). all is the full scan result.
func EmptyParentsHint(all, removed []VersionInfo) []string {
	gone := map[string]bool{}
	for _, v := range removed {
		gone[v.Rel] = true
	}
	remaining := map[string]int{} // parent dir -> remaining version count
	for _, v := range all {
		segs := strings.Split(v.Rel, "/")
		for _, parent := range []string{
			strings.Join(segs[:3], "/"),
			strings.Join(segs[:2], "/"),
		} {
			if !gone[v.Rel] {
				remaining[parent]++
			} else if _, ok := remaining[parent]; !ok {
				remaining[parent] = 0
			}
		}
	}
	var hints []string
	for parent, n := range remaining {
		if n == 0 {
			hints = append(hints, parent)
		}
	}
	sort.Strings(hints)
	return hints
}
