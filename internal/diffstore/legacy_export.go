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
	Converted int // rc5 §13: zstd files rewritten as gzip for the old exe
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
	// rc5 §2.2(4): recycled snapshots have no file any more; the old exe
	// would list them and fail to compare, so they are not exported.
	kept := st.Snapshots[:0]
	for _, m := range st.Snapshots {
		if !recycled(m) {
			kept = append(kept, m)
		}
	}
	st.Snapshots = kept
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
	// §13: the old exe reads gzip only.
	converted, err := convertTreeToGzip(diffDir)
	if err != nil {
		return ExportResult{}, err
	}
	return ExportResult{Snapshots: len(st.Snapshots), Cards: len(st.Cards), Reports: countReports(diffDir), Converted: converted}, nil
}

// convertTreeToGzip rewrites every zstd file under snapshots/, reports/
// and blobs/ as gzip. Running it again is harmless: gzip files are
// skipped, so an interrupted export can simply be repeated.
func convertTreeToGzip(diffDir string) (int, error) {
	n := 0
	for _, sub := range []string{"snapshots", "reports", "blobs"} {
		err := filepath.WalkDir(filepath.Join(diffDir, sub), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".gz") {
				return nil
			}
			ok, err := toGzipFile(p)
			if err != nil {
				return fmt.Errorf("转回 gzip 失败 %s: %w", filepath.Base(p), err)
			}
			if ok {
				n++
			}
			return nil
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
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
	blobs := map[string]bool{}
	ro := &Store{dir: diffDir}
	for _, m := range st.Snapshots {
		ids[m.ID] = true
		if recycled(m) {
			continue // rc5 §2.2(4): recycled rows keep metadata only
		}
		if !fileExists(filepath.Join(diffDir, "snapshots", m.ID+".json.gz")) {
			out = append(out, "快照文件缺失: "+m.ID+"（"+m.VersionName+"）")
			continue
		}
		snap, err := ro.LoadSnapshot(m.ID)
		if err != nil {
			out = append(out, "快照文件无法读取: "+m.ID+"（"+err.Error()+"）")
			continue
		}
		for _, f := range snap.Files {
			if f.HasBlob && !blobs[f.SHA256] {
				blobs[f.SHA256] = true
				if !fileExists(ro.blobPath(f.SHA256)) {
					out = append(out, "快照引用的内容块缺失: "+m.ID+" -> "+f.SHA256)
				}
			}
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
