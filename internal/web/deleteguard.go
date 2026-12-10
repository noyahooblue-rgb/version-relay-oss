package web

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"version-relay/internal/seal"
)

// deleteGuard is the overall design v1.5 删除守卫 for one version
// folder, run before a delete unseal opens the window and again by
// the version delete itself. It refuses a version that is being
// published or carries the 已上生产 mark, and a version this relay
// published unless a read-only search of its JFrog target finds 0
// files right now. note is the audit text of the remote recheck.
func (s *Server) deleteGuard(ctx context.Context, layerRel, folder string) (status int, code, msg, note string) {
	verRel := layerRel + "/" + folder
	if s.diffs != nil && s.diffs.ProductionFor(verRel) {
		return http.StatusConflict, "production", "版本 " + folder + " 标了“已上生产”，须系统管理员先取消该标记再删除", ""
	}
	if s.jfrog == nil {
		return http.StatusOK, "", "", "远端复检：未启用 JFrog"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := s.jfrog.DeleteRemoteCheck(ctx, layerRel, folder)
	switch {
	case err != nil:
		return http.StatusConflict, "remote_unknown", "无法确认 JFrog 上该版本是否已清空（" + s.sanitizePublic(err.Error()) + "），删除被拒绝，请稍后重试", ""
	case res.Publishing:
		return http.StatusConflict, "publishing", "类型层正在发布，发布结束前不能删除其中的版本", ""
	case !res.Published:
		return http.StatusOK, "", "", "远端复检：本站未发布过该版本，免复检"
	case res.RemoteFiles > 0:
		return http.StatusConflict, "remote_not_empty",
			"该版本已发布到 JFrog，目标 " + res.Target + " 下仍有 " + strconv.Itoa(res.RemoteFiles) + " 个文件；请先由人在 JFrog 上手工删除后再试（中转站不会删除 JFrog 上的任何内容）", ""
	}
	return http.StatusOK, "", "", "远端复检：" + res.Target + " 下 0 个文件"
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
