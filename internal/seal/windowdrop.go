package seal

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"version-relay/internal/hashman"
	"version-relay/internal/users"
)

// Deleting a locked version inside an open unseal window (0.9.1).
//
// An append window keeps every version that existed at unseal time
// locked. Before 0.9.1 that also made them undeletable until the layer
// was sealed again. A system admin may now delete one of them: the web
// layer moves the folder into the trash and calls DropLocked, which
// takes exactly that folder out of the window's baseline. Every other
// locked folder stays read-only and is still compared with its digest
// at the reseal. Restoring the folder from the same trash session puts
// it back into the baseline (Relock).

var (
	ErrNotLockedFolder  = errors.New("该版本不是解封窗口内锁定的版本")
	ErrLayerHasVersions = errors.New("类型层下仍有版本，不能按空层处理")
	ErrLayerHeld        = errors.New("该类型层有没收尾的删除或恢复")
)

// Hold stops a layer whose record could not be brought in line with
// the disk after a delete or restore: no seal, upload, delete or
// restore until it is finished (at the next start, from its journal).
// Without this an old version could sit in the layer unlocked, be
// changed, and then be sealed as if it were new.
func (s *Store) Hold(layer, why string) {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if s.holds == nil {
		s.holds = map[string]string{}
	}
	s.holds[layer] = why
}

// Unhold lets a finished layer go on.
func (s *Store) Unhold(layer string) {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	delete(s.holds, layer)
}

// Held returns the reason given to Hold, or "".
func (s *Store) Held(layer string) string {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	return s.holds[layer]
}

// LocksFolder reports whether name is a version the window keeps
// locked (the target of a delete window is not).
func (g *UnsealGuard) LocksFolder(name string) bool { return g != nil && g.lockedName(name) }

// DroppedBySession finds the folder deleted into a trash session.
func (g *UnsealGuard) DroppedBySession(session string) (DroppedFolder, bool) {
	if g == nil || session == "" {
		return DroppedFolder{}, false
	}
	for _, d := range g.Dropped {
		if d.Session == session {
			return d, true
		}
	}
	return DroppedFolder{}, false
}

// SetFolderReadOnly toggles the read-only attribute on every file of a
// version folder (best effort). abs is where the folder is now: in the
// layer or in the trash.
func (s *Store) SetFolderReadOnly(abs, verRel string, ro bool) {
	entries, err := hashman.Collect(abs, "")
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = s.setReadOnlyKeep(e.Abs, verRel+"/"+e.Rel, ro)
	}
}

// FolderMatches reads the folder at abs again and reports whether its
// content is what want recorded. The hash cache is not used: the
// answer decides whether a folder may be locked again.
func (s *Store) FolderMatches(abs, verRel string, want DroppedFolder) (bool, error) {
	fi, err := os.Stat(abs)
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, nil
	}
	entries, err := hashman.Collect(abs, "")
	if err != nil {
		return false, err
	}
	var kept []ManifestEntry
	for _, e := range entries {
		if e.Rel == s.manifestName {
			continue // same exclusion as collectLayer
		}
		kept = append(kept, ManifestEntry{Rel: e.Rel, Size: e.Size, Abs: e.Abs})
	}
	if want.WasEmpty {
		return len(kept) == 0, nil
	}
	if len(kept) != want.FileCount {
		return false, nil
	}
	for i := range kept {
		if err := s.hashOne(sealJob{&kept[i], verRel + "/" + kept[i].Rel}, true); err != nil {
			return false, err
		}
	}
	return Digest(kept) == want.Digest, nil
}

// openWindow loads the record of a layer that is inside an unseal
// window. The caller holds the layer lock.
func (s *Store) openWindow(rel string) (*LayerRecord, error) {
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.State != StateUnsealed || rec.Guard == nil {
		return nil, fmt.Errorf("类型层不在解封窗口内: %s", rel)
	}
	return rec, nil
}

// DropLocked takes one locked version folder out of the window's
// baseline after it moved into the trash session. Calling it again for
// the same session changes nothing.
func (s *Store) DropLocked(rel, folder, session string, op users.Operator) error {
	unlock := s.locks.Lock(rel)
	defer unlock()
	rec, err := s.openWindow(rel)
	if err != nil {
		return err
	}
	g := rec.Guard
	if _, done := g.DroppedBySession(session); done {
		return nil
	}
	if session == "" || !g.lockedName(folder) {
		return fmt.Errorf("%w: %s", ErrNotLockedFolder, folder)
	}
	d := DroppedFolder{FolderDigest: FolderDigest{Name: folder}, Session: session, By: op.Login, At: time.Now()}
	locked := make([]FolderDigest, 0, len(g.Locked))
	found := false
	for _, f := range g.Locked {
		if f.Name == folder {
			d.FolderDigest, found = f, true
			continue
		}
		locked = append(locked, f)
	}
	var empty []string
	for _, n := range g.LockedEmpty {
		if n == folder {
			d.WasEmpty = !found
			continue
		}
		empty = append(empty, n)
	}
	g.Locked, g.LockedEmpty = locked, empty
	g.Dropped = append(g.Dropped, d)
	if err := s.saveLayerRecord(rec); err != nil {
		return err
	}
	s.DropLayerChecks(rel)
	s.Invalidate(rel)
	_ = s.appendHistory(rel, HistoryEvent{At: d.At, Action: "window_delete", User: op.Login,
		UserID: op.UserID, Name: op.Name, IP: op.IP, Folder: folder,
		Detail: "解封窗口内删除旧版本，其他旧版本继续锁定"})
	return nil
}

// Relock puts a folder restored from its trash session back into the
// window's baseline with the digest it had. Calling it again for the
// same session changes nothing.
func (s *Store) Relock(rel, folder, session string, op users.Operator) error {
	unlock := s.locks.Lock(rel)
	defer unlock()
	rec, err := s.openWindow(rel)
	if err != nil {
		return err
	}
	g := rec.Guard
	d, ok := g.DroppedBySession(session)
	if !ok {
		if g.lockedName(folder) {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrNotLockedFolder, folder)
	}
	if d.Name != folder {
		return fmt.Errorf("%w: %s", ErrNotLockedFolder, folder)
	}
	if d.WasEmpty {
		g.LockedEmpty = append(g.LockedEmpty, d.Name)
		sort.Strings(g.LockedEmpty)
	} else {
		g.Locked = append(g.Locked, d.FolderDigest)
		sort.Slice(g.Locked, func(i, j int) bool { return g.Locked[i].Name < g.Locked[j].Name })
	}
	var rest []DroppedFolder
	for _, x := range g.Dropped {
		if x.Session != session {
			rest = append(rest, x)
		}
	}
	g.Dropped = rest
	if err := s.saveLayerRecord(rec); err != nil {
		return err
	}
	s.DropLayerChecks(rel)
	s.Invalidate(rel)
	_ = s.appendHistory(rel, HistoryEvent{At: time.Now(), Action: "window_restore", User: op.Login,
		UserID: op.UserID, Name: op.Name, IP: op.IP, Folder: folder,
		Detail: "从回收区恢复本次解封窗口内删除的旧版本，已重新锁定"})
	return nil
}

// UnsealModeOf returns the open window's mode ("" when none is open).
func (s *Store) UnsealModeOf(rel string) string {
	rec := s.LayerRecordOf(rel)
	if rec == nil || rec.State != StateUnsealed || rec.Guard == nil {
		return ""
	}
	return rec.Guard.Mode
}

// LockedInWindow reports whether pathRel is a version folder the open
// window of its layer keeps locked.
func (s *Store) LockedInWindow(pathRel string) bool {
	layer, ok := GoverningLayer(pathRel)
	if !ok || layer == pathRel {
		return false
	}
	rec := s.LayerRecordOf(layer)
	return rec != nil && rec.State == StateUnsealed &&
		rec.Guard.LocksFolder(strings.TrimPrefix(pathRel, layer+"/"))
}
