package web

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"version-relay/internal/diffstore"
	"version-relay/internal/ioprio"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// rc5 batch 3c (design-rc5-field-fixes §2.2(1)): capture before
// delete, trash busy protection, capture after restore.
//
// Every deletion that moves a version folder (or a layer, batch or
// project holding version folders) out of the storage root claims its
// trash session, registers it in diff/pending_capture/ and only then
// moves the tree. The pending loop captures each version folder from
// the trash copy (source pre_delete, reused when the current snapshot
// already has the same content) and marks the source deleted. Until
// that is done the session is busy: emptying the trash and the
// retention purge skip it. Three failed attempts release it with an
// audit record.

// pendingManual stops the background loop from processing
// registrations; web tests set it and call processPendingCaptures
// themselves.
var pendingManual atomic.Bool

// preDeleteCapture captures one version folder from its trash copy. A
// seam for tests.
var preDeleteCapture = func(s *Server, verRel, abs string) error {
	if diffstore.IsFeatureVersionRel(verRel) {
		// rc6 B1: 功能版本 are not captured; only flag old snapshots.
		s.diffs.MarkSourceDeleted(verRel, true)
		return nil
	}
	digest, err := diffstore.ComputeFolderDigest(abs)
	if err != nil {
		return err
	}
	if _, _, err := s.diffs.CaptureFolderDigest(verRel, abs, "pre_delete", digest); err != nil {
		return err
	}
	s.diffs.MarkSourceDeleted(verRel, true)
	return nil
}

func relDepth(rel string) int {
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return 0
	}
	return strings.Count(rel, "/") + 1
}

func (s *Server) diffDir() string { return filepath.Join(s.cfg.Storage.DataDir, "diff") }

// moveIntoTrashSession is a seam for fault-injection tests (rc6 B5 P2-4).
var moveIntoTrashSession = upload.MoveIntoTrashSession

// trashMove moves abs (root-relative rel) into a new trash session,
// registering the pre-delete capture first when the move takes version
// folders out of the root (rel is a version folder or above).
func (s *Server) trashMove(abs, rel string) (string, error) {
	if relDepth(rel) > 4 {
		sess, serr := upload.NewTrashSession(s.trashDir, "del")
		if serr != nil {
			return "", serr
		}
		dst, merr := moveIntoTrashSession(s.trashDir, sess, abs, rel)
		if merr != nil {
			if errors.Is(merr, upload.ErrMoveRollbackFailed) {
				s.trashIdx.recordReplace(sess, rel, trashNoteMoveRollbackFailed, users.Operator{})
			}
			return "", merr
		}
		return dst, nil
	}
	s.trashMu.RLock()
	defer s.trashMu.RUnlock()
	sess, err := upload.NewTrashSession(s.trashDir, "del")
	if err != nil {
		return "", err
	}
	if rerr := diffstore.RegisterPendingCapture(s.diffDir(), sess, rel); rerr != nil {
		// A capture problem never blocks the deletion (§2.2(1)).
		s.auditOp("-", "-", "删除前补拍登记失败", rel, rerr.Error())
	}
	dst, err := moveIntoTrashSession(s.trashDir, sess, abs, rel)
	if err != nil {
		s.diffs.DonePending(sess)
		if errors.Is(err, upload.ErrMoveRollbackFailed) {
			s.trashIdx.recordReplace(sess, rel, trashNoteMoveRollbackFailed, users.Operator{})
		}
		return "", err
	}
	select {
	case s.pendingKick <- struct{}{}:
	default:
	}
	return dst, nil
}

type versionDir struct{ rel, abs string }

// versionDirs lists the version folders (depth 4) at or below scope,
// whose tree sits at base (scope's own folder).
func versionDirs(base, scope string) []versionDir {
	fi, err := os.Lstat(base)
	if err != nil || !fi.IsDir() {
		return nil
	}
	d := relDepth(scope)
	if d == 4 {
		return []versionDir{{scope, base}}
	}
	if d > 4 {
		return nil
	}
	des, _ := os.ReadDir(base)
	var out []versionDir
	for _, de := range des {
		if de.IsDir() && de.Type()&os.ModeSymlink == 0 {
			out = append(out, versionDirs(filepath.Join(base, de.Name()), scope+"/"+de.Name())...)
		}
	}
	return out
}

// processPendingCaptures runs one pass over the registrations.
func (s *Server) processPendingCaptures() {
	s.pendingRun.Lock()
	defer s.pendingRun.Unlock()
	for _, p := range s.diffs.PendingCaptures() {
		s.trashMu.Lock()
		sessDir := filepath.Join(s.trashDir, p.Session)
		_, serr := os.Stat(sessDir)
		vers := versionDirs(filepath.Join(sessDir, filepath.FromSlash(p.Scope)), p.Scope)
		s.trashMu.Unlock()
		if serr != nil {
			s.diffs.DonePending(p.Session) // restored or removed
			continue
		}
		if len(vers) == 0 {
			// `cleanup -confirm` (another process) registers before it
			// moves; give it time before treating the entry as empty.
			if time.Since(time.Unix(p.RegisteredAt, 0)) < 2*time.Minute {
				continue
			}
			s.diffs.DonePending(p.Session)
			continue
		}
		var failed []string
		var lastErr error
		for _, v := range vers {
			if err := preDeleteCapture(s, v.rel, v.abs); err != nil {
				failed = append(failed, v.rel)
				lastErr = err
			}
		}
		if len(failed) == 0 {
			s.diffs.DonePending(p.Session)
			continue
		}
		msg := s.sanitizePublic(lastErr.Error())
		n := s.diffs.FailPending(p.Session, msg)
		log.Printf("diff: 删除前补拍失败（第 %d 次）%s: %s", n, p.Scope, msg)
		if n < diffstore.PendingMaxAttempts {
			continue
		}
		s.auditOp("-", "-", "删除前补拍失败", p.Scope,
			fmt.Sprintf("重试 %d 次仍失败，回收区占用已释放: %s", n, msg))
		for _, rel := range failed {
			_, _, _, name := diffstore.ParseLayerFromVersionRel(rel)
			_ = s.diffs.SetCardSummary(&diffstore.CardSummary{
				VersionRel: rel, VersionName: name, State: "failed",
				Error: "该版本删除前未能建快照：" + msg,
			})
		}
	}
}

func (s *Server) pendingLoop() {
	defer close(s.pendingDone)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if !pendingManual.Load() {
			ioprio.Background("recapture", s.processPendingCaptures)
		}
		select {
		case <-s.stopCleanup:
			return
		case <-tick.C:
		case <-s.pendingKick:
		}
	}
}

// captureRestored runs after a trash restore: the version folders are
// back, so their snapshots are no longer source-deleted; a version
// whose snapshot was recycled meanwhile is captured again (source
// restore, §2.2(4)).
func (s *Server) captureRestored(rel, abs string) {
	for _, v := range versionDirs(abs, rel) {
		s.diffs.MarkSourceDeleted(v.rel, false)
		if s.diffs.HasLiveSnapshot(v.rel) || diffstore.IsFeatureVersionRel(v.rel) {
			continue
		}
		digest, err := diffstore.ComputeFolderDigest(v.abs)
		if err == nil {
			_, _, err = s.diffs.CaptureFolderDigest(v.rel, v.abs, "restore", digest)
		}
		s.searchDirty(v.rel) // rc5 §6.1: class names come from the new snapshot
		if err != nil {
			s.auditOp("-", "-", "恢复后补拍失败", v.rel, s.sanitizePublic(err.Error()))
		}
	}
}
