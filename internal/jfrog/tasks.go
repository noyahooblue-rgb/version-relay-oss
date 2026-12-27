package jfrog

// Two-level JFrog task model (plan-0.8.0 §2/§6): a task belongs to
// a TYPE LAYER and carries one sub-result per selected VERSION
// FOLDER. Each folder succeeds or fails independently; retrying a
// folder means starting a NEW task containing only it — a terminal
// task is never reopened (§4).
//
// The 0.7.0 model (task per version directory, subfolder units,
// awaiting_confirm collision gate with Confirm/Cancel) is gone: the
// collision gate is replaced by the §5 precheck interception
// （需先清理远端）, which never asks a human to approve overwriting
// remote content. Old-format task files stay readable as history
// and are marked legacy on display; any non-terminal old record is
// turned terminal at startup (§7).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashcache"
	"version-relay/internal/oplock"
	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/users"
)

// Task states (plan-0.8.0 §6: 执行 → 完成 / 部分完成 / 失败， plus
// the restart verdict 已中断）.
const (
	StateRunning     = "running"     // 执行中（逐版本文件夹推进）
	StateDone        = "done"        // 完成：全部版本文件夹已上传
	StatePartial     = "partial"     // 部分完成：部分已上传、部分需先清理远端/失败
	StateFailed      = "failed"      // 失败
	StateInterrupted = "interrupted" // 服务重启时仍在执行：标中断
	// StateStopped (M5, §6 stop): a user stop
	// brought the task to its terminal state — folders already
	// verified keep 已上传， the in-flight folder with progress is
	// 已停止（可续传）, untouched folders carry no sub-result.
	StateStopped = "stopped"

	// Legacy states written by pre-0.8.0 programs. They are only
	// ever READ (old task files) and are all terminal except the
	// pipeline states, which startup reconciliation interrupts.
	StateChecking        = "checking"
	StateUploading       = "uploading"
	StateVerifying       = "verifying"
	StateAwaitingConfirm = "awaiting_confirm"
	StateDoneWithExtras  = "done_with_extras"
	StateCancelled       = "cancelled"
)

// Folder sub-result outcomes (§4/§5 vocabulary).
const (
	OutcomeUploaded     = "uploaded"     // 已上传并核对通过（或零传输全量比对一致）
	OutcomeBlocked      = "blocked"      // 需先清理远端（预检/核对拦截）
	OutcomeFailed       = "failed"       // 失败（可重试）
	OutcomeUndetermined = "undetermined" // 失败（无法判定）：远端查询失败/分页不全
	OutcomeHasExtras    = "has_extras"   // 有多余文件：本夹已传完核对一致，目标下有清单外文件
	OutcomeInterrupted  = "interrupted"  // 任务中断时未终结
	OutcomeStopped      = "stopped"      // 已停止（可续传）：任务被停止时本夹已传一部分（M5，§6）
)

// File states within a task.
const (
	FilePending  = "pending"
	FileSkipped  = "skipped"  // 目标已有且哈希一致，跳过
	FileUploaded = "uploaded" // 本任务实际上传成功
	FileFailed   = "failed"
)

// FileEntry is one manifest file's row in a task. Rel is the
// layer-manifest relative path ("<版本文件夹>/<夹内相对路径>"); Sub
// names the owning version folder.
type FileEntry struct {
	Rel       string `json:"rel"`
	Sub       string `json:"sub,omitempty"`
	Size      int64  `json:"size"`
	SentBytes int64  `json:"sent_bytes,omitempty"`
	SHA256    string `json:"sha256"`
	// SHA1/MD5 are the remote-comparison values of the triple rule
	// (sidecar/backfill via localChecks at task start);
	// local integrity never uses them.
	SHA1     string `json:"sha1,omitempty"`
	MD5      string `json:"md5,omitempty"`
	State    string `json:"state"`
	Attempts int    `json:"attempts,omitempty"`
	Error    string `json:"error,omitempty"`

	// StartedAt / FinishedAt / DurationMS (0.8.6, item 3): the
	// transfer window of the attempt that decided this file
	// (the successful one, or the last failed one); Size above
	// is the byte count. DurationMS is at least 1 for a
	// transferred file. Skipped files carry none. The remaining-
	// time estimate (item 4) averages these.
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	DurationMS int64     `json:"duration_ms,omitempty"`
	// rc6 B3: ChecksumHit marks a file deployed by checksum (no
	// content sent; its time is not a transfer speed). BatchWindow
	// marks a window shared by a whole CLI batch call (the CLI does
	// not report per-file times): the page shows the folder's rate
	// instead of a per-file one.
	ChecksumHit bool `json:"checksum_hit,omitempty"`
	BatchWindow bool `json:"batch_window,omitempty"`
	// MaybeHit: on Path A (CLI) the pre-transfer read-only content
	// lookup could not run, so this file may have been deployed by
	// checksum without anyone knowing; its rate is uncertain.
	MaybeHit bool `json:"maybe_checksum_hit,omitempty"`
	// Retries counts how often the CLI lost the connection and sent
	// this file again from its first byte; RetryCause is why, last time.
	Retries    int    `json:"retries,omitempty"`
	RetryCause string `json:"retry_cause,omitempty"`
}

// FolderResult is one version folder's sub-result inside a layer
// task (§6: 目标路径、预检结果、传输/核对结果、拦截原因都在这里）。
type FolderResult struct {
	Name         string `json:"name"`
	TargetPrefix string `json:"target_prefix"`
	Digest       string `json:"digest"` // §1.9 folder digest at task start
	FileCount    int    `json:"file_count"`
	TotalBytes   int64  `json:"total_bytes"`
	Phase        string `json:"phase,omitempty"`   // 预检中/上传中/核对中 while running
	Outcome      string `json:"outcome,omitempty"` // terminal outcome; "" while running
	Message      string `json:"message,omitempty"`
	// Reason + Detail (0.8.1): the
	// human-readable failure cause and the expandable technical
	// detail (filtered CLI output tail) the web UI shows on
	// failed folders. Message stays the full technical text for
	// the task log / audit; Reason is the one plain sentence.
	Reason     string     `json:"reason,omitempty"`
	Detail     string     `json:"detail,omitempty"`
	Mismatches []Mismatch `json:"mismatches,omitempty"`
	Source     string     `json:"source,omitempty"` // blocked: 本站上传 | 非本站上传
	SourceUser string     `json:"source_user,omitempty"`
	// §13.9 item 4: the source uploader's frozen display name +
	// IP, carried into BlockedInfo for the interception card.
	SourceUserName string    `json:"source_user_name,omitempty"`
	SourceUserIP   string    `json:"source_user_ip,omitempty"`
	SourceAt       time.Time `json:"source_at,omitempty"`
	Uploaded       int       `json:"uploaded_count"`
	Skipped        int       `json:"skipped_count"`
	Failed         int       `json:"failed_count"`
	DoneBytes      int64     `json:"done_bytes"`
	// CurrentFile (0.8.3 收尾批 #4): the file the upload loop is
	// transferring right now, as a slash path relative to the
	// folder. Set before each per-file upload, cleared when the
	// folder leaves the upload phase; the publish card's running
	// block shows it as 「当前文件」. Empty at all other times.
	CurrentFile string    `json:"current_file,omitempty"`
	CheckedAt   time.Time `json:"checked_at,omitempty"` // last full-snapshot verification time
	FinishedAt  time.Time `json:"finished_at,omitempty"`

	// The file in flight (0.8.6, item 4): its size, which attempt
	// (1..3) is running and when THIS attempt started — the page
	// ticks 「已用 m:ss」 from it. CurrentFileElapsedMS is filled
	// only on the status snapshot (the elapsed time at that moment,
	// so the page needs no clock sync) and is never persisted.
	// All cleared with CurrentFile.
	CurrentFileSize      int64     `json:"current_file_size,omitempty"`
	CurrentFileAttempt   int       `json:"current_file_attempt,omitempty"`
	CurrentFileStartedAt time.Time `json:"current_file_started_at,omitempty"`
	// rc5 §16.1 Path A heartbeat: of the files in the batch CLI call,
	// how many it has begun and how many a CLI thread has moved on
	// from (display only; the post-batch snapshot decides).
	BatchStarted         int   `json:"batch_started,omitempty"`
	BatchDone            int   `json:"batch_done,omitempty"`
	BatchTotal           int   `json:"batch_total,omitempty"`
	CurrentFileElapsedMS int64 `json:"current_file_elapsed_ms,omitempty"`
	// LiveBytes: sent by the running transfer and not yet in DoneBytes
	// (an estimate). InFlight: the files being sent, biggest first.
	LiveBytes int64          `json:"live_bytes,omitempty"`
	InFlight  []InFlightFile `json:"in_flight,omitempty"`

	// Spans (0.8.6, item 3): the folder's phase timeline, in
	// order, each with start and end (see timing.go).
	Spans []PhaseSpan `json:"phase_spans,omitempty"`
}

// Mismatch describes one divergence between the local sealed
// manifest and the JFrog target path. Rel is layer-manifest
// relative ("<版本文件夹>/<夹内相对路径>").
//
// Local* / Remote* carry the compared triple values (0.8.2,
// §1.3): the failure detail must name the exact
// differing item, so the values are persisted on the row instead
// of requiring another lookup. RemoteSizeMissing marks a remote
// size the search answer never reported (the 0-byte
// case); a reported remote size of 0 is a real 0, not missing.
type Mismatch struct {
	Rel    string `json:"rel"`
	Kind   string `json:"kind"` // missing | different | extra | local_missing | local_extra | local_changed
	Detail string `json:"detail,omitempty"`
	// Local triple (from the seal sidecar / backfill).
	LocalSize int64  `json:"local_size,omitempty"`
	LocalSHA1 string `json:"local_sha1,omitempty"`
	LocalMD5  string `json:"local_md5,omitempty"`
	// Remote triple (from the rt search snapshot).
	RemoteSize        int64  `json:"remote_size,omitempty"`
	RemoteSHA1        string `json:"remote_sha1,omitempty"`
	RemoteMD5         string `json:"remote_md5,omitempty"`
	RemoteSizeMissing bool   `json:"remote_size_missing,omitempty"`
}

// TaskStructVersion is the on-disk task format version of the
// two-level layer pipeline (plan-0.8.0 §6). Tasks written by older
// programs (1 = 0.7.0 subfolder pipeline, absent = pre-0.7.0) are
// legacy records: display-only, never resumed.
const TaskStructVersion = 2

// Task is one layer-level JFrog upload job, persisted as one JSON
// file under <data_dir>/jfrog-tasks/.
type Task struct {
	ID            string `json:"task_id"`
	StructVersion int    `json:"struct_version,omitempty"`
	// Legacy marks a task the startup reconciliation turned
	// terminal as 「已中断（旧版任务）」 (plan-0.8.0 §7); display
	// code also derives it from StructVersion (see LegacyLayout).
	Legacy bool `json:"legacy,omitempty"`
	// LayerRel is the type layer (3 segments) the task belongs to.
	LayerRel string `json:"layer_path,omitempty"`
	// VersionRel is the pre-0.8.0 level-4 path, kept so old task
	// files still unmarshal with their scope intact.
	VersionRel     string         `json:"version_path,omitempty"`
	Target         string         `json:"target"` // expanded base prefix snapshot
	TargetTemplate string         `json:"target_template,omitempty"`
	Folders        []FolderResult `json:"folders,omitempty"`
	User           string         `json:"user"`
	IP             string         `json:"ip"`
	// UserID / UserName freeze the initiator's identity at task
	// start (plan-0.8.0 §13.4); empty on pre-M2.5 tasks, where
	// display falls back to User (the login name).
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
	// StoppedBy freezes who stopped the task (§6 stop decision writes
	// the stopper's identity); set by the stop action when it lands.
	StoppedBy *users.Operator `json:"stopped_by,omitempty"`
	Stopping  bool            `json:"stopping,omitempty"`
	// ServerNow (rc5 §5.2) is the server clock at snapshot time, set
	// only on status copies of running tasks (never persisted). The
	// page compares it with its own clock to log a skew note.
	ServerNow  *time.Time  `json:"server_now,omitempty"`
	State      string      `json:"state"`
	Message    string      `json:"message,omitempty"`
	Files      []FileEntry `json:"files"`
	TotalBytes int64       `json:"total_bytes"`
	DoneBytes  int64       `json:"done_bytes"`
	Mismatches []Mismatch  `json:"mismatches,omitempty"`
	LogTail    []string    `json:"log_tail,omitempty"`
	CreatedAt  time.Time   `json:"created_at"`
	StartedAt  time.Time   `json:"started_at,omitempty"`
	FinishedAt time.Time   `json:"finished_at,omitempty"`
	UpdatedAt  time.Time   `json:"updated_at"`

	UploadedCount int `json:"uploaded_count"`
	SkippedCount  int `json:"skipped_count"`
	FailedCount   int `json:"failed_count"`

	// Phase (0.8.6, item 1): the task-level phase while the task
	// runs — TaskPhasePreparing while the remote-comparison
	// values are computed, TaskPhaseRunning afterwards; empty on
	// older records and once the task is terminal. Prep carries
	// the preparation's progress counts (kept after it ends, with
	// its timing). Both ride the status API unchanged.
	Phase string     `json:"phase,omitempty"`
	Prep  *PrepState `json:"prep,omitempty"`

	// rc6 B3: Speed is the task's measured transfer rate, set when
	// the task ends; Diag is the read-only self-diagnosis that runs
	// after it (GET/HEAD only).
	Speed *SpeedSummary `json:"speed,omitempty"`
	Diag  *SpeedDiag    `json:"diag,omitempty"`

	// progressSaved throttles the persistence of preparation
	// progress (not serialized).
	progressSaved time.Time
}

// InitiatorDisplay is the task initiator's display string: the
// frozen name, falling back to the login name (§13.4).
func (t *Task) InitiatorDisplay() string {
	if t.UserName != "" {
		return t.UserName
	}
	return t.User
}

// CheckStopPermission is the server-side enforcement point for the
// §6 stop decision / §13.5.1 matrix row: only the task's initiator or
// a system administrator may stop a task. The stop endpoint calls
// this first, then StopTask — hiding the button is not a control.
func (m *Manager) CheckStopPermission(taskID string, op users.Operator, opIsAdmin bool) error {
	t, ok := m.Get(taskID)
	if !ok {
		return fmt.Errorf("任务不存在: %s", taskID)
	}
	if opIsAdmin {
		return nil
	}
	// Initiator match: by immutable ID when both sides have one,
	// else by login name (pre-M2.5 tasks carry no ID).
	if op.UserID != "" && t.UserID != "" {
		if op.UserID == t.UserID {
			return nil
		}
	} else if op.Login == t.User {
		return nil
	}
	return fmt.Errorf("只有任务发起人（%s）或系统管理员可以停止该任务", t.InitiatorDisplay())
}

// StopTask records a stop request (§6 stop decision, M5): the
// stopper's identity is frozen onto the task (StoppedBy, §13.4)
// and the pipeline is nudged to its next phase boundary.
// Read-only phases (precheck / verify) stop immediately — the
// task context is cancelled so an in-flight snapshot query aborts
// at once. During the upload phase the context is NOT cancelled:
// the file currently transferring finishes first (the pipeline
// checks the request between files), and only the single-file
// UploadTimeout can kill a transfer mid-file (§6: Artifactory
// keeps no partial file; resume re-sends it). The pipeline then
// finalizes via finishStopped, which releases every lock.
// Permission is NOT checked here — the endpoint calls
// CheckStopPermission first. A repeated stop on a stopping task is
// a no-op; stopping a terminal or unknown task is an error.
func (m *Manager) StopTask(taskID string, op users.Operator) error {
	m.mu.Lock()
	t, ok := m.tasks[taskID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("任务不存在: %s", taskID)
	}
	if terminal(t.State) {
		m.mu.Unlock()
		return fmt.Errorf("任务已结束（%s），不能停止", t.State)
	}
	if m.stopReq[taskID] {
		m.mu.Unlock()
		return nil
	}
	m.stopReq[taskID] = true
	opCopy := op
	t.StoppedBy = &opCopy
	m.logLocked(t, fmt.Sprintf("停止请求：由 %s 发起（已传完的文件保留，传输中的当前文件立即安全中断，绝不删除远端文件）", op.Display()))
	_ = m.saveLocked(t)
	cancel := m.taskCancel[taskID]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// stopRequested reports whether a stop was requested for the task.
func (m *Manager) stopRequested(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopReq[id]
}

// registerTaskRuntime creates the per-task stop machinery at Start.
func (m *Manager) registerTaskRuntime(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctx, cancel := context.WithCancel(m.ctx)
	m.taskCtx[id] = ctx
	m.taskCancel[id] = cancel
}

// clearTaskRuntime drops the per-task stop machinery once the task
// is terminal. Callers hold m.mu.
func (m *Manager) clearTaskRuntimeLocked(id string) {
	if cancel := m.taskCancel[id]; cancel != nil {
		cancel()
	}
	delete(m.stopReq, id)
	delete(m.taskCtx, id)
	delete(m.taskCancel, id)
	delete(m.taskPhase, id)
}

// taskCallCtx derives a timeout context for one CLI operation of
// one task: parented on the task's own context when the task has
// one, so a stop during a read-only phase aborts the in-flight
// query immediately (§6). During the upload phase StopTask does
// not cancel, so transfers are unaffected.
func (m *Manager) taskCallCtx(id string, d time.Duration) (context.Context, context.CancelFunc) {
	m.mu.Lock()
	parent := m.taskCtx[id]
	m.mu.Unlock()
	if parent == nil {
		parent = m.ctx
	}
	if d <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, d)
}

// finishStopped finalizes a task whose stop request the pipeline
// honored (§6): folders with a terminal sub-result keep it; the
// in-flight folder, when it already transferred or skipped at
// least one file, becomes 已停止（可续传）; folders never started
// keep NO sub-result. The task ends in StateStopped with the
// ruled summary, and every lock is released immediately.
func (m *Manager) finishStopped(id string) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	var uploaded, stopped, pending, blocked, failed int
	var mismatches []Mismatch
	for i := range t.Folders {
		fr := &t.Folders[i]
		switch {
		case fr.Outcome == OutcomeUploaded || fr.Outcome == OutcomeHasExtras:
			uploaded++
		case fr.Outcome == OutcomeBlocked:
			blocked++
		case fr.Outcome == OutcomeFailed || fr.Outcome == OutcomeUndetermined:
			failed++
		case fr.Outcome != "":
			// interrupted etc.: count as not started for the summary
			pending++
		case fr.Uploaded+fr.Skipped > 0 || fr.Phase == PhaseUpload:
			fr.Outcome = OutcomeStopped
			fr.Phase = ""
			fr.closeSpan(time.Now())
			fr.clearCurrent()
			fr.Message = fmt.Sprintf("已停止（可续传）：本文件夹已传 %d 个文件、跳过 %d 个，续传时从断点继续", fr.Uploaded, fr.Skipped)
			fr.FinishedAt = time.Now()
			stopped++
		default:
			fr.Phase = ""
			fr.closeSpan(time.Now())
			fr.clearCurrent()
			pending++
		}
		mismatches = append(mismatches, fr.Mismatches...)
		t.UploadedCount += fr.Uploaded
		t.SkippedCount += fr.Skipped
		t.FailedCount += fr.Failed
	}
	t.Mismatches = mismatches
	t.endPhase()
	t.State = StateStopped
	t.Message = fmt.Sprintf("已停止：%d 个已上传，%d 个可续传，%d 个未开始", uploaded, stopped, pending)
	if blocked > 0 {
		t.Message += fmt.Sprintf("；%d 个需先清理远端", blocked)
	}
	if failed > 0 {
		t.Message += fmt.Sprintf("；%d 个失败（可重试）", failed)
	}
	t.FinishedAt = time.Now()
	t.Speed = computeSpeed(t)
	if t.Speed != nil && t.Speed.Bytes > 0 {
		m.logLocked(t, "传输速度："+t.Speed.Text())
	}
	m.logLocked(t, "任务结束："+t.State+" — "+t.Message)
	_ = m.saveLocked(t)
	delete(m.active, t.LayerRel)
	for norm, holder := range m.targetLocks {
		if holder == id {
			delete(m.targetLocks, norm)
		}
	}
	m.clearTaskRuntimeLocked(id)
	user, ip, layerRel, msg := t.User, t.IP, t.LayerRel, t.Message
	m.mu.Unlock()
	if m.ops != nil {
		m.ops.UnregisterTask(id)
	}
	if m.audit != nil {
		m.audit(user, ip, "JFrog 结论", layerRel, fmt.Sprintf("任务 %s %s", id, msg))
	}
}

// ScopeRel returns the path the task is scoped to: the type layer
// for current tasks, the version directory for legacy ones.
func (t *Task) ScopeRel() string {
	if t.LayerRel != "" {
		return t.LayerRel
	}
	return t.VersionRel
}

// LegacyLayout reports whether the task was written by a pre-0.8.0
// program: its model (subfolder units / old target layout) differs
// from the current one, so it is display-only history (§7: 旧版任务）.
func (t *Task) LegacyLayout() bool { return t.StructVersion != TaskStructVersion }

// terminal reports whether the state ends the task (frees the layer
// and target locks, §6).
func terminal(state string) bool {
	switch state {
	case StateDone, StatePartial, StateFailed, StateInterrupted, StateStopped,
		StateDoneWithExtras, StateCancelled:
		return true
	}
	return false
}

// TerminalState exposes terminal() to the web layer.
func TerminalState(state string) bool { return terminal(state) }

// SelfCheck is the solidified startup probe of §7.6: CLI presence +
// version (v1 only). Tasks refuse to start when it is not Available.
type SelfCheck struct {
	Available bool   `json:"available"`
	CLIPath   string `json:"cli_path,omitempty"`
	// rc6 B3: CLIBundled says the packaged tools\jfrog CLI is in use;
	// Proxy names the proxy (host:port, never credentials) the JFrog
	// address goes through, with the NO_PROXY command to bypass it.
	CLIBundled bool   `json:"cli_bundled,omitempty"`
	Proxy      string `json:"proxy,omitempty"`
	NoProxyCmd string `json:"no_proxy_cmd,omitempty"`
	// ProxyHidden: a proxy is in use, details shown to system admins only.
	ProxyHidden bool      `json:"proxy_hidden,omitempty"`
	CLIVersion  string    `json:"cli_version,omitempty"`
	RepoName    string    `json:"repo_name,omitempty"`
	Error       string    `json:"error,omitempty"`
	CheckedAt   time.Time `json:"checked_at"`
}

// AuditFunc receives audit events (§7.7): the web layer wires it to
// the operation log; user/ip ride along from the task.
type AuditFunc func(user, ip, action, path, result string)

// Manager owns the JFrog upload tasks.
type Manager struct {
	dir         string // <data_dir>/jfrog-tasks
	recheckPath string // <data_dir>/jfrog-rechecks.json
	cli         *Client
	seals       *seal.Store
	st          *store.Store
	repo        string
	audit       AuditFunc

	// UploadBackoff is the base delay between per-file retries.
	// Tests shrink it.
	UploadBackoff time.Duration

	// SearchTimeout bounds one remote snapshot operation (a paged
	// search sequence); UploadTimeout bounds one file's single
	// upload attempt (§6 执行超时： CLI 调用与单文件传输都设超时，
	// 超时判该夹失败进终态、释放锁）。 Zero = defaults applied by
	// callCtx.
	SearchTimeout time.Duration
	UploadTimeout time.Duration

	// SpecUpload (rc5 §16.1 Path A, default on): a folder with two or
	// more spec-safe missing files uploads them in one
	// `rt upload --spec` call; the rest go one by one as before.
	SpecUpload bool

	// ParallelFolders: ParallelAuto, ParallelOn or ParallelOff.
	ParallelFolders string

	// Connections: files one task sends at the same time
	// (0 = DefaultConnections).
	Connections int

	// HTTP (rc5 §16.2 Path B, EXPERIMENTAL, nil by default): when set,
	// a folder's missing files go up over native HTTP (checksum deploy
	// first) instead of the CLI spec call; the same fresh-snapshot
	// settlement decides, and anything not landed falls back to the
	// per-file CLI loop. Only set from config transport_experimental.
	HTTP *HTTPUploader

	// ctx is the manager-wide task context (disposition D14): every
	// pipeline phase and every CLI subprocess derives from it, so
	// Close cancels ALL in-flight work at once.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// targets supplies the effective target template on EVERY Start
	// (edits take effect without a restart: nothing is cached).
	targets *TargetStore

	mu          sync.Mutex
	tasks       map[string]*Task
	active      map[string]string // layer rel -> task id (non-terminal)
	targetLocks map[string]string // normalized target prefix -> task id (§6)
	versionOps  map[string]int    // version rel -> in-flight version ops (delete/unseal guard for the web layer)
	rechecks    map[string]*recheckRecord
	selfChk     SelfCheck
	cliReady    bool

	// Stop machinery (M5, §6): per-task runtime state, created at
	// Start, dropped when the task reaches a terminal state.
	stopReq    map[string]bool            // stop requested (§6: boundary-checked by the pipeline)
	taskCtx    map[string]context.Context // per-task context (children of ctx)
	taskCancel map[string]context.CancelFunc
	taskPhase  map[string]string // current folder phase mirror (precheck/upload/verify)

	// ops mirrors the non-terminal task set into the shared lock
	// manager (plan-0.8.0 §6; see oplock.go). Nil in unit tests that
	// do not wire it.
	ops *oplock.Manager

	// hashes is the shared hash cache used to backfill remote-
	// comparison values for layers sealed before they existed
	// (§3b). Nil in unit tests that do not wire
	// it: localChecks then computes directly.
	hashes *hashcache.Cache

	// Preparation jobs (0.8.6, item 1; see prep.go): at most one
	// backfill per layer, its progress, the last background
	// failure per layer and the values of a backfill whose
	// sidecar write failed. Guarded by prepMu (never held across
	// IO or while taking m.mu); the maps are created lazily.
	prepMu   sync.Mutex
	prepJobs map[string]*prepJob
	prepFail map[string]error
	prepDone map[string]*prepResult

	// N9-08/N9-09 one-click publish & auto-recheck store.
	publish *publishStore
}

// SetHashCache wires the shared hash cache (see the hashes field).
func (m *Manager) SetHashCache(c *hashcache.Cache) { m.hashes = c }

// scrubDetail removes absolute deployment paths from a text about
// to be persisted as a folder's failure Detail or Message
// (P2): the storage root, the data directory and the CLI's own
// directories are layout, not diagnosis. The CLI-level credential
// scrubbing happens in Client.scrubText; this is the Manager-side
// half that knows the roots.
//
// The storage root is scrubbed in BOTH its forms — as configured
// and symlink-resolved. They differ on Windows whenever the
// configured path rides an 8.3 short name (CI runners' %TEMP% is
// the classic case): the version scrubbed only the
// resolved form, so text carrying the configured form survived
// on Windows while Linux (where the forms coincide) stayed green
// (CI follow-up).
func (m *Manager) scrubDetail(s string) string {
	if s == "" {
		return s
	}
	if m.st != nil {
		s = scrubPathPrefix(s, m.st.Root(), "<存储根>")
		s = scrubPathPrefix(s, m.st.ConfiguredRoot(), "<存储根>")
	}
	if m.dir != "" {
		s = scrubPathPrefix(s, m.dir, "<path>")
		s = scrubPathPrefix(s, filepath.Dir(m.dir), "<path>")
	}
	if m.cli != nil {
		s = m.cli.scrubPaths(s)
	}
	return s
}

// reportJobObjectOutcome writes the D14 degradation warning to the
// audit log (see the 0.7.0 note): when the kill-on-close job object
// cannot be established, uploads still start and the manager
// context remains the cancellation path — but operators must be
// able to see that the hard-death layer is missing.
func reportJobObjectOutcome(audit AuditFunc, err error) {
	if err == nil || audit == nil {
		return
	}
	audit("-", "-", "JFrog 进程防护降级", "",
		"Job Object 建立失败（"+err.Error()+"），已降级为仅靠任务上下文取消兜底")
}

// Open loads persisted tasks, reconciles any that were mid-flight
// at shutdown, and rebuilds the lock sets.
func Open(dir string, cli *Client, seals *seal.Store, st *store.Store, repo string, audit AuditFunc) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 JFrog 任务目录失败: %w", err)
	}
	reportJobObjectOutcome(audit, ensureKillOnCloseJob())
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		dir: dir, recheckPath: filepath.Join(filepath.Dir(dir), "jfrog-rechecks.json"),
		cli: cli, seals: seals, st: st, repo: repo, audit: audit,
		UploadBackoff: 400 * time.Millisecond,
		SearchTimeout: 5 * time.Minute,
		UploadTimeout: 2 * time.Hour,
		SpecUpload:    true,
		ctx:           ctx,
		cancel:        cancel,
		tasks:         map[string]*Task{},
		active:        map[string]string{},
		targetLocks:   map[string]string{},
		versionOps:    map[string]int{},
		stopReq:       map[string]bool{},
		taskCtx:       map[string]context.Context{},
		taskCancel:    map[string]context.CancelFunc{},
		taskPhase:     map[string]string{},
		targets:       NewTargetStore(filepath.Dir(dir), repo),
	}
	m.loadRechecks()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取 JFrog 任务目录失败: %w", err)
	}
	// Startup reconciliation (plan-0.8.0 §6/§7): NO non-terminal
	// task survives a startup.
	//   - old-format records (StructVersion != current), in ANY
	//     state incl. 0.7.0's awaiting_confirm: turned terminal as
	//     「已中断（旧版任务）」 and PERSISTED — a lingering
	//     non-terminal record would block legacy-seal release and
	//     the new model's mutual exclusion (§7);
	//   - current-format tasks left in 执行中： interrupted (their
	//     folders may simply be re-uploaded; remote state is
	//     re-derived by precheck, so nothing is lost);
	//   - unfinished folder sub-results are finalized as
	//     interrupted so status derivation sees complete evidence.
	var reconLog []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var t Task
		if err := json.Unmarshal(data, &t); err != nil {
			continue // a corrupt task file must not block the service
		}
		task := t
		if !terminal(task.State) {
			legacy := task.StructVersion != TaskStructVersion
			if legacy {
				task.Legacy = true
				task.Message = "已中断（旧版任务）：任务由旧版本程序创建，旧流程（含等待确认）已下线，请按新流程重新发起上传"
			} else {
				task.Message = "服务重启，任务中断（可重新发起，未传完的文件会自然续传）"
			}
			task.endPhase()
			task.State = StateInterrupted
			task.FinishedAt = time.Now()
			task.UpdatedAt = time.Now()
			for i := range task.Folders {
				if task.Folders[i].Outcome == "" {
					task.Folders[i].Outcome = OutcomeInterrupted
					task.Folders[i].Phase = ""
					task.Folders[i].closeSpan(time.Now())
					task.Folders[i].clearCurrent()
					task.Folders[i].Reason = humanReason(OutcomeInterrupted, task.Message)
					task.Folders[i].Detail = task.Message
					task.Folders[i].FinishedAt = time.Now()
				}
			}
			_ = m.saveLocked(&task)
			var prefixes []string
			for _, fr := range task.Folders {
				prefixes = append(prefixes, fr.TargetPrefix)
			}
			if len(prefixes) == 0 && task.Target != "" {
				prefixes = append(prefixes, task.Target)
			}
			reason := task.Message
			reconLog = append(reconLog, fmt.Sprintf("释放目标前缀 %s（任务 %s，原因：%s）",
				strings.Join(prefixes, ", "), task.ID, reason))
		}
		m.tasks[task.ID] = &task
	}
	if len(reconLog) > 0 && audit != nil {
		for _, line := range reconLog {
			audit("-", "-", "JFrog 启动对账", "", line)
		}
	}
	m.RecoverPipelines()
	return m, nil
}

// Targets exposes the target-settings store.
func (m *Manager) Targets() *TargetStore { return m.targets }

// CheckNow runs the §7.6 startup probe and solidifies the result:
// CLI resolvable + `jfrog --version` reports v1. It never fails the
// caller — an unavailable JFrog only disables the upload feature.
func (m *Manager) CheckNow(ctx context.Context) SelfCheck {
	chk := SelfCheck{RepoName: m.repo, CheckedAt: time.Now()}
	switch {
	case m.repo == "":
		chk.Error = "未配置 jfrog.repo_name，JFrog 一键上传未启用"
	case m.cli == nil || m.cli.Path == "":
		chk.Error = "JFrog CLI 路径未解析"
	default:
		chk.CLIPath = m.cli.Path
		ver, err := m.cli.Version(ctx)
		if err != nil {
			chk.Error = err.Error()
			break
		}
		chk.CLIVersion = ver
		if err := CheckV1(ver); err != nil {
			chk.Error = err.Error()
			break
		}
		chk.Available = true
		chk.CLIBundled = IsBundledCLI(m.cli.Path)
		chk.Proxy, chk.NoProxyCmd = m.proxyInfo()
	}
	m.mu.Lock()
	m.selfChk = chk
	m.cliReady = chk.Available
	m.mu.Unlock()
	return chk
}

// SetCheckError solidifies a self-check failure discovered before
// CheckNow could run (e.g. the configured CLI path does not exist).
func (m *Manager) SetCheckError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.selfChk = SelfCheck{RepoName: m.repo, Error: msg, CheckedAt: time.Now()}
	m.cliReady = false
}

// SelfCheck returns the solidified probe result.
func (m *Manager) SelfCheck() SelfCheck {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selfChk
}

// ---------- task access ----------

func (m *Manager) saveLocked(t *Task) error {
	t.UpdatedAt = time.Now()
	if m.dir == "" {
		// A manager without a directory is memory-only (unit tests):
		// never write "<id>.json" into the working directory.
		return nil
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(m.dir, t.ID+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, filepath.Join(m.dir, t.ID+".json"))
}

// logLocked appends one line to the task's log file + in-memory tail.
// Callers hold m.mu.
func (m *Manager) logLocked(t *Task, line string) {
	line = time.Now().Format("15:04:05 ") + line
	t.LogTail = append(t.LogTail, line)
	if len(t.LogTail) > 60 {
		t.LogTail = t.LogTail[len(t.LogTail)-60:]
	}
	if m.dir == "" {
		return // memory-only manager (unit tests)
	}
	f, err := os.OpenFile(filepath.Join(m.dir, t.ID+".log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
}

func (m *Manager) getCopy(id string) (*Task, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	cp.Files = append([]FileEntry(nil), t.Files...)
	cp.Mismatches = append([]Mismatch(nil), t.Mismatches...)
	cp.LogTail = append([]string(nil), t.LogTail...)
	cp.Folders = append([]FolderResult(nil), t.Folders...)
	for i := range cp.Folders {
		cp.Folders[i].Mismatches = append([]Mismatch(nil), t.Folders[i].Mismatches...)
		cp.Folders[i].Spans = append([]PhaseSpan(nil), t.Folders[i].Spans...)
		cp.Folders[i].InFlight = append([]InFlightFile(nil), t.Folders[i].InFlight...)
	}
	if t.Prep != nil {
		prep := *t.Prep
		cp.Prep = &prep
	}
	if t.Speed != nil {
		sp := *t.Speed
		cp.Speed = &sp
	}
	if t.Diag != nil {
		dg := *t.Diag
		cp.Diag = &dg
	}
	if cp.LegacyLayout() {
		cp.Legacy = true // display derivation for terminal old records (§7)
	}
	if !terminal(cp.State) {
		cp.Stopping = m.stopReq[id]
		cp.fillLive(time.Now()) // 0.8.6 item 4: elapsed + ETA, snapshot-only
	} else {
		cp.Stopping = false
	}
	return &cp, true
}

// Get returns one task by id.
func (m *Manager) Get(id string) (*Task, bool) { return m.getCopy(id) }

// ActiveForLayer returns the non-terminal task of a type layer.
func (m *Manager) ActiveForLayer(layerRel string) (*Task, bool) {
	m.mu.Lock()
	id, ok := m.active[layerRel]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	return m.getCopy(id)
}

// LatestForLayer returns the most recently created task of a type
// layer (any state), for the layer page after a reload.
func (m *Manager) LatestForLayer(layerRel string) (*Task, bool) {
	m.mu.Lock()
	var latest *Task
	for _, t := range m.tasks {
		if t.ScopeRel() == layerRel && (latest == nil || t.CreatedAt.After(latest.CreatedAt)) {
			cp := *t
			latest = &cp
		}
	}
	m.mu.Unlock()
	if latest == nil {
		return nil, false
	}
	return m.getCopy(latest.ID)
}

// HasActiveFor reports whether a non-terminal task covers rel (a
// version directory under a layer with a live task, or a legacy
// task scoped to rel itself) — the version-op guard input.
func (m *Manager) HasActiveFor(rel string) (*Task, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for scope, id := range m.active { // active: layer rel -> task id
		if scope == rel || strings.HasPrefix(rel, scope+"/") {
			cp := *m.tasks[id]
			return &cp, true
		}
	}
	return nil, false
}

// BeginVersionOp registers a version-content operation (delete /
// unseal / re-seal of ONE version folder) against task starts:
// while a non-terminal task covers the version (its layer task, in
// the new model), the op is refused and the task returned; while an
// op is registered, further ops for the same version are refused.
// Layer-scope operations (seal/unseal/delete of whole layers) go
// through the shared oplock manager instead (§3/§6).
func (m *Manager) BeginVersionOp(rel string) (release func(), active *Task, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for scope, id := range m.active { // active: layer rel -> task id
		if scope == rel || strings.HasPrefix(rel, scope+"/") {
			cp := *m.tasks[id]
			return nil, &cp, nil
		}
	}
	if m.versionOps[rel] > 0 {
		return nil, nil, fmt.Errorf("该版本已有删除/解封/重新封版操作正在进行，请稍后再试")
	}
	m.versionOps[rel]++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.versionOps[rel]--
		if m.versionOps[rel] <= 0 {
			delete(m.versionOps, rel)
		}
	}, nil, nil
}

// ---------- pipeline helpers ----------

// callCtx derives a timeout context for one CLI operation from the
// manager context (§6 timeouts). A non-positive d means no extra
// timeout beyond the manager's own lifetime.
func (m *Manager) callCtx(d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(m.ctx)
	}
	return context.WithTimeout(m.ctx, d)
}

// launch runs one pipeline goroutine under the manager's wait group
// so Close can wait for the unwind (disposition D14).
func (m *Manager) launch(fn func()) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		fn()
	}()
}

// aborted reports whether the manager is shutting down. Pipeline
// phases check it after a failed step: a shutdown must not be
// misreported as a task failure — the task keeps its persisted
// non-terminal state and the next Open marks it interrupted.
func (m *Manager) aborted() bool { return m.ctx.Err() != nil }

// Close shuts the manager down (disposition D14): cancelling the
// manager context kills any in-flight jfrog CLI subprocess through
// exec.CommandContext, and waits briefly for the pipeline
// goroutines to unwind.
func (m *Manager) Close() {
	m.cancel()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// mutate runs fn against the live task under lock and persists.
func (m *Manager) mutate(id string, fn func(t *Task)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tasks[id]; ok {
		fn(t)
		_ = m.saveLocked(t)
	}
}

// mutateMemory updates live in-memory task progress under lock without
// rewriting the task JSON file on disk (rc2 B2a: avoids per-second fsync/rename
// stalls in the upload hot path while keeping live status polls up to date).
func (m *Manager) mutateMemory(id string, fn func(t *Task)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tasks[id]; ok {
		fn(t)
	}
}

// setFolderPhase records a folder's in-progress sub-phase (§4 row 1).
func (m *Manager) setFolderPhase(id string, idx int, phase string) {
	m.mutate(id, func(t *Task) {
		if idx < len(t.Folders) {
			// enterPhase sets Phase and keeps the folder's phase
			// timeline (0.8.6, item 3).
			t.Folders[idx].enterPhase(phase, time.Now())
			if phase != PhaseUpload {
				// 「当前文件」 only exists while files are moving.
				t.Folders[idx].clearCurrent()
			}
		}
	})
	// Mirror for the stop machinery: StopTask reads the task's
	// current phase to decide whether cancelling the task context
	// is safe (never during the upload phase, §6).
	m.mu.Lock()
	if _, ok := m.tasks[id]; ok {
		m.taskPhase[id] = phase
	}
	m.mu.Unlock()
}

// setFolderOutcome finalizes one folder's sub-result.
// humanReason maps a folder outcome + its technical message to
// the ONE plain-language sentence the web UI shows as the failure
// cause (0.8.1, — the field failure's
// "invalid character 'I'..." helped nobody). The full technical
// text stays in Message / Detail; this is presentation only and
// never feeds a decision.
func humanReason(outcome, message string) string {
	switch outcome {
	case OutcomeUndetermined:
		switch {
		case strings.Contains(message, "解析 rt search 输出失败"):
			return "远端查询失败：JFrog 返回内容无法解析"
		case strings.Contains(message, "执行预检查询失败"):
			return "远端查询失败：无法从 JFrog 取得远端文件清单"
		case strings.Contains(message, "上传后核对查询失败"):
			return "远端查询失败：上传后核对时无法取得远端清单"
		case strings.Contains(message, "重查远端失败"):
			return "远端查询失败：上传被拒后重查远端失败"
		default:
			return "远端查询失败，无法判定"
		}
	case OutcomeFailed:
		switch {
		case strings.Contains(message, seal.SealUnchanged):
			return "暂时读不了本地文件，可能正被其他程序占用；" + seal.SealUnchanged + "，请稍后重新推送"
		case strings.Contains(message, "拒绝写入（403）"):
			// PUT refused and nothing on the remote
			// (walkthrough): name the permission cause,
			// or the user retries forever against an account
			// that has no deploy permission.
			return "JFrog 拒绝写入（403），远端没有这个文件，可能是专用账号没有部署权限，请联系系统管理员"
		case strings.Contains(message, "准备阶段补算校验值失败"):
			// 0.8.6 item 1: the backfill runs inside the task now.
			if strings.Contains(message, "与封版清单不一致") {
				return "本地文件与封版清单不一致，已拒绝上传"
			}
			return "准备阶段补算校验值失败，详见失败详情"
		case strings.Contains(message, "上传后核对发现差异"):
			return "上传后核对发现远端内容与清单不一致"
		case strings.Contains(message, "执行前重验不通过"):
			return "本地文件与封版清单不一致，已拒绝上传"
		case strings.Contains(message, "上传失败"):
			return "文件上传失败（多次重试仍未成功）"
		default:
			return "上传失败，详见失败详情"
		}
	case OutcomeInterrupted:
		return "任务被中断（服务重启），可重新发起"
	}
	return ""
}

// setFolderCurrentFile records the file the upload loop is about
// to transfer (0.8.3 收尾批 #4), so the task status output carries
// current_file for the publish card's running block.
func (m *Manager) setFolderCurrentFile(id string, idx int, rel string) {
	m.mutate(id, func(t *Task) {
		if idx < len(t.Folders) {
			fr := &t.Folders[idx]
			fr.CurrentFile = rel
			// 0.8.6, item 4: the file's size from the task's file
			// table; the attempt number and attempt start are set by
			// beginAttempt at the top of each attempt.
			fr.CurrentFileSize = fileSizeOf(t, fr.Name+"/"+rel)
			fr.CurrentFileAttempt = 0
			fr.CurrentFileStartedAt = time.Now()
		}
	})
}

// beginAttempt records the start of upload attempt n of one file
// (0.8.6, item 4): the live attempt number on the file row and the
// folder's current-file block, and the start the page's elapsed
// counter ticks from.
func (m *Manager) beginAttempt(id string, idx int, fullRel string, n int, start time.Time) {
	m.mutate(id, func(t *Task) {
		for i := range t.Files {
			if t.Files[i].Rel == fullRel {
				t.Files[i].Attempts = n
				break
			}
		}
		if idx < len(t.Folders) {
			t.Folders[idx].CurrentFileAttempt = n
			t.Folders[idx].CurrentFileStartedAt = start
		}
	})
}

func (m *Manager) setFolderOutcome(id string, idx int, outcome, message string, fill func(fr *FolderResult)) {
	// P2: the message embeds CLI error text, which can carry
	// the storage-root absolute path (upload errors echo source
	// paths); scrub it at this funnel so Message, Reason, Detail
	// and the task log all stay clean.
	message = m.scrubDetail(message)
	m.mutate(id, func(t *Task) {
		if idx >= len(t.Folders) {
			return
		}
		fr := &t.Folders[idx]
		fr.Outcome = outcome
		fr.Phase = ""
		fr.closeSpan(time.Now())
		fr.clearCurrent()
		fr.Message = message
		fr.FinishedAt = time.Now()
		if fill != nil {
			fill(fr)
		}
		// 0.8.1: every terminal folder carries its plain-language
		// reason and an expandable detail. A fill callback may
		// supply a better detail (e.g. the raw CLI output tail
		// behind a search failure); otherwise the technical
		// message itself is the detail.
		if fr.Reason == "" {
			fr.Reason = humanReason(outcome, message)
		}
		if fr.Detail == "" {
			fr.Detail = message
		}
		// P2: whatever path produced the detail, the
		// storage-root absolute path never persists in it.
		fr.Detail = m.scrubDetail(fr.Detail)
		m.logLocked(t, fmt.Sprintf("版本文件夹 %s：%s — %s", fr.Name, outcome, message))
	})
}

// finishTask rolls the folder sub-results up into the task's
// terminal state (§5/§6) and releases every lock.
//
// Roll-up: all folders uploaded (extras count as uploaded, noted)
// → 完成； any folder succeeded while others are blocked/failed →
// 部分完成 with the §5 wording; nothing uploaded but at least one
// blocked (an interception is not a failure) → 部分完成； otherwise
// → 失败.
func (m *Manager) finishTask(id string) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	var uploaded, blocked, failed, extras int
	var mismatches []Mismatch
	for _, fr := range t.Folders {
		switch fr.Outcome {
		case OutcomeUploaded:
			uploaded++
		case OutcomeHasExtras:
			uploaded++
			extras++
		case OutcomeBlocked:
			blocked++
		default: // failed / undetermined / interrupted
			failed++
		}
		mismatches = append(mismatches, fr.Mismatches...)
		t.UploadedCount += fr.Uploaded
		t.SkippedCount += fr.Skipped
		t.FailedCount += fr.Failed
	}
	t.Mismatches = mismatches
	t.endPhase()
	switch {
	case blocked == 0 && failed == 0:
		t.State = StateDone
		t.Message = fmt.Sprintf("完成：%d 个版本文件夹已上传并核对通过", uploaded)
		if extras > 0 {
			t.Message += fmt.Sprintf("（其中 %d 个版本文件夹的目标下存在清单外文件，已逐项列出）", extras)
		}
	case uploaded > 0 || (blocked > 0 && failed == 0):
		t.State = StatePartial
		t.Message = fmt.Sprintf("部分完成：%d 个已上传，%d 个需先清理远端", uploaded, blocked)
		if failed > 0 {
			t.Message += fmt.Sprintf("；另有 %d 个失败（可单独重试）", failed)
		}
	default:
		t.State = StateFailed
		t.Message = fmt.Sprintf("失败：%d 个版本文件夹未能上传（%d 个需先清理远端、%d 个失败），可单独重试", len(t.Folders), blocked, failed)
	}
	t.FinishedAt = time.Now()
	t.Speed = computeSpeed(t)
	if t.Speed != nil && t.Speed.Bytes > 0 {
		m.logLocked(t, "传输速度："+t.Speed.Text())
	}
	m.logLocked(t, "任务结束："+t.State+" — "+t.Message)
	_ = m.saveLocked(t)
	delete(m.active, t.LayerRel)
	for norm, holder := range m.targetLocks {
		if holder == id {
			delete(m.targetLocks, norm)
		}
	}
	m.clearTaskRuntimeLocked(id)
	user, ip, layerRel, msg := t.User, t.IP, t.LayerRel, t.Message
	m.mu.Unlock()
	if m.ops != nil {
		m.ops.UnregisterTask(id)
	}
	if m.audit != nil {
		m.audit(user, ip, "JFrog 结论", layerRel, fmt.Sprintf("任务 %s %s", id, msg))
	}
}

// finishTaskWith fails a task before any folder ran (e.g. the §3
// execution pre-verify refused the whole start): every unfinished
// folder takes the failure outcome with the shared reason, and the
// task ends 失败 with that message.
func (m *Manager) finishTaskWith(id, message string) {
	message = m.scrubDetail(message)
	m.mutate(id, func(t *Task) {
		for i := range t.Folders {
			if t.Folders[i].Outcome == "" {
				t.Folders[i].Outcome = OutcomeFailed
				t.Folders[i].Phase = ""
				t.Folders[i].closeSpan(time.Now())
				t.Folders[i].clearCurrent()
				t.Folders[i].Message = message
				t.Folders[i].Reason = humanReason(OutcomeFailed, message)
				t.Folders[i].Detail = m.scrubDetail(message)
				t.Folders[i].FinishedAt = time.Now()
			}
		}
	})
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	t.endPhase()
	t.State = StateFailed
	t.Message = message
	t.FinishedAt = time.Now()
	t.Speed = computeSpeed(t)
	if t.Speed != nil && t.Speed.Bytes > 0 {
		m.logLocked(t, "传输速度："+t.Speed.Text())
	}
	m.logLocked(t, "任务结束："+t.State+" — "+t.Message)
	_ = m.saveLocked(t)
	delete(m.active, t.LayerRel)
	for norm, holder := range m.targetLocks {
		if holder == id {
			delete(m.targetLocks, norm)
		}
	}
	m.clearTaskRuntimeLocked(id)
	user, ip, layerRel := t.User, t.IP, t.LayerRel
	m.mu.Unlock()
	if m.ops != nil {
		m.ops.UnregisterTask(id)
	}
	if m.audit != nil {
		m.audit(user, ip, "JFrog 结论", layerRel, fmt.Sprintf("任务 %s %s", id, message))
	}
}

// BasePrefixFor returns the currently effective expanded base
// prefix for a type layer (browse-page target rendering).
func (m *Manager) BasePrefixFor(rel string) (string, error) {
	if seal.IsLayerDir(rel) {
		return m.basePrefixForLayer(rel)
	}
	// Legacy level-4 callers (old pages): expand from its layer.
	segs := strings.Split(rel, "/")
	if len(segs) != 4 {
		return "", fmt.Errorf("目标必须是第 3 级类型层或第 4 级版本目录")
	}
	targets, err := m.targets.Get()
	if err != nil {
		return "", err
	}
	return Expand(targets.EffectiveTemplate(segs[2]), segs[1], segs[2])
}

// sortedFolderNames is a small helper for deterministic messages.
func sortedFolderNames(frs []FolderResult) []string {
	names := make([]string, 0, len(frs))
	for _, fr := range frs {
		names = append(names, fr.Name)
	}
	sort.Strings(names)
	return names
}
