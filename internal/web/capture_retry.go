package web

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"version-relay/internal/access"
	"version-relay/internal/atomicfile"
	"version-relay/internal/diffstore"
	"version-relay/internal/ioprio"
	"version-relay/internal/seal"
)

// A capture fails for reasons that pass: a virus scanner holds a file, the
// disk is full. The version is captured again by itself, after a minute at
// first and at most an hour later when it keeps failing.
type captureRetry struct {
	at   time.Time
	wait time.Duration
}

const (
	retryFirst = time.Minute
	retryMax   = time.Hour
)

// captureFailed plans the next attempt and reports whether this was the
// first failure in a row.
func (s *Server) captureFailed(rel string) bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if s.retries == nil {
		s.retries = map[string]*captureRetry{}
	}
	e, again := s.retries[rel]
	if !again {
		e = &captureRetry{wait: retryFirst / 2}
		s.retries[rel] = e
	}
	e.wait = min(2*e.wait, retryMax)
	e.at = time.Now().Add(e.wait)
	return !again
}

func (s *Server) captureDone(rel string) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	delete(s.retries, rel)
}

// retryCaptures captures the versions whose next attempt is due.
func (s *Server) retryCaptures(now time.Time) {
	if s.diffs == nil || s.seals == nil || !s.accessPolicy.FeatureEnabled(access.FeatureDiff) {
		return
	}
	if paused, _ := s.diffs.Degraded(); paused {
		return
	}
	var due []string
	s.retryMu.Lock()
	for rel, e := range s.retries {
		if !e.at.After(now) {
			due = append(due, rel)
			e.at = now.Add(24 * time.Hour) // until this attempt has ended
		}
	}
	s.retryMu.Unlock()
	if len(due) == 0 {
		return
	}
	slices.Sort(due)
	s.goBackground(func() {
		s.recapture.Lock()
		defer s.recapture.Unlock()
		ioprio.Background("recapture", func() {
			for _, rel := range due {
				select {
				case <-s.stopCleanup:
					return
				default:
				}
				abs, digest, ok := s.sealedVersion(rel)
				if !ok || !s.stillWanted(rel) {
					s.captureDone(rel) // sealing it again captures it
					continue
				}
				s.captureVersionFolder(rel, abs, digest)
			}
		})
	})
}

// stillWanted reports whether the failed capture of a version is still to
// be made up for, and shows it on the card.
func (s *Server) stillWanted(rel string) bool {
	if c, ok := s.diffs.GetCardSummary(rel); ok && c.WantsCapture() {
		if c.State == diffstore.CardPending {
			return false // sealed again meanwhile; that capture is on its way
		}
		_ = s.diffs.BeginCapture(rel)
		return true
	}
	if !s.diffs.HasLiveSnapshot(rel) {
		return true
	}
	m, _ := s.diffs.FindSnapshotByVersionRel(rel)
	return s.diffs.NeedsCapture(m, true)
}

// sealedVersion is the folder and the recorded digest of a version whose
// layer is sealed.
func (s *Server) sealedVersion(rel string) (abs, digest string, ok bool) {
	layer, ok := seal.GoverningLayer(rel)
	if !ok {
		return "", "", false
	}
	rec := s.seals.LayerStatus(layer).Record
	if rec == nil || rec.State != seal.StateSealed {
		return "", "", false // captured when it is sealed
	}
	i := slices.IndexFunc(rec.Folders, func(f seal.FolderDigest) bool { return f.Name == path.Base(rel) })
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil || !fi.IsDir() || i < 0 {
		return "", "", false
	}
	return abs, rec.Folders[i].Digest, true
}

// recoverConfig takes the comparison up again once its settings, held by
// another program at the start, can be read.
func (s *Server) recoverConfig() {
	if s.diffs == nil || s.diffs.ConfigUnread() == nil || s.diffs.RetryMigration() != nil {
		return
	}
	s.auditOp("system", "-", "比对设置已恢复", "diff/config.json", "文件能读了，新比对继续")
	s.auditDiffMigration()
	s.comparisonResumed()
}

// comparisonResumed does what the start left out while paused.
func (s *Server) comparisonResumed() {
	s.publishSearch() // the home page goes by the naming rule
	s.resumePendingDiffs()
	s.recaptureFormal()
}

// captureCause tells a person why no comparison data could be made and
// what comes next.
func (s *Server) captureCause(err error) string {
	if errors.Is(err, diffstore.ErrDiffPaused) {
		return err.Error()
	}
	var pe *fs.PathError
	if atomicfile.IsBusy(err) {
		what := "版本里的文件"
		if errors.As(err, &pe) {
			what = "“" + filepath.Base(pe.Path) + "”"
		}
		return what + "正被别的程序占用。放开后系统会自动再试，不用重新封版"
	}
	cause := s.sanitizePublic(err.Error())
	if strings.Contains(cause, "服务器磁盘已满") {
		return "服务器磁盘已满。腾出空间后系统会自动再试，不用重新封版"
	}
	return cause + "。系统会自动再试"
}
