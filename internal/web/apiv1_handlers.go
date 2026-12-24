package web

// N9-13: Open API v1 (/api/v1/*) + Admin API Token Management.
//
// Strict contracts:
//   - /api/v1/* ONLY accepts Authorization: Bearer <token> (web session
//     cookies are NOT accepted; API tokens CANNOT log into web UI).
//   - Zero DELETE methods, zero delete/unseal/overwrite routes.
//   - Unified error envelope: {"code": "...", "message": "..."} obeying G2.
//   - Every call (including 401/403 rejections) writes an audit record tagged
//     with the token name so the audit page can filter by token.
//   - Per-token concurrency cap: max 2 active ingest sessions, sharing space
//     reservation with web uploads.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"version-relay/internal/apitoken"
	"version-relay/internal/fsopen"
	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/space"
	"version-relay/internal/users"
)

const apiV1MaxConcurrentIngests = 2

type apiV1FileSpec struct {
	Rel      string `json:"rel"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Received int64  `json:"received,omitempty"`
	Done     bool   `json:"done,omitempty"`
}

type apiV1IngestSession struct {
	ID             string                    `json:"id"`
	TokenID        string                    `json:"token_id"`
	TokenName      string                    `json:"token_name"`
	TargetPath     string                    `json:"target_path"`
	IdempotencyKey string                    `json:"idempotency_key,omitempty"`
	ClientRef      string                    `json:"client_ref,omitempty"`
	AttemptNo      int                       `json:"attempt_no,omitempty"`
	Status         string                    `json:"status"` // receiving / ingested / failed / superseded
	Files          map[string]*apiV1FileSpec `json:"files"`
	TotalBytes     int64                     `json:"total_bytes"`
	StagingDir     string                    `json:"-"`
	ReserveID      string                    `json:"-"`
	CreatedAt      time.Time                 `json:"created_at"`
	CompletedAt    time.Time                 `json:"completed_at,omitempty"`
}

type apiV1Job struct {
	JobID          string `json:"job_id"`
	Path           string `json:"path"`
	Status         string `json:"status"` // sealing / sealed / publishing / published / needs_action / failed
	ReasonCode     string `json:"reason_code,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	FileCount      int    `json:"file_count,omitempty"`
	PipelineID     string `json:"pipeline_id,omitempty"`
	TokenName      string `json:"token_name,omitempty"`
	AlreadySealed  bool   `json:"already_sealed,omitempty"`
	ClientRef      string `json:"client_ref,omitempty"`
	AttemptNo      int    `json:"attempt_no,omitempty"`
}

type apiV1Manager struct {
	mu          sync.Mutex
	sessions    map[string]*apiV1IngestSession
	byIdem      map[string]string // tokenID|idemKey -> sessionID
	byRef       map[string]string // client_ref|target_path -> latest attempt's sessionID (not token-bound)
	jobs        map[string]*apiV1Job
	stagingRoot string
}

func (s *Server) apiV1() *apiV1Manager {
	s.apiV1Once.Do(func() {
		s.apiV1Mgr = &apiV1Manager{
			sessions:    make(map[string]*apiV1IngestSession),
			byIdem:      make(map[string]string),
			byRef:       make(map[string]string),
			jobs:        make(map[string]*apiV1Job),
			stagingRoot: filepath.Join(s.cfg.Storage.DataDir, "apiv1-staging"),
		}
	})
	return s.apiV1Mgr
}

func writeV1Error(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"code":    code,
		"message": message,
	})
}

func extractBearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// guardAPIToken enforces Authorization: Bearer <token> + scope + IP + expiry + revocation,
// and audits every rejection immediately (never logging plaintext token!).
func (s *Server) guardAPIToken(w http.ResponseWriter, r *http.Request, scope, target string) (*apitoken.Record, bool) {
	ip := clientIP(r)
	if s.tokens == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "token_store_unavailable", "API 令牌服务未初始化")
		return nil, false
	}
	raw := extractBearerToken(r)
	rec, errCode, status := s.tokens.Verify(raw, ip, scope)
	if status != http.StatusOK {
		tokActor := "token:anonymous"
		if rec != nil && rec.Name != "" {
			tokActor = "token:" + rec.Name
		}
		s.auditOp(tokActor, ip, "APIv1", r.Method+" "+r.URL.Path,
			fmt.Sprintf("target=%s code=%s status=%d bytes=0", target, errCode, status))
		msg := "API 令牌鉴权失败"
		switch errCode {
		case "token_required":
			msg = "缺少 Authorization: Bearer 令牌"
		case "token_invalid":
			msg = "无效的 API 令牌"
		case "token_revoked":
			msg = "API 令牌已吊销"
		case "token_expired":
			msg = "API 令牌已过期"
		case "ip_not_allowed":
			msg = "来源 IP 不在该 API 令牌允许名单内"
		case "scope_denied":
			msg = "API 令牌缺少所需权限：" + scope + "（可选权限 ingest / seal / publish / read）"
		case "publish_requires_ip":
			msg = "含 publish 权限的令牌必须限定来源 IP，请管理员重新签发"
		}
		writeV1Error(w, status, errCode, msg)
		return nil, false
	}
	return rec, true
}

func (s *Server) auditAPIV1(rec *apitoken.Record, r *http.Request, target string, status int, nbytes int64) {
	actor := "token:" + rec.Name
	s.auditOp(actor, clientIP(r), "APIv1", r.Method+" "+r.URL.Path,
		fmt.Sprintf("target=%s status=%d bytes=%d", target, status, nbytes))
}

func newV1ID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func cleanV1RelPath(p string) (string, bool) {
	p = strings.Trim(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "/")
	if p == "" || strings.Contains(p, "..") || strings.HasPrefix(p, "/") {
		return "", false
	}
	return p, true
}

func fileSHA256(abs string) (string, int64, error) {
	f, err := fsopen.Open(abs)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// handleAPIV1IngestCreate handles POST /api/v1/ingest (permAPIToken, scope=ingest).
func (s *Server) handleAPIV1IngestCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetPath     string          `json:"target_path"`
		Files          []apiV1FileSpec `json:"files"`
		IdempotencyKey string          `json:"idempotency_key"`
		ClientRef      string          `json:"client_ref"`
		AttemptNo      int             `json:"attempt_no"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		// Still authenticate first so unauth calls return 401 and audit.
		if _, ok := s.guardAPIToken(w, r, apitoken.ScopeIngest, ""); !ok {
			return
		}
		writeV1Error(w, http.StatusBadRequest, "bad_request", "请求 JSON 格式不正确")
		return
	}
	targetRel, okPath := cleanV1RelPath(req.TargetPath)
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeIngest, targetRel)
	if !ok {
		return
	}
	if !okPath || len(strings.Split(targetRel, "/")) != 4 {
		s.auditAPIV1(rec, r, targetRel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_target", "target_path 须为 4 级版本路径（项目/批次/类型层/版本名）")
		return
	}
	if len(req.Files) == 0 {
		s.auditAPIV1(rec, r, targetRel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "empty_files", "文件清单不能为空")
		return
	}
	clientRef, attemptNo, refErr := parseClientRef(req.ClientRef, req.AttemptNo)
	if refErr != "" {
		s.auditAPIV1(rec, r, targetRel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_client_ref", refErr)
		return
	}
	refKey := ""
	if clientRef != "" {
		refKey = clientRef + "|" + targetRel
	}

	mgr := s.apiV1()
	mgr.mu.Lock()
	// Phase 1: client_ref|target|attempt_no is the idempotency key, not
	// bound to the token (a rotated token still finds its session); a
	// newer attempt supersedes, an older one is refused.
	if refKey != "" {
		if sid, exists := mgr.byRef[refKey]; exists {
			if prev, ok := mgr.sessions[sid]; ok {
				switch {
				case prev.AttemptNo == attemptNo:
					cp := *prev
					mgr.mu.Unlock()
					s.auditAPIV1Ref(rec, r, targetRel, http.StatusOK, 0, cp.ClientRef, cp.AttemptNo)
					writeJSON(w, http.StatusOK, map[string]any{
						"session_id":  cp.ID,
						"status":      cp.Status,
						"target_path": cp.TargetPath,
						"client_ref":  cp.ClientRef,
						"attempt_no":  cp.AttemptNo,
						"replayed":    true,
					})
					return
				case prev.AttemptNo > attemptNo:
					mgr.mu.Unlock()
					s.auditAPIV1Ref(rec, r, targetRel, http.StatusConflict, 0, clientRef, attemptNo)
					writeV1Error(w, http.StatusConflict, "attempt_superseded",
						fmt.Sprintf("发版单 %s 的该子版本已有更新的尝试轮次 %d，旧轮次 %d 不再受理", clientRef, prev.AttemptNo, attemptNo))
					return
				}
			}
		}
	}
	// Idempotency replay check.
	if req.IdempotencyKey != "" {
		if sid, exists := mgr.byIdem[rec.ID+"|"+req.IdempotencyKey]; exists {
			if sess, ok := mgr.sessions[sid]; ok {
				cp := *sess
				mgr.mu.Unlock()
				s.auditAPIV1(rec, r, targetRel, http.StatusOK, 0)
				writeJSON(w, http.StatusOK, map[string]any{
					"session_id":  cp.ID,
					"status":      cp.Status,
					"target_path": cp.TargetPath,
					"replayed":    true,
				})
				return
			}
		}
	}
	// Per-token concurrent ingest session limit (default <= 2).
	activeCount := 0
	for _, sess := range mgr.sessions {
		// A session this request supersedes does not count.
		if sess.TokenID == rec.ID && sess.Status == "receiving" && (refKey == "" || sess.ClientRef+"|"+sess.TargetPath != refKey) {
			activeCount++
		}
	}
	if activeCount >= apiV1MaxConcurrentIngests {
		mgr.mu.Unlock()
		s.auditAPIV1(rec, r, targetRel, http.StatusTooManyRequests, 0)
		writeV1Error(w, http.StatusTooManyRequests, "concurrency_limit", "同一令牌同时进行的入库会话不能超过 2 个")
		return
	}
	mgr.mu.Unlock()

	// Check 409 #1: layer/version already sealed.
	layerRel := strings.Join(strings.Split(targetRel, "/")[:3], "/")
	_ = layerRel
	if st, code, msg := s.v1LayerGate(rec, r, targetRel, true); st != http.StatusOK {
		s.auditAPIV1(rec, r, targetRel, st, 0)
		writeV1Error(w, st, code, msg)
		return
	}

	// Check 409 #2: unsealed target already has a same-name file with different content.
	targetAbs, err := s.store.Resolve(strings.Split(targetRel, "/"))
	if err != nil {
		s.auditAPIV1(rec, r, targetRel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_target", s.sanitizePublic(err.Error()))
		return
	}
	filesMap := make(map[string]*apiV1FileSpec, len(req.Files))
	var totalBytes int64
	for _, f := range req.Files {
		frel, ok := cleanV1RelPath(f.Rel)
		if !ok || f.Size < 0 || len(strings.TrimSpace(f.SHA256)) != 64 {
			s.auditAPIV1(rec, r, targetRel, http.StatusBadRequest, 0)
			writeV1Error(w, http.StatusBadRequest, "invalid_file_spec", "文件清单项缺少合法相对路径、大小或 64 位 SHA-256")
			return
		}
		existingAbs := filepath.Join(targetAbs, filepath.FromSlash(frel))
		if _, serr := os.Stat(existingAbs); serr == nil {
			gotHash, _, herr := fileSHA256(existingAbs)
			if herr == nil && !strings.EqualFold(gotHash, f.SHA256) {
				s.auditAPIV1(rec, r, targetRel, http.StatusConflict, 0)
				writeV1Error(w, http.StatusConflict, "file_conflict", "目标版本已存在同名但内容不同的文件："+frel)
				return
			}
		}
		cp := f
		cp.Rel = frel
		cp.SHA256 = strings.ToLower(strings.TrimSpace(f.SHA256))
		filesMap[frel] = &cp
		totalBytes += f.Size
	}

	// Reserve space jointly with web uploads.
	sid := newV1ID("ing")
	resID := ""
	if s.space != nil && totalBytes > 0 {
		decls := make([]space.FileDecl, 0, len(filesMap))
		for frel, fs := range filesMap {
			decls = append(decls, space.FileDecl{Target: targetRel + "/" + frel, Size: fs.Size})
		}
		rsv, _, rerr := s.space.ReserveInit("apiv1:"+rec.Name, decls)
		if rerr != nil {
			s.auditAPIV1(rec, r, targetRel, http.StatusInsufficientStorage, 0)
			writeV1Error(w, http.StatusInsufficientStorage, "insufficient_space", s.sanitizePublic(rerr.Error()))
			return
		}
		resID = rsv.ID
	}

	stagingDir := filepath.Join(mgr.stagingRoot, sid)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		if s.space != nil && resID != "" {
			s.space.AbortReservation(resID)
		}
		writeV1Error(w, http.StatusInternalServerError, "internal_error", "创建暂存目录失败")
		return
	}

	sess := &apiV1IngestSession{
		ID:             sid,
		TokenID:        rec.ID,
		TokenName:      rec.Name,
		TargetPath:     targetRel,
		IdempotencyKey: req.IdempotencyKey,
		ClientRef:      clientRef,
		AttemptNo:      attemptNo,
		Status:         "receiving",
		Files:          filesMap,
		TotalBytes:     totalBytes,
		StagingDir:     stagingDir,
		ReserveID:      resID,
		CreatedAt:      time.Now(),
	}
	mgr.mu.Lock()
	if refKey != "" {
		if prevID, exists := mgr.byRef[refKey]; exists {
			if prev, ok := mgr.sessions[prevID]; ok && prev.AttemptNo > attemptNo {
				// A newer attempt registered meanwhile: this one lost.
				mgr.mu.Unlock()
				s.releaseV1Session(&apiV1IngestSession{StagingDir: stagingDir, ReserveID: resID, Status: "receiving"})
				s.auditAPIV1Ref(rec, r, targetRel, http.StatusConflict, 0, clientRef, attemptNo)
				writeV1Error(w, http.StatusConflict, "attempt_superseded", "该子版本已有更新的尝试轮次，本轮不再受理")
				return
			} else if ok {
				// The new attempt supersedes the old session(s).
				for _, old := range mgr.sessions {
					if old.ClientRef == clientRef && old.TargetPath == targetRel && old.Status != "superseded" {
						wasReceiving := old.Status == "receiving"
						old.Status = "superseded"
						cp := *old
						if wasReceiving {
							defer s.releaseV1Session(&cp)
						}
						defer s.auditOp("token:"+rec.Name, clientIP(r), "APIv1", "入库会话作废",
							fmt.Sprintf("target=%s session=%s client_ref=%s attempt=%d superseded_by=%d", targetRel, cp.ID, clientRef, cp.AttemptNo, attemptNo))
					}
				}
			}
		}
		mgr.byRef[refKey] = sid
	}
	mgr.sessions[sid] = sess
	if req.IdempotencyKey != "" {
		mgr.byIdem[rec.ID+"|"+req.IdempotencyKey] = sid
	}
	mgr.mu.Unlock()

	s.auditAPIV1Ref(rec, r, targetRel, http.StatusCreated, 0, clientRef, attemptNo)
	resp := map[string]any{
		"session_id":  sid,
		"status":      sess.Status,
		"target_path": sess.TargetPath,
		"replayed":    false,
	}
	if clientRef != "" {
		resp["client_ref"], resp["attempt_no"] = clientRef, attemptNo
	}
	writeJSON(w, http.StatusCreated, resp)
}

// handleAPIV1IngestPutFile handles PUT /api/v1/ingest/{id}/files/{file...} (permAPIToken, scope=ingest).
// Supports streaming upload and offset resume via ?offset= or Content-Range: bytes start-end/total.
func (s *Server) handleAPIV1IngestPutFile(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	fileRel, okPath := cleanV1RelPath(r.PathValue("file"))
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeIngest, sid+"/"+fileRel)
	if !ok {
		return
	}
	if !okPath {
		s.auditAPIV1(rec, r, sid, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_file", "非法文件相对路径")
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
		s.auditAPIV1(rec, r, sess.TargetPath, http.StatusConflict, 0)
		writeV1Error(w, http.StatusConflict, "session_closed", "该入库会话已结束")
		return
	}
	fspec, fexists := sess.Files[fileRel]
	stagingDir := sess.StagingDir
	targetPath := sess.TargetPath
	mgr.mu.Unlock()
	if !fexists {
		s.auditAPIV1(rec, r, targetPath, http.StatusNotFound, 0)
		writeV1Error(w, http.StatusNotFound, "file_not_in_manifest", "该文件不在会话清单中")
		return
	}

	var offset int64
	if offStr := strings.TrimSpace(r.URL.Query().Get("offset")); offStr != "" {
		v, err := strconv.ParseInt(offStr, 10, 64)
		if err != nil || v < 0 {
			writeV1Error(w, http.StatusBadRequest, "invalid_offset", "offset 参数无效")
			return
		}
		offset = v
	} else if cr := strings.TrimSpace(r.Header.Get("Content-Range")); strings.HasPrefix(cr, "bytes ") {
		rng := strings.TrimPrefix(cr, "bytes ")
		if dash := strings.IndexByte(rng, '-'); dash > 0 {
			if v, err := strconv.ParseInt(rng[:dash], 10, 64); err == nil && v >= 0 {
				offset = v
			}
		}
	}

	stageFile := filepath.Join(stagingDir, filepath.FromSlash(fileRel))
	if err := os.MkdirAll(filepath.Dir(stageFile), 0o755); err != nil {
		writeV1Error(w, http.StatusInternalServerError, "internal_error", "创建暂存目录失败")
		return
	}
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(stageFile, flags, 0o644)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "internal_error", "打开暂存文件失败")
		return
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			writeV1Error(w, http.StatusBadRequest, "invalid_offset", "定位续传偏移失败")
			return
		}
	}
	n, copyErr := io.Copy(f, r.Body)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		s.auditAPIV1(rec, r, targetPath+"/"+fileRel, http.StatusInternalServerError, n)
		writeV1Error(w, http.StatusInternalServerError, "write_failed", "写入上传流失败")
		return
	}
	fi, _ := os.Stat(stageFile)
	var totalRecv int64
	if fi != nil {
		totalRecv = fi.Size()
	}

	mgr.mu.Lock()
	fspec.Received = totalRecv
	mgr.mu.Unlock()

	s.auditAPIV1(rec, r, targetPath+"/"+fileRel, http.StatusOK, n)
	writeJSON(w, http.StatusOK, map[string]any{
		"file":          fileRel,
		"bytes_written": n,
		"received":      totalRecv,
		"expected":      fspec.Size,
	})
}

// handleAPIV1IngestComplete handles POST /api/v1/ingest/{id}/complete (permAPIToken, scope=ingest).
func (s *Server) handleAPIV1IngestComplete(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeIngest, sid)
	if !ok {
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
	if sess.Status == "ingested" {
		cp := *sess
		mgr.mu.Unlock()
		s.auditAPIV1(rec, r, cp.TargetPath, http.StatusOK, 0)
		writeJSON(w, http.StatusOK, map[string]any{
			"session_id":  cp.ID,
			"status":      cp.Status,
			"target_path": cp.TargetPath,
			"file_count":  len(cp.Files),
		})
		return
	}
	targetRel := sess.TargetPath
	stagingDir := sess.StagingDir
	filesCopy := make([]apiV1FileSpec, 0, len(sess.Files))
	for _, f := range sess.Files {
		filesCopy = append(filesCopy, *f)
	}
	mgr.mu.Unlock()

	// Re-check sealed status before committing.
	layerRel := strings.Join(strings.Split(targetRel, "/")[:3], "/")
	_ = layerRel
	if st, code, msg := s.v1LayerGate(rec, r, targetRel, false); st != http.StatusOK {
		s.auditAPIV1(rec, r, targetRel, st, 0)
		writeV1Error(w, st, code, msg)
		return
	}

	// Verify all staged files exist and match declared size + SHA-256.
	var totalBytes int64
	for _, f := range filesCopy {
		stageFile := filepath.Join(stagingDir, filepath.FromSlash(f.Rel))
		gotHash, gotSize, err := fileSHA256(stageFile)
		if err != nil {
			s.auditAPIV1(rec, r, targetRel, http.StatusBadRequest, 0)
			writeV1Error(w, http.StatusBadRequest, "file_missing", "尚未上传文件："+f.Rel)
			return
		}
		if gotSize != f.Size || !strings.EqualFold(gotHash, f.SHA256) {
			s.auditAPIV1(rec, r, targetRel, http.StatusUnprocessableEntity, 0)
			writeV1Error(w, http.StatusUnprocessableEntity, "hash_mismatch", "文件哈希或大小与清单不符："+f.Rel)
			return
		}
		totalBytes += gotSize
	}

	// A newer attempt may have superseded this session while the
	// files were being verified: never commit a stale attempt.
	mgr.mu.Lock()
	superseded := sess.Status == "superseded"
	if !superseded {
		sess.Status = "committing"
	}
	mgr.mu.Unlock()
	if superseded {
		s.auditAPIV1(rec, r, targetRel, http.StatusConflict, 0)
		writeV1Error(w, http.StatusConflict, "session_superseded", "该入库会话已被更新的尝试轮次取代")
		return
	}
	committed := false
	defer func() {
		if !committed {
			mgr.mu.Lock()
			if sess.Status == "committing" {
				sess.Status = "receiving"
			}
			mgr.mu.Unlock()
		}
	}()

	// Commit staged files into target version directory.
	targetAbs, err := s.store.Resolve(strings.Split(targetRel, "/"))
	if err != nil {
		writeV1Error(w, http.StatusBadRequest, "invalid_target", s.sanitizePublic(err.Error()))
		return
	}
	if err := os.MkdirAll(targetAbs, 0o755); err != nil {
		writeV1Error(w, http.StatusInternalServerError, "internal_error", "创建目标版本目录失败")
		return
	}
	for _, f := range filesCopy {
		dst := filepath.Join(targetAbs, filepath.FromSlash(f.Rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			writeV1Error(w, http.StatusInternalServerError, "internal_error", "创建子目录失败")
			return
		}
		src := filepath.Join(stagingDir, filepath.FromSlash(f.Rel))
		if err := os.Rename(src, dst); err != nil {
			// Cross-device fallback: copy then remove staging.
			in, oerr := os.Open(src)
			if oerr != nil {
				writeV1Error(w, http.StatusInternalServerError, "commit_failed", "提交文件失败")
				return
			}
			out, cerr := os.Create(dst)
			if cerr != nil {
				_ = in.Close()
				writeV1Error(w, http.StatusInternalServerError, "commit_failed", "提交文件失败")
				return
			}
			_, cpErr := io.Copy(out, in)
			_ = in.Close()
			_ = out.Close()
			if cpErr != nil {
				writeV1Error(w, http.StatusInternalServerError, "commit_failed", "提交文件失败")
				return
			}
		}
	}
	_ = os.RemoveAll(stagingDir)
	if s.space != nil {
		if sess.ReserveID != "" {
			s.space.AbortReservation(sess.ReserveID)
		}
		s.space.AddUsage(targetRel, totalBytes)
	}

	committed = true
	mgr.mu.Lock()
	if sess.Status == "committing" {
		sess.Status = "ingested"
	}
	sess.CompletedAt = time.Now()
	mgr.mu.Unlock()

	s.searchDirty(targetRel)
	s.auditAPIV1(rec, r, targetRel, http.StatusOK, totalBytes)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":  sid,
		"status":      "ingested",
		"target_path": targetRel,
		"file_count":  len(filesCopy),
		"total_bytes": totalBytes,
	})
}

// handleAPIV1Seal handles POST /api/v1/seal (permAPIToken).
// publish=false requires scope=seal; publish=true requires BOTH scope=seal AND scope=publish
// (decision A: missing either returns 403 + audit).
func (s *Server) handleAPIV1Seal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path      string   `json:"path"`
		Publish   bool     `json:"publish"`
		Folders   []string `json:"folders"`
		ClientRef string   `json:"client_ref"`
		AttemptNo int      `json:"attempt_no"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)
	rel, okPath := cleanV1RelPath(req.Path)
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeSeal, rel)
	if !ok {
		return
	}
	if req.Publish {
		if _, okPub := s.guardAPIToken(w, r, apitoken.ScopePublish, rel); !okPub {
			return
		}
	}
	if !okPath {
		s.auditAPIV1(rec, r, rel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_path", "缺少合法路径")
		return
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || len(parts) > 4 {
		s.auditAPIV1(rec, r, rel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_path", "path 须为 3 级类型层或 4 级版本路径")
		return
	}
	layerRel := strings.Join(parts[:3], "/")
	folders, fstatus, fcode, fmsg := s.sealFolders(parts, req.Folders)
	if fstatus != http.StatusOK {
		s.auditAPIV1(rec, r, rel, fstatus, 0)
		writeV1Error(w, fstatus, fcode, fmsg)
		return
	}
	clientRef, attemptNo, refErr := parseClientRef(req.ClientRef, req.AttemptNo)
	if refErr != "" {
		s.auditAPIV1(rec, r, rel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_client_ref", refErr)
		return
	}
	op := users.Operator{Login: "token:" + rec.Name, Name: rec.Name, IP: clientIP(r)}

	mgr := s.apiV1()
	// v1.5: only StateSealed is "already sealed"; a sealing or
	// abnormal layer is refused, never skipped past SealLayer and
	// never answered with an old pipeline's state.
	alreadySealed, refuse := s.v1LayerSealed(layerRel)
	if refuse {
		s.auditAPIV1(rec, r, rel, http.StatusConflict, 0)
		writeV1Error(w, http.StatusConflict, "layer_needs_attention", "类型层正在封版或处于“需要处理”，须系统管理员处理后再封版/发布")
		return
	}
	if req.Publish && s.jfrog != nil {
		// D1 (0.9.1): for an already-sealed layer with publish=true,
		// return an active or already-published pipeline idempotently;
		// otherwise StartOneClickPublish skips re-sealing and runs
		// precheck -> upload -> reconcile.
		if alreadySealed {
			var sealedAt time.Time
			if info := s.seals.LayerStatus(layerRel); info.Record != nil {
				sealedAt = info.Record.SealedAt
			}
			if existing, found := s.jfrog.LatestPipelineForLayer(layerRel); found && pipelineReusable(existing, folders, sealedAt) {
				job := &apiV1Job{
					JobID:         existing.ID,
					Path:          rel,
					Status:        existing.State,
					ReasonCode:    existing.Reason,
					PipelineID:    existing.ID,
					TokenName:     rec.Name,
					AlreadySealed: true,
					ClientRef:     clientRef,
					AttemptNo:     attemptNo,
				}
				mgr.mu.Lock()
				mgr.jobs[job.JobID] = job
				mgr.mu.Unlock()
				s.auditAPIV1(rec, r, rel, http.StatusAccepted, 0)
				writeJSON(w, http.StatusAccepted, job)
				return
			}
		}
		p, _, err := s.jfrog.StartOneClickPublish(op, clientIP(r), layerRel, folders)
		var busy *jfrog.BusyError
		if errors.As(err, &busy) {
			s.auditAPIV1(rec, r, rel, http.StatusConflict, 0)
			writeV1Error(w, http.StatusConflict, "publishing", busy.Error())
			return
		}
		if err != nil {
			s.auditAPIV1(rec, r, rel, http.StatusConflict, 0)
			writeV1Error(w, http.StatusConflict, "publish_failed", s.sanitizePublic(err.Error()))
			return
		}
		job := &apiV1Job{
			JobID:         p.ID,
			Path:          rel,
			Status:        p.State,
			PipelineID:    p.ID,
			TokenName:     rec.Name,
			AlreadySealed: alreadySealed,
			ClientRef:     clientRef,
			AttemptNo:     attemptNo,
		}
		mgr.mu.Lock()
		mgr.jobs[job.JobID] = job
		mgr.mu.Unlock()
		s.auditAPIV1Ref(rec, r, rel, http.StatusAccepted, 0, clientRef, attemptNo)
		writeJSON(w, http.StatusAccepted, job)
		return
	}

	// Seal-only path.
	if s.seals == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "seal_unavailable", "封版服务未初始化")
		return
	}
	// D1 (0.9.1): for an already-sealed layer with publish=false, return
	// current state (200 OK) idempotently instead of 409 Conflict.
	var layerRec *seal.LayerRecord
	if !alreadySealed {
		var err error
		layerRec, _, err = s.seals.SealLayer(layerRel, op.Display())
		if err != nil {
			if errors.Is(err, seal.ErrAlreadySealed) {
				alreadySealed = true
			} else if errors.Is(err, seal.ErrResealMismatch) || errors.Is(err, seal.ErrSealAbnormal) || errors.Is(err, seal.ErrLayerHeld) {
				s.auditAPIV1(rec, r, rel, http.StatusConflict, 0)
				writeV1Error(w, http.StatusConflict, "layer_needs_attention", s.sanitizePublic(err.Error()))
				return
			} else {
				s.auditAPIV1(rec, r, rel, http.StatusConflict, 0)
				writeV1Error(w, http.StatusConflict, "seal_failed", s.sanitizePublic(err.Error()))
				return
			}
		} else {
			s.triggerSealedLayerDiffs(layerRel)
			s.searchDirty(layerRel)
		}
	}
	status := "sealed"
	reasonCode := ""
	pipelineID := ""
	manifestSHA := ""
	fileCount := 0
	if layerRec != nil {
		manifestSHA = layerRec.ManifestSHA256
		fileCount = layerRec.FileCount
	} else {
		info := s.seals.LayerStatus(layerRel)
		if info.Record != nil {
			manifestSHA = info.Record.ManifestSHA256
			fileCount = info.Record.FileCount
		}
		if s.jfrog != nil {
			if existing, found := s.jfrog.LatestPipelineForLayer(layerRel); found {
				status = existing.State
				reasonCode = existing.Reason
				pipelineID = existing.ID
			}
		}
	}

	job := &apiV1Job{
		JobID:          newV1ID("job"),
		Path:           rel,
		Status:         status,
		ReasonCode:     reasonCode,
		ManifestSHA256: manifestSHA,
		FileCount:      fileCount,
		PipelineID:     pipelineID,
		TokenName:      rec.Name,
		AlreadySealed:  alreadySealed,
		ClientRef:      clientRef,
		AttemptNo:      attemptNo,
	}
	mgr.mu.Lock()
	mgr.jobs[job.JobID] = job
	mgr.mu.Unlock()
	s.auditAPIV1Ref(rec, r, rel, http.StatusOK, 0, clientRef, attemptNo)
	writeJSON(w, http.StatusOK, job)
}

// handleAPIV1VersionStatus handles GET /api/v1/versions/{rest...} (permAPIToken, scope=read).
func (s *Server) handleAPIV1VersionStatus(w http.ResponseWriter, r *http.Request) {
	rel, okPath := cleanV1RelPath(r.PathValue("rest"))
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeRead, rel)
	if !ok {
		return
	}
	if !okPath {
		s.auditAPIV1(rec, r, rel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_path", "缺少版本路径")
		return
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 3 {
		s.auditAPIV1(rec, r, rel, http.StatusBadRequest, 0)
		writeV1Error(w, http.StatusBadRequest, "invalid_path", "路径须至少包含 3 级（项目/批次/类型层）")
		return
	}
	layerRel := strings.Join(parts[:3], "/")
	status := "ingested"
	reasonCode := ""
	manifestSHA := ""
	fileCount := 0

	if s.seals != nil {
		info := s.seals.LayerStatus(layerRel)
		switch info.State {
		case seal.StateSealed:
			status = "sealed"
		case seal.StateSealing:
			status = "sealing"
		case seal.StateAbnormal:
			status = "needs_attention"
		}
		if info.Record != nil {
			manifestSHA = info.Record.ManifestSHA256
			fileCount = info.Record.FileCount
		}
	}
	var jfrogSummary any
	if s.jfrog != nil {
		if p, found := s.jfrog.LatestPipelineForLayer(layerRel); found {
			// v1.5: a sealing / abnormal layer never reports an
			// older pipeline's state.
			if status != "needs_attention" && status != "sealing" {
				status = p.State
				if p.Reason != "" {
					reasonCode = p.Reason
				}
			}
			jfrogSummary = map[string]any{
				"pipeline_id": p.ID,
				"state":       p.State,
				"stage":       p.Stage,
				"task_id":     p.JFrogTaskID,
			}
		}
	}
	var diffSummary any
	if s.diffs != nil && len(parts) == 4 {
		if cs, ok := s.diffs.GetCardSummary(rel); ok {
			diffSummary = cs
		}
	}

	resp := map[string]any{
		"path":            rel,
		"status":          status,
		"reason_code":     reasonCode,
		"manifest_sha256": manifestSHA,
		"file_count":      fileCount,
		"diff_summary":    diffSummary,
		"jfrog":           jfrogSummary,
	}
	if len(parts) == 4 {
		// Phase 1: the version folder's own JFrog status (the
		// layer status above aggregates every folder).
		if fs := s.folderStatusOf(layerRel, parts[3]); fs != nil {
			resp["folder"] = fs
		}
	}
	s.auditAPIV1(rec, r, rel, http.StatusOK, 0)
	writeJSON(w, http.StatusOK, resp)
}

// handleAPIV1JobStatus handles GET /api/v1/jobs/{id} (permAPIToken, scope=read).
func (s *Server) handleAPIV1JobStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeRead, id)
	if !ok {
		return
	}
	mgr := s.apiV1()
	mgr.mu.Lock()
	job, exists := mgr.jobs[id]
	mgr.mu.Unlock()
	if !exists {
		// Also check if id is directly a pipeline ID.
		if s.jfrog != nil {
			if p, ok := s.jfrog.GetPipeline(id); ok {
				s.auditAPIV1(rec, r, p.LayerRel, http.StatusOK, 0)
				writeJSON(w, http.StatusOK, map[string]any{
					"job_id":      p.ID,
					"path":        p.LayerRel,
					"status":      p.State,
					"reason_code": p.Reason,
					"jfrog":       p,
				})
				return
			}
		}
		s.auditAPIV1(rec, r, id, http.StatusNotFound, 0)
		writeV1Error(w, http.StatusNotFound, "job_not_found", "未找到该任务")
		return
	}

	resp := map[string]any{
		"job_id":          job.JobID,
		"path":            job.Path,
		"status":          job.Status,
		"reason_code":     job.ReasonCode,
		"manifest_sha256": job.ManifestSHA256,
		"file_count":      job.FileCount,
	}
	if job.PipelineID != "" && s.jfrog != nil {
		if p, ok := s.jfrog.GetPipeline(job.PipelineID); ok {
			resp["status"] = p.State
			resp["reason_code"] = p.Reason
			resp["jfrog"] = p
			if s.seals != nil {
				info := s.seals.LayerStatus(p.LayerRel)
				if info.Record != nil {
					resp["manifest_sha256"] = info.Record.ManifestSHA256
					resp["file_count"] = info.Record.FileCount
				}
			}
		}
	}
	if s.diffs != nil && len(strings.Split(job.Path, "/")) == 4 {
		if cs, ok := s.diffs.GetCardSummary(job.Path); ok {
			resp["diff_summary"] = cs
		}
	}

	s.auditAPIV1(rec, r, job.Path, http.StatusOK, 0)
	writeJSON(w, http.StatusOK, resp)
}

// --- Admin Token Management Endpoints (permAdmin) ---

func (s *Server) handleAdminTokensList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok {
		return
	}
	if s.tokens == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "token_store_unavailable", "API 令牌服务未初始化", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"tokens": s.tokens.List(),
	})
}

func (s *Server) handleAdminTokensCreate(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	if s.tokens == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "token_store_unavailable", "API 令牌服务未初始化", "")
		return
	}
	var spec apitoken.CreateSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&spec); err != nil {
		writeCodedError(w, http.StatusBadRequest, "bad_request", "请求参数格式不正确", "")
		return
	}
	spec.CreatedBy = ac.User
	rec, plaintext, err := s.tokens.Create(spec)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "bad_request", s.sanitizePublic(err.Error()), "")
		return
	}
	// Audit creation WITHOUT ever logging plaintext.
	s.auditOp(ac.User, clientIP(r), "创建API令牌", rec.Name,
		fmt.Sprintf("id=%s scopes=%s", rec.ID, strings.Join(rec.Scopes, ",")))
	rec.TokenHash = ""
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"token": rec,
		// Shown ONCE at creation; never retrievable again.
		"plaintext": plaintext,
	})
}

func (s *Server) handleAdminTokensRevoke(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	if s.tokens == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "token_store_unavailable", "API 令牌服务未初始化", "")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		writeCodedError(w, http.StatusBadRequest, "bad_request", "缺少令牌 ID", "")
		return
	}
	rec, err := s.tokens.Revoke(strings.TrimSpace(req.ID))
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "not_found", s.sanitizePublic(err.Error()), "")
		return
	}
	s.auditOp(ac.User, clientIP(r), "吊销API令牌", rec.Name, "id="+rec.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"token": rec,
	})
}

// Keep jfrog import referenced cleanly for type assertions.
var _ *jfrog.PublishPipeline
