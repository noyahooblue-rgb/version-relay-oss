// Package store resolves storage-root-relative paths safely.
//
// Implements plan §4.4 (path security, shared by all read/write paths) and
// §3.4 (hidden/service files are invisible to browse/download):
//   - per-segment validation: no absolute paths, drive letters, UNC, "..",
//     "." or empty segments; no Windows-illegal characters < > : " | ? *
//     (colon is rejected unconditionally, which also kills NTFS ADS forms
//     like "a.txt:stream"), no control characters, no backslash separators;
//   - Windows reserved names (CON/PRN/AUX/NUL/COM1-9/LPT1-9) rejected
//     case-insensitively, including extension forms ("CON.txt");
//   - segments ending in a space or a dot are rejected (Windows would
//     silently strip them, enabling bypasses);
//   - every existing component of the resolved path is checked for reparse
//     points (symlinks on unix; symlink/junction reparse points on
//     Windows) and rejected outright — all types, all targets;
//   - the fully resolved real path must sit inside the storage root:
//     case-insensitive prefix comparison on Windows, and it must end on a
//     separator boundary so a sibling like "root_evil" cannot pass.
package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	// ErrInvalid marks a path that violates a §4.4 rule (HTTP 400).
	ErrInvalid = errors.New("路径不合法")
	// ErrNotFound marks paths the service pretends do not exist (HTTP 404):
	// missing entries and hidden (dot-prefixed) segments.
	ErrNotFound = errors.New("路径不存在")
	// ErrForbidden marks reparse-point escapes (HTTP 403).
	ErrForbidden = errors.New("路径被拒绝")
)

// Store anchors all resolution at a storage root directory.
type Store struct {
	root     string // as configured (absolute, cleaned)
	rootReal string // symlink-resolved root
}

// New validates the root and pre-resolves its real path.
func New(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("存储根路径无效: %w", err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("存储根 %s 不可访问: %w", abs, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("存储根 %s 不是目录", abs)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("解析存储根真实路径失败: %w", err)
	}
	return &Store{root: abs, rootReal: real}, nil
}

// Root returns the resolved real storage root.
func (s *Store) Root() string { return s.rootReal }

// ConfiguredRoot returns the storage root as configured (absolute,
// cleaned, NOT symlink-resolved). On Windows the two forms differ
// whenever the configured path rides an 8.3 short name or a symlink
// (e.g. %TEMP% on CI runners): text produced from the configured
// form must be matched against this one, not Root().
func (s *Store) ConfiguredRoot() string { return s.root }

var reservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// ValidateSegment checks one path segment against §4.4 rules 1–3.
func ValidateSegment(seg string) error {
	if seg == "" {
		return fmt.Errorf("%w: 路径段为空", ErrInvalid)
	}
	if seg == "." || seg == ".." {
		return fmt.Errorf("%w: 不允许的路径段 %q", ErrInvalid, seg)
	}
	for _, r := range seg {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: 路径段含控制字符", ErrInvalid)
		}
		switch r {
		case '<', '>', ':', '"', '|', '?', '*', '\\', '/':
			return fmt.Errorf("%w: 路径段含非法字符 %q", ErrInvalid, string(r))
		}
	}
	if strings.HasSuffix(seg, " ") || strings.HasSuffix(seg, ".") {
		return fmt.Errorf("%w: 路径段 %q 以空格或点结尾", ErrInvalid, seg)
	}
	base := seg
	if i := strings.IndexByte(seg, '.'); i >= 0 {
		base = seg[:i]
	}
	if reservedNames[strings.ToUpper(base)] {
		return fmt.Errorf("%w: 路径段 %q 是 Windows 保留名", ErrInvalid, seg)
	}
	return nil
}

// IsHidden reports whether any segment is dot-prefixed (§3.4: such entries
// are invisible to browse/download and answered 404).
func IsHidden(segs []string) bool {
	for _, seg := range segs {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// SplitRel splits a slash-separated relative path (as used in URLs and
// query parameters) into validated segments. "" yields no segments (root).
// Absolute paths, drive letters and UNC prefixes are rejected up front.
func SplitRel(rel string) ([]string, error) {
	if rel == "" {
		return nil, nil
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
		return nil, fmt.Errorf("%w: 不允许绝对路径", ErrInvalid)
	}
	if len(rel) >= 2 && rel[1] == ':' {
		return nil, fmt.Errorf("%w: 不允许盘符路径", ErrInvalid)
	}
	rel = strings.TrimRight(rel, "/")
	if rel == "" {
		return nil, nil
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if err := ValidateSegment(p); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

// IsReparsePoint exposes the reparse-point check for the cleanup
// scanner (disposition D42): link-type directories must be excluded
// from cleanup enumeration under exactly the same rule the store
// applies to browsing (§4.4.5), not a second hand-rolled one.
func IsReparsePoint(fi os.FileInfo) bool { return isReparsePoint(fi) }

// Resolve maps validated segments to an absolute filesystem path and proves
// it stays inside the storage root. The target need not exist; every
// existing component is reparse-checked, and if the target itself exists
// its real path must satisfy the in-root prefix rule.
func (s *Store) Resolve(segs []string) (string, error) {
	abs := s.rootReal
	// Reparse-check each existing component as we descend.
	for _, seg := range segs {
		abs = filepath.Join(abs, seg)
		fi, err := os.Lstat(abs)
		if err != nil {
			if os.IsNotExist(err) {
				// Remaining segments cannot exist either; still return
				// the lexical path (callers stat and 404 as needed).
				continue
			}
			return "", fmt.Errorf("访问路径失败: %w", err)
		}
		if isReparsePoint(fi) {
			return "", fmt.Errorf("%w: 路径经过重解析点 %q", ErrForbidden, seg)
		}
	}
	if _, err := os.Stat(abs); err == nil {
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", fmt.Errorf("解析真实路径失败: %w", err)
		}
		if !WithinRoot(s.rootReal, real) {
			return "", fmt.Errorf("%w: 真实路径越出存储根", ErrForbidden)
		}
		return real, nil
	}
	return abs, nil
}

// WithinRoot reports whether target equals root or sits under it on a
// separator boundary. Comparison is case-insensitive on Windows (§4.4.5).
func WithinRoot(root, target string) bool {
	if runtime.GOOS == "windows" {
		if strings.EqualFold(target, root) {
			return true
		}
		return strings.HasPrefix(strings.ToLower(target), strings.ToLower(root)+`\`)
	}
	if target == root {
		return true
	}
	return strings.HasPrefix(target, root+string(os.PathSeparator))
}
