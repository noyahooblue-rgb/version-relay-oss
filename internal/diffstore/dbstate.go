package diffstore

// rc5 §12: diff metadata in <data_dir>/vr.db instead of diff/state.json.
//
// The in-memory model (storeState) is unchanged; only its persistence
// moved. writeStateDB rewrites the rows in ONE transaction, so a crash
// leaves either the old or the new state, never a half-written file.
// Row-level updates come with the batches that need them (blob
// reference counts in batch 3, search tables in batch 5).
//
// Migration (§12.3): state.json is copied into a read-only
// <data_dir>/migrate-backup-<time>/, imported into vr.db.migrating,
// read back and compared byte for byte with the JSON model, then
// renamed to vr.db. Any failure removes the temporary database and
// leaves state.json exactly as it was; the store then runs DEGRADED:
// old snapshots, reports and cards stay readable, every write returns
// ErrDiffPaused (no second writable backend), and the layers sealed
// meanwhile are remembered in diff/migrate-paused.json so the service
// can capture them once a retry succeeds. Upload, download, seal and
// JFrog publishing never depend on this store.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/vrdb"
)

// ErrDiffPaused is returned by every write while the store is degraded.
var ErrDiffPaused = errors.New("新比对已暂停，请系统管理员打开“版本比对”页，看原因并重试")

const migrateFailed = "比对数据迁移失败，新比对已暂停，请系统管理员重试迁移"

// testMigrateFail injects a failure at a migration stage (tests only).
var testMigrateFail func(stage string) error

type openOpts struct {
	legacyJSON bool // pre-rc5 behaviour: state.json only (tests build fixtures with it)
}

// MigrationEvent describes one migration attempt, for the audit log.
type MigrationEvent struct {
	Failed    bool
	Err       string
	BackupDir string
	Snapshots int
	Reports   int
	Cards     int
}

func dbPathFor(diffDir string) string  { return filepath.Join(filepath.Dir(diffDir), vrdb.FileName) }
func pausedPath(diffDir string) string { return filepath.Join(diffDir, "migrate-paused.json") }

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// openBackend picks the persistence for a store being opened: vr.db if
// present, else a migration from state.json, else a fresh vr.db.
func (s *Store) openBackend() {
	dbPath := dbPathFor(s.dir)
	switch {
	case fileExists(dbPath):
		db, err := vrdb.Open(dbPath)
		if err == nil {
			var st storeState
			if st, err = loadStateDB(db); err == nil {
				s.db, s.state = db, st
				return
			}
			db.Close()
		}
		s.loadState()
		s.degrade("比对数据库 vr.db 打不开（" + err.Error() + "），新比对已暂停，请系统管理员处理后重试")
	case fileExists(s.statePath()):
		ev, db, err := migrateLegacy(s.dir, time.Now())
		s.migEvent = ev
		if err != nil {
			s.loadState()
			s.degrade(migrateFailed + "（" + err.Error() + "）")
			return
		}
		st, err := loadStateDB(db)
		if err != nil {
			db.Close()
			s.loadState()
			s.degrade(migrateFailed + "（" + err.Error() + "）")
			return
		}
		s.db, s.state = db, st
	default:
		db, err := vrdb.Open(dbPath)
		if err != nil {
			s.degrade("比对数据库 vr.db 无法创建（" + err.Error() + "），新比对已暂停")
			return
		}
		s.db = db
	}
}

func (s *Store) degrade(reason string) {
	s.degraded = true
	s.degradeReason = reason
}

func (s *Store) isDegraded() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.degraded
}

// Degraded reports whether new comparisons are paused, and why.
func (s *Store) Degraded() (bool, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.degraded, s.degradeReason
}

// TakeMigrationEvent returns the last migration attempt once (nil if none).
func (s *Store) TakeMigrationEvent() *MigrationEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev := s.migEvent
	s.migEvent = nil
	return ev
}

// JournalMode reports the database journal mode ("" without a database).
func (s *Store) JournalMode() string {
	if s.db == nil {
		return ""
	}
	return vrdb.JournalMode(s.db)
}

// Close waits for background work and closes the database.
func (s *Store) Close() error {
	s.reconcileWG.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// RetryMigration re-runs the migration (or re-opens vr.db) of a degraded
// store. On success the store leaves degraded mode; the layers sealed in
// the meantime are then available from TakePausedLayers.
func (s *Store) RetryMigration() error {
	retried, err := s.retryBackend()
	if err != nil || !retried {
		return err
	}
	// A degraded start skipped this; run it now, exactly as a normal
	// start would (review P2-5c). It takes s.mu itself.
	s.mergeDuplicates()
	s.ReconcileLegacyChains()
	return nil
}

func (s *Store) retryBackend() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.degraded {
		return false, nil
	}
	if s.cfgErr != nil {
		if s.cfgErr = s.loadConfig(); s.cfgErr != nil {
			s.degradeReason = s.cfgErr.Error()
			return false, s.cfgErr
		}
	}
	var (
		db  = s.db // open when only the settings were missing
		err error
	)
	switch {
	case db != nil:
		s.degraded, s.degradeReason = false, ""
		return true, nil
	case fileExists(dbPathFor(s.dir)):
		db, err = vrdb.Open(dbPathFor(s.dir))
	case fileExists(s.statePath()):
		var ev *MigrationEvent
		ev, db, err = migrateLegacy(s.dir, time.Now())
		s.migEvent = ev
	default:
		// Fresh install whose vr.db could not be created (review P2-5a).
		db, err = vrdb.Open(dbPathFor(s.dir))
	}
	if err != nil {
		return false, err
	}
	st, err := loadStateDB(db)
	if err != nil {
		db.Close()
		return false, err
	}
	s.db, s.state = db, st
	s.degraded, s.degradeReason = false, ""
	return true, nil
}

// NotePausedLayer remembers a layer sealed while new snapshots are paused.
func (s *Store) NotePausedLayer(layerRel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := readPaused(s.dir)
	for _, l := range list {
		if l == layerRel {
			return
		}
	}
	list = append(list, layerRel)
	if raw, err := json.Marshal(list); err == nil {
		tmp := pausedPath(s.dir) + ".tmp"
		if os.WriteFile(tmp, raw, 0o644) == nil {
			_ = atomicfile.Replace(tmp, pausedPath(s.dir))
		}
	}
}

// TakePausedLayers returns and forgets the layers sealed while paused.
// Empty while the store is still degraded.
func (s *Store) TakePausedLayers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.degraded {
		return nil
	}
	list := readPaused(s.dir)
	if len(list) > 0 {
		_ = os.Remove(pausedPath(s.dir))
	}
	return list
}

func readPaused(dir string) []string {
	raw, err := os.ReadFile(pausedPath(dir))
	if err != nil {
		return nil
	}
	var list []string
	_ = json.Unmarshal(raw, &list)
	return list
}

const (
	metaNextSeq  = "next_seq"
	metaAlert    = "retention_alert"
	metaAlertMsg = "retention_alert_msg"
)

func loadStateDB(db *sql.DB) (storeState, error) {
	st := storeState{ChainBaselines: map[string]string{}, Cards: map[string]*CardSummary{}}
	rows, err := db.Query("SELECT key, value FROM meta")
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return st, err
		}
		switch k {
		case metaNextSeq:
			fmt.Sscan(v, &st.NextSeq)
		case metaAlert:
			st.RetentionAlert = v == "1"
		case metaAlertMsg:
			st.RetentionAlertMsg = v
		}
	}
	rows.Close()
	if rows, err = db.Query("SELECT meta FROM snapshots ORDER BY ord"); err != nil {
		return st, err
	}
	for rows.Next() {
		var raw string
		var m SnapshotMeta
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return st, err
		}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			rows.Close()
			return st, fmt.Errorf("快照元数据损坏: %w", err)
		}
		st.Snapshots = append(st.Snapshots, m)
	}
	rows.Close()
	if rows, err = db.Query("SELECT version_rel, card FROM cards"); err != nil {
		return st, err
	}
	for rows.Next() {
		var k, raw string
		var c CardSummary
		if err := rows.Scan(&k, &raw); err != nil {
			rows.Close()
			return st, err
		}
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			rows.Close()
			return st, fmt.Errorf("比对卡片损坏: %w", err)
		}
		st.Cards[k] = &c
	}
	rows.Close()
	if rows, err = db.Query("SELECT chain_key, snapshot_id FROM chain_baselines"); err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return st, err
		}
		st.ChainBaselines[k] = v
	}
	return st, rows.Err()
}

func writeStateDB(db *sql.DB, st storeState) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{"DELETE FROM meta", "DELETE FROM snapshots", "DELETE FROM cards", "DELETE FROM chain_baselines"} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	alert := "0"
	if st.RetentionAlert {
		alert = "1"
	}
	for k, v := range map[string]string{metaNextSeq: fmt.Sprint(st.NextSeq), metaAlert: alert, metaAlertMsg: st.RetentionAlertMsg} {
		if _, err := tx.Exec("INSERT INTO meta(key, value) VALUES(?, ?)", k, v); err != nil {
			return err
		}
	}
	for i, m := range st.Snapshots {
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO snapshots(id, ord, seq, version_rel, chain_key, created_at, meta) VALUES(?,?,?,?,?,?,?)",
			m.ID, i, m.Seq, m.VersionRel, m.ChainKey, m.CreatedAt, string(raw)); err != nil {
			return err
		}
	}
	for k, c := range st.Cards {
		if c == nil {
			continue
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO cards(version_rel, card) VALUES(?, ?)", k, string(raw)); err != nil {
			return err
		}
	}
	for k, v := range st.ChainBaselines {
		if _, err := tx.Exec("INSERT INTO chain_baselines(chain_key, snapshot_id) VALUES(?, ?)", k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func stage(name string) error {
	if testMigrateFail != nil {
		return testMigrateFail(name)
	}
	return nil
}

func removeDBFiles(p string) {
	for _, suf := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(p + suf)
	}
}

// canonicalState renders a state for byte comparison (maps marshal sorted).
func canonicalState(st storeState) []byte {
	// Empty and missing lists are the same state: "snapshots": [] in a
	// legacy file reads back from vr.db as no rows (nil).
	if len(st.Snapshots) == 0 {
		st.Snapshots = nil
	}
	if st.Cards == nil {
		st.Cards = map[string]*CardSummary{}
	}
	if st.ChainBaselines == nil {
		st.ChainBaselines = map[string]string{}
	}
	raw, _ := json.Marshal(st)
	return raw
}

// migrateLegacy imports diff/state.json into vr.db (see the file comment).
//
// On any failure the temporary database is closed BEFORE its files are
// removed (Windows keeps an open file undeletable); the handle lives in
// a local, so a `return ..., nil, err` cannot hide it from the cleanup.
func migrateLegacy(diffDir string, now time.Time) (ev *MigrationEvent, _ *sql.DB, err error) {
	ev = &MigrationEvent{}
	var db *sql.DB
	dataDir := filepath.Dir(diffDir)
	dbPath := dbPathFor(diffDir)
	tmp := dbPath + ".migrating"
	defer func() {
		if err != nil {
			if db != nil {
				db.Close()
				db = nil
			}
			removeDBFiles(tmp)
			ev.Failed, ev.Err = true, err.Error()
		}
	}()
	raw, err := os.ReadFile(filepath.Join(diffDir, "state.json"))
	if err != nil {
		return ev, nil, fmt.Errorf("读取旧比对数据失败: %w", err)
	}
	var st storeState
	if err = json.Unmarshal(raw, &st); err != nil {
		return ev, nil, fmt.Errorf("旧比对数据 state.json 无法解析: %w", err)
	}
	bdir, err := os.MkdirTemp(dataDir, "migrate-backup-"+now.Format("20060102-150405")+"-")
	if err != nil {
		return ev, nil, fmt.Errorf("创建迁移备份目录失败: %w", err)
	}
	ev.BackupDir = bdir
	for _, name := range []string{"state.json", "config.json"} {
		b, rerr := os.ReadFile(filepath.Join(diffDir, name))
		if rerr != nil {
			continue
		}
		dst := filepath.Join(bdir, name)
		if err = os.WriteFile(dst, b, 0o444); err != nil {
			return ev, nil, fmt.Errorf("写迁移备份失败: %w", err)
		}
	}
	removeDBFiles(tmp)
	if db, err = vrdb.Open(tmp); err != nil {
		return ev, nil, err
	}
	if err = stage("import"); err != nil {
		return ev, nil, err
	}
	if err = writeStateDB(db, st); err != nil {
		return ev, nil, fmt.Errorf("导入比对数据失败: %w", err)
	}
	if err = stage("verify"); err != nil {
		return ev, nil, err
	}
	back, err := loadStateDB(db)
	if err != nil {
		return ev, nil, fmt.Errorf("核对迁移结果失败: %w", err)
	}
	if !bytes.Equal(canonicalState(back), canonicalState(st)) {
		return ev, nil, errors.New("核对迁移结果失败：导入后的内容与 state.json 不一致")
	}
	if _, err = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return ev, nil, err
	}
	db.Close()
	db = nil
	if err = stage("rename"); err != nil {
		return ev, nil, err
	}
	if err = os.Rename(tmp, dbPath); err != nil {
		return ev, nil, fmt.Errorf("启用 vr.db 失败: %w", err)
	}
	removeDBFiles(tmp)
	if db, err = vrdb.Open(dbPath); err != nil {
		return ev, nil, err
	}
	ev.Snapshots, ev.Cards = len(back.Snapshots), len(back.Cards)
	ev.Reports = countReports(diffDir)
	return ev, db, nil
}

func countReports(diffDir string) int {
	m, _ := filepath.Glob(filepath.Join(diffDir, "reports", "*.json.gz"))
	return len(m)
}
