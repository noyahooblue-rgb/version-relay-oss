package diffstore

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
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
	LineDiff    []DiffLine `json:"line_diff,omitempty"`
	// LineDiffNote says why there is no line diff (rc5 §6.2: too large).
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

// lineEdits is the rc5 §6.2 full edit script (red stub).
func lineEdits(a, b []string) []DiffLine { return nil }

// JarDiff lists third-party jar changes separately (N9-05).
type JarDiff struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	ChangeType string `json:"change_type"` // added | deleted | modified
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
	// rc5 §4.3(5)(7)(2)
	SQLDDLChanges []SQLChange `json:"sql_ddl_changes,omitempty"`
	SQLModules    []SQLModule `json:"sql_modules,omitempty"`
	SQLUnparsable []string    `json:"sql_unparsable,omitempty"`
	SQLUnscanned  []SQLSkip   `json:"sql_unscanned,omitempty"`
	SQLPartial    bool        `json:"sql_partial,omitempty"`
	SQLLegacy     bool        `json:"sql_legacy,omitempty"` // a side was captured under older SQL rules
	SummaryText   string      `json:"summary_text"`
}

// FormatCardSummary produces the canonical N9-07 version card conclusion text.
func FormatCardSummary(added, modified, deleted, sqlChanges int) string {
	if added == 0 && modified == 0 && deleted == 0 && sqlChanges == 0 {
		return "比上一版：无变化"
	}
	return fmt.Sprintf("比上一版：新增 %d、修改 %d、删除 %d 个文件；SQL 变化 %d 条",
		added, modified, deleted, sqlChanges)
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

	oldMap := make(map[string]FileRecord, len(oldSnap.Files))
	for _, f := range oldSnap.Files {
		oldMap[f.Path] = f
	}
	newMap := make(map[string]FileRecord, len(newSnap.Files))
	for _, f := range newSnap.Files {
		newMap[f.Path] = f
	}

	var added, deleted, modified []FileDiff
	var thirdParty []JarDiff

	// Added & Modified
	for _, nf := range newSnap.Files {
		s.maybeYield()
		of, existed := oldMap[nf.Path]
		if !existed {
			fd := FileDiff{
				Path:        nf.Path,
				ChangeType:  "added",
				NewSize:     nf.Size,
				NewSHA256:   nf.SHA256,
				IsContainer: nf.IsContainer,
			}
			if nf.IsText && nf.HasBlob {
				if raw, err := s.ReadBlob(nf.SHA256); err == nil {
					fd.LineDiff, fd.LineDiffNote = computeLineDiff("", string(decodeTextForDiff(raw)))
				}
			}
			added = append(added, fd)
			if nf.IsThirdPartyJar {
				thirdParty = append(thirdParty, JarDiff{
					Path:       nf.Path,
					Name:       path.Base(nf.Path),
					ChangeType: "added",
					NewSize:    nf.Size,
					NewSHA256:  nf.SHA256,
				})
			}
			continue
		}
		if of.SHA256 != nf.SHA256 {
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
					fd.LineDiff, fd.LineDiffNote = computeLineDiff(string(decodeTextForDiff(oldRaw)), string(decodeTextForDiff(newRaw)))
				}
			}
			modified = append(modified, fd)
			if nf.IsThirdPartyJar || of.IsThirdPartyJar {
				thirdParty = append(thirdParty, JarDiff{
					Path:       nf.Path,
					Name:       path.Base(nf.Path),
					ChangeType: "modified",
					OldSize:    of.Size,
					NewSize:    nf.Size,
					OldSHA256:  of.SHA256,
					NewSHA256:  nf.SHA256,
				})
			}
		}
	}

	// Deleted
	for _, of := range oldSnap.Files {
		s.maybeYield()
		if _, exists := newMap[of.Path]; !exists {
			fd := FileDiff{
				Path:        of.Path,
				ChangeType:  "deleted",
				OldSize:     of.Size,
				OldSHA256:   of.SHA256,
				IsContainer: of.IsContainer,
			}
			if of.IsText && of.HasBlob {
				if raw, err := s.ReadBlob(of.SHA256); err == nil {
					fd.LineDiff, fd.LineDiffNote = computeLineDiff(string(decodeTextForDiff(raw)), "")
				}
			}
			deleted = append(deleted, fd)
			if of.IsThirdPartyJar {
				thirdParty = append(thirdParty, JarDiff{
					Path:       of.Path,
					Name:       path.Base(of.Path),
					ChangeType: "deleted",
					OldSize:    of.Size,
					OldSHA256:  of.SHA256,
				})
			}
		}
	}

	sort.Slice(added, func(i, j int) bool { return added[i].Path < added[j].Path })
	sort.Slice(deleted, func(i, j int) bool { return deleted[i].Path < deleted[j].Path })
	sort.Slice(modified, func(i, j int) bool { return modified[i].Path < modified[j].Path })
	sort.Slice(thirdParty, func(i, j int) bool { return thirdParty[i].Path < thirdParty[j].Path })

	// rc5 §4.3(8): a side captured under older SQL rules is re-extracted
	// from its stored mapper blobs; SQLLegacy says only that something
	// could not be recovered.
	oldSQL, oldOK := s.sqlEntriesOf(oldSnap)
	newSQL, newOK := s.sqlEntriesOf(newSnap)
	sqlLegacy := !oldOK || !newOK
	sqlChanges, sqlDDL := DiffSQL(oldSQL, newSQL)
	sqlPartial := len(newSnap.SQLUnscanned)+len(oldSnap.SQLUnscanned) > 0
	summary := FormatCardSummary(len(added), len(modified), len(deleted), len(sqlChanges))
	if sqlPartial || sqlLegacy {
		summary += "（SQL 部分未扫描）"
	}

	rep := &Report{
		ID:             newShortID(),
		Kind:           kind,
		CreatedAt:      time.Now().Unix(),
		OldSnapshot:    oldSnap.Meta,
		NewSnapshot:    newSnap.Meta,
		Added:          added,
		Deleted:        deleted,
		Modified:       modified,
		ThirdPartyJars: thirdParty,
		SQLChanges:     sqlChanges,
		SQLDDLChanges:  sqlDDL,
		SQLModules:     sqlModules(newSQL),
		SQLUnparsable:  newSnap.SQLUnparsable,
		SQLUnscanned:   newSnap.SQLUnscanned,
		SQLPartial:     sqlPartial,
		SQLLegacy:      sqlLegacy,
		SummaryText:    summary,
	}
	if err := s.saveReport(rep); err != nil {
		return nil, err
	}
	return rep, nil
}

func (s *Store) saveReport(rep *Report) error {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gw).Encode(rep); err != nil {
		_ = gw.Close()
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}
	dst := s.reportPath(rep.ID)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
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
	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	var rep Report
	if err := json.NewDecoder(gr).Decode(&rep); err != nil {
		return nil, err
	}
	return &rep, nil
}

// computeLineDiff produces a bounded LCS line-by-line diff for text files.
func computeLineDiff(oldText, newText string) ([]DiffLine, string) {
	return computeLineDiffOld(oldText, newText), ""
}

func computeLineDiffOld(oldText, newText string) []DiffLine {
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)

	// Guard against huge quadratic DP on very large text files.
	const maxLines = 400
	if len(oldLines) > maxLines || len(newLines) > maxLines {
		var out []DiffLine
		for i, l := range oldLines {
			if i >= 100 {
				out = append(out, DiffLine{Op: "-", Text: "...（旧文件其余行已省略）"})
				break
			}
			out = append(out, DiffLine{Op: "-", Text: l})
		}
		for i, l := range newLines {
			if i >= 100 {
				out = append(out, DiffLine{Op: "+", Text: "...（新文件其余行已省略）"})
				break
			}
			out = append(out, DiffLine{Op: "+", Text: l})
		}
		return out
	}

	m, n := len(oldLines), len(newLines)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var out []DiffLine
	i, j := 0, 0
	for i < m && j < n {
		if oldLines[i] == newLines[j] {
			out = append(out, DiffLine{Op: " ", Text: oldLines[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			out = append(out, DiffLine{Op: "-", Text: oldLines[i]})
			i++
		} else {
			out = append(out, DiffLine{Op: "+", Text: newLines[j]})
			j++
		}
	}
	for ; i < m; i++ {
		out = append(out, DiffLine{Op: "-", Text: oldLines[i]})
	}
	for ; j < n; j++ {
		out = append(out, DiffLine{Op: "+", Text: newLines[j]})
	}
	return out
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
