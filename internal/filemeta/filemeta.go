// Package filemeta stores per-file uploader metadata
// (plan-0.8.0 §13.9 item 7): which person uploaded each file in the
// storage root, frozen at upload time per §13.4.
//
// Storage design (decided in M2.5, per the §13.9 implementation
// note):
//   - One JSON file <data_dir>/filemeta.json mapping a storage-
//     relative path ("批次/类型/版本文件夹/文件") to the uploader's
//     frozen identity {user_id, login, name, ip, at}.
//   - Only web uploads get an entry. Files copied into the storage
//     root with Explorer or a copy tool have NO entry; the file list
//     renders their uploader as "—".
//   - The store is written by the serving process only (uploads and
//     deletes are web operations), so a plain mutex + atomic rename
//     suffices — no cross-process lock like users.json needs.
//
// Follow rules (plan-0.8.0 §11 M3, M2.5 review S5 — completed
// in M3; M2.5 landed only the store and the delete migration):
//   - Keys are normalized by Windows rules: NFC + case-folded, so a
//     rename that only changes case or normalization form still
//     finds its entry (on Windows those are the same file anyway).
//   - Rename / move of a file or folder migrates every key at or
//     below the old prefix in ONE atomic save (batch writes are
//     never persisted half-migrated).
//   - Trash keys carry the trash item's unique session ID
//     ("trash/<session>/<rel>"), so deleting the same path twice
//     never lets the two copies' metadata overwrite each other.
//   - Recognition is double-checked: an entry is only trusted as a
//     file's uploader when the file's CURRENT size and modification
//     time both equal the values stamped at record time — a file
//     silently replaced through Explorer under the same name does
//     not inherit the previous file's uploader. Entries written
//     before size/mod stamping existed carry zeros and are accepted
//     unverified (nothing better is knowable for them).
package filemeta

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"

	"version-relay/internal/atomicfile"
	"version-relay/internal/users"
)

// Entry is the frozen uploader identity for one file, plus the
// size / modification time the file had when the entry was
// recorded (the S5 double-check values; zero on legacy entries).
type Entry struct {
	UserID      string    `json:"user_id,omitempty"`
	Login       string    `json:"login"`
	Name        string    `json:"name,omitempty"`
	IP          string    `json:"ip,omitempty"`
	At          time.Time `json:"at"`
	Size        int64     `json:"size,omitempty"`
	ModUnixNano int64     `json:"mod_unix_nano,omitempty"`
}

// Display is the uploader's display name (name, falling back to
// login for entries written before names existed).
func (e Entry) Display() string {
	if e.Name != "" {
		return e.Name
	}
	return e.Login
}

// Operator converts the entry back to a users.Operator.
func (e Entry) Operator() users.Operator {
	return users.Operator{UserID: e.UserID, Login: e.Login, Name: e.Name, IP: e.IP}
}

type fileData struct {
	Entries map[string]Entry `json:"entries"`
}

// foldKey normalizes a storage-relative key by Windows rules: NFC
// first, then Unicode case folding (strings.ToUpper is the closest
// standard-library fold; the storage layer already refuses creating
// case-variant siblings, so collisions here mean "same file").
func foldKey(rel string) string {
	return strings.ToUpper(norm.NFC.String(rel))
}

// Store is the filemeta.json handle.
type Store struct {
	path string

	mu      sync.Mutex
	entries map[string]Entry // keyed by foldKey(rel)
}

// Open loads (or lazily creates) the metadata file at path. Keys
// written before the S5 normalization are re-folded in memory on
// load (and persisted folded on the next save).
func Open(path string) (*Store, error) {
	s := &Store{path: path, entries: map[string]Entry{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("读取文件元数据 %s 失败: %w", path, err)
	}
	if len(data) > 0 {
		var fd fileData
		if err := json.Unmarshal(data, &fd); err != nil {
			return nil, fmt.Errorf("解析文件元数据 %s 失败: %w", path, err)
		}
		for k, e := range fd.Entries {
			s.entries[foldKey(k)] = e
		}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	keys := make([]string, 0, len(s.entries))
	for k := range s.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fd := fileData{Entries: make(map[string]Entry, len(s.entries))}
	for _, k := range keys {
		fd.Entries[k] = s.entries[k]
	}
	data, err := json.MarshalIndent(fd, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("写文件元数据失败: %w", err)
	}
	if err := atomicfile.Replace(tmp, s.path); err != nil {
		return fmt.Errorf("替换文件元数据失败: %w", err)
	}
	return nil
}

// Record stores (or replaces) the uploader identity for rel,
// stamping the file's size and modification time for the S5
// double-check.
func (s *Store) Record(rel string, op users.Operator, size int64, mod time.Time, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := Entry{UserID: op.UserID, Login: op.Login, Name: op.Name, IP: op.IP, At: at, Size: size}
	if !mod.IsZero() {
		e.ModUnixNano = mod.UnixNano()
	}
	s.entries[foldKey(rel)] = e
	return s.saveLocked()
}

// Get returns the uploader entry for rel; ok=false means the file
// has no recorded uploader (e.g. copied in via Explorer → "—").
// Get does NOT verify size/mod — use Lookup for display trust.
func (s *Store) Get(rel string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[foldKey(rel)]
	return e, ok
}

// Lookup is Get plus the S5 recognition rule: the entry is only
// returned when the file's current size and modification time both
// match the stamped values, so a same-named replacement file does
// not inherit the previous file's uploader. Legacy entries (no
// stamped values) are returned unverified.
func (s *Store) Lookup(rel string, size int64, mod time.Time) (Entry, bool) {
	e, ok := s.Get(rel)
	if !ok {
		return e, false
	}
	if e.ModUnixNano == 0 && e.Size == 0 {
		return e, true // legacy entry: nothing to check against
	}
	if e.Size != size || e.ModUnixNano != mod.UnixNano() {
		return Entry{}, false
	}
	return e, true
}

// Move renames an entry (and any entries below it, for folders)
// from src to dst, following the file it describes. All matching
// keys migrate in one atomic save.
func (s *Store) Move(src, dst string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fsrc, fdst := foldKey(src), foldKey(dst)
	changed := false
	for k, e := range s.entries {
		if k == fsrc || strings.HasPrefix(k, fsrc+"/") {
			delete(s.entries, k)
			s.entries[fdst+k[len(fsrc):]] = e
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked()
}

// Delete drops the entry for rel (and any below it).
func (s *Store) Delete(rel string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	frel := foldKey(rel)
	changed := false
	for k := range s.entries {
		if k == frel || strings.HasPrefix(k, frel+"/") {
			delete(s.entries, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked()
}

// TrashKey builds the trash-side key for rel under one trash item:
// the trash session ID (the timestamped session folder name) makes
// every deletion's keys unique (S5).
func TrashKey(session, rel string) string { return "trash/" + session + "/" + rel }

// ToTrash moves rel's entries under the trash key prefix of one
// trash item (delete follow rule); FromTrash moves them back
// (restore). Whole-batch deletes ride the same prefix migration.
func (s *Store) ToTrash(session, rel string) error {
	return s.Move(rel, TrashKey(session, rel))
}
func (s *Store) FromTrash(session, rel string) error {
	return s.Move(TrashKey(session, rel), rel)
}

// DropTrash forgets one trash item's entries for good (trash purge
// or empty).
func (s *Store) DropTrash(session, rel string) error { return s.Delete(TrashKey(session, rel)) }

// DropTrashSession forgets every entry of one trash session folder.
func (s *Store) DropTrashSession(session string) error { return s.Delete("trash/" + session) }

// FoldKey exposes the store's key normalization (Windows rules:
// NFC + case-folded) so callers can build keep-sets in the same key
// space, e.g. for PruneMissing.
func FoldKey(rel string) string { return foldKey(rel) }

// PruneMissing drops every entry whose folded key keep() rejects
// (S5 orphan cleanup): files deleted out-of-band (Explorer) and
// trash items physically removed by the retention cleanup leave
// entries with no corresponding file; the §14.2 calibration pass
// calls this with a keep-set walked from the storage root and the
// trash area, so the store cannot accumulate stale entries
// forever. The prune persists in ONE atomic save.
func (s *Store) PruneMissing(keep func(foldedKey string) bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.entries {
		if !keep(k) {
			delete(s.entries, k)
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return n, nil
}

// Len reports the entry count (tests/diagnostics).
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}
