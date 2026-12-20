package diffstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
)

// rc5 batch 3c (design-rc5-field-fixes §2.2(1)): pre-delete capture
// registry. A deletion that moves version folders into the trash
// writes one entry per trash session into diff/pending_capture/; the
// service captures every version folder of that session from the
// trash copy and removes the entry. Until then the session is busy:
// emptying the trash and the retention purge skip it. An entry is a
// small JSON file written with rename, so the `cleanup -confirm`
// process can register without touching the diff database.

// PendingMaxAttempts failed captures release a session for good.
const PendingMaxAttempts = 3

// PendingCapture is one registration.
type PendingCapture struct {
	Session      string `json:"session"`
	Scope        string `json:"scope"` // the deleted path, relative to the storage root
	RegisteredAt int64  `json:"registered_at"`
	Attempts     int    `json:"attempts"`
	LastError    string `json:"last_error,omitempty"`
}

var (
	pendingMu        sync.Mutex
	pendingSessionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]*$`)
)

func pendingDir(diffDir string) string { return filepath.Join(diffDir, "pending_capture") }

func pendingFile(diffDir, session string) string {
	return filepath.Join(pendingDir(diffDir), session+".json")
}

func writePending(diffDir string, p PendingCapture) error {
	dir := pendingDir(diffDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, _ := json.Marshal(p)
	f, err := os.CreateTemp(dir, ".reg-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(raw)
	if serr := f.Sync(); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(f.Name())
		return werr
	}
	// atomicfile.Replace retries the sharing violations Windows gives a
	// rename while a reader holds the target (antigravity P2, 12-10).
	if err := atomicfile.Replace(f.Name(), pendingFile(diffDir, p.Session)); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}

// RegisterPendingCapture records that trash session holds version
// folders deleted from scope. diffDir is <data_dir>/diff.
func RegisterPendingCapture(diffDir, session, scope string) error {
	if !pendingSessionRe.MatchString(session) || strings.Contains(session, "..") {
		return errors.New("回收区会话号不合法")
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	return writePending(diffDir, PendingCapture{Session: session, Scope: scope, RegisteredAt: time.Now().Unix()})
}

func readPending(path string) (PendingCapture, bool) {
	var p PendingCapture
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &p) != nil || !pendingSessionRe.MatchString(p.Session) {
		return p, false
	}
	return p, true
}

// PendingCaptures lists the registrations, oldest first. An entry that
// does not parse is removed (it cannot name a session to protect).
func (s *Store) PendingCaptures() []PendingCapture {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	files, _ := filepath.Glob(filepath.Join(pendingDir(s.dir), "*.json"))
	var out []PendingCapture
	for _, f := range files {
		p, ok := readPending(f)
		if !ok || filepath.Base(f) != p.Session+".json" {
			_ = os.Remove(f)
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RegisteredAt != out[j].RegisteredAt {
			return out[i].RegisteredAt < out[j].RegisteredAt
		}
		return out[i].Session < out[j].Session
	})
	return out
}

// PendingBusy reports whether a trash session still waits for its
// pre-delete capture.
func (s *Store) PendingBusy(session string) bool {
	if !pendingSessionRe.MatchString(session) {
		return false
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	_, ok := readPending(pendingFile(s.dir, session))
	return ok
}

// FailPending counts one failed capture and returns the attempts so
// far; at PendingMaxAttempts the registration is dropped (released).
func (s *Store) FailPending(session, msg string) int {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	path := pendingFile(s.dir, session)
	p, ok := readPending(path)
	if !ok {
		return PendingMaxAttempts
	}
	p.Attempts++
	p.LastError = msg
	if p.Attempts >= PendingMaxAttempts || writePending(s.dir, p) != nil {
		_ = os.Remove(path)
	}
	return p.Attempts
}

// DonePending drops a registration (capture done, or nothing left to
// capture).
func (s *Store) DonePending(session string) {
	if !pendingSessionRe.MatchString(session) {
		return
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	_ = os.Remove(pendingFile(s.dir, session))
}

// MarkSourceDeleted sets (deleted) or clears (restored) source_deleted_at
// on the snapshots of a version that are not recycled.
func (s *Store) MarkSourceDeleted(versionRel string, deleted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := int64(0)
	if deleted {
		at = s.clock().Unix()
	}
	changed := false
	for i := range s.state.Snapshots {
		m := &s.state.Snapshots[i]
		if m.VersionRel != versionRel || recycled(*m) {
			continue
		}
		if (deleted && m.SourceDeletedAt == 0) || (!deleted && m.SourceDeletedAt != 0) {
			m.SourceDeletedAt = at
			changed = true
		}
	}
	if changed {
		_ = s.saveStateLocked()
	}
}

// HasLiveSnapshot reports whether a version has a current snapshot
// (not superseded, not recycled).
func (s *Store) HasLiveSnapshot(versionRel string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Snapshots {
		if m.VersionRel == versionRel && !m.Superseded && !recycled(m) {
			return true
		}
	}
	return false
}

// ProductionFor reports whether a snapshot of the version that is still
// in place carries the 已上生产 mark. Snapshots of a deleted upload
// (source_deleted_at set) do not count, so a same-name version uploaded
// again does not inherit the old mark; restoring the deleted version
// clears source_deleted_at and brings the mark back.
func (s *Store) ProductionFor(versionRel string) bool {
	for _, m := range s.ListSnapshotsAll("", true) {
		if m.VersionRel == versionRel && m.Production && m.LayerType == LayerFormal && m.SourceDeletedAt == 0 {
			return true
		}
	}
	return false
}
