package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"version-relay/internal/apitoken"
	"version-relay/internal/atomicfile"
	"version-relay/internal/fsopen"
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

// v1NearPrefix names the folders in tmp_dir that hold a session's files
// while they land from another volume.
const v1NearPrefix = ".vr-ingest-"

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

// v1Refused reports whether the version itself refused the session: asking
// again changes nothing until someone deals with the version.
func v1Refused(err error) bool {
	var ve *v1Error
	if !errors.As(err, &ve) {
		return false
	}
	switch ve.code {
	case "file_conflict", "version_sealed", "version_locked":
		return true
	}
	return false
}

// dropRefusedLocked gives up the token's oldest refused session, so that
// such sessions do not block new ones until a restart. The caller frees
// what the returned session holds.
func (m *apiV1Manager) dropRefusedLocked(tokenID string) *apiV1IngestSession {
	var old *apiV1IngestSession
	for _, sess := range m.sessions {
		if sess.TokenID == tokenID && sess.Status == "receiving" && sess.Refused && (old == nil || sess.CreatedAt.Before(old.CreatedAt)) {
			old = sess
		}
	}
	if old != nil {
		delete(m.sessions, old.ID)
	}
	return old
}

// endCommit closes the commit; it reports whether a newer attempt
// superseded the session meanwhile.
func (m *apiV1Manager) endCommit(sess *apiV1IngestSession, err error) (superseded bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	done := err == nil
	sess.Refused = v1Refused(err)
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
	//
	// With data_dir on another volume the files are copied to the storage
	// root's volume here, so that landing is a rename for each of them. The
	// staged ones stay until the session is done.
	check := hasV1Content
	from := stagedAt
	if !v1SameVolume(sess.StagingDir, s.cfg.Storage.TmpDir) {
		near, err := os.MkdirTemp(s.cfg.Storage.TmpDir, v1NearPrefix+"*")
		if err != nil {
			return 0, &v1Error{http.StatusInternalServerError, "commit_failed", "创建临时目录失败，请重试"}
		}
		defer os.RemoveAll(near)
		from = func(f *apiV1FileSpec) string { return filepath.Join(near, filepath.FromSlash(f.Rel)) }
		check = func(abs string, f *apiV1FileSpec) (bool, error) { return copyV1Content(abs, from(f), f) }
	}
	staged := make(map[string]bool, len(files))
	for _, f := range files {
		switch same, err := check(stagedAt(f), f); {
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
			err = v1MoveFn(from(f), dst)
		}
		if err == nil {
			landed += f.Size
			continue
		}
		stuck, done := 0, move[:i]
		if _, serr := os.Lstat(from(f)); os.IsNotExist(serr) { // it did move, but perhaps not for good
			done = move[:i+1]
			landed += f.Size
		}
		for _, back := range slices.Backward(done) {
			if v1MoveFn(targetAt(back), from(back)) == nil {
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

// v1SameVolume tries whether a file can be renamed from one folder to the
// other. When that cannot be told, the answer is no: copying always works.
func v1SameVolume(from, to string) bool {
	f, err := os.CreateTemp(from, v1NearPrefix+"*")
	if err != nil {
		return false
	}
	_ = f.Close()
	defer os.Remove(f.Name())
	moved := filepath.Join(to, filepath.Base(f.Name()))
	if err := atomicfile.ReplaceNoSync(f.Name(), moved); err != nil {
		return false
	}
	_ = os.Remove(moved)
	return true
}

// copyV1Content copies the staged file src to dst, flushes it and reports
// whether it has the declared size and SHA-256.
func copyV1Content(src, dst string, f *apiV1FileSpec) (bool, error) {
	fi, err := os.Lstat(src)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() != f.Size {
		return false, nil
	}
	in, err := fsopen.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	return n == f.Size && strings.EqualFold(hex.EncodeToString(h.Sum(nil)), f.SHA256), nil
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
