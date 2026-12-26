package web

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"version-relay/internal/apitoken"
	"version-relay/internal/oplock"
	"version-relay/internal/upload"
)

// Landing an API ingest session (0.9.3).
//
// The version folder is held as an operation, so a delete or a restore
// of the same version cannot run at the same time, and the landing is
// registered as an in-flight commit, so a seal waits for all of its
// files. Two versions of one layer land side by side.
//
// Browser uploads into the version wait meanwhile. A failure half way
// takes back what has landed, so that no half version stays to be sealed;
// what cannot be taken back is counted as done when the session is
// completed again. A file with other content is never overwritten.

// v1Error is an API answer carried as an error.
type v1Error struct {
	status    int
	code, msg string
}

func (e *v1Error) Error() string { return e.msg }

// Seams for tests.
var (
	v1MoveFn = upload.MoveFile
	v1OpWait = oplock.OpWait
)

// waitV1Op takes the operation lock for an API call, waiting for a
// short operation in progress.
func (s *Server) waitV1Op(r *http.Request, scope, kind string) (func(), error) {
	if s.ops == nil {
		return func() {}, nil
	}
	return s.ops.WaitOp(r.Context(), scope, kind, v1OpWait)
}

// takeForCommit marks a session as committing. A client that timed out
// asks again while its first request is still at work, so the second one
// waits for the first and then answers with its outcome: code "ingested"
// means there is nothing left to do.
func (m *apiV1Manager) takeForCommit(ctx context.Context, sid, tokenID string) (*apiV1IngestSession, int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, v1OpWait)
	defer cancel()
	for {
		m.mu.Lock()
		sess, status, code, msg := m.lookupLocked(sid, tokenID)
		switch {
		case sess == nil:
			m.mu.Unlock()
			return nil, status, code, msg
		case sess.Status == "ingested":
			m.mu.Unlock()
			return sess, http.StatusOK, "ingested", ""
		case sess.Status != "committing":
			sess.Status = "committing"
			m.mu.Unlock()
			return sess, http.StatusOK, "", ""
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, http.StatusConflict, "layer_busy", "这次入库还在处理中，请稍后再提交一次"
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// endCommit closes the commit; it reports whether a newer attempt
// superseded the session meanwhile.
func (m *apiV1Manager) endCommit(sess *apiV1IngestSession, done bool) (superseded bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if done {
		sess.CompletedAt = time.Now()
	}
	if sess.Status != "committing" {
		return true
	}
	sess.Status = "receiving"
	if done {
		sess.Status = "ingested"
	}
	return false
}

// commitV1Session verifies the staged files and moves them into the
// target version. It returns the bytes that landed, also on an error.
func (s *Server) commitV1Session(r *http.Request, rec *apitoken.Record, sess *apiV1IngestSession) (landed int64, err error) {
	targetRel := sess.TargetPath
	gate := func() error {
		if st, code, msg := s.v1LayerGate(rec, r, targetRel, false); st != http.StatusOK {
			return &v1Error{st, code, msg}
		}
		return nil
	}
	if err := gate(); err != nil {
		return 0, err
	}
	targetAbs, err := s.store.Resolve(strings.Split(targetRel, "/"))
	if err != nil {
		return 0, &v1Error{http.StatusBadRequest, "invalid_target", err.Error()}
	}
	files := make([]*apiV1FileSpec, 0, len(sess.Files))
	for _, f := range sess.Files {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	stagedAt := func(f *apiV1FileSpec) string { return filepath.Join(sess.StagingDir, filepath.FromSlash(f.Rel)) }
	targetAt := func(f *apiV1FileSpec) string { return filepath.Join(targetAbs, filepath.FromSlash(f.Rel)) }

	// The long reads come first, outside the operation lock. A file that
	// is not staged may have landed in an earlier try; that is judged
	// under the lock.
	staged := make(map[string]bool, len(files))
	for _, f := range files {
		switch same, err := hasV1Content(stagedAt(f), f); {
		case os.IsNotExist(err):
		case err != nil:
			return 0, &v1Error{http.StatusInternalServerError, "commit_failed", "读取暂存文件失败，请重试：" + f.Rel}
		case !same:
			return 0, &v1Error{http.StatusUnprocessableEntity, "hash_mismatch", "文件哈希或大小与清单不符：" + f.Rel}
		default:
			staged[f.Rel] = true
		}
	}

	release, err := s.waitV1Op(r, targetRel, "接口入库")
	if err != nil {
		return 0, &v1Error{http.StatusConflict, "layer_busy", err.Error()}
	}
	defer release()
	// Same order as a browser upload: the version, then the commit.
	defer s.uploads.LockVersion(targetRel)()
	if s.ops != nil {
		commitDone, frozen := s.ops.BeginCommit(targetRel)
		if frozen {
			if err := gate(); err != nil {
				return 0, err
			}
			return 0, &v1Error{http.StatusConflict, "version_sealed", "目标版本层已封版，拒绝入库"}
		}
		defer commitDone()
	}
	if err := gate(); err != nil {
		return 0, err
	}
	mgr := s.apiV1()
	mgr.mu.Lock()
	superseded := sess.Status == "superseded"
	mgr.mu.Unlock()
	if superseded {
		return 0, &v1Error{http.StatusConflict, "session_superseded", "该入库会话已被更新的尝试轮次取代"}
	}

	// Judge every file before the first one moves.
	var move []*apiV1FileSpec
	for _, f := range files {
		switch same, err := hasV1Content(targetAt(f), f); {
		case os.IsNotExist(err):
			if !staged[f.Rel] {
				return 0, &v1Error{http.StatusBadRequest, "file_missing", "尚未上传文件：" + f.Rel}
			}
			move = append(move, f)
		case err != nil:
			return 0, &v1Error{http.StatusInternalServerError, "commit_failed", "读取目标版本里的同名文件失败，请重试：" + f.Rel}
		case !same:
			return 0, &v1Error{http.StatusConflict, "file_conflict", "目标版本已存在同名但内容不同的文件：" + f.Rel}
		}
	}
	var made []string // folders created here, outermost first
	for i, f := range move {
		dst := targetAt(f)
		dirs, err := mkdirAll(filepath.Dir(dst))
		made = append(made, dirs...)
		if err == nil {
			err = v1MoveFn(stagedAt(f), dst)
		}
		if err == nil {
			landed += f.Size
			continue
		}
		stuck, done := 0, move[:i]
		if _, serr := os.Lstat(stagedAt(f)); os.IsNotExist(serr) { // it did move, but perhaps not for good
			done = move[:i+1]
			landed += f.Size
		}
		for _, back := range slices.Backward(done) {
			if v1MoveFn(targetAt(back), stagedAt(back)) == nil {
				landed -= back.Size
			} else {
				stuck++
			}
		}
		for _, d := range slices.Backward(made) {
			_ = os.Remove(d) // stays when something is in it
		}
		msg := "提交文件失败，这次没有入库，请重试，不用重传：" + f.Rel
		if stuck > 0 {
			msg = fmt.Sprintf("提交文件失败，版本现在不完整（已进来 %d 个文件，没能退回），请重试，补齐之前不要封版：%s", stuck, f.Rel)
			s.auditOp("token:"+rec.Name, clientIP(r), "APIv1", targetRel, fmt.Sprintf("入库中途失败，版本不完整：%d 个文件没能退回暂存区", stuck))
		}
		return landed, &v1Error{http.StatusInternalServerError, "commit_failed", msg}
	}
	return landed, nil
}

// mkdirAll is os.MkdirAll returning the folders it had to create.
func mkdirAll(dir string) (made []string, err error) {
	for d := dir; ; d = filepath.Dir(d) {
		if _, serr := os.Lstat(d); !os.IsNotExist(serr) || d == filepath.Dir(d) {
			break
		}
		made = append(made, d)
	}
	slices.Reverse(made)
	return made, os.MkdirAll(dir, 0o755)
}

// hasV1Content reports whether the file at abs has the declared size and
// SHA-256. Anything there that is not a regular file is other content.
func hasV1Content(abs string, f *apiV1FileSpec) (bool, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() != f.Size {
		return false, nil
	}
	sum, _, err := fileSHA256(abs)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(sum, f.SHA256), nil
}
