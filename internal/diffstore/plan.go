package diffstore

// 0.9.4: nothing is compared on its own any more. A person picks what a
// 正式版本 is compared with; the plan says, for every part of it, which
// release shipped that part last, and why it is suggested.

import (
	"cmp"
	"path"
	"slices"
	"strings"
)

// Base is a release a part can be compared with.
type Base struct {
	ID          string `json:"id"`
	VersionName string `json:"version_name"`
	VersionRel  string `json:"version_rel"`
	Batch       string `json:"batch"`
	Recycled    bool   `json:"recycled,omitempty"`   // only its list of parts is left
	SameBatch   bool   `json:"same_batch,omitempty"` // an earlier issue of the same batch
	Unsure      bool   `json:"unsure,omitempty"`     // the names do not say which goes live first
}

// PlanPart is one part of the release with its suggested baseline.
type PlanPart struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Last shipped this part most recently before the release, Before is
	// the one before that, Outside the last one of another batch.
	Last    *Base `json:"last,omitempty"`
	Before  *Base `json:"before,omitempty"`
	Outside *Base `json:"outside,omitempty"`
	// Unknown: no release that is still on record had the part, but there
	// are older ones whose record is gone.
	Unknown bool `json:"unknown,omitempty"`
	// Lost names the releases after Last of which no record is left: they
	// may have shipped the part too.
	Lost []string `json:"lost,omitempty"`
	// In lists the releases that shipped the part, by ID.
	In []string `json:"in,omitempty"`
}

// Absent is a module that earlier releases shipped and this one does not.
type Absent struct {
	Name string `json:"name"`
	Last Base   `json:"last"`
}

// PlanRelease is one release a person may pick, the newest first.
type PlanRelease struct {
	Base
	Later       bool `json:"later,omitempty"`         // goes live after the release in question
	FolderGone  bool `json:"folder_gone,omitempty"`   // deleted here, the snapshot is kept
	Modules     int  `json:"modules"`                 // how many modules it shipped
	HasModules  int  `json:"has_modules"`             // how many of this release's modules it has
	NoPartsLeft bool `json:"no_parts_left,omitempty"` // recycled before 0.9.4: nothing is known
}

// Plan is what the comparison page offers for one release.
type Plan struct {
	Target   SnapshotMeta  `json:"target"`
	Releases []PlanRelease `json:"releases"`
	Parts    []PlanPart    `json:"parts"`
	Absent   []Absent      `json:"absent,omitempty"`

	line []SnapshotMeta // the earlier releases, the oldest first
}

// lostAfter names the releases between id and the target that may have
// shipped anything: they were recycled before 0.9.4 kept their parts.
func (p *Plan) lostAfter(id string) []string {
	var out []string
	for i := slices.IndexFunc(p.line, func(m SnapshotMeta) bool { return m.ID == id }) + 1; i > 0 && i < len(p.line); i++ {
		if m := p.line[i]; m.PartsRules == "" && recycled(m) {
			out = append(out, m.VersionName)
		}
	}
	return out
}

// SetPushTimes tells the store when each version was first pushed to
// JFrog (Unix nanoseconds by version path).
func (s *Store) SetPushTimes(fn func() map[string]int64) {
	s.mu.Lock()
	s.pushTimes = fn
	s.mu.Unlock()
}

// orderFacts is what the order goes by besides the snapshots.
type orderFacts struct {
	pushed  map[string]int64 // first push to JFrog, by version
	pattern string           // how the names are read
}

// orderFacts must not be called under s.mu: it asks another part of the
// program.
func (s *Store) orderFacts() orderFacts {
	s.mu.RLock()
	fn, pattern := s.pushTimes, s.cfg.VersionPattern
	s.mu.RUnlock()
	f := orderFacts{pattern: pattern}
	if fn != nil {
		f.pushed = fn()
	}
	return f
}

// releaseOf is what the order needs to know of a snapshot.
func releaseOf(m SnapshotMeta, facts orderFacts) Release {
	sealed := m.FirstSealedAt
	if sealed == 0 {
		sealed = effectiveSealedAt(m)
	}
	return Release{Rel: m.VersionRel, Batch: m.Batch, Pushed: facts.pushed[m.VersionRel], Sealed: sealed, Name: VersionOrderOf(facts.pattern, m.VersionName), Seq: m.Seq}
}

// releaseLine returns the releases of of's sub-version, itself included,
// the oldest first.
func releaseLine(all []SnapshotMeta, of SnapshotMeta, facts orderFacts) []SnapshotMeta {
	by := map[string]SnapshotMeta{}
	var list []Release
	add := func(m SnapshotMeta) {
		if _, dup := by[m.VersionRel]; !dup {
			by[m.VersionRel] = m
			list = append(list, releaseOf(m, facts))
		}
	}
	add(of)
	for _, m := range all {
		if m.LayerType == LayerFormal && !m.Unrecognized && !m.Superseded && !of.Unrecognized && sameSubVersion(m, of) {
			add(m)
		}
	}
	OrderReleases(list)
	out := make([]SnapshotMeta, len(list))
	for i, r := range list {
		out[i] = by[r.Rel]
	}
	return out
}

func baseOf(m, target SnapshotMeta) *Base {
	return &Base{
		ID: m.ID, VersionName: m.VersionName, VersionRel: m.VersionRel, Batch: m.Batch,
		Recycled: recycled(m), SameBatch: m.Batch == target.Batch, Unsure: sameMonthUnsure(m.Batch, target.Batch),
	}
}

func (s *Store) metas() []SnapshotMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.state.Snapshots)
}

// Plan suggests a baseline for every part of a snapshot.
func (s *Store) Plan(id string) (*Plan, error) {
	target, ok := s.MetaByID(id)
	if !ok {
		return nil, ErrSnapshotNotFound
	}
	if target.LayerType != LayerFormal {
		return nil, ErrFeatureNoDiff
	}
	p := makePlan(s.metas(), target, s.orderFacts())
	s.mu.RLock()
	exists := s.folderExists
	s.mu.RUnlock()
	for i := range p.Releases {
		p.Releases[i].FolderGone = exists != nil && !exists(p.Releases[i].VersionRel)
	}
	return p, nil
}

func makePlan(all []SnapshotMeta, target SnapshotMeta, facts orderFacts) *Plan {
	line := releaseLine(all, target, facts)
	at := slices.IndexFunc(line, func(m SnapshotMeta) bool { return m.VersionRel == target.VersionRel })
	p := &Plan{Target: target.Slim(), line: line[:at]}
	lost := false // an earlier release of which nothing is known
	for i, m := range line {
		if i == at {
			continue
		}
		r := PlanRelease{Base: *baseOf(m, target), Later: i > at}
		for _, q := range m.Parts {
			if q.Kind == PartModule {
				r.Modules++
			}
		}
		for _, q := range target.Parts {
			if _, has := findPart(m.Parts, q); has && q.Kind == PartModule {
				r.HasModules++
			}
		}
		if m.PartsRules == "" {
			r.NoPartsLeft = recycled(m)
			lost = lost || i < at
		}
		p.Releases = append(p.Releases, r)
	}
	slices.Reverse(p.Releases)
	for _, q := range target.Parts {
		pp := PlanPart{Key: q.Key, Kind: q.Kind, Name: q.Name}
		for i := len(line) - 1; i >= 0; i-- {
			if i == at {
				continue
			}
			if _, has := findPart(line[i].Parts, q); !has {
				continue
			}
			if q.Kind == PartModule {
				pp.In = append(pp.In, line[i].ID)
			}
			if i > at {
				continue
			}
			b := baseOf(line[i], target)
			switch {
			case pp.Last == nil:
				pp.Last = b
			case pp.Before == nil:
				pp.Before = b
			}
			if pp.Outside == nil && !b.SameBatch {
				pp.Outside = b
			}
		}
		pp.Unknown = pp.Last == nil && lost
		if pp.Last != nil && (q.Kind == PartModule || q.Kind == PartConfig) {
			pp.Lost = p.lostAfter(pp.Last.ID)
		}
		p.Parts = append(p.Parts, pp)
	}
	seen := map[string]bool{}
	for i := at - 1; i >= 0; i-- {
		for _, q := range line[i].Parts {
			if q.Kind != PartModule || seen[q.Key] {
				continue
			}
			seen[q.Key] = true
			if _, has := findPart(target.Parts, q); !has {
				p.Absent = append(p.Absent, Absent{Name: q.Name, Last: *baseOf(line[i], target)})
			}
		}
	}
	slices.SortFunc(p.Absent, func(a, b Absent) int { return cmp.Compare(a.Name, b.Name) })
	return p
}

// lastBases names, per module, the release that was suggested. A card
// keeps it to notice a release that was sealed late.
func (p *Plan) lastBases() map[string]string {
	out := map[string]string{}
	for _, q := range p.Parts {
		if q.Kind == PartModule {
			out[q.Key] = ""
			if q.Last != nil {
				out[q.Key] = q.Last.VersionRel
			}
		}
	}
	return out
}

// CardNotes fills in what depends on the releases around a card's version:
// whether one was added since it was compared.
func (s *Store) CardNotes(cards map[string]*CardSummary) {
	var all []SnapshotMeta
	var facts orderFacts
	for _, c := range cards {
		if c == nil || c.State != CardReady || c.Rules < cardRules || len(c.Suggested) == 0 {
			continue
		}
		if all == nil {
			all, facts = s.metas(), s.orderFacts()
		}
		i := slices.IndexFunc(all, func(m SnapshotMeta) bool { return m.ID == c.SnapshotID })
		if i < 0 {
			continue
		}
		var late []string
		for _, q := range makePlan(all, all[i], facts).Parts {
			was, known := c.Suggested[q.Key]
			if known && q.Last != nil && q.Last.VersionRel != was && !slices.Contains(late, q.Last.VersionName) {
				late = append(late, q.Last.VersionName)
			}
		}
		if len(late) > 0 {
			slices.Sort(late)
			c.Later = strings.Join(late, "、")
		}
	}
	for _, c := range cards {
		if c != nil {
			c.Suggested = nil // of no use to anyone reading the card
		}
	}
}

// RankVersions orders version folders of one sub-version, the newest
// first. A folder without a snapshot goes by sealedAt, its own time.
func (s *Store) RankVersions(rels []string, modTime map[string]int64) []string {
	facts := s.orderFacts()
	cur := map[string]SnapshotMeta{}
	for _, m := range s.metas() {
		if c, ok := cur[m.VersionRel]; !ok || m.Seq > c.Seq {
			cur[m.VersionRel] = m
		}
	}
	list := make([]Release, 0, len(rels))
	for _, rel := range rels {
		if m, ok := cur[rel]; ok {
			list = append(list, releaseOf(m, facts))
			continue
		}
		_, batch, _, _ := ParseLayerFromVersionRel(rel)
		list = append(list, Release{Rel: rel, Batch: batch, Pushed: facts.pushed[rel], Sealed: modTime[rel], Name: VersionOrderOf(facts.pattern, path.Base(rel))})
	}
	OrderReleases(list)
	out := make([]string, len(list))
	for i, r := range list {
		out[len(list)-1-i] = r.Rel
	}
	return out
}
