package diffstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"path"
	"slices"
	"strings"
	"time"
)

// How the baselines of a comparison are picked.
const (
	PickSuggested = "suggested" // per part, the last release that shipped it
	PickOutside   = "outside"   // the same, but none of this batch
	PickRelease   = "release"   // one release for everything
)

// CompareRequest is what a person asked for.
type CompareRequest struct {
	NewID  string            `json:"new_id"`
	Pick   string            `json:"pick"`
	BaseID string            `json:"base_id"`         // PickRelease
	Parts  map[string]string `json:"parts,omitempty"` // module key -> snapshot, instead of the above
	By     string            `json:"-"`
}

var errNoRelease = errors.New("请选择要跟哪个版本比")

// CheckCompare refuses what cannot be compared, before anything runs.
func (s *Store) CheckCompare(r CompareRequest) error {
	m, ok := s.MetaByID(r.NewID)
	if !ok || recycled(m) {
		return ErrSnapshotNotFound
	}
	if m.LayerType != LayerFormal {
		return ErrFeatureNoDiff
	}
	if c, ok := s.GetCardSummary(m.VersionRel); ok {
		if err := c.outdated(); err != nil {
			return err
		}
	}
	var ids []string
	switch r.Pick {
	case PickSuggested, PickOutside:
	case PickRelease:
		ids = append(ids, r.BaseID)
	default:
		return errNoRelease
	}
	for _, id := range r.Parts {
		ids = append(ids, id)
	}
	for _, id := range ids {
		if id == "" || id == r.NewID {
			return errNoRelease
		}
		if err := s.CheckManualPair(id, r.NewID); err != nil {
			return err
		}
	}
	return nil
}

// Compare holds newID against one release, part by part.
func (s *Store) Compare(oldID, newID, by string) (*Report, error) {
	return s.CompareRelease(CompareRequest{NewID: newID, Pick: PickRelease, BaseID: oldID, By: by})
}

// loaded is one snapshot sorted into parts, with its SQL per module.
type loaded struct {
	snap  *Snapshot
	parts *partSet
	sql   map[*part][]SQLEntry // Module is "module" or "module/own jar"
	sqlOK bool
}

func (s *Store) loadParts(cfg Config, id string, names *Snapshot) (*loaded, error) {
	snap, err := s.LoadSnapshot(id)
	if err != nil {
		return nil, err
	}
	if names != nil {
		snap = withNamesOf(snap, names)
	}
	if m, ok := s.MetaByID(id); ok {
		snap.Meta = m // the file keeps the metadata as it was when captured
	}
	l := &loaded{snap: snap, parts: splitParts(cfg, snap), sql: map[*part][]SQLEntry{}}
	var entries []SQLEntry
	entries, l.sqlOK = s.sqlEntriesOf(snap)
	l.placeSQL(entries)
	return l, nil
}

// placeSQL gives every statement to the module it is in and names it so
// that it can be found again in another release.
func (l *loaded) placeSQL(entries []SQLEntry) {
	holders := map[string][]string{} // chain of names -> packages
	seen := map[string]bool{}
	for p := range l.parts.xml {
		c, _, _ := cutLast(p, "!/")
		if !seen[c] {
			seen[c] = true
			chain, _, _ := sqlModuleOf(c + "!/")
			holders[chain] = append(holders[chain], c)
		}
	}
	for _, h := range holders {
		slices.Sort(h)
	}
	count := map[string]int{}
	for _, e := range entries {
		_, module, _ := cutLast(e.Module, "/")
		inner := strings.TrimSuffix(e.Location, "#selectKey")
		if h, _, ok := cutLast(inner, "#"); ok {
			inner = h
		}
		inner = strings.TrimPrefix(inner, module+"/")
		var homes []xmlHome
		for _, c := range holders[e.Module] {
			if h, ok := l.parts.xml[c+"!/"+inner]; ok {
				homes = append(homes, h)
			}
		}
		if len(homes) == 0 {
			continue
		}
		// Packages of one name: their statements come in turn.
		k := e.Module + "\x00" + e.Location
		h := homes[count[k]%len(homes)]
		count[k]++
		e.Module = h.p.info.Name
		if h.jar != "" {
			e.Module += "/" + h.jar
		}
		l.sql[h.p] = append(l.sql[h.p], e)
	}
}

// find returns the part of l that is the same part as p.
func (l *loaded) find(p PartInfo) *part {
	q, ok := findPart(l.parts.infos(), p)
	if !ok {
		return nil
	}
	return l.parts.byKey[q.Key]
}

// job is one part to compare and the snapshots it needs.
type job struct {
	p                  *part
	plan               PlanPart
	base, last, before *part // nil: not there, or not left
	baseID             string
	baseSQL            []SQLEntry
	out                ReportPart
}

// CompareRelease compares every part of a release with its baseline and
// keeps the report.
func (s *Store) CompareRelease(req CompareRequest) (*Report, error) {
	if s.isDegraded() {
		return nil, ErrDiffPaused
	}
	if err := s.CheckCompare(req); err != nil {
		return nil, err
	}
	s.workSem <- struct{}{}
	defer func() { <-s.workSem }()

	cfg := s.Config()
	now, err := s.loadParts(cfg, req.NewID, nil)
	if err != nil {
		return nil, fmt.Errorf("加载目标快照失败: %w", err)
	}
	all := s.metas()
	target := now.snap.Meta
	target.Parts = now.parts.infos() // under the settings in force
	plan := makePlan(all, target, s.orderFacts())
	byID := map[string]SnapshotMeta{}
	for _, m := range all {
		byID[m.ID] = m
	}

	rep := &Report{
		ID: newShortID(), Kind: "release", CreatedAt: time.Now().Unix(), Rules: cardRules, By: req.By, RulesHash: cfg.RulesHash(),
		NewSnapshot: target.Slim(), Absent: plan.Absent, Unopened: now.parts.shut,
		SQLUnparsable: now.snap.SQLUnparsable, SQLUnscanned: now.snap.SQLUnscanned,
		SQLLegacy: !now.sqlOK, SQLPartial: len(now.snap.SQLUnscanned) > 0,
	}

	// 1. What each part is compared with, and which snapshots that takes.
	var jobs []*job
	need := map[string][]func(*loaded){}
	for i, p := range now.parts.parts {
		j := &job{p: p, plan: plan.Parts[i]}
		j.out = ReportPart{Key: p.info.Key, Kind: p.info.Kind, Name: p.info.Name, Files: p.info.Files}
		jobs = append(jobs, j)
		if p.info.Kind == PartSQL || p.info.Kind == PartOther {
			j.out.Status = PartListed
			continue
		}
		s.pickBase(req, byID, target, plan, j)
		if j.out.Status == PartCompared {
			need[j.baseID] = append(need[j.baseID], func(l *loaded) {
				if j.base = l.find(p.info); j.base != nil {
					j.baseSQL = l.sql[j.base]
					if was := j.base.info.Name; was != p.info.Name {
						j.baseSQL = slices.Clone(j.baseSQL)
						for i := range j.baseSQL {
							j.baseSQL[i].Module = p.info.Name + strings.TrimPrefix(j.baseSQL[i].Module, was)
						}
					}
				}
				rep.SQLLegacy = rep.SQLLegacy || !l.sqlOK
				rep.SQLPartial = rep.SQLPartial || len(l.snap.SQLUnscanned) > 0
			})
		}
		if last, before := j.plan.Last, j.plan.Before; p.info.Kind == PartModule && last != nil && before != nil && !last.Recycled && !before.Recycled {
			need[last.ID] = append(need[last.ID], func(l *loaded) { j.last = l.find(p.info) })
			need[before.ID] = append(need[before.ID], func(l *loaded) { j.before = l.find(p.info) })
		}
	}
	// 2. One snapshot at a time: they are large.
	ids := make([]string, 0, len(need))
	for id := range need {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		s.maybeYield()
		l, err := s.loadParts(cfg, id, now.snap)
		if err != nil {
			if slices.ContainsFunc(jobs, func(j *job) bool { return j.baseID == id && j.out.Status == PartCompared }) {
				return nil, fmt.Errorf("加载基准快照失败: %w", err)
			}
			continue // only the check for reverted files goes without
		}
		for _, f := range need[id] {
			f(l)
		}
	}

	for _, j := range jobs {
		if j.out.Status == PartCompared && j.base == nil {
			j.out.Status = PartNotInBase
		}
	}

	// 3. Compare.
	c := &comparer{s: s, rep: rep, files: map[string]*FileDiff{}, jars: map[string]*JarDiff{}, recs: map[*FileDiff][2]*FileRecord{}, open: map[string]bool{}}
	var oldSQL, newSQL []SQLEntry
	bases := map[string]map[string]SnapshotMeta{PartModule: {}, PartConfig: {}} // by kind of part
	for _, j := range jobs {
		s.maybeYield()
		if j.base != nil || j.out.Same != nil {
			bases[j.p.info.Kind][j.out.Base.ID] = byID[j.out.Base.ID]
		}
		if j.base != nil {
			noSQL := c.part(j)
			if j.p.info.Kind == PartModule {
				oldSQL = append(oldSQL, noSQL.drop(j.baseSQL)...)
				newSQL = append(newSQL, noSQL.drop(now.sql[j.p])...)
			}
		} else if j.out.Status == PartFirst && j.p.info.Kind == PartConfig {
			f := j.p.files[""]
			c.file(j, "", "added", nil, &f.rec, "")
		}
	}
	c.finish()

	changes, ddl := DiffSQL(oldSQL, newSQL)
	rep.SQLChanges, rep.SQLDDLChanges = FilterDMLSQL(changes, ddl)
	rep.SQLGroups = GroupSQLByProject(rep.SQLChanges)
	var allSQL []SQLEntry
	for _, l := range now.sql {
		allSQL = append(allSQL, l...)
	}
	rep.SQLModules = sqlModules(allSQL)
	for _, j := range jobs {
		for _, ch := range rep.SQLChanges {
			if slices.ContainsFunc(ch.Modules, func(m string) bool {
				return m == j.p.info.Name || strings.HasPrefix(m, j.p.info.Name+"/")
			}) && j.out.Kind == PartModule {
				j.out.SQL++
			}
		}
		rep.Parts = append(rep.Parts, j.out)
	}
	rep.Reverted = c.reverted(jobs)
	rep.JarSplits = jarSplits(all, target, plan, cfg.partsRules())
	rep.Scripts = checkScripts(all, target, s.orderFacts())

	used := bases[PartModule]
	if len(used) == 0 {
		used = bases[PartConfig]
	}
	switch {
	case req.Pick == PickRelease && len(req.Parts) == 0:
		rep.OldSnapshot = byID[req.BaseID].Slim()
	case len(used) == 1:
		for _, m := range used {
			rep.OldSnapshot = m.Slim()
		}
	case len(used) > 1:
		rep.OldSnapshot = SnapshotMeta{VersionName: "按模块各自的上一版"}
	default:
		rep.OldSnapshot = SnapshotMeta{VersionName: "没有更早的版本"}
	}
	rep.Label = "比 " + rep.OldSnapshot.VersionName
	if rep.OldSnapshot.ID == "" {
		rep.Label = rep.OldSnapshot.VersionName
		if len(used) > 1 {
			rep.Label = "按模块比上一版"
		}
	}
	rep.SummaryText = rep.summary(true)
	if err := s.saveReport(rep); err != nil {
		return nil, err
	}
	return rep, nil
}

// pickBase settles what a part is compared with.
func (s *Store) pickBase(req CompareRequest, byID map[string]SnapshotMeta, target SnapshotMeta, plan *Plan, j *job) {
	p, id, chosen := j.p.info, "", false
	switch req.Pick {
	case PickSuggested:
		if j.plan.Last != nil {
			id = j.plan.Last.ID
		}
	case PickOutside:
		if j.plan.Outside != nil {
			id = j.plan.Outside.ID
		}
	case PickRelease:
		id, chosen = req.BaseID, true
	}
	if own := req.Parts[p.Key]; own != "" {
		id, chosen = own, true
	}
	if id == "" {
		j.out.Status = PartFirst
		if j.plan.Unknown {
			j.out.Status = PartUnknown
		} else if j.plan.Last != nil {
			j.out.Note = "本批次之前没有出过"
		}
		return
	}
	m := byID[id]
	b := baseOf(m, target)
	j.out.Base = b
	q, has := findPart(m.Parts, p)
	switch {
	case b.Recycled && m.PartsRules == "":
		j.out.Status = PartUnknown
	case chosen && !has && m.PartsRules != "":
		j.out.Status = PartNotInBase
	case b.Recycled:
		j.out.Status = PartRecycled
		if m.PartsRules == s.Config().partsRules() && comparableTokens(q.Digest, p.Digest) {
			same := q.Digest == p.Digest
			j.out.Same = &same
		}
	default:
		j.out.Status, j.baseID = PartCompared, id
	}
	if lost := plan.lostAfter(id); len(lost) > 0 && j.out.Status != PartNotInBase {
		j.out.addNote("中间的 " + strings.Join(lost, "、") + " 记录已清理，可能也出过")
	}
	if chosen && p.Kind == PartModule && has {
		for _, in := range j.plan.In { // the newest first
			if in == id {
				break
			}
			if m := byID[in]; !slices.ContainsFunc(j.out.Between, func(v string) bool { return v == m.VersionName }) && isEarlier(j.plan, in) {
				j.out.Between = append(j.out.Between, m.VersionName)
			}
		}
	}
}

// isEarlier: the release id comes before the one being compared. In lists
// the later ones first, down to the suggested one.
func isEarlier(p PlanPart, id string) bool {
	if p.Last == nil {
		return false
	}
	return slices.Index(p.In, id) >= slices.Index(p.In, p.Last.ID)
}

type comparer struct {
	s     *Store
	rep   *Report
	files map[string]*FileDiff
	order []*FileDiff
	jars  map[string]*JarDiff
	jarOr []*JarDiff
	recs  map[*FileDiff][2]*FileRecord
	open  map[string]bool // noted by unsure
}

// verdict is what two records tell about the content of a file.
type verdict int

const (
	differs verdict = iota
	same
	unsure // the same size, and nothing else to go by
)

// compareRecords tells whether two records have the same content. An entry taken
// from the archive's directory only has its size and CRC.
func (s *Store) compareRecords(a, b FileRecord) verdict {
	is := func(ok bool) verdict {
		if ok {
			return same
		}
		return differs
	}
	if a.CDOnly == b.CDOnly {
		return is(a.SHA256 == b.SHA256 && a.Size == b.Size)
	}
	if a.Size != b.Size {
		return differs
	}
	if a.CDOnly {
		a, b = b, a
	}
	if a.CRC32 != 0 || a.Size == 0 {
		return is(a.CRC32 == b.CRC32)
	}
	if a.HasBlob {
		if raw, err := s.ReadBlob(a.SHA256); err == nil {
			return is(crc32.ChecksumIEEE(raw) == b.CRC32)
		}
	}
	return unsure
}

// level makes the same part of several releases comparable: a package that
// one of them could not open is compared as a whole. It returns the
// packages this happened to.
func level(parts ...*part) (out []map[string]partFile, whole []string) {
	for _, p := range parts {
		out = append(out, p.files)
	}
	seen := map[string]bool{}
	for _, x := range parts {
		for rel, f := range x.files {
			if !f.shut || seen[rel] {
				continue
			}
			seen[rel] = true
			for i, y := range parts {
				pkg, ok := y.pkgs[rel]
				if _, shut := y.files[rel]; !ok || shut {
					continue
				}
				if !slices.Contains(whole, rel) {
					whole = append(whole, rel)
				}
				next := map[string]partFile{}
				for r, v := range out[i] {
					if rel != "" && !strings.HasPrefix(r, rel+"!/") {
						next[r] = v
					}
				}
				next[rel] = partFile{rec: pkg, jar: f.jar, shut: true}
				out[i] = next
			}
		}
	}
	return out, whole
}

// withoutSQL names the modules, as SQLEntry.Module has them, whose
// statements one of the two releases does not have on record.
type withoutSQL struct {
	module string
	all    bool
	jars   map[string]bool
}

func (w withoutSQL) drop(list []SQLEntry) []SQLEntry {
	if !w.all && len(w.jars) == 0 {
		return list
	}
	return slices.DeleteFunc(slices.Clone(list), func(e SQLEntry) bool {
		return w.all || w.jars[strings.TrimPrefix(e.Module, w.module+"/")]
	})
}

func (c *comparer) part(j *job) withoutSQL {
	j.out.Status = PartCompared
	sides, whole := level(j.base, j.p)
	of, nf := sides[0], sides[1]
	noSQL := withoutSQL{module: j.p.info.Name, jars: map[string]bool{}}
	var sqlOpen []string // whose statements may have changed unseen
	if len(whole) > 0 {
		j.out.addNote("有的包没展开，只能比整包")
	}
	for _, rel := range whole {
		if rel == "" {
			noSQL.all = true
		} else if jar := nf[rel].jar; jar != "" {
			noSQL.jars[jar] = true
		}
	}
	isXML := func(rel string, f partFile) bool {
		return f.rec.CDOnly && f.jar != "" && !f.build && strings.HasSuffix(strings.ToLower(rel), ".xml")
	}
	var ojars, njars []FileRecord
	full := map[string]string{}
	jarRec := func(rel string, f partFile, list *[]FileRecord) {
		r := f.rec
		r.Path, r.IsThirdPartyJar = "m.jar!/"+rel, true
		full[r.Path] = f.rec.Path
		*list = append(*list, r)
	}
	rels := make([]string, 0, len(nf))
	for rel := range nf {
		rels = append(rels, rel)
	}
	for rel := range of {
		if _, both := nf[rel]; !both {
			rels = append(rels, rel)
		}
	}
	slices.Sort(rels)
	for _, rel := range rels {
		o, was := of[rel]
		n, is := nf[rel]
		if was && o.third {
			jarRec(rel, o, &ojars)
		}
		if is && n.third {
			jarRec(rel, n, &njars)
		}
		if o.third || n.third {
			continue
		}
		listed := isXML(rel, o) || isXML(rel, n)
		if listed { // from the directory only: no statements were read
			noSQL.jars[cmp.Or(n.jar, o.jar)] = true
		}
		v := differs
		if was && is {
			v = c.s.compareRecords(o.rec, n.rec)
		}
		if v == same {
			continue
		}
		if jar := cmp.Or(n.jar, o.jar); (listed || n.shut && jar != "" && slices.Contains(whole, rel)) && !slices.Contains(sqlOpen, jar) {
			sqlOpen = append(sqlOpen, jar)
		}
		if o.build || n.build {
			j.out.BuildInfo++
			continue
		}
		if v == unsure {
			c.unsure(j, rel, n.rec.Path, n.jar)
			continue
		}
		jar := n.jar
		if !is {
			jar = o.jar
		}
		switch {
		case !was:
			j.out.Added++
			c.file(j, rel, "added", nil, &n.rec, jar)
		case !is:
			j.out.Deleted++
			c.file(j, rel, "deleted", &o.rec, nil, jar)
		default:
			j.out.Modified++
			c.file(j, rel, "modified", &o.rec, &n.rec, jar)
		}
		if n.shut {
			c.rep.Unopened = append(c.rep.Unopened, n.rec.Path)
		}
	}
	if noSQL.all && len(j.baseSQL)+j.out.Modified > 0 {
		j.out.SQLNote, c.rep.SQLPartial = "有一个版本没展开，SQL 没比", true
	} else if len(sqlOpen) > 0 {
		j.out.SQLNote, c.rep.SQLPartial = "有一个版本的记录里没有 "+strings.Join(sqlOpen, "、")+" 的 SQL，这部分没比", true
	}
	for _, d := range DiffThirdPartyJars(ojars, njars) {
		if d.ChangeType == "modified" && !comparableTokens(d.OldSHA256, d.NewSHA256) && d.OldSize == d.NewSize {
			c.unsure(j, d.Path, full[d.Path], "")
			continue
		}
		j.out.Jars++
		k := strings.Join([]string{d.ChangeType, strings.ToLower(d.Artifact), d.OldVersion, d.NewVersion, d.OldSHA256, d.NewSHA256}, "\x00")
		if have := c.jars[k]; have != nil {
			have.Modules = append(have.Modules, j.p.info.Name)
			continue
		}
		d.Path, d.OldPath, d.Project, d.Modules = full[d.Path], full[d.OldPath], j.p.info.Name, []string{j.p.info.Name}
		c.jars[k] = &d
		c.jarOr = append(c.jarOr, &d)
	}
	return noSQL
}

// unsure notes a file of which nobody can tell whether it changed.
func (c *comparer) unsure(j *job, rel, full, jar string) {
	j.out.Unsure++
	k := full
	if jar != "" { // the same jar in several modules
		k = jarRel(jar, rel)
	}
	if !c.open[k] {
		c.open[k] = true
		c.rep.Unsure = append(c.rep.Unsure, full)
	}
}

// file notes one change; the same change in one of our own jars is listed
// once, with all modules that carry it.
func (c *comparer) file(j *job, rel, what string, o, n *FileRecord, jar string) {
	fd := &FileDiff{ChangeType: what, Rel: rel, Jar: jar, Kind: j.p.info.Kind}
	if j.p.info.Kind == PartConfig {
		fd.Rel = j.p.info.Name
	} else {
		fd.Modules = []string{j.p.info.Name}
	}
	if o != nil {
		fd.Path, fd.OldSize, fd.OldSHA256, fd.IsContainer = o.Path, o.Size, o.SHA256, o.IsContainer
	}
	if n != nil {
		fd.Path, fd.NewSize, fd.NewSHA256, fd.IsContainer = n.Path, n.Size, n.SHA256, n.IsContainer
	}
	if jar != "" {
		k := strings.Join([]string{what, jarRel(jar, rel), fd.OldSHA256, fd.NewSHA256}, "\x00")
		if have := c.files[k]; have != nil {
			have.Modules = append(have.Modules, j.p.info.Name)
			return
		}
		c.files[k] = fd
	}
	c.order = append(c.order, fd)
	c.recs[fd] = [2]*FileRecord{o, n}
}

// jarRel is a file's place in one of our own jars, wherever the jar lies.
func jarRel(jar, rel string) string {
	if _, inner, ok := strings.Cut(rel, "!/"); ok {
		return strings.ToLower(jar) + "!/" + inner
	}
	return strings.ToLower(jar)
}

// finish works out the line differences and fills the report's lists.
func (c *comparer) finish() {
	var classes []*FileDiff
	for _, fd := range c.order {
		c.s.maybeYield()
		o, n := c.recs[fd][0], c.recs[fd][1]
		either := func(f func(*FileRecord) bool) bool { return o != nil && f(o) || n != nil && f(n) }
		if either(func(r *FileRecord) bool { return r.IsOwnClass }) {
			classes = append(classes, fd)
			continue
		}
		if !either(func(r *FileRecord) bool { return r.IsText }) {
			continue
		}
		text := func(r *FileRecord) (string, bool) {
			if r == nil {
				return "", true
			}
			if !r.HasBlob {
				return "", false
			}
			raw, err := c.s.ReadBlob(r.SHA256)
			return decodeTextForDiff(raw), err == nil
		}
		a, ok1 := text(o)
		b, ok2 := text(n)
		if ok1 && ok2 {
			fd.LineDiff, fd.LineDiffNote = computeLineDiff(a, b)
		}
	}
	c.classLines(classes)
	for _, fd := range c.order {
		slices.Sort(fd.Modules)
		switch fd.ChangeType {
		case "added":
			c.rep.Added = append(c.rep.Added, *fd)
		case "deleted":
			c.rep.Deleted = append(c.rep.Deleted, *fd)
		default:
			c.rep.Modified = append(c.rep.Modified, *fd)
		}
	}
	for _, l := range [][]FileDiff{c.rep.Added, c.rep.Deleted, c.rep.Modified} {
		slices.SortStableFunc(l, func(a, b FileDiff) int { return strings.Compare(a.Path, b.Path) })
	}
	for _, d := range c.jarOr {
		c.rep.ThirdPartyJars = append(c.rep.ThirdPartyJars, *d)
	}
	slices.SortStableFunc(c.rep.ThirdPartyJars, func(a, b JarDiff) int { return cmp.Compare(a.Artifact, b.Artifact) })
	slices.Sort(c.rep.Unopened)
	c.rep.Unopened = slices.Compact(c.rep.Unopened)
}

// decompile returns the source of every class it can, within one budget.
func (c *comparer) decompile(recs []*FileRecord) (src map[string]DecompileResult, note map[*FileRecord]string) {
	note = map[*FileRecord]string{}
	var items []DecompileItem
	for _, r := range recs {
		if !r.HasBlob {
			note[r] = "class 未留存字节内容，已退回按摘要比对"
			continue
		}
		raw, err := c.s.ReadBlob(r.SHA256)
		if err != nil {
			note[r] = "读取 class 内容失败，已退回按摘要比对"
			continue
		}
		items = append(items, DecompileItem{SHA: r.SHA256, ClassPath: r.Path, Raw: raw})
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.s.decompiler.ReportTimeout())
	defer cancel()
	return c.s.decompiler.DecompileBatch(ctx, items), note
}

func (c *comparer) classLines(list []*FileDiff) {
	if c.s.decompiler == nil || len(list) == 0 {
		return
	}
	var recs []*FileRecord
	for _, fd := range list {
		for _, r := range c.recs[fd] {
			if r != nil {
				recs = append(recs, r)
			}
		}
	}
	src, note := c.decompile(recs)
	for _, fd := range list {
		text := [2]string{}
		why, late := "", false
		for i, r := range c.recs[fd] {
			if r == nil || why != "" {
				continue
			}
			if n, bad := note[r]; bad {
				why = []string{"旧版 ", "新版 "}[i] + n
			} else if d := src[r.SHA256]; d.Err != "" {
				why, late = d.Err, d.BudgetExceeded
			} else {
				text[i] = d.Src
			}
		}
		if why != "" {
			fd.LineDiffNote = why
			if late {
				c.rep.DecompileTimedOut++
			}
			continue
		}
		fd.LineDiff, fd.LineDiffNote = computeLineDiff(text[0], text[1])
		fd.Decompiled = true
		if text[0] == text[1] && fd.LineDiffNote == "" {
			fd.LineDiffNote = "反编译后的代码一样，只是编译结果不同"
		}
	}
}

// maxRevertClasses bounds how many classes are decompiled only to look
// for reverted fixes.
const maxRevertClasses = 200

// reverted finds what is as it was before the last release that shipped
// the module. It does not depend on the baseline a person picked.
func (c *comparer) reverted(jobs []*job) []Reverted {
	found := map[string]*Reverted{}
	var order []*Reverted
	note := func(j *job, rel, jar, what string) {
		where := j.p.info.Name + "\x00" + rel
		if jar != "" {
			where = jarRel(jar, rel)
		}
		k := strings.Join([]string{where, what, j.plan.Last.ID, j.plan.Before.ID}, "\x00")
		if r := found[k]; r != nil {
			r.Modules = append(r.Modules, j.p.info.Name)
			return
		}
		r := &Reverted{Modules: []string{j.p.info.Name}, Rel: rel, Jar: jar, What: what,
			Last: j.plan.Last.VersionName, Before: j.plan.Before.VersionName}
		found[k] = r
		order = append(order, r)
	}
	type maybe struct {
		j        *job
		rel, jar string
		n, l, b  FileRecord
	}
	var classes []maybe
	for _, j := range jobs {
		if j.last == nil || j.before == nil {
			c.revertedWhole(j, note)
			continue
		}
		view := func(files map[string]partFile) map[string]partFile { // third-party jars by name, whatever their version
			out := map[string]partFile{}
			twice := map[string]bool{}
			for rel, f := range files {
				if f.build {
					continue
				}
				if f.third {
					name, _ := ParseJarNameVersion(rel)
					f.jar = name
					rel = path.Join(path.Dir(rel), name+".jar")
					if _, dup := out[rel]; dup {
						twice[rel] = true
					}
				}
				out[rel] = f
			}
			for rel := range twice {
				delete(out, rel)
			}
			return out
		}
		sides, _ := level(j.p, j.last, j.before)
		n, l, b := view(sides[0]), view(sides[1]), view(sides[2])
		rels := map[string]bool{}
		for _, m := range []map[string]partFile{n, l, b} {
			for rel := range m {
				rels[rel] = true
			}
		}
		for rel := range rels {
			fn, hn := n[rel]
			fl, hl := l[rel]
			fb, hb := b[rel]
			jar := cmp.Or(fn.jar, fl.jar, fb.jar)
			eq := func(x, y partFile, hx, hy bool) verdict {
				if hx && hy {
					return c.s.compareRecords(x.rec, y.rec)
				}
				if hx == hy {
					return same
				}
				return differs
			}
			if eq(fn, fl, hn, hl) != differs || eq(fl, fb, hl, hb) != differs {
				continue
			}
			if v := eq(fn, fb, hn, hb); v != same {
				if v == differs && hn && hl && hb && fn.rec.IsOwnClass && fn.rec.HasBlob && fl.rec.HasBlob && fb.rec.HasBlob {
					classes = append(classes, maybe{j, rel, jar, fn.rec, fl.rec, fb.rec})
				}
				continue
			}
			what := "content"
			if !hn {
				what = "gone"
			} else if !hl {
				what = "back"
			}
			note(j, rel, jar, what)
		}
	}
	// The same code compiled anew has other bytes.
	if c.s.decompiler != nil && len(classes) > 0 && len(classes) <= maxRevertClasses {
		var recs []*FileRecord
		for i := range classes {
			recs = append(recs, &classes[i].n, &classes[i].l, &classes[i].b)
		}
		src, _ := c.decompile(recs)
		for _, m := range classes {
			n, l, b := src[m.n.SHA256], src[m.l.SHA256], src[m.b.SHA256]
			if n.Err+l.Err+b.Err == "" && n.Src != "" && n.Src == b.Src && n.Src != l.Src {
				note(m.j, m.rel, m.jar, "content")
			}
		}
	}
	out := make([]Reverted, 0, len(order))
	for _, r := range order {
		slices.Sort(r.Modules)
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b Reverted) int {
		return cmp.Or(strings.Compare(a.Modules[0], b.Modules[0]), strings.Compare(a.Rel, b.Rel))
	})
	return out
}

// revertedWhole is what the digests alone can tell when a snapshot needed
// for the check was recycled.
func (c *comparer) revertedWhole(j *job, note func(j *job, rel, jar, what string)) {
	last, before := j.plan.Last, j.plan.Before
	if j.p.info.Kind != PartModule || last == nil || before == nil {
		return
	}
	digest := func(b *Base) string {
		m, ok := c.s.MetaByID(b.ID)
		if !ok || m.PartsRules != c.s.Config().partsRules() {
			return ""
		}
		q, _ := findPart(m.Parts, j.p.info)
		return q.Digest
	}
	if l, b := digest(last), digest(before); l != "" && b == j.p.info.Digest && l != b {
		note(j, "", "", "content")
	}
}

// jarSplits looks for our own jars that are not the same in all modules.
func jarSplits(all []SnapshotMeta, target SnapshotMeta, plan *Plan, rules string) []JarSplit {
	byID := map[string]SnapshotMeta{}
	for _, m := range all {
		byID[m.ID] = m
	}
	shipped := map[string]map[string][]string{} // jar -> content -> modules
	updated := map[string]bool{}
	for i, p := range target.Parts {
		for jar, d := range p.Own {
			if shipped[jar] == nil {
				shipped[jar] = map[string][]string{}
			}
			shipped[jar][d] = append(shipped[jar][d], p.Name)
			if last := plan.Parts[i].Last; last != nil && byID[last.ID].PartsRules == rules {
				if q, ok := findPart(byID[last.ID].Parts, p); ok && q.Own[jar] != "" && q.Own[jar] != d && comparableTokens(q.Own[jar], d) {
					updated[jar] = true
				}
			}
		}
	}
	var out []JarSplit
	for jar, by := range shipped {
		s := JarSplit{Jar: jar}
		full := 0
		for d := range by {
			if !strings.HasPrefix(d, "crc32:") {
				full++
			}
		}
		if len(by) > 1 && (full == len(by) || full == 0) {
			for _, mods := range by {
				slices.Sort(mods)
				s.Groups = append(s.Groups, mods)
			}
			slices.SortFunc(s.Groups, func(a, b []string) int {
				return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a[0], b[0]))
			})
		}
		if updated[jar] {
			for _, a := range plan.Absent {
				m := byID[a.Last.ID]
				if m.PartsRules != rules {
					continue
				}
				for _, q := range m.Parts {
					if q.Kind != PartModule || q.Name != a.Name || q.Own[jar] == "" {
						continue
					}
					if _, current := by[q.Own[jar]]; !current {
						s.Behind = append(s.Behind, a.Name+"（"+a.Last.VersionName+"）")
					}
				}
			}
		}
		if len(s.Groups) > 0 || len(s.Behind) > 0 {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b JarSplit) int { return strings.Compare(a.Jar, b.Jar) })
	return out
}

// checkScripts holds the database scripts against those of the earlier
// releases: run twice, or changed under the same name.
func checkScripts(all []SnapshotMeta, target SnapshotMeta, facts orderFacts) []ScriptCheck {
	scripts := func(m SnapshotMeta) map[string]string {
		for _, p := range m.Parts {
			if p.Kind == PartSQL {
				return p.Scripts
			}
		}
		return nil
	}
	mine := scripts(target)
	line := releaseLine(all, target, facts)
	at := slices.IndexFunc(line, func(m SnapshotMeta) bool { return m.VersionRel == target.VersionRel })
	var out []ScriptCheck
	for name, d := range mine {
		c := ScriptCheck{Name: name, Status: "new"}
		var repeated, changed, reissued []string
		for i := at - 1; i >= 0; i-- {
			m := line[i]
			for other, od := range scripts(m) {
				switch {
				case od == d && m.Batch == target.Batch:
					reissued = append(reissued, m.VersionName)
				case od == d:
					repeated = append(repeated, m.VersionName)
				case path.Base(other) == path.Base(name) && comparableTokens(od, d):
					changed = append(changed, m.VersionName)
				}
			}
		}
		switch {
		case len(repeated) > 0:
			c.Status, c.Versions = "repeated", slices.Compact(repeated)
		case len(reissued) > 0:
			c.Status, c.Versions = "reissued", slices.Compact(reissued)
		case len(changed) > 0:
			c.Status, c.Versions = "changed", slices.Compact(changed)
		}
		out = append(out, c)
	}
	// Issued again: what the batch's previous issue had and this has not.
	if i := at - 1; len(mine) > 0 && i >= 0 && line[i].Batch == target.Batch {
		have := map[string]bool{}
		for name, d := range mine {
			have[d], have[path.Base(name)] = true, true
		}
		for name, d := range scripts(line[i]) {
			if !have[d] && !have[path.Base(name)] {
				out = append(out, ScriptCheck{Name: name, Status: "missing", Versions: []string{line[i].VersionName}})
			}
		}
	}
	rank := map[string]int{"repeated": 0, "changed": 1, "missing": 2, "reissued": 3, "new": 4}
	slices.SortFunc(out, func(a, b ScriptCheck) int {
		return cmp.Or(cmp.Compare(rank[a.Status], rank[b.Status]), strings.Compare(a.Name, b.Name))
	})
	return out
}

// warnings counts what a person should look at besides the changes.
func (r *Report) warnings(withSQL bool) int {
	n := 0
	for _, s := range r.JarSplits {
		if len(s.Groups) > 0 {
			n++
		}
	}
	for _, j := range r.ThirdPartyJars {
		if j.ChangeType == "modified" {
			n++
		}
	}
	if withSQL {
		for _, c := range r.Scripts {
			if c.Status == "repeated" || c.Status == "changed" || c.Status == "missing" {
				n++
			}
		}
	}
	return n
}

// tally counts what was and was not compared.
func (r *Report) tally() Tally {
	t := Tally{Jars: len(r.ThirdPartyJars), Unsure: len(r.Unsure)}
	for _, j := range r.ThirdPartyJars {
		if j.ChangeType == "added" {
			t.NewJars++
		}
	}
	for _, v := range r.Reverted {
		if isScript(v.Rel) {
			t.SQLReverted++
		}
	}
	for _, p := range r.Parts {
		switch p.Status {
		case PartCompared:
			t.Compared++
		case PartFirst:
			if p.Kind == PartModule { // a configuration file is among the added ones
				t.First++
			}
		case PartNotInBase:
			t.NotInBase++
		case PartUnknown:
			t.NoRecord++
		case PartRecycled:
			switch {
			case p.Same == nil:
				t.NoRecord++
			case *p.Same:
				t.Compared++
			default:
				t.Differ++
			}
		}
	}
	return t
}

func isScript(rel string) bool { return strings.HasSuffix(strings.ToLower(rel), ".sql") }

// summary is the one-line conclusion.
func (r *Report) summary(withSQL bool) string {
	t := resultLine(r.Label, len(r.Added), len(r.Modified), len(r.Deleted), len(r.SQLChanges), len(r.Reverted), r.warnings(withSQL), r.tally(), withSQL)
	if withSQL && (r.SQLPartial || r.SQLLegacy) {
		t += "（SQL 部分未扫描）"
	}
	if r.DecompileTimedOut > 0 {
		t += fmt.Sprintf("（%d 个类反编译超时，已退回摘要比对）", r.DecompileTimedOut)
	}
	return t
}

// resultLine says "无变化" only when everything was compared and is the
// same.
func resultLine(label string, added, modified, deleted, sql, reverted, warnings int, t Tally, withSQL bool) string {
	var more []string
	add := func(n int, format string) {
		if n > 0 {
			more = append(more, fmt.Sprintf(format, n))
		}
	}
	add(t.Jars, "第三方 JAR 变化 %d 个")
	if t.NewJars > 0 {
		more[0] += fmt.Sprintf("（新引入 %d 个）", t.NewJars)
	}
	add(t.Differ, "%d 项内容不同，明细已清理")
	add(t.NotInBase, "%d 项所选版本没出，没比")
	add(t.NoRecord, "%d 项旧记录已清理，没法比")
	add(t.First, "%d 个模块首次出现")
	add(t.Unsure, "%d 个文件无法确认变没变")
	line := CardLine(label, added, modified, deleted, sql, withSQL)
	if added+modified+deleted == 0 && (sql == 0 || !withSQL) {
		switch {
		case t.Compared == 0 && len(more) == 0:
			line = label + "：没有可比的内容"
		case t.Compared == 0:
			line, more = label+"："+more[0], more[1:]
		case len(more) > 0:
			line = label + "：没有发现文件变化"
		}
	}
	if reverted > 0 { // what matters most
		more = slices.Insert(more, 0, fmt.Sprintf("%d 处可能退回", reverted))
	}
	add(warnings, "%d 处要留意")
	return strings.Join(append([]string{line}, more...), "；")
}

// WithoutSQL is the report for someone who may not see the SQL list.
func (r *Report) WithoutSQL() *Report {
	cp := *r
	cp.SQLChanges, cp.SQLGroups, cp.SQLDDLChanges, cp.SQLModules = nil, nil, nil, nil
	cp.SQLUnparsable, cp.SQLUnscanned, cp.Scripts = nil, nil, nil
	cp.SQLPartial, cp.SQLLegacy = false, false
	cp.Parts = nil
	for _, p := range r.Parts {
		if p.Kind == PartSQL {
			continue
		}
		p.SQL, p.SQLNote = 0, ""
		cp.Parts = append(cp.Parts, p)
	}
	cp.Reverted = slices.DeleteFunc(slices.Clone(r.Reverted), func(v Reverted) bool { return isScript(v.Rel) })
	cp.SummaryText = cp.summary(false)
	return &cp
}
