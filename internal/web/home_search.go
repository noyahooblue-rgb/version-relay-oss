package web

// N9-11 (Homepage Latest-by-Chain, Global Search, Permalinks, Latest Bookmark)
// and N9-12 (Copy Download Command — PowerShell 5.1 & curl with resume + SHA-256).

import (
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/diffstore"
	"version-relay/internal/ioprio"
)

// SearchIndexEntry represents one indexed version (plus its files and .class names).
type SearchIndexEntry struct {
	VersionName  string   `json:"version_name"`
	VersionRel   string   `json:"version_rel"`
	LayerRel     string   `json:"layer_rel"`
	ChainKey     string   `json:"chain_key"`
	Build        string   `json:"build,omitempty"`
	Unrecognized bool     `json:"unrecognized"`
	Sealed       bool     `json:"sealed"`
	ModTime      int64    `json:"mod_time"`
	Files        []string `json:"files,omitempty"`
	Classes      []string `json:"classes,omitempty"`

	// Pre-lowercased fields for <= 1s search over 10,000+ versions.
	nameLower    string
	order        diffstore.VersionOrder // the version and build numbers of the name
	filesLower   []string
	classesLower []string
}

// SearchHit is one result returned by GET /api/search.
type SearchHit struct {
	Kind         string `json:"kind"` // "version" | "file" | "class"
	Match        string `json:"match"`
	VersionName  string `json:"version_name"`
	VersionRel   string `json:"version_rel"`
	Permalink    string `json:"permalink"`
	DownloadURL  string `json:"download_url,omitempty"`
	LatestURL    string `json:"latest_url,omitempty"`
	Unrecognized bool   `json:"unrecognized"`
}

// ChainLatestSummary is one chain's latest published entry on the home page.
type ChainLatestSummary struct {
	ChainKey    string   `json:"chain_key"`
	ChainLabel  string   `json:"chain_label"`
	VersionName string   `json:"version_name"`
	VersionRel  string   `json:"version_rel"`
	LatestURL   string   `json:"latest_url"`
	Permalink   string   `json:"permalink"`
	TopFiles    []string `json:"top_files,omitempty"`
	ModTime     int64    `json:"mod_time"`
	// Recent (0.9.4) are the 正式版本 before the latest one, the newest
	// first: a chain holds the large batches and the fixes together.
	Recent []ChainRecent `json:"recent,omitempty"`
}

// ChainRecent is one earlier 正式版本 on the home page.
type ChainRecent struct {
	VersionName string `json:"version_name"`
	VersionRel  string `json:"version_rel"`
	Permalink   string `json:"permalink"`
}

// homeReleases is how many 正式版本 of a sub-version the home page shows.
const homeReleases = 3

// versionSearchIndex is the rc5 §6.1 search index: kept in memory,
// one entry per version folder, updated by write events (searchDirty)
// and a periodic directory-only reconcile. Search requests read the
// published slice only and never touch the disk.
type versionSearchIndex struct {
	mu          sync.RWMutex
	entries     []SearchIndexEntry // published, in storage-root order
	builtAt     time.Time
	extraLoaded bool // seeded by a test: scans do not overwrite it

	publishMu sync.Mutex

	mapMu sync.Mutex
	byRel map[string]*searchSlot

	classMu    sync.Mutex
	classNames map[string]string              // one copy of every class name
	classLists map[[sha256.Size]byte]classSet // one copy of every distinct list

	ready atomic.Bool // the startup build has finished

	dirtyMu sync.Mutex
	dirty   map[string]bool
	kick    chan struct{}
}

// searchSlot is one version's entry and what it was built from; while
// all three stay the same the entry is reused without reading files.
type searchSlot struct {
	entry  SearchIndexEntry
	mtime  int64
	snapID string
	sealed bool
}

// classSet is the class list of one or more versions with its
// lower-case form. Consecutive builds mostly hold the same classes, so
// lists and names are shared between versions (never modified).
type classSet struct{ names, lower []string }

func (idx *versionSearchIndex) shareClasses(names []string) classSet {
	if len(names) == 0 {
		return classSet{}
	}
	h := sha256.New()
	for _, n := range names {
		_, _ = io.WriteString(h, n)
		_, _ = h.Write([]byte{0})
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	idx.classMu.Lock()
	defer idx.classMu.Unlock()
	if cs, ok := idx.classLists[sum]; ok {
		return cs
	}
	if idx.classLists == nil {
		idx.classLists, idx.classNames = map[[sha256.Size]byte]classSet{}, map[string]string{}
	}
	one := func(n string) string {
		if have, ok := idx.classNames[n]; ok {
			return have
		}
		n = strings.Clone(n) // do not keep the whole snapshot text alive
		idx.classNames[n] = n
		return n
	}
	cs := classSet{names: make([]string, len(names)), lower: make([]string, len(names))}
	for i, n := range names {
		cs.names[i], cs.lower[i] = one(n), one(strings.ToLower(n))
	}
	idx.classLists[sum] = cs
	return cs
}

// dropUnusedClasses forgets lists no published version uses. Caller
// holds mapMu.
func (idx *versionSearchIndex) dropUnusedClasses() {
	used := map[*string]bool{}
	for _, sl := range idx.byRel {
		if len(sl.entry.Classes) > 0 {
			used[&sl.entry.Classes[0]] = true
		}
	}
	idx.classMu.Lock()
	defer idx.classMu.Unlock()
	dropped := false
	for k, cs := range idx.classLists {
		if !used[&cs.names[0]] {
			delete(idx.classLists, k)
			dropped = true
		}
	}
	if !dropped {
		return
	}
	idx.classNames = map[string]string{}
	for _, cs := range idx.classLists {
		for i := range cs.names {
			idx.classNames[cs.names[i]] = cs.names[i]
			idx.classNames[cs.lower[i]] = cs.lower[i]
		}
	}
}

func (s *Server) searchIdx() *versionSearchIndex {
	s.searchOnce.Do(func() {
		s.searchIndex = &versionSearchIndex{
			byRel: map[string]*searchSlot{},
			dirty: map[string]bool{},
			kick:  make(chan struct{}, 1),
		}
	})
	return s.searchIndex
}

// SeedSearchEntriesForTest allows benchmarks/tests to populate 10,000+ versions
// directly into the in-memory search index to verify N9-11 ④ (<= 1s search).
func (s *Server) SeedSearchEntriesForTest(entries []SearchIndexEntry) {
	idx := s.searchIdx()
	prepared := make([]SearchIndexEntry, len(entries))
	for i, e := range entries {
		prepared[i] = withLower(e)
	}
	idx.mu.Lock()
	idx.entries = prepared
	idx.builtAt = time.Now()
	idx.extraLoaded = true
	idx.mu.Unlock()
	idx.ready.Store(true)
}

func withLower(e SearchIndexEntry) SearchIndexEntry {
	e.nameLower = strings.ToLower(e.VersionName)
	e.filesLower = make([]string, len(e.Files))
	for j, f := range e.Files {
		e.filesLower[j] = strings.ToLower(f)
	}
	if len(e.classesLower) == len(e.Classes) {
		return e // shared list, already prepared
	}
	e.classesLower = make([]string, len(e.Classes))
	for j, c := range e.Classes {
		e.classesLower[j] = strings.ToLower(c)
	}
	return e
}

// searchEntries returns the published index (no disk access).
func (s *Server) searchEntries() []SearchIndexEntry {
	idx := s.searchIdx()
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.entries
}

// refreshSearchIndex rebuilds the index synchronously (tests, and the
// first build when nothing has been published). force rebuilds every
// entry; otherwise unchanged versions are reused.
func (s *Server) refreshSearchIndex(force bool) []SearchIndexEntry {
	s.scanSearch("", force, false)
	s.searchIdx().ready.Store(true)
	return s.searchEntries()
}

// searchWriteActions are the audited actions that change what is under
// the storage root; their object is a storage-relative path. Hooking the
// audit call keeps every write entrance covered (rc5 §6.1 event list),
// including ones added later that audit themselves.
var searchWriteActions = map[string]bool{
	"上传完成": true, "替换": true, "新建目录": true, "封版": true, "解封": true,
	"回收区恢复": true, "旧版封版解除": true, "旧版封版全部解除": true, "旧版封版随删除作废": true,
}

func isSearchWriteAction(action string) bool {
	return searchWriteActions[action] || strings.HasPrefix(action, "删除")
}

// searchDirty queues a storage-relative path for re-indexing: a version
// folder (or anything inside it) rebuilds that version; a project,
// batch or layer path rescans that subtree. Never blocks.
func (s *Server) searchDirty(rel string) {
	rel = strings.ReplaceAll(rel, "\\", "/")
	if i := strings.Index(rel, "!/"); i >= 0 {
		rel = rel[:i]
	}
	var segs []string
	for _, p := range strings.Split(rel, "/") {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return
		}
		segs = append(segs, p)
	}
	if len(segs) == 0 {
		return
	}
	if len(segs) > 4 {
		segs = segs[:4]
	}
	if s.seals != nil {
		s.seals.Invalidate(strings.Join(segs, "/")) // rc5 §17: browse cache of the layer
	}
	idx := s.searchIdx()
	idx.dirtyMu.Lock()
	idx.dirty[strings.Join(segs, "/")] = true
	idx.dirtyMu.Unlock()
	select {
	case idx.kick <- struct{}{}:
	default:
	}
}

// searchBusy is the G5 yield test for background index work.
func (s *Server) searchBusy() bool { return len(s.sem) >= 20 }

// searchLoop builds the index once at startup (yielding to downloads),
// then applies write events within ~100 ms and reconciles every 10
// minutes.
func (s *Server) searchLoop() {
	defer close(s.searchDone)
	idx := s.searchIdx()
	ioprio.Background("search", func() { s.scanSearch("", false, true) })
	idx.ready.Store(true)
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-s.stopCleanup:
			return
		case <-tick.C:
			ioprio.Background("search", s.reconcileSearch)
		case <-idx.kick:
			time.Sleep(100 * time.Millisecond) // let a burst of events settle
			idx.dirtyMu.Lock()
			batch := idx.dirty
			idx.dirty = map[string]bool{}
			idx.dirtyMu.Unlock()
			for rel := range batch {
				s.scanSearch(rel, true, false)
			}
		}
	}
}

// reconcileSearch compares directory modification times against the
// index and rebuilds only versions that changed (catches copies made
// outside the service).
func (s *Server) reconcileSearch() { s.scanSearch("", false, false) }

// scanSearch re-indexes the version folders under prefix ("" = all).
func (s *Server) scanSearch(prefix string, force, background bool) {
	idx := s.searchIdx()
	root := s.store.Root()
	current := map[string]string{} // version rel -> current snapshot ID
	if s.diffs != nil {
		for _, m := range s.diffs.ListSnapshots("") {
			if _, ok := current[m.VersionRel]; !ok { // newest first
				current[m.VersionRel] = m.ID
			}
		}
	}
	seen := map[string]bool{}
	lastPublish := time.Now()
	for _, verRel := range listVersionRels(root, prefix) {
		if background {
			for i := 0; i < 100 && s.searchBusy(); i++ {
				time.Sleep(50 * time.Millisecond)
			}
		}
		seen[verRel] = true
		fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(verRel)))
		if err != nil {
			continue
		}
		segs := strings.Split(verRel, "/")
		layerRel := strings.Join(segs[:3], "/")
		key := searchSlot{
			mtime:  fi.ModTime().UnixNano(),
			snapID: current[verRel],
			sealed: s.seals != nil && s.seals.LayerFrozen(layerRel),
		}
		idx.mapMu.Lock()
		old := idx.byRel[verRel]
		idx.mapMu.Unlock()
		if !force && old != nil && old.mtime == key.mtime && old.snapID == key.snapID && old.sealed == key.sealed {
			continue
		}
		if old != nil && old.mtime != key.mtime && s.seals != nil {
			s.seals.Invalidate(verRel) // rc5 §17: changed by hand in a cached layer
		}
		key.entry = s.buildSearchEntry(root, verRel, fi.ModTime().Unix(), key.snapID, key.sealed)
		idx.mapMu.Lock()
		idx.byRel[verRel] = &key
		idx.mapMu.Unlock()
		if background && time.Since(lastPublish) > time.Second {
			s.publishSearch() // partial results while the startup build runs
			lastPublish = time.Now()
		}
	}
	idx.mapMu.Lock()
	for rel := range idx.byRel {
		if (prefix == "" || rel == prefix || strings.HasPrefix(rel, prefix+"/")) && !seen[rel] {
			delete(idx.byRel, rel)
		}
	}
	if prefix == "" {
		idx.dropUnusedClasses()
	}
	idx.mapMu.Unlock()
	s.publishSearch()
}

// versionPattern is the version-name rule in force.
func (s *Server) versionPattern() string {
	if s.diffs == nil {
		return diffstore.DefaultVersionPattern
	}
	return s.diffs.Config().VersionPattern
}

// applyVersionRule files an entry under the chain its name belongs to.
func applyVersionRule(pattern string, e *SearchIndexEntry) {
	parsed := diffstore.ParseVersionName(pattern, e.VersionName)
	e.ChainKey, e.Build, e.Unrecognized = "", parsed.Build, parsed.Unrecognized
	e.order = diffstore.VersionOrderOf(pattern, e.VersionName)
	if segs := strings.Split(e.VersionRel, "/"); !parsed.Unrecognized && len(segs) >= 3 {
		e.ChainKey = diffstore.MakeChainKey(segs[0], segs[1], segs[2], parsed.Region, parsed.App, parsed.SubVersion)
	}
}

// publishSearch swaps in a fresh sorted slice of the entries, all read
// with the version-name rule in force, so a changed rule needs no walk.
func (s *Server) publishSearch() {
	idx := s.searchIdx()
	// One at a time: a publish that started under the old rule must not
	// land on top of one that used the new rule.
	idx.publishMu.Lock()
	defer idx.publishMu.Unlock()
	pattern := s.versionPattern()
	idx.mapMu.Lock()
	out := make([]SearchIndexEntry, 0, len(idx.byRel))
	for _, sl := range idx.byRel {
		out = append(out, sl.entry)
	}
	idx.mapMu.Unlock()
	for i := range out {
		applyVersionRule(pattern, &out[i])
	}
	sort.Slice(out, func(i, j int) bool { return segLess(out[i].VersionRel, out[j].VersionRel) })
	idx.mu.Lock()
	if !idx.extraLoaded {
		idx.entries = out
		idx.builtAt = time.Now()
	}
	idx.mu.Unlock()
}

// segLess orders paths segment by segment, the order os.ReadDir walks.
func segLess(a, b string) bool {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if as[i] != bs[i] {
			return as[i] < bs[i]
		}
	}
	return len(as) < len(bs)
}

// listVersionRels lists version folders (depth 4) under prefix.
func listVersionRels(root, prefix string) []string {
	var segs []string
	if prefix != "" {
		segs = strings.Split(prefix, "/")
	}
	cur := []string{strings.Join(segs, "/")}
	for depth := len(segs); depth < 4; depth++ {
		var next []string
		for _, rel := range cur {
			ents, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil {
				continue
			}
			for _, e := range ents {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				if rel == "" {
					next = append(next, e.Name())
				} else {
					next = append(next, rel+"/"+e.Name())
				}
			}
		}
		cur = next
	}
	if len(segs) == 4 {
		if fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(prefix))); err != nil || !fi.IsDir() {
			return nil
		}
	}
	return cur
}

// buildSearchEntry reads one version folder: its file list and the
// class names of its current snapshot. publishSearch fills in what the
// version-name rule says about it.
func (s *Server) buildSearchEntry(root, verRel string, modTime int64, snapID string, sealed bool) SearchIndexEntry {
	s.searchWalks.Add(1)
	segs := strings.Split(verRel, "/")
	proj, batch, layer, name := segs[0], segs[1], segs[2], segs[3]
	verAbs := filepath.Join(root, filepath.FromSlash(verRel))
	var files, classes []string
	classSeen := make(map[string]struct{})
	_ = filepath.WalkDir(verAbs, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if p != verAbs && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if relFile, rerr := filepath.Rel(verAbs, p); rerr == nil {
			files = append(files, filepath.ToSlash(relFile))
		}
		return nil
	})
	// Class names from the version's current snapshot (§3: the newest
	// snapshot of a folder only).
	if s.diffs != nil && snapID != "" {
		if snap, serr := s.diffs.LoadSnapshot(snapID); serr == nil && snap != nil {
			for _, fe := range snap.Files {
				if strings.HasSuffix(strings.ToLower(fe.Path), ".class") {
					if _, ok := classSeen[fe.Path]; !ok {
						classSeen[fe.Path] = struct{}{}
						classes = append(classes, fe.Path)
					}
				}
			}
		}
	}
	// Fallback: .class entries from the pkgview index of a sealed version.
	if len(classes) == 0 && sealed && s.pkgIdx != nil {
		for _, f := range files {
			low := strings.ToLower(f)
			if !strings.HasSuffix(low, ".jar") && !strings.HasSuffix(low, ".zip") && !strings.HasSuffix(low, ".war") {
				continue
			}
			fileRel := verRel + "/" + f
			fileAbs := filepath.Join(verAbs, filepath.FromSlash(f))
			if idxObj, ierr := s.pkgIdx.GetForSearch(fileRel, fileAbs); ierr == nil && idxObj != nil {
				for _, pe := range idxObj.Entries {
					if !pe.IsDir && strings.HasSuffix(strings.ToLower(pe.Path), ".class") {
						full := f + "!/" + pe.Path
						if _, ok := classSeen[full]; !ok {
							classSeen[full] = struct{}{}
							classes = append(classes, full)
						}
					}
				}
			}
		}
	}
	cs := s.searchIdx().shareClasses(classes)
	return withLower(SearchIndexEntry{
		VersionName:  name,
		VersionRel:   verRel,
		LayerRel:     proj + "/" + batch + "/" + layer,
		Sealed:       sealed,
		ModTime:      modTime,
		Files:        files,
		Classes:      cs.names,
		classesLower: cs.lower,
	})
}

// LatestChains computes the latest version per recognized chain (excluding
// unrecognized versions). 正式版本 go by the day their batch goes live
// (diffstore.OrderReleases), the others by when they were put here.
func (s *Server) LatestChains() []ChainLatestSummary {
	entries := s.searchEntries()
	best := make(map[string]SearchIndexEntry)
	formal := map[string][]string{}
	byRel := map[string]SearchIndexEntry{}
	at := map[string]int64{}
	for _, e := range entries {
		if e.Unrecognized || e.ChainKey == "" {
			continue
		}
		if s.diffs != nil && strings.HasSuffix(e.LayerRel, "/"+diffstore.LayerFormal) {
			formal[e.ChainKey] = append(formal[e.ChainKey], e.VersionRel)
			byRel[e.VersionRel], at[e.VersionRel] = e, e.ModTime*int64(time.Second)
			continue
		}
		cur, ok := best[e.ChainKey]
		if !ok || compareVersionOrder(e, cur) > 0 {
			best[e.ChainKey] = e
		}
	}
	recent := map[string][]ChainRecent{}
	for ck, rels := range formal {
		rels = s.diffs.RankVersions(rels, at)
		best[ck] = byRel[rels[0]]
		for _, rel := range rels[1:min(len(rels), homeReleases)] {
			recent[ck] = append(recent[ck], ChainRecent{byRel[rel].VersionName, rel, "/p/" + rel})
		}
	}
	out := make([]ChainLatestSummary, 0, len(best))
	for ck, e := range best {
		top := e.Files
		if len(top) > 4 {
			top = top[:4]
		}
		out = append(out, ChainLatestSummary{
			ChainKey:    ck,
			ChainLabel:  chainLabel(ck),
			VersionName: e.VersionName,
			VersionRel:  e.VersionRel,
			LatestURL:   "/latest/" + url.PathEscape(ck),
			Permalink:   "/p/" + e.VersionRel,
			TopFiles:    top,
			ModTime:     e.ModTime,
			Recent:      recent[ck],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ModTime != out[j].ModTime {
			return out[i].ModTime > out[j].ModTime
		}
		return out[i].ChainKey < out[j].ChainKey
	})
	return out
}

// formalOrder lists the version folders of a 正式版本 layer, the newest
// first, for the pages that sort them into new and old.
func (s *Server) formalOrder(layerRel string, names []string, modTime map[string]int64) []string {
	rels := make([]string, len(names))
	at := map[string]int64{}
	for i, n := range names {
		rels[i] = layerRel + "/" + n
		at[rels[i]] = modTime[n]
	}
	out := s.diffs.RankVersions(rels, at)
	for i, rel := range out {
		out[i] = strings.TrimPrefix(rel, layerRel+"/")
	}
	return out
}

// unreadVersions counts the versions the naming rule does not recognise.
func (s *Server) unreadVersions() int {
	n := 0
	for _, e := range s.searchEntries() {
		if e.Unrecognized {
			n++
		}
	}
	return n
}

// chainLabel is the readable form of a chain key. A rule without region
// or sub-version leaves those parts out.
func chainLabel(key string) string {
	parts := strings.Split(key, "|")
	if n := len(parts); n >= 3 && parts[n-3] == diffstore.NoRegion {
		parts = append(parts[:n-3:n-3], parts[n-2:]...)
	}
	return strings.TrimSuffix(strings.Join(parts, " / "), " / ")
}

func compareVersionOrder(a, b SearchIndexEntry) int {
	if a.ModTime != b.ModTime {
		if a.ModTime > b.ModTime {
			return 1
		}
		return -1
	}
	// Put here together (one copy or one upload): the numbers decide.
	if c := diffstore.CompareVersionOrder(a.order, b.order); c != 0 {
		return c
	}
	if a.VersionName > b.VersionName {
		return 1
	}
	if a.VersionName < b.VersionName {
		return -1
	}
	return 0
}

// SearchVersions searches version names, file names and class names. Each
// kind has its own limit, so many matching versions do not push out the
// files and classes. Unrecognized versions ARE searchable (N9-11 ③).
func (s *Server) SearchVersions(q string, limit int) ([]SearchHit, time.Duration) {
	start := time.Now()
	hits, _ := s.searchVersions(q, limit)
	return hits, time.Since(start)
}

// searchVersions also says of which kinds there is more than it returns.
func (s *Server) searchVersions(q string, limit int) (hits []SearchHit, more map[string]bool) {
	more = map[string]bool{}
	q = strings.TrimSpace(strings.ToLower(q))
	if q == "" {
		return nil, more
	}
	if limit <= 0 {
		limit = 50
	}
	const kinds = 3
	count := map[string]int{}
	add := func(e *SearchIndexEntry, kind, match, suffix string) bool {
		if count[kind] >= limit {
			more[kind] = true
			return false
		}
		count[kind]++
		h := SearchHit{
			Kind:         kind,
			Match:        match,
			VersionName:  e.VersionName,
			VersionRel:   e.VersionRel,
			Permalink:    "/p/" + e.VersionRel + suffix,
			Unrecognized: e.Unrecognized,
		}
		if kind == "file" {
			h.DownloadURL = "/dl/" + e.VersionRel + suffix
		}
		if !e.Unrecognized && e.ChainKey != "" {
			h.LatestURL = "/latest/" + url.PathEscape(e.ChainKey)
		}
		hits = append(hits, h)
		return true
	}
	entries := s.searchEntries()
	for i := range entries {
		e := &entries[i]
		if len(more) == kinds {
			break
		}
		if !more["version"] && strings.Contains(e.nameLower, q) {
			add(e, "version", e.VersionName, "")
		}
		if !more["file"] {
			for j, fl := range e.filesLower {
				if strings.Contains(fl, q) && !add(e, "file", e.Files[j], "/"+e.Files[j]) {
					break
				}
			}
		}
		if !more["class"] {
			for j, cl := range e.classesLower {
				if strings.Contains(cl, q) && !add(e, "class", e.Classes[j], "!/"+e.Classes[j]) {
					break
				}
			}
		}
	}
	return hits, more
}

// handleAPISearch handles GET /api/search?q=... (permPublic).
func (s *Server) handleAPISearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	start := time.Now()
	hits, more := s.searchVersions(q, 50)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"query":      q,
		"total":      len(hits),
		"more":       more,
		"elapsed_ms": time.Since(start).Milliseconds(),
		"results":    hits,
		"indexing":   !s.searchIdx().ready.Load(), // rc5 §6.1: startup build still running
	})
}

// handleAPIHomeChains handles GET /api/home/chains (permPublic).
func (s *Server) handleAPIHomeChains(w http.ResponseWriter, r *http.Request) {
	chains := s.LatestChains()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"chains": chains,
	})
}

// handleLatestChain handles GET /latest/{chain...} (permPublic):
// Permanent "最新版" bookmark that automatically resolves to the latest version
// on the requested chain whenever a newer version is published (N9-11 ②).
func (s *Server) handleLatestChain(w http.ResponseWriter, r *http.Request) {
	rawChain := strings.Trim(strings.TrimPrefix(r.URL.Path, "/latest/"), "/")
	chainKey, err := url.PathUnescape(rawChain)
	if err != nil {
		chainKey = rawChain
	}
	if chainKey == "" {
		http.Redirect(w, r, "/browse/", http.StatusFound)
		return
	}
	// rc5 §6.1: re-check only this chain's project, reusing every
	// version whose folder did not change (directory reads only), so a
	// version copied in by hand still resolves at once.
	if proj, _, ok := strings.Cut(chainKey, "|"); ok && proj != "" && !strings.Contains(proj, "/") && proj != ".." {
		s.scanSearch(proj, false, false)
	}
	chains := s.LatestChains()
	for _, ch := range chains {
		if ch.ChainKey == chainKey {
			if file := strings.TrimSpace(r.URL.Query().Get("file")); file != "" {
				http.Redirect(w, r, "/dl/"+ch.VersionRel+"/"+file, http.StatusFound)
				return
			}
			http.Redirect(w, r, "/browse/"+ch.VersionRel+"/", http.StatusFound)
			return
		}
	}
	if _, fi, segs, rerr := s.resolveRel(chainKey); rerr == nil && fi.IsDir() {
		http.Redirect(w, r, escapePath("/browse/", segs)+"/", http.StatusFound)
		return
	}
	writeCodedError(w, http.StatusNotFound, "not_found", "未找到该版本链的最新版本", "")
}

// handlePermalink handles GET /p/{rest...} (permPublic):
// Permanent link for any version (/p/<ver_rel>), file (/p/<ver_rel>/<file>),
// or in-package entry (/p/<ver_rel>!/<inner>).
func (s *Server) handlePermalink(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/p/"), "/")
	if rest == "" {
		http.Redirect(w, r, "/browse/", http.StatusFound)
		return
	}
	if before, after, hasInner := strings.Cut(rest, "!/"); hasInner {
		http.Redirect(w, r, "/pkg/"+before+"?inner="+url.QueryEscape(after), http.StatusFound)
		return
	}
	abs, err := s.store.Resolve(strings.Split(rest, "/"))
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "not_found", "永久链接目标不存在", "")
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "not_found", "永久链接目标不存在", "")
		return
	}
	if fi.IsDir() {
		http.Redirect(w, r, "/browse/"+rest+"/", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/dl/"+rest, http.StatusFound)
}

// BuildDownloadCommands constructs N9-12 PowerShell 5.1 and curl download
// commands using the caller-provided origin (never a hardcoded IP), with
// resume support and post-download SHA-256 verification.
func BuildDownloadCommands(origin, downloadPath, fileName, expectedSHA256 string) (psCmd, curlCmd string) {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if !strings.HasPrefix(downloadPath, "/") {
		downloadPath = "/" + downloadPath
	}
	fullURL := origin + downloadPath
	safeName := strings.ReplaceAll(fileName, `"`, "")
	shaLower := strings.ToLower(strings.TrimSpace(expectedSHA256))

	if shaLower != "" {
		curlCmd = fmt.Sprintf(`curl -C - -fL -o "%s" "%s" && echo "%s  %s" | sha256sum -c -`, safeName, fullURL, shaLower, safeName)
		psCmd = fmt.Sprintf(`$u="%s";$f="%s";$h="%s";$req=[Net.HttpWebRequest]::Create($u);if(Test-Path $f){$req.AddRange((Get-Item $f).Length)};$resp=$req.GetResponse();$s=$resp.GetResponseStream();$fs=[IO.File]::Open($f,[IO.FileMode]::Append);$s.CopyTo($fs);$fs.Close();$resp.Close();if((Get-FileHash $f -Algorithm SHA256).Hash.ToLower() -ne $h){throw "SHA256 mismatch"}`, fullURL, safeName, shaLower)
	} else {
		curlCmd = fmt.Sprintf(`curl -C - -fL -o "%s" "%s"`, safeName, fullURL)
		psCmd = fmt.Sprintf(`$u="%s";$f="%s";$req=[Net.HttpWebRequest]::Create($u);if(Test-Path $f){$req.AddRange((Get-Item $f).Length)};$resp=$req.GetResponse();$s=$resp.GetResponseStream();$fs=[IO.File]::Open($f,[IO.FileMode]::Append);$s.CopyTo($fs);$fs.Close();$resp.Close()`, fullURL, safeName)
	}
	return psCmd, curlCmd
}
