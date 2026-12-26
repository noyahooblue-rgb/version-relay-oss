package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"version-relay/internal/apitoken"
	"version-relay/internal/atomicfile"
)

// Same-machine handoff (phase 1 P1b, ruling on RP-O6). The release
// platform writes a package file under <handoff_dir>/<order>/<attempt>/,
// marks it read-only, and claims it into an open ingest session:
//
//	POST /api/v1/ingest/{id}/claim  {"file": <session rel>, "handoff_rel": <path under handoff_dir>}
//
// The relay accepts only a regular, single-link file reached through
// plain directories inside the handoff root, on the same volume as
// its staging area, and RENAMES it into staging (the platform's path
// no longer holds it afterwards). complete re-hashes it as usual.
// Every check is repeated on the staged file after the rename, which
// sits in a directory only the relay can write.

// handoffRoot returns the cleaned handoff root, or "" when the claim
// is disabled (not configured, missing, or not on the staging volume).
func (s *Server) handoffRoot() string {
	s.handoffOnce.Do(func() {
		root := strings.TrimSpace(s.cfg.Ingest.HandoffDir)
		if root == "" {
			return
		}
		root = filepath.Clean(root)
		fi, err := os.Lstat(root)
		if err != nil || !fi.IsDir() {
			s.auditOp("-", "", "同机交接未启用", root, "交接目录不存在或不是普通目录，入库走 HTTP 上传")
			return
		}
		_, rv, rr, rerr := handoffLinkInfo(root)
		staging := s.apiV1().stagingRoot
		_ = os.MkdirAll(staging, 0o755)
		_, sv, _, serr := handoffLinkInfo(staging)
		if rerr != nil || serr != nil || rr || rv != sv {
			s.auditOp("-", "", "同机交接未启用", root, "交接目录与入库暂存目录不在同一个卷（或是重解析点），入库走 HTTP 上传")
			return
		}
		s.handoffDir = root
	})
	return s.handoffDir
}

// handoffRefusal checks one handoff path without following links:
// every directory below the root must be a plain directory, the file
// a regular single-link file that is no reparse point, on vol.
func handoffRefusal(root, rel string, vol uint64) (status int, code, msg string) {
	parts := strings.Split(rel, "/")
	cur := root
	for i, p := range parts {
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return http.StatusNotFound, "handoff_not_found", "交接目录里没有这个文件"
			}
			return http.StatusUnprocessableEntity, "handoff_rejected", "无法读取交接路径"
		}
		nlink, v, reparse, err := handoffLinkInfo(cur)
		if err != nil || reparse || fi.Mode().Type()&fs.ModeSymlink != 0 {
			return http.StatusUnprocessableEntity, "handoff_rejected", "交接路径含符号链接或重解析点，拒绝领用"
		}
		if v != vol {
			return http.StatusUnprocessableEntity, "handoff_rejected", "交接文件不在入库暂存所在的卷上，拒绝领用"
		}
		last := i == len(parts)-1
		if !last {
			if fi.Mode().Type() != fs.ModeDir {
				return http.StatusUnprocessableEntity, "handoff_rejected", "交接路径的上级不是普通目录，拒绝领用"
			}
			continue
		}
		if !fi.Mode().IsRegular() {
			return http.StatusUnprocessableEntity, "handoff_rejected", "交接路径不是普通文件，拒绝领用"
		}
		if nlink != 1 {
			return http.StatusUnprocessableEntity, "handoff_rejected", "交接文件有多个硬链接，拒绝领用"
		}
	}
	return http.StatusOK, "", ""
}

// handleAPIV1IngestClaim handles POST /api/v1/ingest/{id}/claim.
func (s *Server) handleAPIV1IngestClaim(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeIngest, sid)
	if !ok {
		return
	}
	var req struct {
		File       string `json:"file"`
		HandoffRel string `json:"handoff_rel"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeV1Error(w, http.StatusBadRequest, "bad_request", "请求 JSON 格式不正确")
		return
	}
	root := s.handoffRoot()
	if root == "" {
		s.auditAPIV1(rec, r, sid, http.StatusConflict, 0)
		writeV1Error(w, http.StatusConflict, "handoff_disabled", "同机交接未启用，请改用 HTTP 上传")
		return
	}
	fileRel, okFile := cleanV1RelPath(req.File)
	handRel, okHand := cleanV1RelPath(req.HandoffRel)
	if !okFile || !okHand {
		s.auditAPIV1(rec, r, sid, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_file", "file 或 handoff_rel 不是合法的相对路径")
		return
	}
	mgr := s.apiV1()
	mgr.mu.Lock()
	sess, status, code, msg := mgr.lookupLocked(sid, rec.ID)
	if sess == nil {
		mgr.mu.Unlock()
		s.auditAPIV1(rec, r, sid, status, 0)
		writeV1Error(w, status, code, msg)
		return
	}
	if sess.Status != "receiving" {
		mgr.mu.Unlock()
		writeV1Error(w, http.StatusConflict, "session_closed", "该入库会话已结束")
		return
	}
	fspec, fexists := sess.Files[fileRel]
	stagingDir := sess.StagingDir
	targetPath := sess.TargetPath
	mgr.mu.Unlock()
	if !fexists {
		writeV1Error(w, http.StatusNotFound, "file_not_in_manifest", "该文件不在会话清单中")
		return
	}
	_ = os.MkdirAll(stagingDir, 0o755)
	_, vol, _, err := handoffLinkInfo(stagingDir)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "internal_error", "无法读取入库暂存目录")
		return
	}
	src := filepath.Join(root, filepath.FromSlash(handRel))
	if st, c, m := handoffRefusal(root, handRel, vol); st != http.StatusOK {
		s.auditAPIV1(rec, r, targetPath+"/"+fileRel+" handoff="+handRel, st, 0)
		writeV1Error(w, st, c, m)
		return
	}
	if fi, _ := os.Lstat(src); fi == nil || fi.Size() != fspec.Size {
		writeV1Error(w, http.StatusUnprocessableEntity, "size_mismatch", "交接文件大小与会话清单声明不一致")
		return
	}
	stageFile := filepath.Join(stagingDir, filepath.FromSlash(fileRel))
	if err := os.MkdirAll(filepath.Dir(stageFile), 0o755); err != nil {
		writeV1Error(w, http.StatusInternalServerError, "internal_error", "创建暂存目录失败")
		return
	}
	_ = os.Remove(stageFile) // a partial HTTP upload of the same file
	if err := os.Rename(src, stageFile); err != nil {
		s.auditAPIV1(rec, r, targetPath+"/"+fileRel+" handoff="+handRel, http.StatusUnprocessableEntity, 0)
		writeV1Error(w, http.StatusUnprocessableEntity, "handoff_rejected", "移入暂存失败（须同卷）："+s.sanitizePublic(err.Error()))
		return
	}
	// Authoritative re-check on the staged file (only the relay can
	// write there): regular, one link, no reparse point, right size.
	fi, lerr := os.Lstat(stageFile)
	nlink, v, reparse, ierr := handoffLinkInfo(stageFile)
	if lerr != nil || ierr != nil || !fi.Mode().IsRegular() || reparse || nlink != 1 || v != vol || fi.Size() != fspec.Size {
		// The platform hands files over read-only; on Windows a read-only
		// file cannot be deleted until that attribute is cleared.
		_ = os.Chmod(stageFile, 0o644)
		_ = os.Remove(stageFile)
		s.auditAPIV1(rec, r, targetPath+"/"+fileRel+" handoff="+handRel, http.StatusUnprocessableEntity, 0)
		writeV1Error(w, http.StatusUnprocessableEntity, "handoff_rejected", "交接文件在移入时被替换或改动，已丢弃，请重新交接")
		return
	}
	_ = os.Chmod(stageFile, 0o644) // the platform left it read-only
	// A power cut must not empty what is confirmed here.
	if err := atomicfile.SyncFile(stageFile); err != nil {
		_ = os.Rename(stageFile, src) // so that it can be claimed again
		s.auditAPIV1(rec, r, targetPath+"/"+fileRel+" handoff="+handRel, http.StatusInternalServerError, 0)
		writeV1Error(w, http.StatusInternalServerError, "write_failed", "交接文件没能写入磁盘，请重试")
		return
	}
	mgr.mu.Lock()
	fspec.Received = fi.Size()
	mgr.mu.Unlock()
	s.auditAPIV1(rec, r, targetPath+"/"+fileRel+" handoff="+handRel, http.StatusOK, fi.Size())
	writeJSON(w, http.StatusOK, map[string]any{
		"file":     fileRel,
		"claimed":  true,
		"received": fi.Size(),
		"expected": fspec.Size,
	})
}
