package diffstore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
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
}

// FormatCardSummary produces the canonical N9-07 version card conclusion text.
func FormatCardSummary(added, modified, deleted, sqlChanges int) string {
	return CardLine("", added, modified, deleted, sqlChanges, true)
}

// FormatCardSummaryWithoutSQL produces the same canonical conclusion text with
// the SQL change count omitted (for callers without FeatureSQLList permission).
func FormatCardSummaryWithoutSQL(added, modified, deleted int) string {
	return CardLine("", added, modified, deleted, 0, false)
}

// Compare computes a complete file-level + third-party jar + SQL diff between two
// snapshots and saves the resulting Report permanently on disk.
func (s *Store) Compare(oldID, newID, kind string) (*Report, error) {
	if s.isDegraded() {
		return nil, ErrDiffPaused
	}
	s.workSem <- struct{}{}
	defer func() { <-s.workSem }()

	oldSnap, err := s.LoadSnapshot(oldID)
	if err != nil {
		return nil, fmt.Errorf("加载基准快照失败: %w", err)
	}
	newSnap, err := s.LoadSnapshot(newID)
	if err != nil {
		return nil, fmt.Errorf("加载目标快照失败: %w", err)
	}
	if kind == "" {
		kind = "manual"
	}
	rep := s.compareSnapshots(oldSnap, newSnap, kind)
	if err := s.saveReport(rep); err != nil {
		return nil, err
	}
	return rep, nil
}

// compareSnapshots builds the report without saving it.
func (s *Store) compareSnapshots(oldSnap, newSnap *Snapshot, kind string) *Report {
	oldSnap, newSnap = alignLegacyNames(oldSnap, newSnap)

	oldMap := make(map[string]FileRecord, len(oldSnap.Files))
	for _, f := range oldSnap.Files {
		oldMap[f.Path] = f
	}
	newMap := make(map[string]FileRecord, len(newSnap.Files))
	for _, f := range newSnap.Files {
		newMap[f.Path] = f
	}

	var added, deleted, modified []FileDiff
	type pendingClassJob struct {
		bucket string // "added" | "modified" | "deleted"
		idx    int
		oldRec *FileRecord
		newRec *FileRecord
	}
	var classJobs []pendingClassJob

	// Added & Modified
	for _, nf := range newSnap.Files {
		s.maybeYield()
		of, existed := oldMap[nf.Path]
		if !existed {
			if insideUnchangedThirdPartyJar(nf.Path, oldMap, newMap) {
				continue
			}
			fd := FileDiff{
				Path:        nf.Path,
				ChangeType:  "added",
				NewSize:     nf.Size,
				NewSHA256:   nf.SHA256,
				IsContainer: nf.IsContainer,
			}
			if nf.IsText && nf.HasBlob {
				if raw, err := s.ReadBlob(nf.SHA256); err == nil {
					fd.LineDiff, fd.LineDiffNote = computeLineDiff("", decodeTextForDiff(raw))
				}
			} else if nf.IsOwnClass && s.decompiler != nil {
				nfCopy := nf
				classJobs = append(classJobs, pendingClassJob{bucket: "added", idx: len(added), newRec: &nfCopy})
			}
			added = append(added, fd)
			continue
		}
		if recordChanged(of, nf, oldMap, newMap) {
			fd := FileDiff{
				Path:        nf.Path,
				ChangeType:  "modified",
				OldSize:     of.Size,
				NewSize:     nf.Size,
				OldSHA256:   of.SHA256,
				NewSHA256:   nf.SHA256,
				IsContainer: nf.IsContainer || of.IsContainer,
			}
			if nf.IsText && of.HasBlob && nf.HasBlob {
				oldRaw, err1 := s.ReadBlob(of.SHA256)
				newRaw, err2 := s.ReadBlob(nf.SHA256)
				if err1 == nil && err2 == nil {
					fd.LineDiff, fd.LineDiffNote = computeLineDiff(decodeTextForDiff(oldRaw), decodeTextForDiff(newRaw))
				}
			} else if (nf.IsOwnClass || of.IsOwnClass) && s.decompiler != nil {
				ofCopy, nfCopy := of, nf
				classJobs = append(classJobs, pendingClassJob{bucket: "modified", idx: len(modified), oldRec: &ofCopy, newRec: &nfCopy})
			}
			modified = append(modified, fd)
		}
	}

	// Deleted
	for _, of := range oldSnap.Files {
		s.maybeYield()
		if _, exists := newMap[of.Path]; !exists {
			if insideUnchangedThirdPartyJar(of.Path, oldMap, newMap) {
				continue
			}
			fd := FileDiff{
				Path:        of.Path,
				ChangeType:  "deleted",
				OldSize:     of.Size,
				OldSHA256:   of.SHA256,
				IsContainer: of.IsContainer,
			}
			if of.IsText && of.HasBlob {
				if raw, err := s.ReadBlob(of.SHA256); err == nil {
					fd.LineDiff, fd.LineDiffNote = computeLineDiff(decodeTextForDiff(raw), "")
				}
			} else if of.IsOwnClass && s.decompiler != nil {
				ofCopy := of
				classJobs = append(classJobs, pendingClassJob{bucket: "deleted", idx: len(deleted), oldRec: &ofCopy})
			}
			deleted = append(deleted, fd)
		}
	}

	// rc6 B5 P1-1: batch-decompile all changed own .class files under a single
	// whole-report budget (default 120s) and single JVM invocation.
	decompileTimedOut := 0
	if len(classJobs) > 0 && s.decompiler != nil {
		var batchItems []DecompileItem
		missingNote := make(map[int]string)
		for i, job := range classJobs {
			if job.oldRec != nil {
				if !job.oldRec.HasBlob {
					missingNote[i] = "旧版 class 未留存字节内容，已退回按摘要比对"
					continue
				}
				raw, err := s.ReadBlob(job.oldRec.SHA256)
				if err != nil {
					missingNote[i] = "读取旧版 class 内容失败，已退回按摘要比对"
					continue
				}
				batchItems = append(batchItems, DecompileItem{SHA: job.oldRec.SHA256, ClassPath: job.oldRec.Path, Raw: raw})
			}
			if job.newRec != nil {
				if !job.newRec.HasBlob {
					missingNote[i] = "新版 class 未留存字节内容，已退回按摘要比对"
					continue
				}
				raw, err := s.ReadBlob(job.newRec.SHA256)
				if err != nil {
					missingNote[i] = "读取新版 class 内容失败，已退回按摘要比对"
					continue
				}
				batchItems = append(batchItems, DecompileItem{SHA: job.newRec.SHA256, ClassPath: job.newRec.Path, Raw: raw})
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.decompiler.ReportTimeout())
		batchRes := s.decompiler.DecompileBatch(ctx, batchItems)
		cancel()

		for i, job := range classJobs {
			var dst *FileDiff
			switch job.bucket {
			case "added":
				dst = &added[job.idx]
			case "modified":
				dst = &modified[job.idx]
			case "deleted":
				dst = &deleted[job.idx]
			}
			if note, ok := missingNote[i]; ok {
				dst.LineDiffNote = note
				continue
			}
			var oldSrc, newSrc string
			var failNote string
			var timedOut bool
			if job.oldRec != nil {
				r := batchRes[job.oldRec.SHA256]
				if r.Err != "" {
					failNote = r.Err
					timedOut = r.BudgetExceeded
				} else {
					oldSrc = r.Src
				}
			}
			if failNote == "" && job.newRec != nil {
				r := batchRes[job.newRec.SHA256]
				if r.Err != "" {
					failNote = r.Err
					timedOut = r.BudgetExceeded
				} else {
					newSrc = r.Src
				}
			}
			if failNote != "" {
				dst.LineDiffNote = failNote
				if timedOut {
					decompileTimedOut++
				}
				continue
			}
			dst.LineDiff, dst.LineDiffNote = computeLineDiff(oldSrc, newSrc)
			dst.Decompiled = true
		}
	}

	sort.Slice(added, func(i, j int) bool { return added[i].Path < added[j].Path })
	sort.Slice(deleted, func(i, j int) bool { return deleted[i].Path < deleted[j].Path })
	sort.Slice(modified, func(i, j int) bool { return modified[i].Path < modified[j].Path })
	thirdParty := DiffThirdPartyJars(oldSnap.Files, newSnap.Files)

	// rc5 §4.3(8): a side captured under older SQL rules is re-extracted
	// from its stored mapper blobs; SQLLegacy says only that something
	// could not be recovered.
	oldSQL, oldOK := s.sqlEntriesOf(oldSnap)
	newSQL, newOK := s.sqlEntriesOf(newSnap)
	sqlLegacy := !oldOK || !newOK
	rawSQLChanges, rawNonDML := DiffSQL(oldSQL, newSQL)
	sqlChanges, sqlDDL := FilterDMLSQL(rawSQLChanges, rawNonDML)
	sqlGroups := GroupSQLByProject(sqlChanges)
	sqlPartial := len(newSnap.SQLUnscanned)+len(oldSnap.SQLUnscanned) > 0
	summary := FormatCardSummary(len(added), len(modified), len(deleted), len(sqlChanges))
	if sqlPartial || sqlLegacy {
		summary += "（SQL 部分未扫描）"
	}
	if decompileTimedOut > 0 {
		summary += fmt.Sprintf("（%d 个类反编译超时，已退回摘要比对）", decompileTimedOut)
	}

	rep := &Report{
		ID:                newShortID(),
		Kind:              kind,
		CreatedAt:         time.Now().Unix(),
		OldSnapshot:       oldSnap.Meta,
		NewSnapshot:       newSnap.Meta,
		Added:             added,
		Deleted:           deleted,
		Modified:          modified,
		ThirdPartyJars:    thirdParty,
		SQLChanges:        sqlChanges,
		SQLGroups:         sqlGroups,
		SQLDDLChanges:     sqlDDL,
		SQLModules:        sqlModules(newSQL),
		SQLUnparsable:     newSnap.SQLUnparsable,
		SQLUnscanned:      newSnap.SQLUnscanned,
		SQLPartial:        sqlPartial,
		SQLLegacy:         sqlLegacy,
		DecompileTimedOut: decompileTimedOut,
		SummaryText:       summary,
	}
	return rep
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

// recordChanged says whether a path present on both sides changed. A
// third-party jar entry is a central-directory record since rc5 §11.3
// (CRC-32 + size) but a full sha256 in older snapshots: across the two
// formats the entry follows its enclosing jar (unchanged jar, unchanged
// entry), otherwise only a size change can be told; the jar-level row
// still reports the jar as changed.
func recordChanged(of, nf FileRecord, oldMap, newMap map[string]FileRecord) bool {
	if of.CDOnly == nf.CDOnly {
		return of.SHA256 != nf.SHA256 || (of.CDOnly && of.Size != nf.Size)
	}
	if i := strings.LastIndex(nf.Path, "!/"); i > 0 {
		jar := nf.Path[:i]
		oj, ok1 := oldMap[jar]
		nj, ok2 := newMap[jar]
		if ok1 && ok2 && oj.SHA256 != "" && oj.SHA256 == nj.SHA256 {
			return false
		}
	}
	return of.Size != nf.Size
}

// insideUnchangedThirdPartyJar reports whether p sits inside a third-party
// jar that has the exact same non-empty SHA-256 on both sides. Across
// pre-§11.3 (recursive nested archive expansion) and §11.3 CDOnly snapshots,
// nested entries inside an unchanged third-party jar must stay quiet.
func insideUnchangedThirdPartyJar(p string, oldMap, newMap map[string]FileRecord) bool {
	for idx := strings.LastIndex(p, "!/"); idx > 0; idx = strings.LastIndex(p[:idx], "!/") {
		anc := p[:idx]
		oa, ok1 := oldMap[anc]
		na, ok2 := newMap[anc]
		if ok1 && ok2 && (oa.IsThirdPartyJar || na.IsThirdPartyJar) && oa.SHA256 != "" && oa.SHA256 == na.SHA256 {
			return true
		}
	}
	return false
}
