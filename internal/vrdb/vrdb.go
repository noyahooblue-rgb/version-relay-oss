// Package vrdb opens the service's embedded SQLite database
// <data_dir>/vr.db (design-rc5-field-fixes §12.1): pure Go
// (modernc.org/sqlite, no CGO, the single exe stays single), WAL
// journal, synchronous=NORMAL, busy_timeout=5000, foreign keys on.
// Only the service process opens it for writing; command-line tools
// read it (export-legacy, diff-fsck) while the service is stopped.
//
// Schema v1 holds the diff metadata that used to live in
// diff/state.json. Users, permissions, seals, audit, JFrog task
// ledgers and configuration stay in their own files (§12.2).
package vrdb

import (
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// FileName is the database file name inside data_dir.
const FileName = "vr.db"

// SchemaVersion is stored in PRAGMA user_version.
const SchemaVersion = 1

const dsnPragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"

// fileURI turns a file path into a SQLite "file:" URI with every path
// segment percent-escaped, so a data_dir holding '#', '?' or '%' can
// neither cut the pragmas off nor name a different file (review P2-5b).
// Windows "C:\a\b" becomes "file:///C:/a/b".
func fileURI(path, query string) string {
	p := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" && !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if i == 1 && filepath.VolumeName(path) != "" && strings.HasSuffix(seg, ":") {
			continue // drive letter "C:" stays as is
		}
		segs[i] = url.PathEscape(seg)
	}
	p = strings.Join(segs, "/")
	if strings.HasPrefix(p, "/") {
		p = "//" + p
	}
	return "file:" + p + "?" + query
}

const schemaV1 = `
CREATE TABLE IF NOT EXISTS meta(
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS snapshots(
  id          TEXT PRIMARY KEY,
  ord         INTEGER NOT NULL,
  seq         INTEGER NOT NULL,
  version_rel TEXT NOT NULL,
  chain_key   TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  meta        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS snapshots_version ON snapshots(version_rel);
CREATE INDEX IF NOT EXISTS snapshots_chain   ON snapshots(chain_key, seq);
CREATE TABLE IF NOT EXISTS cards(
  version_rel TEXT PRIMARY KEY,
  card        TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS chain_baselines(
  chain_key   TEXT PRIMARY KEY,
  snapshot_id TEXT NOT NULL
);
-- Filled from batch 3 on (reference-counted blob GC, §12.2).
CREATE TABLE IF NOT EXISTS blobs(
  sha256       TEXT PRIMARY KEY,
  size         INTEGER NOT NULL,
  ref_count    INTEGER NOT NULL DEFAULT 0,
  pinned_until INTEGER NOT NULL DEFAULT 0
);
`

// Open opens (creating if needed) the database at path and brings
// its schema to SchemaVersion. A database written by a NEWER schema
// is refused rather than guessed at.
func Open(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", fileURI(path, dsnPragmas))
	if err != nil {
		return nil, fmt.Errorf("打开 %s 失败: %w", FileName, err)
	}
	var ver int
	if err := db.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		db.Close()
		return nil, fmt.Errorf("读取 %s 版本失败: %w", FileName, err)
	}
	if ver > SchemaVersion {
		db.Close()
		return nil, fmt.Errorf("%s 由更新版本的程序写入（库版本 %d，本程序支持 %d），请先回退数据或升级程序", FileName, ver, SchemaVersion)
	}
	if _, err := db.Exec(schemaV1); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化 %s 失败: %w", FileName, err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// OpenReadOnly opens an existing database for inspection only
// (diff-fsck): mode=ro, query_only, no schema creation and no version
// stamp, so a check can never change the file it checks.
func OpenReadOnly(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", fileURI(path, "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(ON)"))
	if err != nil {
		return nil, fmt.Errorf("打开 %s 失败: %w", FileName, err)
	}
	var ver int
	if err := db.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		db.Close()
		return nil, fmt.Errorf("读取 %s 版本失败: %w", FileName, err)
	}
	if ver != SchemaVersion {
		db.Close()
		return nil, fmt.Errorf("%s 库版本 %d，本程序支持 %d", FileName, ver, SchemaVersion)
	}
	return db, nil
}

// JournalMode reports the database's journal mode ("wal" expected).
func JournalMode(db *sql.DB) string {
	var m string
	_ = db.QueryRow("PRAGMA journal_mode").Scan(&m)
	return m
}

// IntegrityCheck runs PRAGMA integrity_check; nil means "ok".
func IntegrityCheck(db *sql.DB) []string {
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		return []string{err.Error()}
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil && s != "ok" {
			out = append(out, s)
		}
	}
	return out
}
