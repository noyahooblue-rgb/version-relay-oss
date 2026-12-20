package web

import (
	"net/http"
	"strings"

	"version-relay/internal/seal"
)

// deleteGuard is the 删除守卫 for one version folder, run before a
// delete unseal opens the window and again by the version delete
// itself. Since 12-20 (用户规矩) it refuses only a version whose layer
// is being published. It never queries JFrog: a version pushed to JFrog
// stays there for good, and its local copy on the relay may be deleted
// whatever its type or 已上生产 mark. The upload task, op lock, seal
// window, permission and confirmation checks run elsewhere. note is
// the audit text.
func (s *Server) deleteGuard(layerRel string) (status int, code, msg, note string) {
	if s.jfrog != nil && s.jfrog.LayerPublishing(layerRel) {
		return http.StatusConflict, "publishing", "类型层正在发布，发布结束前不能删除其中的版本", ""
	}
	return http.StatusOK, "", "", "JFrog 上的内容保留（中转站不删除 JFrog）"
}

// supersedeV1SessionsFor marks the open API ingest sessions bound to a
// deleted version as superseded (their writes then answer 409
// session_superseded) and releases their staging.
func (s *Server) supersedeV1SessionsFor(verRel string) int {
	mgr := s.apiV1()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	n := 0
	for _, sess := range mgr.sessions {
		if sess.TargetPath != verRel && !strings.HasPrefix(sess.TargetPath, verRel+"/") {
			continue
		}
		if sess.Status == "receiving" || sess.Status == "committing" {
			sess.Status = "superseded"
			s.releaseV1Session(sess)
			n++
		}
	}
	for _, job := range mgr.jobs {
		if job.Path == verRel {
			job.Status = "superseded"
		}
	}
	return n
}

// packingDigestOf returns the version's pre-unseal digest from the
// open window (or the seal record) for the delete audit.
func (s *Server) packingDigestOf(layerRel, folder string) string {
	lr := s.seals.LayerRecordOf(layerRel)
	if lr == nil {
		return ""
	}
	list := lr.Folders
	if lr.Guard != nil {
		list = lr.Guard.Locked
	}
	for _, f := range list {
		if f.Name == folder {
			return f.Digest
		}
	}
	return ""
}

// layerStateText names a layer state for audit lines.
func layerStateText(lr *seal.LayerRecord) string {
	if lr == nil {
		return "未封版"
	}
	if lr.Guard != nil {
		return lr.State + "/" + lr.Guard.Mode
	}
	return lr.State
}
