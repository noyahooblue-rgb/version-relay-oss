package web

// N9-03: startup cleanup of orphan .tmp files inside storage.data_dir.
//
// Only regular files inside this service's data_dir whose names strictly
// match VersionRelay's own atomic-write .tmp naming patterns are removed.
// Every removal writes one audit record (with a relative path under
// data_dir, obeying G2). Files that do not match the service's naming
// rules — as well as directories, symlinks, and anything outside data_dir
// — are left untouched.

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	// Exact root-level state .tmp filenames created by this service inside data_dir.
	knownRootTmpFiles = map[string]bool{
		"users.json.tmp":          true,
		"sessions.json.tmp":       true,
		"filemeta.json.tmp":       true,
		"space.json.tmp":          true,
		"hashcache.db.tmp":        true,
		"trash-index.json.tmp":    true,
		"jfrog-targets.json.tmp":  true,
		"jfrog-rechecks.json.tmp": true,
		"access-policy.json.tmp":  true,
	}

	// <data_dir>/seals/<64-hex>.checks.json.tmp or <64-hex>.json.tmp
	reSealTmpFile = regexp.MustCompile(`^[0-9a-f]{64}(\.checks)?\.json(\.bak)?\.tmp$`)

	// <data_dir>/jfrog-tasks/<32-hex>.json.tmp
	reTaskTmpFile   = regexp.MustCompile(`^[0-9a-f]{32}\.json\.tmp$`)
	rePkgIdxTmpFile = regexp.MustCompile(`^[0-9a-f]{64}\.json\.gz\.tmp$`)
)

// cleanOrphanTmpFiles removes leftover service .tmp files under data_dir
// at startup (while holding the exclusive instance lock) and records one
// audit entry per removed file.
func (s *Server) cleanOrphanTmpFiles() int {
	if s == nil || s.cfg == nil || s.cfg.Storage.DataDir == "" {
		return 0
	}
	dataDir := s.cfg.Storage.DataDir

	type scanTarget struct {
		subDir string // "" for data_dir root, otherwise single-level child dir
		match  func(name string) bool
	}
	targets := []scanTarget{
		{subDir: "", match: func(name string) bool { return knownRootTmpFiles[name] }},
		{subDir: "seals", match: reSealTmpFile.MatchString},
		{subDir: "jfrog-tasks", match: reTaskTmpFile.MatchString},
		{subDir: "pkgindex", match: rePkgIdxTmpFile.MatchString},
		{subDir: "diff", match: func(name string) bool { return name == "config.json.tmp" || name == "state.json.tmp" }},
		{subDir: filepath.Join("diff", "snapshots"), match: func(name string) bool { return strings.HasSuffix(name, ".json.gz.tmp") }},
		{subDir: filepath.Join("diff", "reports"), match: func(name string) bool { return strings.HasSuffix(name, ".json.gz.tmp") }},
	}

	removed := 0
	for _, tgt := range targets {
		dir := dataDir
		if tgt.subDir != "" {
			dir = filepath.Join(dataDir, tgt.subDir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			name := e.Name()
			if !tgt.match(name) {
				continue
			}
			// Never remove directories or symlinks — only regular files.
			if !e.Type().IsRegular() {
				continue
			}
			full := filepath.Join(dir, name)
			rel := name
			if tgt.subDir != "" {
				rel = tgt.subDir + "/" + name
			}
			if err := os.Remove(full); err != nil {
				if !os.IsNotExist(err) {
					log.Printf("tmpclean: 清理孤儿临时文件失败 (%s): %v", rel, err)
				}
				continue
			}
			removed++
			s.auditOp("-", "-", "启动清理孤儿临时文件", rel, "已清理")
		}
	}
	return removed
}
