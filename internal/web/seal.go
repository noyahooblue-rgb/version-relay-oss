// Seal / unseal / verify / delete endpoints (plan §3.5, §6;
// plan-0.8.0 §1.2/§3/§7/§9 for the type-layer move).
//
// 0.8.0 M1: the seal unit is the level-3 TYPE LAYER. /api/seal,
// /api/unseal and /api/verify now take a layer path; the 0.7.0
// version-folder seal/unseal endpoints are REMOVED (a level-4 path
// is refused with directions, §7/§9). Old-format seals leave only
// through /api/seal/release-legacy[/all]. Layer status and history
// are queryable at /api/seal/layer-status and /api/seal/history.
// Seal/unseal/delete/legacy-release register in the shared lock
// manager (oplock) in the same critical section the JFrog task
// Start consults (plan-0.8.0 §3/§6).
//
// Seal and verify are asynchronous tasks (§3.5): hashing a whole
// layer can take minutes, so POST returns a task id immediately and
// the page polls /api/seal/status. Unseal runs synchronously, gated
// by the typed-name confirmation. Delete keeps the §3.5 two-step
// confirmation-token flow, then parks the version in the trash
// area instead of erasing it.
//
// All endpoints are POST and pass the full write guard (login +
// CSRF + origin + IP whitelist, §5.3).
package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// ---------- async task registry (§3.5) ----------

type sealTask struct {
	ID       string   `json:"task_id"`
	Kind     string   `json:"kind"` // "seal" | "verify"
	Path     string   `json:"path"`
	State    string   `json:"state"` // "running" | "done" | "failed"
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// SidecarWarning (0.8.6): set to the
	// fixed text 「首次上传前需补算，会较慢」 when the seal
	// succeeded but the remote-comparison sidecar could not be
	// written even after one automatic retry. A dedicated field —
	// separate from Warnings — so the result page can render it
	// prominently; Warnings keeps carrying it too.
	SidecarWarning string     `json:"sidecar_warning,omitempty"`
	Diff           *seal.Diff `json:"diff,omitempty"`
	FileCount      int        `json:"file_count,omitempty"`
	TotalSize      int64      `json:"total_size,omitempty"`
	// P6 determinate progress (0.8.2): files hashed so far / total
	// files, reported by the seal task while running and left at
	// done == total after a successful seal (verify tasks keep 0).
	// FolderCount is the sealed record's version-folder count,
	// set with FileCount on success (P-12 completion wording).
	ProgressDone  int `json:"progress_done"`
	ProgressTotal int `json:"progress_total"`
	FolderCount   int `json:"folder_count,omitempty"`
	// Cleaned lists the folders a feature_cleanup task moved to the
	// trash (rc6 B2), in order; on failure, those done before it.
	Cleaned    []string  `json:"cleaned,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`

	user string // audit attribution, not serialized
	ip   string
	op   users.Operator // frozen actor identity (§13.4), not serialized
}

type taskRegistry struct {
	mu      sync.Mutex
	tasks   map[string]*sealTask
	running map[string]string // path -> task id, for conflict detection
}

func newTaskRegistry() *taskRegistry {
	return &taskRegistry{tasks: map[string]*sealTask{}, running: map[string]string{}}
}

// start registers a running task for path; it fails when another task
// already runs for the same version (§10.3 race: the latecomer gets a
// clear conflict, never a silent queue).
func (reg *taskRegistry) start(kind, path, user, ip string) (*sealTask, bool) {
	return reg.startOp(kind, path, users.Operator{Login: user, IP: ip})
}

// startOp is start with the actor's frozen identity (§13.4).
func (reg *taskRegistry) startOp(kind, path string, op users.Operator) (*sealTask, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if _, busy := reg.running[path]; busy {
		return nil, false
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, false
	}
	t := &sealTask{
		ID: hex.EncodeToString(idBytes), Kind: kind, Path: path,
		State: "running", StartedAt: time.Now(), user: op.Login, ip: op.IP, op: op,
	}
	reg.tasks[t.ID] = t
	reg.running[path] = t.ID
	return t, true
}

// finishWith is finish with the task's result fields published
// under the SAME lock hold (fill runs inside the critical
// section). Result fields must go through here, never through
// bare assignments on the shared task pointer: get/runningCopy
// copy the whole struct under the lock, so a lock-free write
// races the copy — and a torn slice header (Warnings, Diff)
// can corrupt a concurrent JSON encode. (0.8.2 backend
// walkthrough condition C-1: the seal/verify goroutines used
// to assign FileCount/FolderCount/TotalSize/Warnings/Diff
// between the work call and finish, outside reg.mu.)
func (reg *taskRegistry) finishWith(t *sealTask, err error, fill func(*sealTask)) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if fill != nil {
		fill(t)
	}
	t.FinishedAt = time.Now()
	if err != nil {
		t.State = "failed"
		t.Error = err.Error()
	} else {
		t.State = "done"
	}
	delete(reg.running, t.Path)
}

// applySealResult publishes a finished seal's result fields onto
// its task. It runs inside the registry lock (finishWith's fill),
// and is split out so the sidecar_warning derivation is testable
// without a running seal.
func applySealResult(t *sealTask, rec *seal.LayerRecord, warnings []string) {
	t.FileCount = rec.FileCount
	t.FolderCount = len(rec.Folders)
	t.TotalSize = rec.TotalSize
	t.Warnings = warnings
	t.SidecarWarning = seal.SidecarWarningFrom(warnings)
}

func (reg *taskRegistry) get(id string) (*sealTask, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	t, ok := reg.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

// setProgress records a running task's P6 progress under the
// registry lock, so status polls (get's locked copy) never race
// the seal goroutine's updates.
func (reg *taskRegistry) setProgress(t *sealTask, done, total int) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	t.ProgressDone = done
	t.ProgressTotal = total
}

// runningCopy returns a copy of the task currently running for
// path, if any (the layer-status progress attachment).
func (reg *taskRegistry) runningCopy(path string) (*sealTask, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	id, ok := reg.running[path]
	if !ok {
		return nil, false
	}
	t, ok := reg.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

// ---------- delete confirmation tokens (§3.5) ----------

type deleteToken struct {
	user    string
	path    string
	expires time.Time
}

type deleteTokenStore struct {
	mu     sync.Mutex
	tokens map[string]deleteToken
}

func newDeleteTokenStore() *deleteTokenStore {
	return &deleteTokenStore{tokens: map[string]deleteToken{}}
}

func (d *deleteTokenStore) issue(user, path string, now time.Time) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, v := range d.tokens { // opportunistic expiry sweep
		if now.After(v.expires) {
			delete(d.tokens, k)
		}
	}
	d.tokens[tok] = deleteToken{user: user, path: path, expires: now.Add(5 * time.Minute)}
	return tok, nil
}

// consume validates and burns a token (one-time use: a token that
// matched user + path is consumed even if a later check fails, so it
// can never be replayed or brute-forced in halves).
func (d *deleteTokenStore) consume(tok, user, path string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.tokens[tok]
	if !ok {
		return false
	}
	if v.user != user || v.path != path {
		return false
	}
	delete(d.tokens, tok)
	return now.Before(v.expires)
}

// ---------- shared helpers ----------

type pathReq struct {
	Path string `json:"path"`
}

func decodePathReq(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req pathReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return "", false
	}
	return strings.TrimSpace(req.Path), true
}

// requireVersionDir enforces the §4.4.8 protocol constraint and the
// directory's existence. It answers the request on failure.
func (s *Server) requireVersionDir(w http.ResponseWriter, rel string) bool {
	segs, err := store.SplitRel(rel)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if len(segs) != 4 {
		writeJSONError(w, http.StatusBadRequest, "目标必须是第 4 级版本目录（业务线/批次/类型/版本号）")
		return false
	}
	_, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return false
	}
	if !fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "目标不是目录")
		return false
	}
	return true
}

// writeStoreErrJSON is writeStoreErr for the JSON write endpoints.
func writeStoreErrJSON(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalid):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "路径不存在")
	case errors.Is(err, store.ErrForbidden):
		writeJSONError(w, http.StatusForbidden, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "服务器内部错误: "+err.Error())
	}
}

// sealErrorStatus maps seal errors to HTTP statuses.
func sealErrorStatus(err error) int {
	switch {
	case errors.Is(err, seal.ErrAlreadySealed), errors.Is(err, seal.ErrNotSealed),
		errors.Is(err, seal.ErrManifestTampered), errors.Is(err, seal.ErrAlreadySealing),
		errors.Is(err, seal.ErrSealAbnormal), errors.Is(err, seal.ErrLayerHeld), errors.Is(err, seal.ErrHasLegacySeals),
		errors.Is(err, seal.ErrNoVersionFolders), errors.Is(err, seal.ErrUnsealWindow),
		errors.Is(err, seal.ErrResealMismatch), errors.Is(err, seal.ErrNotAbnormal):
		return http.StatusConflict
	case errors.Is(err, store.ErrInvalid), errors.Is(err, seal.ErrNotVersionDir),
		errors.Is(err, seal.ErrNotTypeLayer), errors.Is(err, seal.ErrTypeName),
		errors.Is(err, seal.ErrNotLegacySeal), errors.Is(err, seal.ErrNoLegacySeal),
		errors.Is(err, seal.ErrUnsealMode), errors.Is(err, seal.ErrUnsealTarget),
		errors.Is(err, seal.ErrClearReason):
		return http.StatusBadRequest
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrForbidden):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

// requireLayerDir enforces the plan-0.8.0 protocol constraint: seal
// operations target exactly the level-3 type layer. A level-4
// version path gets the §7 removal notice, not a silent 400.
func (s *Server) requireLayerDir(w http.ResponseWriter, rel string) bool {
	segs, err := store.SplitRel(rel)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if len(segs) == 4 {
		writeJSONError(w, http.StatusBadRequest, "封版已上移到类型层：0.7.0 的版本文件夹级封版/解封接口已删除，请对类型层路径（业务线/批次/类型）操作；旧版封版请用一键解除")
		return false
	}
	if len(segs) != 3 {
		writeJSONError(w, http.StatusBadRequest, "目标必须是第 3 级类型层目录（业务线/批次/类型）")
		return false
	}
	_, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return false
	}
	if !fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "目标不是目录")
		return false
	}
	return true
}

// beginLayerOp registers a type-layer operation in the shared lock
// manager (plan-0.8.0 §3/§6): the registration and the JFrog task
// set are consulted in ONE critical section, so an unseal can never
// slip between a task's check and its registration. It answers the
// request on refusal.
func (s *Server) beginLayerOp(w http.ResponseWriter, scope, kind string) (func(), bool) {
	if s.ops == nil {
		return func() {}, true
	}
	release, err := s.ops.BeginOp(scope, kind)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return nil, false
	}
	return release, true
}

// refuseIfLayerFrozen refuses a write/delete under a frozen type
// layer (sealing / sealed / abnormal). A version folder's own
// legacy seal does NOT trigger this guard — legacy folders leave
// through the release entries, and deleting one is handled by the
// caller's legacy branch.
func (s *Server) refuseIfLayerFrozen(w http.ResponseWriter, r *http.Request, ac *authContext, rel, action string) bool {
	layer, ok := seal.GoverningLayer(rel)
	if !ok {
		return false
	}
	if why := s.seals.WindowRefusal(rel); why != "" {
		// v1.5: an open unseal window locks the layer root and the
		// folders that existed at unseal time.
		msg := why + "，禁止" + action
		s.auditOp(ac.User, clientIP(r), "解封窗口拒绝", rel, msg)
		writeCodedError(w, http.StatusForbidden, "sealed", msg, "")
		return true
	}
	if !s.seals.LayerFrozen(layer) {
		return false
	}
	msg := "该路径所在类型层" + layer + "已封版（或封版中/封版异常），禁止" + action + "；请先整层解封"
	s.auditOp(ac.User, clientIP(r), "封版冻结拒绝", rel, msg)
	// The registry's "sealed" code names exactly this class
	// (目标已封版或所在类型层已冻结); the delete previews carry
	// the same code for it (confirmation item 4-1), so a
	// preview blocker and the real refusal agree on the code.
	writeCodedError(w, http.StatusForbidden, "sealed", msg, "")
	return true
}

func baseName(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[i+1:]
	}
	return rel
}

// ---------- handlers ----------

// refuseIfJFrogActive enforces §4.8 (plan-0.7.0): while a version has
// a non-terminal JFrog task, deleting it, unsealing it (取消封版) or
// re-sealing it (重新封版) is refused server-side, naming the task
// state — the task's manifest fingerprint, grouping and mismatch
// list are all anchored to the current sealed content.
func (s *Server) refuseIfJFrogActive(w http.ResponseWriter, r *http.Request, ac *authContext, rel, action string) bool {
	if s.jfrog == nil {
		return false
	}
	task, ok := s.jfrog.HasActiveFor(rel)
	if !ok {
		return false
	}
	msg := "该版本存在未结束的 JFrog 上传任务（状态 " + task.State + "），任务结束前不能" + action
	s.auditOp(ac.User, clientIP(r), "JFrog 任务保护拒绝", rel, msg)
	writeJSONError(w, http.StatusConflict, msg)
	return true
}

// guardJFrogVersionOp is refuseIfJFrogActive PLUS the same-lock
// registration (item ②): on success it returns a
// release func the caller holds for the WHOLE operation (defer it;
// for async work, defer it inside the goroutine), so no upload task
// can be created for the version mid-operation — the §4.8 check and
// Start's task registration share the Manager's lock domain instead
// of being a check-then-act pair. On refusal it writes the response
// and returns ok=false.
func (s *Server) guardJFrogVersionOp(w http.ResponseWriter, r *http.Request, ac *authContext, rel, action string) (func(), bool) {
	if s.jfrog == nil {
		return func() {}, true
	}
	release, active, err := s.jfrog.BeginVersionOp(rel)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return nil, false
	}
	if active != nil {
		msg := "该版本存在未结束的 JFrog 上传任务（状态 " + active.State + "），任务结束前不能" + action
		s.auditOp(ac.User, clientIP(r), "JFrog 任务保护拒绝", rel, msg)
		writeJSONError(w, http.StatusConflict, msg)
		return nil, false
	}
	return release, true
}

func (s *Server) handleSeal(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireLayerDir(w, rel) {
		return
	}
	// Synchronous pre-check: a non-compliant type name can never
	// seal (§1.1) — refuse at once instead of failing the task.
	if !seal.IsTypeName(seal.TypeNameOf(rel)) {
		writeJSONError(w, http.StatusBadRequest, seal.ErrTypeName.Error()+": "+seal.TypeNameOf(rel))
		return
	}
	// Synchronous pre-check: a layer with legacy seals below it
	// refuses sealing until they are released (§7). SealLayer
	// re-checks inside the task (TOCTOU).
	if legacy := s.seals.LegacySeals(rel); len(legacy) > 0 {
		writeJSONError(w, http.StatusConflict, seal.ErrHasLegacySeals.Error()+"，请先一键解除")
		return
	}
	releaseOp, ok := s.beginLayerOp(w, rel, "封版")
	if !ok {
		return
	}
	if info := s.seals.LayerStatus(rel); info.State == seal.StateSealed {
		releaseOp()
		writeJSONError(w, http.StatusConflict, seal.ErrAlreadySealed.Error()+": "+rel)
		return
	}
	task, started := s.sealTasks.startOp("seal", rel, ac.Operator(clientIP(r)))
	if !started {
		releaseOp()
		writeJSONError(w, http.StatusConflict, "该类型层已有封版/校验任务正在执行，请等待其完成")
		return
	}
	go func() {
		defer releaseOp()
		rec, warnings, err := s.seals.SealLayerBy(rel, task.op, func(done, total int) {
			s.sealTasks.setProgress(task, done, total)
		})
		if err == nil {
			result := "成功"
			if len(warnings) > 0 {
				result = "成功（只读设置有警告）"
			}
			s.auditOp(task.user, task.ip, "封版", rel, result)
			s.warmSealedLayerPkgIndexes(rel)
			s.triggerSealedLayerDiffs(rel)
			if seal.SidecarWarningFrom(warnings) != "" {
				s.auditOp(task.user, task.ip, "封版附属数据", rel,
					"写入失败（已自动重试一次）："+seal.SidecarWarningText)
			}
		} else {
			s.auditOp(task.user, task.ip, "封版", rel, "失败: "+err.Error())
		}
		// Result fields are published inside the registry lock
		// (walkthrough condition C-1) — see finishWith.
		s.sealTasks.finishWith(task, err, func(t *sealTask) {
			if err == nil {
				applySealResult(t, rec, warnings)
			}
		})
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": task.ID, "state": "running"})
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireLayerDir(w, rel) {
		return
	}
	info := s.seals.LayerStatus(rel)
	if info.Record == nil || (info.State != seal.StateSealed && info.State != seal.StateAbnormal) {
		writeJSONError(w, http.StatusConflict, seal.ErrNotSealed.Error()+": "+rel)
		return
	}
	releaseOp, ok := s.beginLayerOp(w, rel, "校验完整性")
	if !ok {
		return
	}
	task, started := s.sealTasks.start("verify", rel, ac.User, clientIP(r))
	if !started {
		releaseOp()
		writeJSONError(w, http.StatusConflict, "该类型层已有封版/校验任务正在执行，请等待其完成")
		return
	}
	go func() {
		defer releaseOp()
		ldiff, err := s.seals.VerifyLayer(rel)
		var diff *seal.Diff
		if err == nil {
			// The status endpoint's shape stays the §6.5 Diff.
			diff = &seal.Diff{
				OK: ldiff.OK, ManifestTampered: ldiff.ManifestTampered,
				ManifestMissing: ldiff.ManifestMissing,
				Missing:         ldiff.Missing, Extra: ldiff.Extra, Changed: ldiff.Changed,
			}
			result := "一致"
			if !diff.OK {
				result = "发现差异"
			}
			s.auditOp(task.user, task.ip, "封版校验", rel, result)
		} else {
			s.auditOp(task.user, task.ip, "封版校验", rel, "失败: "+err.Error())
		}
		// Same C-1 publication rule as the seal goroutine.
		s.sealTasks.finishWith(task, err, func(t *sealTask) {
			if diff != nil {
				t.Diff = diff
			}
		})
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": task.ID, "state": "running"})
}

func (s *Server) handleSealStatus(w http.ResponseWriter, r *http.Request) {
	_, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	task, ok := s.sealTasks.get(req.TaskID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "任务不存在或已过期")
		return
	}
	writeJSON(w, http.StatusOK, task)
}

type unsealReq struct {
	Path        string `json:"path"`
	ConfirmName string `json:"confirm_name"`
	// Mode is "append" (default: add new versions; version admins)
	// or "delete" (open one version for delete + re-upload; system
	// admins only, Target names the version). Overall design v1.5.
	Mode   string `json:"mode"`
	Target string `json:"target"`
}

func (s *Server) handleUnseal(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req unsealReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel := strings.TrimSpace(req.Path)
	if !s.requireLayerDir(w, rel) {
		return
	}
	releaseOp, ok := s.beginLayerOp(w, rel, "解封")
	if !ok {
		return
	}
	defer releaseOp()
	// Second confirmation: the operator types the type layer's
	// name by hand — a mis-click cannot unseal a whole layer.
	if req.ConfirmName != baseName(rel) {
		s.auditOp(ac.User, clientIP(r), "解封拒绝", rel, "二次确认的目录名不一致")
		writeJSONError(w, http.StatusBadRequest, "二次确认失败：请输入类型层目录名「"+baseName(rel)+"」")
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = seal.UnsealAppend
	}
	target := strings.TrimSpace(req.Target)
	if mode == seal.UnsealDelete && !ac.IsAdmin() {
		s.auditOp(ac.User, clientIP(r), "解封拒绝", rel, "删除解封只允许系统管理员")
		writeCodedError(w, http.StatusForbidden, "forbidden", "删除解封只允许系统管理员操作", "")
		return
	}
	remoteNote := ""
	if mode == seal.UnsealDelete && target != "" {
		// 删除守卫 runs before the window opens: only a layer being
		// published is refused; JFrog is not queried (12-20 用户规矩).
		if lr := s.seals.LayerRecordOf(rel); lr != nil && lr.State == seal.StateSealed && lr.HasFolder(target) {
			st, code, msg, note := s.deleteGuard(rel)
			if st != http.StatusOK {
				s.auditOp(ac.User, clientIP(r), "解封拒绝", rel, "删除解封 "+target+"："+msg)
				writeCodedError(w, st, code, msg, "")
				return
			}
			remoteNote = "；" + note
		}
	}
	if err := s.seals.UnsealLayerMode(rel, ac.Operator(clientIP(r)), mode, target); err != nil {
		s.auditOp(ac.User, clientIP(r), "解封", rel, "失败: "+err.Error())
		writeJSONError(w, sealErrorStatus(err), err.Error())
		return
	}
	detail := "成功（追加解封：已有版本和层根保持锁定，只能新建版本文件夹）"
	if mode == seal.UnsealDelete {
		detail = "成功（删除解封：只开放 " + target + "，其余版本和层根锁定" + remoteNote + "）"
	}
	s.auditOp(ac.User, clientIP(r), "解封", rel, detail)
	writeJSON(w, http.StatusOK, map[string]any{"unsealed": rel, "mode": mode, "target": target})
}

type clearAbnormalReq struct {
	Path        string `json:"path"`
	ConfirmName string `json:"confirm_name"`
	Reason      string `json:"reason"`
}

// handleClearAbnormal is the permAdmin-only exit from “需要处理”
// (overall design v1.5): unseal and verify cannot clear a reseal
// mismatch. The layer goes back to unsealed with no guard; it is
// then resealed from scratch.
func (s *Server) handleClearAbnormal(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req clearAbnormalReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel := strings.TrimSpace(req.Path)
	if !s.requireLayerDir(w, rel) {
		return
	}
	if req.ConfirmName != baseName(rel) {
		writeJSONError(w, http.StatusBadRequest, "二次确认失败：请输入类型层目录名「"+baseName(rel)+"」")
		return
	}
	releaseOp, ok := s.beginLayerOp(w, rel, "清除需要处理")
	if !ok {
		return
	}
	defer releaseOp()
	prev := s.seals.LayerStatus(rel)
	before := ""
	if prev.Record != nil {
		before = prev.Record.AbnormalReason
	}
	if err := s.seals.ClearAbnormalBy(rel, ac.Operator(clientIP(r)), req.Reason); err != nil {
		s.auditOp(ac.User, clientIP(r), "清除需要处理", rel, "失败: "+err.Error())
		writeJSONError(w, sealErrorStatus(err), err.Error())
		return
	}
	if s.seals.Held(rel) != "" { // the admin has settled it by hand
		s.dropCleanupJournal(rel)
	}
	s.auditOp(ac.User, clientIP(r), "清除需要处理", rel, "成功；原状态原因："+before+"；清除原因："+strings.TrimSpace(req.Reason))
	writeJSON(w, http.StatusOK, map[string]any{"cleared": rel, "state": seal.StateUnsealed})
}

// ---------- layer status / history / legacy release (§7, §9) ----------

// layerFolderJSON is one folders[] row of the layer-status
// answer: the seal FolderDigest plus the version folder's
// preview list (0.8.3 第三批 #12) — the folder's 3 largest
// files, recursive. preview_files is always present (empty
// when the folder has no files or the preview walk failed),
// so readers never have to probe for the field.
type layerFolderJSON struct {
	seal.FolderDigest
	PreviewFiles []seal.PreviewFile `json:"preview_files"`
}

func foldersWithPreviews(folders []seal.FolderDigest, previews map[string][]seal.PreviewFile) []layerFolderJSON {
	out := make([]layerFolderJSON, 0, len(folders))
	for _, fd := range folders {
		pf := previews[fd.Name]
		if pf == nil {
			pf = []seal.PreviewFile{}
		}
		out = append(out, layerFolderJSON{FolderDigest: fd, PreviewFiles: pf})
	}
	return out
}

// handleSealLayerStatus answers the §9 status query for a type
// layer: the COMPLETE state set (unsealed / sealing / sealed /
// abnormal), freeze + stale facts, the legacy seals below it
// (old_seal markers) and the root loose-file count.
func (s *Server) handleSealLayerStatus(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	_ = ac
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireLayerDir(w, rel) {
		return
	}
	info := s.seals.LayerStatus(rel)
	// #12 previews are best-effort: a walk failure leaves every
	// folder's preview_files empty rather than failing the
	// whole status answer (same degrade rule as DiskStats).
	previews, _ := s.seals.FolderPreviews(rel)
	resp := map[string]any{
		"path":              rel,
		"state":             info.State,
		"frozen":            info.Frozen,
		"manifest_stale":    info.ManifestStale,
		"stale_reason":      info.StaleReason,
		"manifest_tampered": info.ManifestTampered,
		"root_file_count":   info.RootFileCount,
		"type_name_valid":   seal.IsTypeName(seal.TypeNameOf(rel)),
		"legacy_seals":      info.Legacy,
		"unseal_mode":       s.seals.UnsealModeOf(rel), // 0.9.1: "" | append | delete
	}
	// P6 (0.8.2): while a seal task runs on this layer, attach its
	// determinate progress so any page landing mid-seal (not just
	// the one that started it) can render the progress bar. The
	// task_id rides along (backend walkthrough B-1): a one-shot
	// progress snapshot froze the landing page's bar mid-seal —
	// with the id the frontend joins the seal/status poll loop
	// and the bar keeps advancing.
	if t, ok := s.sealTasks.runningCopy(rel); ok && t.Kind == "seal" {
		resp["task_id"] = t.ID
		resp["progress_done"] = t.ProgressDone
		resp["progress_total"] = t.ProgressTotal
	}
	if info.Record != nil {
		resp["sealed_by"] = info.Record.SealedBy
		// sealed_by_name (0.8.2 backend gaps batch): the sealer's
		// display name frozen at seal time (§13.4); absent on
		// legacy records that froze no name — readers fall back
		// to sealed_by, mirroring the §13.4 display fallback.
		if info.Record.SealedByName != "" {
			resp["sealed_by_name"] = info.Record.SealedByName
		}
		resp["sealed_at"] = info.Record.SealedAt
		resp["manifest_sha256"] = info.Record.ManifestSHA256
		resp["folders"] = foldersWithPreviews(info.Record.Folders, previews)
		resp["file_count"] = info.Record.FileCount
		resp["total_size"] = info.Record.TotalSize
	}
	if info.State == seal.StateUnsealed {
		// folders for an unsealed layer follow the DISK (0.8.2
		// backend gaps batch): the same count口径 the anonymous
		// browse/list pages render, so the logged-in Hero count
		// and the anonymous count can no longer disagree. A
		// sealed layer's folders above follow the manifest.
		// 0.8.3 (#7): the header statistics ride
		// along — file_count / total_size in the seal record's
		// 口径 (folders + root loose files), so 总文件数 / 总大小
		// show in the unsealed state too, as the prototype has
		// them. A disk read failure omits the fields rather than
		// failing the whole status answer.
		if folders, fc, ts, err := s.seals.DiskStats(rel); err == nil {
			resp["folders"] = foldersWithPreviews(folders, previews)
			resp["file_count"] = fc
			resp["total_size"] = ts
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleSealHistory returns the layer's full seal history (§3:
// every seal/unseal event is kept and queryable).
func (s *Server) handleSealHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireLayerDir(w, rel) {
		return
	}
	hist, err := s.seals.History(rel)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if hist == nil {
		hist = []seal.HistoryEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": rel, "history": hist})
}

// handleReleaseLegacy is the §7 one-click release for ONE folder's
// old-format seal. The format judgement lives in the seal store:
// new-format records are refused there.
func (s *Server) handleReleaseLegacy(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !seal.IsVersionDir(rel) {
		writeJSONError(w, http.StatusBadRequest, "一键解除的目标必须是第 4 级版本目录（业务线/批次/类型/版本号）")
		return
	}
	if _, _, _, err := s.resolveRel(rel); err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	layer, _ := seal.GoverningLayer(rel)
	releaseOp, ok := s.beginLayerOp(w, layer, "旧版封版解除")
	if !ok {
		return
	}
	defer releaseOp()
	if err := s.seals.ReleaseLegacyBy(rel, ac.Operator(clientIP(r))); err != nil {
		s.auditOp(ac.User, clientIP(r), "旧版封版解除", rel, "失败: "+err.Error())
		writeJSONError(w, sealErrorStatus(err), err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "旧版封版解除", rel, "成功（旧清单已归档）")
	writeJSON(w, http.StatusOK, map[string]any{"released": rel})
}

// handleReleaseLegacyAll releases every old-format seal below a
// layer in one call (§7 本层旧封版全部解除）: per-folder results,
// failures listed by name, no rollback of the released ones.
func (s *Server) handleReleaseLegacyAll(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireLayerDir(w, rel) {
		return
	}
	releaseOp, ok := s.beginLayerOp(w, rel, "旧版封版全部解除")
	if !ok {
		return
	}
	defer releaseOp()
	released, failed := s.seals.ReleaseAllLegacyBy(rel, ac.Operator(clientIP(r)))
	failedNames := make([]string, 0, len(failed))
	for name, err := range failed {
		failedNames = append(failedNames, name+": "+err.Error())
	}
	s.auditOp(ac.User, clientIP(r), "旧版封版全部解除", rel,
		"成功解除 "+strings.Join(released, "、")+"；失败 "+strings.Join(failedNames, "、"))
	writeJSON(w, http.StatusOK, map[string]any{
		"released": released, "failed": failedNames,
	})
}

func (s *Server) handleDeletePrepare(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireVersionDir(w, rel) {
		return
	}
	// S5-2: the prepare answers the unified
	// delete preview — blockers included, not as errors; the
	// one-time token is issued only when the blocker list is
	// empty. (The delete itself re-judges everything in
	// handleDelete, so a stale preview authorizes nothing.)
	preview, err := s.buildDeletePreview(r.Context(), rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	resp := map[string]any{"preview": preview, "name": baseName(rel)}
	if len(preview.Blockers) == 0 {
		tok, ierr := s.delTokens.issue(ac.User, rel, time.Now())
		if ierr != nil {
			writeJSONError(w, http.StatusInternalServerError, "签发确认令牌失败")
			return
		}
		resp["token"] = tok
		resp["expires_in"] = 300
	}
	writeJSON(w, http.StatusOK, resp)
}

type deleteReq struct {
	Path        string `json:"path"`
	Token       string `json:"token"`
	ConfirmName string `json:"confirm_name"`
	// Reason is mandatory (overall design v1.5 删除守卫).
	Reason string `json:"reason"`
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req deleteReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel := strings.TrimSpace(req.Path)
	if !s.requireVersionDir(w, rel) {
		return
	}
	releaseOp, ok := s.guardJFrogVersionOp(w, r, ac, rel, "删除")
	if !ok {
		return
	}
	defer releaseOp()
	// Redesign v2 batch 4 review P1-2: the delete holds an op over the
	// version in the shared op registry for the whole request, so it
	// excludes (and is excluded by) seal / unseal / one-step delete /
	// cleanup ops over its layer. Without it a second delete could run
	// inside the delete window a one-step delete had opened.
	releaseVerOp, ok := s.beginLayerOp(w, rel, "删除版本")
	if !ok {
		return
	}
	verOpHeld := true
	defer func() {
		if verOpHeld {
			releaseVerOp()
		}
	}()
	if !s.delTokens.consume(req.Token, ac.User, rel, time.Now()) {
		s.auditOp(ac.User, clientIP(r), "删除拒绝", rel, "确认令牌无效或已过期")
		writeCodedError(w, http.StatusForbidden, "confirm_token_invalid", "确认令牌无效或已过期，请重新发起删除", "")
		return
	}
	if req.ConfirmName != baseName(rel) {
		s.auditOp(ac.User, clientIP(r), "删除拒绝", rel, "二次确认的目录名不一致")
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "二次确认失败：请输入版本目录名「"+baseName(rel)+"」", "")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		writeCodedError(w, http.StatusBadRequest, "reason_required", "删除版本必须填写原因", "")
		return
	}
	// Redesign v2 (D1): the delete re-judges with the SAME rule set
	// its preview used (deleteBlockersFor: seal, layer freeze, live
	// tasks AND the 删除守卫), so a preview that showed no blocker can
	// only be refused here when the state changed in between — and
	// then with the same code and text the preview would now show.
	layerRel, _ := seal.GoverningLayer(rel)
	folder := baseName(rel)
	beforeState := layerStateText(s.seals.LayerRecordOf(layerRel))
	packing := s.packingDigestOf(layerRel, folder)
	guard, remoteNote := s.deleteGuardBlockers(rel)
	blockers := append(s.versionBaseBlockers(rel), guard...)
	if len(blockers) > 0 {
		b := blockers[0]
		s.auditOp(ac.User, clientIP(r), "删除拒绝", rel, b.Text+"；原因："+reason)
		writeCodedError(w, blockerStatus(b.Code), b.Code, b.Text, "")
		return
	}
	if layerRel != "" && s.sealedOneStep(layerRel) {
		// Redesign v2 D7: one step in a sealed layer. Its layer op
		// covers this version, so the version op is handed over: the
		// background task re-checks the layer under the layer op.
		verOpHeld = false
		releaseVerOp()
		s.startSealedVersionDelete(w, r, ac, layerRel, folder, reason, remoteNote)
		return
	}
	if layerRel != "" && s.seals.LockedInWindow(rel) {
		// 0.9.1: a locked version inside an open unseal window. This
		// changes the layer's window record, so it needs the layer op.
		verOpHeld = false
		releaseVerOp()
		releaseLayerOp, ok := s.beginLayerOp(w, layerRel, "删除版本")
		if !ok {
			return
		}
		defer releaseLayerOp()
		s.deleteLockedInWindow(w, r, ac, layerRel, folder, reason)
		return
	}
	inDeleteWindow := layerRel != "" && s.seals.UnsealModeOf(layerRel) == seal.UnsealDelete
	if inDeleteWindow {
		// The target of a delete window. If it is the last version the
		// window closes, which changes the layer's record: layer op.
		verOpHeld = false
		releaseVerOp()
		releaseLayerOp, ok := s.beginLayerOp(w, layerRel, "删除版本")
		if !ok {
			return
		}
		defer releaseLayerOp()
		guard, _ := s.deleteGuardBlockers(rel)
		blockers := append(s.versionBaseBlockers(rel), guard...)
		if len(blockers) == 0 && (s.seals.UnsealModeOf(layerRel) != seal.UnsealDelete || s.seals.LockedInWindow(rel)) {
			blockers = []deleteBlocker{{Code: blockerDeleteBlock, Text: "类型层状态已变化（" + layerStateText(s.seals.LayerRecordOf(layerRel)) + "），请刷新后重试"}}
		}
		if len(blockers) > 0 {
			b := blockers[0]
			s.auditOp(ac.User, clientIP(r), "删除拒绝", rel, b.Text+"；原因："+reason)
			writeCodedError(w, blockerStatus(b.Code), b.Code, b.Text, "")
			return
		}
	}
	abs, _, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	// §14.2: the deleted version's bytes come off the usage
	// counters (the trash area lives outside the root and is not
	// counted).
	deletedSize, _ := dirSize(abs)
	// The version moves to the trash area (§6.3: retention window,
	// physical removal only by the cleanup task) — never erased here.
	dst, err := s.trashMove(abs, rel)
	if err != nil {
		if errors.Is(err, upload.ErrMoveRollbackFailed) && layerRel != "" {
			if merr := s.seals.MarkAbnormal(layerRel, "删除版本时跨盘移动及回滚均失败: "+rel); merr != nil {
				s.auditOp(ac.User, clientIP(r), "标记异常", layerRel, "失败: "+merr.Error())
			}
		}
		s.auditOp(ac.User, clientIP(r), "删除", rel, "失败: "+err.Error())
		writeJSONError(w, http.StatusInternalServerError, "移入回收区失败: "+err.Error())
		return
	}
	if sess := trashSessionOf(s.trashDir, dst); sess != "" {
		s.afterVersionTrashed(sess, rel, deletedSize, ac.Operator(clientIP(r)))
	} else {
		_ = s.seals.Forget(rel)
		s.space.AddUsage(rel, -deletedSize)
	}
	if inDeleteWindow {
		remoteNote = s.windowTailText(layerRel, ac.Operator(clientIP(r))) + "；" + remoteNote
	}
	superseded := s.supersedeV1SessionsFor(rel)
	s.auditOp(ac.User, clientIP(r), "删除版本", rel, fmt.Sprintf(
		"成功（已移入回收区，保留 %d 天）；原因：%s；删除前层状态：%s；装箱单摘要：%s；%s；作废入库会话 %d 个",
		s.cfg.Storage.TrashRetentionDays, reason, beforeState, packing, remoteNote, superseded))
	writeJSON(w, http.StatusOK, map[string]any{"deleted": rel, "trashed": true})
}
