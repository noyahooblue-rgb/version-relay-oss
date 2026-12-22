// Chunked-upload HTTP endpoints (plan §3.5 / §4). All of them are POST
// and pass the full write guard (login + CSRF + origin + IP whitelist,
// §5.3). Bodies and replies are JSON, except chunk payloads which are
// raw bytes with the session id and index in the query string.
package web

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/space"
	"version-relay/internal/store"
	"version-relay/internal/upload"
	"version-relay/internal/zipseg"
)

// writeJSONError answers a JSON error in the unified envelope
// (§0.2): {code, error} with the generic
// code for the status. Callers with a specific refusal reason use
// writeCodedError.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeCodedError(w, status, codeForStatus(status), msg, "")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	body := sanitizerOf(w).SanitizeJSON(buf.Bytes())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// uploadErrorStatus maps upload/store errors to HTTP statuses.
func uploadErrorStatus(err error) int {
	switch {
	case errors.Is(err, upload.ErrSessionNotFound), errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, upload.ErrInsufficient):
		return http.StatusInsufficientStorage // 507
	case errors.Is(err, upload.ErrSealed):
		return http.StatusForbidden
	case errors.Is(err, upload.ErrTargetExists), errors.Is(err, upload.ErrConflict),
		errors.Is(err, upload.ErrIncomplete), errors.Is(err, upload.ErrReuse):
		return http.StatusConflict // 409
	case errors.Is(err, upload.ErrHashMismatch), errors.Is(err, upload.ErrChunkDigest):
		return http.StatusUnprocessableEntity // 422
	case errors.Is(err, store.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, store.ErrForbidden):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

// uploadErrorCode maps upload/store errors to specific codes
// (S5-6); anything unmapped falls back to the status generic.
func uploadErrorCode(err error) string {
	switch {
	case errors.Is(err, upload.ErrSessionNotFound):
		return "session_not_found"
	case errors.Is(err, upload.ErrInsufficient):
		return "disk_insufficient"
	case errors.Is(err, upload.ErrSealed):
		return "sealed"
	case errors.Is(err, upload.ErrTargetExists):
		return "target_exists"
	case errors.Is(err, upload.ErrHashMismatch):
		return "hash_mismatch"
	case errors.Is(err, upload.ErrChunkDigest):
		return "chunk_mismatch"
	case errors.Is(err, upload.ErrReuse):
		return "reuse_unavailable"
	default:
		return codeForStatus(uploadErrorStatus(err))
	}
}

func (s *Server) writeUploadErr(w http.ResponseWriter, r *http.Request, username, action string, err error) {
	s.auditOp(username, clientIP(r), action, r.URL.Path, "失败: "+err.Error())
	writeCodedError(w, uploadErrorStatus(err), uploadErrorCode(err), err.Error(), "")
}

// metaJSON renders the public view of an upload session.
func metaJSON(m *upload.Meta) map[string]any {
	return map[string]any{
		"upload_id":    m.ID,
		"target":       m.TargetRel,
		"size":         m.Size,
		"sha256":       m.SHA256,
		"chunk_size":   m.ChunkSize,
		"total_chunks": m.TotalChunks,
		"received":     m.Received(),
		"bitmap":       m.Bitmap,
		"state":        m.State,
	}
}

type uploadInitReq struct {
	Target string `json:"target"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Parts opens a session without a declared hash: every chunk
	// carries its own digest instead (internal/upload/parts.go).
	Parts    bool  `json:"parts"`
	Modified int64 `json:"modified"`
	// SpaceSession optionally links the upload to its §14.3
	// storage reservation (opened via /api/space/reserve).
	SpaceSession string `json:"space_session"`
}

// writeSpaceRefusal renders a §14 refusal with the display numbers
// the frontend shows (§14.3: 数字随拒绝一起返回）.
func (s *Server) writeSpaceRefusal(w http.ResponseWriter, err error) {
	var ref *space.Refusal
	if errors.As(err, &ref) {
		status := http.StatusConflict
		code := "quota_exceeded"
		if errors.Is(err, space.ErrDiskUnknown) {
			// A failed probe is NOT a confirmed shortage: it
			// carries its own code + a retryable status (0.8.2
			// errcode gap batch — the frontend's handling is
			// "retry later", not the cleanup guidance a full
			// disk gets). It previously merged into
			// disk_insufficient, indistinguishable downstream.
			status = http.StatusServiceUnavailable
			code = "disk_unknown"
		} else if errors.Is(err, space.ErrDisk) {
			status = http.StatusInsufficientStorage
			code = "disk_insufficient"
		}
		if errors.Is(err, space.ErrDeleting) {
			code = "batch_deleting"
		}
		writeJSON(w, status, map[string]any{
			"code":    code,
			"error":   err.Error(),
			"numbers": ref.Numbers,
		})
		return
	}
	writeJSONError(w, http.StatusBadRequest, err.Error())
}

func (s *Server) handleUploadInit(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req uploadInitReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	// §14.3 server-side enforcement: with a reservation, the file
	// must be on its declared list and no larger than declared.
	// WITHOUT one (a client bypassing the reservation flow, a
	// browser still running a cached pre-B1 upload.js, a future
	// frontend change that forgets to pass the session), the
	// server opens an IMPLICIT single-file reservation for this
	// file in the same critical section, so its declared bytes
	// are actually HELD — the pre-rc3 CheckAdHoc only re-ran the
	// admission arithmetic and held nothing, so two no-session
	// inits could each pass against the same snapshot and jointly
	// exceed the limit (rc2 incremental review, item B1).
	// Refusing with 400 instead was considered and rejected: it
	// would break every client still holding a cached old page.
	// All reservation rules apply unchanged to the implicit
	// session: declared size is the hard cap, chunk activity
	// touches it, abort/expiry release it, completion converts
	// it at the actual size.
	spaceID := req.SpaceSession
	implicit := false
	if req.SpaceSession != "" {
		res, ok := s.space.Get(req.SpaceSession)
		if !ok || res.Owner != ac.User {
			// Registry code at its canonical status (0.8.2
			// errcode gap batch): this path previously answered
			// the generic bad_request/400 envelope although
			// session_not_found (404) was already registered.
			// The display text is unchanged — the rc3 frontend
			// recovery keys on it until the UI batch moves to
			// code-based branching.
			writeCodedError(w, http.StatusNotFound, "session_not_found", "预留会话不存在或已过期，请重新打开上传会话", "")
			return
		}
		declared, ok := s.space.Declared(req.SpaceSession, req.Target)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "文件不在预留清单内（会话开始后追加文件请开新会话）")
			return
		}
		if req.Size > declared {
			writeJSONError(w, http.StatusBadRequest, "上传大小超过预留声明大小")
			return
		}
	} else {
		// §4.2 resume comes first: a live session from an
		// earlier session-less init already holds its implicit
		// reservation, and Init matches on that reservation id —
		// reuse the hold instead of reserving the same bytes
		// twice (the lost-response / page-refresh retry path;
		// without this, the retry's fresh implicit id never
		// matches and the upload restarts from zero). A
		// resumable session bound to an EXPLICIT reservation is
		// not adopted — its owning client still drives it under
		// that session id — and one whose implicit reservation
		// was already reaped gets a fresh hold and a fresh
		// upload session, exactly like an expired explicit one.
		prevID, resumable := s.uploads.FindResumable(ac.User, req.Target, req.Size, req.SHA256)
		if req.Parts {
			prevID, resumable = s.uploads.FindResumableParts(ac.User, req.Target, req.Size, req.Modified)
		}
		switch {
		case resumable && prevID != "" && s.space.IsImplicit(prevID):
			spaceID = prevID
		case resumable && prevID == "":
			// A pre-rc3 leftover session (created before
			// implicit reservations existed) carries no
			// reservation id: resume it as-is. No new session
			// can take this branch; the window is bounded by
			// the upload session TTL.
			spaceID = ""
		default:
			res, _, err := s.space.ReserveImplicit(ac.User, []space.FileDecl{{Target: req.Target, Size: req.Size}})
			if err != nil {
				s.writeSpaceRefusal(w, err)
				return
			}
			spaceID, implicit = res.ID, true
		}
	}
	chunkSize := int64(s.cfg.Upload.ChunkSizeMB) << 20
	var meta *upload.Meta
	var err error
	if req.Parts {
		meta, err = s.uploads.InitParts(ac.User, req.Target, req.Size, req.Modified, chunkSize, spaceID)
	} else {
		meta, err = s.uploads.Init(ac.User, req.Target, req.Size, req.SHA256, chunkSize, spaceID)
	}
	if err != nil {
		// An implicit session is invisible to the client, so it
		// can never be retried or settled by it: release the file
		// at once instead of leaking the bytes until idle expiry.
		// (An explicit session keeps its declaration — the client
		// may fix the cause and init again under the same session.)
		if implicit {
			s.space.Dropped(spaceID, req.Target)
		}
		s.writeUploadErr(w, r, ac.User, "上传初始化", err)
		return
	}
	// Opening the upload session is itself session progress
	// (§14.3 renewal-by-any-progress): stamp the reservation.
	s.space.Touch(spaceID)
	s.auditOp(ac.User, clientIP(r), "上传初始化", req.Target, "成功")
	writeJSON(w, http.StatusOK, s.metaWithSums(meta))
}

func (s *Server) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	index, err := strconv.Atoi(r.URL.Query().Get("index"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "分块序号不合法")
		return
	}
	// Read at most one chunk plus a byte: the manager rejects wrong sizes.
	chunkSize := int64(s.cfg.Upload.ChunkSizeMB) << 20
	sum := r.Header.Get("X-Chunk-SHA256")
	refs := 0
	if v := r.URL.Query().Get("refs"); v != "" {
		refs, err = strconv.Atoi(v)
		if err != nil || refs < 0 || int64(refs) > chunkSize/zipseg.MinSize+2 {
			writeJSONError(w, http.StatusBadRequest, "分块引用数量不合法")
			return
		}
	}
	data, err := readChunk(r, chunkSize+int64(refs)*upload.RefSize+1)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "读取分块数据失败")
		return
	}
	var meta *upload.Meta
	if sum != "" {
		meta, err = s.uploads.ChunkParts(id, ac.User, index, data, refs, sum)
	} else {
		meta, err = s.uploads.Chunk(id, ac.User, index, data)
	}
	if err != nil {
		s.writeUploadErr(w, r, ac.User, "上传分块", err)
		return
	}
	// §14.3: byte activity keeps the reservation alive.
	if meta.SpaceID != "" {
		s.space.Touch(meta.SpaceID)
	}
	writeJSON(w, http.StatusOK, metaJSON(meta))
}

// readChunk reads a chunk body of at most limit bytes into a buffer of
// the announced size (io.ReadAll would grow and copy it several times).
func readChunk(r *http.Request, limit int64) ([]byte, error) {
	if n := r.ContentLength; n >= 0 && n < limit {
		data := make([]byte, n)
		_, err := io.ReadFull(r.Body, data)
		return data, err
	}
	return io.ReadAll(io.LimitReader(r.Body, limit))
}

// metaWithSums is metaJSON plus what the browser needs to continue a
// parts session: the digests of the chunks already here.
func (s *Server) metaWithSums(m *upload.Meta) map[string]any {
	out := metaJSON(m)
	if m.SHA256 == "" {
		out["parts"] = true
		out["sums"] = m.Sums
		out["reuse"] = s.cfg.Upload.ReuseContent == nil || *s.cfg.Upload.ReuseContent
	}
	return out
}

// handleUploadKnown answers which zip members of the file being
// uploaded already lie here in earlier builds. The body is the list of
// members, 12 bytes each: CRC-32, compressed and full size
// (little-endian); the answer has one bit per member.
func (s *Server) handleUploadKnown(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if v := s.cfg.Upload.ReuseContent; v != nil && !*v {
		writeJSON(w, http.StatusOK, map[string]any{"have": ""})
		return
	}
	body, err := readChunk(r, 12*400_000+1)
	if err != nil || len(body)%12 != 0 {
		writeJSONError(w, http.StatusBadRequest, "成员清单不合法")
		return
	}
	keys := make([]zipseg.Key, len(body)/12)
	for i := range keys {
		b := body[12*i:]
		keys[i] = zipseg.Key{CRC: binary.LittleEndian.Uint32(b), CSize: binary.LittleEndian.Uint32(b[4:]), USize: binary.LittleEndian.Uint32(b[8:])}
	}
	have, err := s.uploads.Known(r.URL.Query().Get("id"), ac.User, keys)
	if err != nil {
		s.writeUploadErr(w, r, ac.User, "上传复用查询", err)
		return
	}
	bits := make([]byte, (len(have)+7)/8)
	for i, h := range have {
		if h {
			bits[i/8] |= 1 << (i % 8)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"have": base64.StdEncoding.EncodeToString(bits)})
}

// registerReplaced lists an overwritten file's trash session like a
// deletion and moves its uploader metadata along.
func (s *Server) registerReplaced(ac *authContext, ip, session, rel string) {
	op := ac.Operator(ip)
	s.trashIdx.recordReplace(session, rel, "由 "+op.Display()+" 替换", op)
	if terr := s.filemeta.ToTrash(session, rel); terr != nil {
		s.auditOp(ac.User, ip, "替换", rel, "旧文件元数据迁入回收区失败: "+terr.Error())
	}
}

type uploadIDReq struct {
	UploadID  string `json:"upload_id"`
	Overwrite bool   `json:"overwrite"`
	// ListSHA256 completes a parts session: the SHA-256 of all chunk
	// digests in order.
	ListSHA256 string `json:"list_sha256"`
}

func (s *Server) decodeUploadID(w http.ResponseWriter, r *http.Request) (uploadIDReq, bool) {
	var req uploadIDReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return req, false
	}
	return req, true
}

func (s *Server) handleUploadStatus(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	req, ok := s.decodeUploadID(w, r)
	if !ok {
		return
	}
	meta, err := s.uploads.Status(req.UploadID, ac.User)
	if err != nil {
		s.writeUploadErr(w, r, ac.User, "上传状态查询", err)
		return
	}
	writeJSON(w, http.StatusOK, s.metaWithSums(meta))
}

func (s *Server) handleUploadComplete(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	req, ok := s.decodeUploadID(w, r)
	if !ok {
		return
	}
	fin, release := s.finished.begin(ac.User, req.UploadID, time.Now())
	defer release()
	if fin.resp != nil && fin.list == req.ListSHA256 {
		writeJSON(w, http.StatusOK, fin.resp)
		return
	}
	// §14 accounting prep: capture the session's reservation link
	// and the overwritten file's current size BEFORE Complete
	// consumes the session.
	preMeta, _ := s.uploads.Status(req.UploadID, ac.User)
	var oldSize int64
	if preMeta != nil {
		if labs, _, _, rerr := s.resolveRel(preMeta.TargetRel); rerr == nil {
			if st, serr := os.Stat(labs); serr == nil && !st.IsDir() {
				oldSize = st.Size()
			}
		}
	}
	var landed string
	var repInfo *upload.ReplaceInfo
	var err error
	if req.ListSHA256 != "" {
		landed, repInfo, err = s.uploads.CompleteParts(req.UploadID, ac.User, req.ListSHA256, req.Overwrite)
	} else {
		landed, repInfo, err = s.uploads.CompleteWithInfo(req.UploadID, ac.User, req.Overwrite)
	}
	if err != nil {
		// Audit A2: the replacement failed and the old file could not
		// be put back; it rests in the trash and must be listed there.
		if repInfo != nil && preMeta != nil {
			s.registerReplaced(ac, clientIP(r), repInfo.Session, preMeta.TargetRel)
			s.space.AddUsage(preMeta.TargetRel, -oldSize)
			s.auditOp(ac.User, clientIP(r), "替换", preMeta.TargetRel,
				fmt.Sprintf("失败: 新文件未落位，旧文件（%d 字节）保留在回收区 %s，可恢复", repInfo.OldSize, repInfo.Session))
		}
		// §3/§14.3 race with sealing: a commit refused by the freeze
		// releases the reservation entry for this file AND deletes
		// its temp file (R1) — the upload manager keeps the session
		// on refusal, so the web layer aborts it; the queue item
		// shows the refusal reason and re-queues from scratch.
		if errors.Is(err, upload.ErrSealed) {
			if preMeta != nil && preMeta.SpaceID != "" {
				s.space.Dropped(preMeta.SpaceID, preMeta.TargetRel)
			}
			_ = s.uploads.Abort(req.UploadID, ac.User)
		}
		// R4: the target did not exist when this session opened but
		// exists now — another session landed it meanwhile. This is
		// a same-name collision, NOT an overwrite confirmation:
		// Complete already refused (the winner's file is never
		// overwritten); release the loser's reservation entry and
		// drop its temp file. (When the target existed at init, the
		// reservation and session stay: the client may confirm and
		// retry with overwrite=true.)
		// M5 fix: the session abort must NOT be gated on having a
		// space reservation — a session can exist without one
		// (session-less bypass flow), and a surviving loser session
		// could simply retry with overwrite=true and overwrite
		// the winner's file after all, defeating the refusal
		// (found by TestM5R4ConcurrentSameNameLoserRefused;
		// the same rule covers both flows). Only the
		// reservation release needs the SpaceID. (Since the B1
		// fix on rc2 the shipped frontend DOES reserve per batch;
		// the ad-hoc path remains the server-side fallback.)
		if errors.Is(err, upload.ErrTargetExists) && preMeta != nil &&
			!preMeta.ExistedAtInit {
			if preMeta.SpaceID != "" {
				s.space.Dropped(preMeta.SpaceID, preMeta.TargetRel)
			}
			_ = s.uploads.Abort(req.UploadID, ac.User)
		}
		s.writeUploadErr(w, r, ac.User, "上传落位", err)
		return
	}
	// §14.2/§14.3: account the landed bytes. With a reservation,
	// the file's declared bytes convert at the actual size; an
	// overwritten predecessor's bytes come back off either way.
	if preMeta != nil && preMeta.SpaceID != "" {
		if lerr := s.space.Landed(preMeta.SpaceID, landed, preMeta.Size); lerr != nil {
			s.auditOp(ac.User, clientIP(r), "空间预留结转", landed, "失败: "+lerr.Error())
		}
		if oldSize > 0 {
			s.space.AddUsage(landed, -oldSize)
		}
	} else if preMeta != nil {
		s.space.AddUsage(landed, preMeta.Size-oldSize)
	}
	// M5 (R4): a confirmed replacement moved the
	// old file into the trash area inside Complete. Register it
	// like a deletion — same index, same restorability — with the
	// 「由 <姓名> 替换」 note, migrate the old file's uploader
	// metadata to the trash key (BEFORE the new file's Record
	// below overwrites the live key), and audit the 「替换」
	// action with the operator frozen at action time (§13.4).
	if repInfo != nil {
		s.registerReplaced(ac, clientIP(r), repInfo.Session, landed)
		s.auditOp(ac.User, clientIP(r), "替换", landed,
			fmt.Sprintf("旧文件（%d 字节）已移入回收区 %s，可恢复", repInfo.OldSize, repInfo.Session))
	}
	// §13.9 item 7: freeze the uploader identity onto the landed
	// file (files copied in via Explorer never get an entry → "—").
	// S5 (§11 M3): the entry also stamps size + modification time
	// so display recognition double-checks them.
	var fsize int64
	var fmod time.Time
	if labs, _, _, rerr := s.resolveRel(landed); rerr == nil {
		if st, serr := os.Stat(labs); serr == nil {
			fsize, fmod = st.Size(), st.ModTime()
		}
	}
	if err := s.filemeta.Record(landed, ac.Operator(clientIP(r)), fsize, fmod, time.Now()); err != nil {
		s.auditOp(ac.User, clientIP(r), "上传人元数据", landed, "记录失败: "+err.Error())
	}
	s.auditOp(ac.User, clientIP(r), "上传完成", landed, "成功")
	resp := map[string]any{"landed": landed}
	if repInfo != nil {
		resp["replaced"] = true
		resp["trash_session"] = repInfo.Session
	}
	fin.list, fin.at, fin.resp = req.ListSHA256, time.Now(), resp
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUploadAbort(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	req, ok := s.decodeUploadID(w, r)
	if !ok {
		return
	}
	preMeta, _ := s.uploads.Status(req.UploadID, ac.User)
	if err := s.uploads.Abort(req.UploadID, ac.User); err != nil {
		s.writeUploadErr(w, r, ac.User, "上传中止", err)
		return
	}
	// §14.3: an aborted file's declared bytes are released.
	if preMeta != nil && preMeta.SpaceID != "" {
		s.space.Dropped(preMeta.SpaceID, preMeta.TargetRel)
	}
	s.auditOp(ac.User, clientIP(r), "上传中止", req.UploadID, "成功")
	writeJSON(w, http.StatusOK, map[string]any{"aborted": req.UploadID})
}

// handleUploadUnfinished is the Q3 (0.8.2) "my
// unfinished uploads" list: the caller's own resumable sessions
// only, newest first. The frontend polls it after login and shows
// the bottom-right capsule 「有 N 个文件未传完」 on every page
// when the count is non-zero; expired sessions simply drop off
// (the cleanup loop removes them). "hash_mismatch" sessions are
// excluded — they are kept for investigation, not resumption (see
// upload.Manager.ListUnfinished). Each row additionally carries
// last_active and the Q3-2 resumable/reason pair (contract §2.4).
func (s *Server) handleUploadUnfinished(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	ttl := time.Duration(s.cfg.Upload.SessionExpireHours) * time.Hour
	metas := s.uploads.ListUnfinished(ac.User, time.Now(), ttl)
	out := make([]map[string]any, 0, len(metas))
	for i := range metas {
		row := metaJSON(&metas[i])
		row["last_active"] = metas[i].LastActive.Format(time.RFC3339)
		resumable, reason := s.sessionResumable(&metas[i])
		row["resumable"] = resumable
		row["reason"] = reason
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out, "count": len(out)})
}

// sessionResumable judges whether one unfinished session can
// still be resumed (contract §2.4, Q3-2). The first matching
// reason wins, in this order: the target batch is gone from
// disk; the governing type layer is sealed / sealing / abnormal;
// the session's space reservation is no longer on record
// (reservation expiry normally aborts the session outright —
// Q3-1 — so this is the belt-and-braces case of a meta that
// outlived its reservation); the temp file was cleaned up.
// Anything else is resumable, with an empty reason.
func (s *Server) sessionResumable(m *upload.Meta) (bool, string) {
	segs := strings.Split(m.TargetRel, "/")
	if len(segs) >= 2 {
		if _, _, _, err := s.resolveRel(strings.Join(segs[:2], "/")); err != nil {
			return false, "目标批次已删除"
		}
	}
	if layer, ok := seal.GoverningLayer(m.TargetRel); ok {
		switch s.seals.LayerStatus(layer).State {
		case seal.StateSealed:
			return false, "目标层已封版"
		case seal.StateSealing:
			return false, "目标层封版中"
		case seal.StateAbnormal:
			return false, "目标层封版异常"
		}
	}
	if m.SpaceID != "" {
		if _, ok := s.space.Get(m.SpaceID); !ok {
			return false, "预留已过期"
		}
	}
	if !s.uploads.TempExists(m.ID) {
		return false, "临时文件已清除"
	}
	return true, ""
}
