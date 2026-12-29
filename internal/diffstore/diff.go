package diffstore

import (
	"encoding/json"
	"os"
	"strings"
)

// FileDiff describes one added, deleted, or modified file in a comparison report.
type FileDiff struct {
	Path        string     `json:"path"`
	ChangeType  string     `json:"change_type"` // added | deleted | modified
	OldSize     uint64     `json:"old_size,omitempty"`
	NewSize     uint64     `json:"new_size,omitempty"`
	OldSHA256   string     `json:"old_sha256,omitempty"`
	NewSHA256   string     `json:"new_sha256,omitempty"`
	IsContainer bool       `json:"is_container,omitempty"`
	Decompiled  bool       `json:"decompiled,omitempty"` // rc6 B5: LineDiff comes from Vineflower decompilation
	LineDiff    []DiffLine `json:"line_diff,omitempty"`
	// LineDiffNote says why there is no line diff (rc5 §6.2: too large, or rc6 B5 decompile fallback).
	LineDiffNote string `json:"line_diff_note,omitempty"`
	// 0.9.4: Rel is the path inside the module (or the file's lasting
	// name), Jar our own jar it is in, Modules the modules that have
	// this very change.
	Rel     string   `json:"rel,omitempty"`
	Jar     string   `json:"jar,omitempty"`
	Modules []string `json:"modules,omitempty"`
	Kind    string   `json:"kind,omitempty"` // PartModule or PartConfig
}

// DiffLine is one line in a unified text diff. "@" is a hunk header
// (rc5 §6.2); OldLine/NewLine are 1-based, 0 when not on that side.
type DiffLine struct {
	Op      string `json:"op"` // " " | "+" | "-" | "@"
	Text    string `json:"text"`
	OldLine int    `json:"old_line,omitempty"`
	NewLine int    `json:"new_line,omitempty"`
}

// JarDiff lists third-party jar changes separately (N9-05 / rc6 B4: by artifact + version).
type JarDiff struct {
	Path       string `json:"path"`
	OldPath    string `json:"old_path,omitempty"`
	Name       string `json:"name"`
	Artifact   string `json:"artifact,omitempty"`
	OldVersion string `json:"old_version,omitempty"`
	NewVersion string `json:"new_version,omitempty"`
	Project    string `json:"project,omitempty"`
	ChangeType string `json:"change_type"` // added | deleted | upgraded | downgraded | modified
	OldSize    uint64 `json:"old_size,omitempty"`
	NewSize    uint64 `json:"new_size,omitempty"`
	OldSHA256  string `json:"old_sha256,omitempty"`
	NewSHA256  string `json:"new_sha256,omitempty"`
	// Modules that have this change (0.9.4).
	Modules []string `json:"modules,omitempty"`
}

// How a part was compared (ReportPart.Status).
const (
	PartCompared  = "compared"
	PartFirst     = "first"       // shipped for the first time
	PartNotInBase = "not_in_base" // the release a person picked did not ship it
	PartRecycled  = "recycled"    // the baseline's content is gone; Same may still be known
	PartUnknown   = "unknown"     // older releases are gone, so nothing can be said
	PartListed    = "listed"      // scripts and documents: not compared file by file
)

// ReportPart is the result for one part of the release.
type ReportPart struct {
	Key       string `json:"key"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Base      *Base  `json:"base,omitempty"`
	Files     int    `json:"files"`
	Added     int    `json:"added"`
	Modified  int    `json:"modified"`
	Deleted   int    `json:"deleted"`
	Jars      int    `json:"jars"` // third-party jars that changed
	SQL       int    `json:"sql"`
	Unsure    int    `json:"unsure,omitempty"`     // files nobody can tell about any more
	BuildInfo int    `json:"build_info,omitempty"` // files the build writes anew each time
	// Same says, for a recycled baseline, whether the content is the same.
	Same *bool `json:"same,omitempty"`
	// Between: releases after the chosen baseline that shipped it too.
	Between []string `json:"between,omitempty"`
	Note    string   `json:"note,omitempty"`
	SQLNote string   `json:"sql_note,omitempty"` // whose statements were not compared
}

func (p *ReportPart) addNote(n string) {
	if p.Note != "" {
		p.Note += "；"
	}
	p.Note += n
}

// Tally is what a conclusion says besides the changed files. A part is a
// module or a configuration file.
type Tally struct {
	Compared    int `json:"compared,omitempty"`     // parts held against a baseline
	First       int `json:"first,omitempty"`        // modules that never shipped before
	NotInBase   int `json:"not_in_base,omitempty"`  // the chosen release does not have the part
	NoRecord    int `json:"no_record,omitempty"`    // nothing is left to compare with
	Differ      int `json:"differ,omitempty"`       // not the same, more is not known
	Unsure      int `json:"unsure,omitempty"`       // files nobody can tell about any more
	Jars        int `json:"jars,omitempty"`         // third-party jars that changed
	NewJars     int `json:"new_jars,omitempty"`     // those of them that are new
	SQLReverted int `json:"sql_reverted,omitempty"` // reverted files that are SQL scripts
}

// Reverted is a file that is as it was before the last release that
// shipped the module: a fix of that release may be missing.
type Reverted struct {
	Modules []string `json:"modules"`
	Rel     string   `json:"rel"`
	Jar     string   `json:"jar,omitempty"`
	What    string   `json:"what"` // content | gone | back
	Last    string   `json:"last"`
	Before  string   `json:"before"`
}

// JarSplit says that one of our own jars is not the same everywhere.
type JarSplit struct {
	Jar string `json:"jar"`
	// Groups: modules of this release by the content they carry.
	Groups [][]string `json:"groups,omitempty"`
	// Behind: modules this release does not ship and that still have the
	// jar as it was, with the release they were last shipped in.
	Behind []string `json:"behind,omitempty"`
}

// ScriptCheck is one database script held against the earlier releases.
type ScriptCheck struct {
	Name     string   `json:"name"`
	Status   string   `json:"status"` // new | repeated | changed | reissued | missing
	Versions []string `json:"versions,omitempty"`
}

// Report is a permanently saved file-level + SQL comparison report (N9-05 + N9-06).
type Report struct {
	ID             string       `json:"id"`
	Kind           string       `json:"kind"` // "chain" | "formal_vs_feature" | "manual"
	CreatedAt      int64        `json:"created_at"`
	OldSnapshot    SnapshotMeta `json:"old_snapshot"`
	NewSnapshot    SnapshotMeta `json:"new_snapshot"`
	Added          []FileDiff   `json:"added"`
	Deleted        []FileDiff   `json:"deleted"`
	Modified       []FileDiff   `json:"modified"`
	ThirdPartyJars []JarDiff    `json:"third_party_jars"`
	SQLChanges     []SQLChange  `json:"sql_changes"`
	// rc6 B4: DML SQL changes grouped by deployable project.
	SQLGroups []SQLProjectGroup `json:"sql_groups,omitempty"`
	// rc5 §4.3(5)(7)(2)
	SQLDDLChanges     []SQLChange `json:"sql_ddl_changes,omitempty"`
	SQLModules        []SQLModule `json:"sql_modules,omitempty"`
	SQLUnparsable     []string    `json:"sql_unparsable,omitempty"`
	SQLUnscanned      []SQLSkip   `json:"sql_unscanned,omitempty"`
	SQLPartial        bool        `json:"sql_partial,omitempty"`
	SQLLegacy         bool        `json:"sql_legacy,omitempty"`          // a side was captured under older SQL rules
	DecompileTimedOut int         `json:"decompile_timed_out,omitempty"` // rc6 B5 P1-1: classes that hit report total budget
	SummaryText       string      `json:"summary_text"`

	// 0.9.4 (Rules 2): the comparison part by part.
	Rules     int           `json:"rules,omitempty"`
	By        string        `json:"by,omitempty"`
	Label     string        `json:"label,omitempty"`
	Parts     []ReportPart  `json:"parts,omitempty"`
	Absent    []Absent      `json:"absent,omitempty"`
	Reverted  []Reverted    `json:"reverted,omitempty"`
	JarSplits []JarSplit    `json:"jar_splits,omitempty"`
	Scripts   []ScriptCheck `json:"scripts,omitempty"`
	Unopened  []string      `json:"unopened,omitempty"`   // packages compared as a whole only
	Unsure    []string      `json:"unsure,omitempty"`     // same size, content not on record
	RulesHash string        `json:"rules_hash,omitempty"` // Config.RulesHash it was made under
}

func (s *Store) saveReport(rep *Report) error {
	raw, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	_, err = writeCompressed(s.reportPath(rep.ID), raw, ".tmp")
	return err
}

// LoadReport loads a permanently saved comparison report by ID.
func (s *Store) LoadReport(id string) (*Report, error) {
	if id == "" || strings.ContainsAny(id, "/\\.") {
		return nil, ErrReportNotFound
	}
	f, err := os.Open(s.reportPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrReportNotFound
		}
		return nil, err
	}
	defer f.Close()
	raw, err := decompressFrom(f)
	if err != nil {
		return nil, err
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}
