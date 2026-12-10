package diffstore

// rc5 §12.4 tools over vr.db: export-legacy (back to the pre-rc5
// diff/state.json for 回退.bat) and diff-fsck (read-only consistency
// check). Both run with the service stopped.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"version-relay/internal/atomicfile"
	"version-relay/internal/vrdb"
)

// ExportResult counts what export-legacy wrote.
type ExportResult struct {
	Snapshots int
	Cards     int
	Reports   int
}

// ExportLegacy writes vr.db back to diff/state.json in the pre-rc5
// format (§12.4), for 回退.bat before the old exe is put back. It only
// writes inside diffDir; the storage root, seals and audit are never
// touched. Run it with the service stopped.
func ExportLegacy(diffDir string) (ExportResult, error) {
	dbPath := dbPathFor(diffDir)
	if !fileExists(dbPath) {
		return ExportResult{}, fmt.Errorf("没有找到 %s，无需导出", dbPath)
	}
	db, err := vrdb.Open(dbPath)
	if err != nil {
		return ExportResult{}, err
	}
	defer db.Close()
	st, err := loadStateDB(db)
	if err != nil {
		return ExportResult{}, err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return ExportResult{}, err
	}
	dst := filepath.Join(diffDir, "state.json")
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		_ = os.Remove(tmp)
		return ExportResult{}, err
	}
	if err := atomicfile.Replace(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return ExportResult{}, err
	}
	return ExportResult{Snapshots: len(st.Snapshots), Cards: len(st.Cards), Reports: countReports(diffDir)}, nil
}

// Fsck checks vr.db against the files of the diff store (read-only):
// database integrity, a file for every snapshot row, existing targets
// for chain baselines and card references, and leftover temp files.
func Fsck(diffDir string) ([]string, error) {
	dbPath := dbPathFor(diffDir)
	if !fileExists(dbPath) {
		return nil, fmt.Errorf("没有找到 %s", dbPath)
	}
	db, err := vrdb.OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var out []string
	for _, p := range vrdb.IntegrityCheck(db) {
		out = append(out, "数据库完整性: "+p)
	}
	st, err := loadStateDB(db)
	if err != nil {
		return append(out, "读取元数据失败: "+err.Error()), nil
	}
	ids := map[string]bool{}
	for _, m := range st.Snapshots {
		ids[m.ID] = true
		if !fileExists(filepath.Join(diffDir, "snapshots", m.ID+".json.gz")) {
			out = append(out, "快照文件缺失: "+m.ID+"（"+m.VersionName+"）")
		}
	}
	for k, v := range st.ChainBaselines {
		if !ids[v] {
			out = append(out, "手动基线指向不存在的快照: "+k+" -> "+v)
		}
	}
	for k, c := range st.Cards {
		if c.SnapshotID != "" && !ids[c.SnapshotID] {
			out = append(out, "卡片指向不存在的快照: "+k)
		}
		if c.ReportID != "" && !fileExists(filepath.Join(diffDir, "reports", c.ReportID+".json.gz")) {
			out = append(out, "卡片指向不存在的报告: "+k)
		}
	}
	_ = filepath.WalkDir(diffDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".tmp") {
			rel, _ := filepath.Rel(diffDir, p)
			out = append(out, "残留临时文件: "+filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out, nil
}
