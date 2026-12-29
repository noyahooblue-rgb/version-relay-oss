package jfrog

// N9-08 (One-Click Publish) and N9-09 (Post-Interception Auto-Recheck &
// Cleanup Sheet).
//
// Pipeline states (3-state card model + sealed when auto_publish=false):
//   - "publishing"   (发布中)
//   - "published"    (已发布)
//   - "needs_action" (需要你处理)
//   - "sealed"       (已封版 — only when sysadmin disabled auto_publish)
//
// Durability & Restart Recovery (N9-08 ③):
//   Every state transition is atomically persisted under
//   <jfrog_dir>/pipelines/<id>.json. On Manager startup, RecoverPipelines()
//   scans persisted pipelines:
//     - Any in-flight "publishing" pipeline is recovered from its last
//       completed stage or transitioned to "needs_action" with an audit record
//       — never left as a zombie "publishing" state.
//     - Any "needs_action" pipeline with an active, non-expired N9-09 recheck
//       automatically resumes its read-only polling loop.
//
// Read-Only Auto-Recheck (N9-09 ②):
//   During recheck, ONLY read-only remote queries (SearchPrefix) are issued.
//   Once the Artifactory admin clears the conflicting/extra files, the
//   pipeline automatically resumes upload + reconcile and transitions to
//   "published". After RecheckMaxDuration (default 24h), recheck stops and
//   updates the card hint for the uploader.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/oplock"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// Pipeline high-level card states.
const (
	PublishStatePublishing  = "publishing"   // 发布中
	PublishStatePublished   = "published"    // 已发布
	PublishStateNeedsAction = "needs_action" // 需要你处理
	PublishStateSealed      = "sealed"       // 已封版（关闭自动上传时）
)

// Pipeline detailed stages.
const (
	StageSealing     = "sealing"
	StagePrecheck    = "precheck"
	StageUploading   = "uploading"
	StageReconciling = "reconciling"
	StageDone        = "done"
)

// Recheck states (N9-09).
const (
	RecheckActive  = "active"
	RecheckCleared = "cleared"
	RecheckExpired = "expired"
	RecheckStopped = "stopped"
)

// PublishConfig holds runtime-configurable N9-08/09/10 settings.
type PublishConfig struct {
	AutoPublish            bool `json:"auto_publish"`
	RecheckIntervalSeconds int  `json:"recheck_interval_seconds"` // default 600 (10m)
	RecheckMaxHours        int  `json:"recheck_max_hours"`        // default 24
	// SelfDiagnosisOff (rc6 B3) turns off the read-only speed
	// self-diagnosis after each publish (on by default; inverted so
	// an older publish_config.json keeps it on).
	SelfDiagnosisOff bool `json:"self_diagnosis_off"`
}

// CleanupItem describes one remote path that must be cleaned by the
// Artifactory admin before upload can proceed (N9-09).
type CleanupItem struct {
	RepoPath   string `json:"repo_path"`
	Folder     string `json:"folder,omitempty"`
	FileName   string `json:"file_name"`
	Reason     string `json:"reason"`
	LocalSHA1  string `json:"local_sha1,omitempty"`
	RemoteSHA1 string `json:"remote_sha1,omitempty"`
}

// CleanupSheet is the N9-09 copyable remediation sheet for blocked publishes.
// Strictly contains ONLY in-repo paths and reasons — never credentials or
// local absolute paths.
type CleanupSheet struct {
	LayerRel    string        `json:"layer_rel"`
	GeneratedAt time.Time     `json:"generated_at"`
	Items       []CleanupItem `json:"items"`
	CopyText    string        `json:"copy_text"`
}

// RecheckStatus tracks the N9-09 read-only auto-recheck lifecycle.
type RecheckStatus struct {
	State           string    `json:"state"` // active / cleared / expired / stopped
	IntervalSeconds int       `json:"interval_seconds"`
	StartedAt       time.Time `json:"started_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	LastCheckAt     time.Time `json:"last_check_at,omitempty"`
	NextCheckAt     time.Time `json:"next_check_at,omitempty"`
	CheckCount      int       `json:"check_count"`
	Hint            string    `json:"hint,omitempty"`
}

// PublishPipeline represents one N9-08 one-click publish execution.
type PublishPipeline struct {
	ID              string         `json:"id"`
	LayerRel        string         `json:"layer_rel"`
	Folders         []string       `json:"folders,omitempty"`
	User            string         `json:"user"`
	UserDisplay     string         `json:"user_display,omitempty"`
	IP              string         `json:"ip"`
	State           string         `json:"state"` // publishing / published / needs_action / sealed
	Stage           string         `json:"stage"` // sealing / precheck / uploading / reconciling / done
	Reason          string         `json:"reason,omitempty"`
	JFrogTaskID     string         `json:"jfrog_task_id,omitempty"`
	AutoPublish     bool           `json:"auto_publish"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
	CompletedAt     time.Time      `json:"completed_at,omitempty"`
	TimeToPublishMS int64          `json:"time_to_publish_ms,omitempty"`
	Cleanup         *CleanupSheet  `json:"cleanup,omitempty"`
	Recheck         *RecheckStatus `json:"recheck,omitempty"`
}

// PublishHooks allows the web layer to attach optional callbacks (e.g. async
// N9-05 diff capture after sealing) without creating circular imports.
type PublishHooks struct {
	OnLayerSealed func(layerRel string)
}

type publishStore struct {
	mu                 sync.Mutex
	cfg                PublishConfig
	cfgUnread          bool // publish_config.json is there but could not be read
	pipelines          map[string]*PublishPipeline
	activeByLayer      map[string]string
	recheckCancels     map[string]context.CancelFunc
	recheckMaxOverride time.Duration // optional test override for 24h timeout
	hooks              PublishHooks
}

func (m *Manager) pub() *publishStore {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.publish == nil {
		m.publish = &publishStore{
			cfg: PublishConfig{
				AutoPublish:            true,
				RecheckIntervalSeconds: 600,
				RecheckMaxHours:        24,
			},
			pipelines:      make(map[string]*PublishPipeline),
			activeByLayer:  make(map[string]string),
			recheckCancels: make(map[string]context.CancelFunc),
		}
	}
	return m.publish
}

// SetPublishHooks registers optional web-layer callbacks (e.g. diff snapshot).
func (m *Manager) SetPublishHooks(h PublishHooks) {
	ps := m.pub()
	ps.mu.Lock()
	ps.hooks = h
	ps.mu.Unlock()
}

// SetRecheckMaxDurationForTest overrides the 24h recheck expiration window in tests.
func (m *Manager) SetRecheckMaxDurationForTest(d time.Duration) {
	ps := m.pub()
	ps.mu.Lock()
	ps.recheckMaxOverride = d
	ps.mu.Unlock()
}

// PublishConfig returns the current N9-08/09/10 runtime config.
func (m *Manager) PublishConfig() PublishConfig {
	ps := m.pub()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.cfg
}

// SetPublishConfig updates N9-08/09/10 runtime config and persists it.
func (m *Manager) SetPublishConfig(cfg PublishConfig) error {
	if cfg.RecheckIntervalSeconds <= 0 {
		cfg.RecheckIntervalSeconds = 600
	}
	if cfg.RecheckMaxHours <= 0 {
		cfg.RecheckMaxHours = 24
	}
	ps := m.pub()
	ps.mu.Lock()
	ps.cfg = cfg
	unread := ps.cfgUnread
	ps.mu.Unlock()
	if unread {
		// The start applies its defaults here; they must not replace what
		// the held file says.
		return errors.New("设置只在这次运行中有效，没有存下来：启动时 publish_config.json 读不出来，可能正被别的程序占用。请放开后重启服务再设")
	}
	if m.dir != "" {
		return writeJSONAtomic(filepath.Join(m.dir, "publish_config.json"), cfg)
	}
	return nil
}

func (m *Manager) loadPublishConfig() {
	if m.dir == "" {
		return
	}
	data, err := atomicfile.ReadFile(filepath.Join(m.dir, "publish_config.json"))
	if err != nil {
		ps := m.pub()
		ps.mu.Lock()
		ps.cfgUnread = !os.IsNotExist(err)
		ps.mu.Unlock()
		return
	}
	var cfg PublishConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return
	}
	_ = m.SetPublishConfig(cfg)
}

func (m *Manager) pipelinesDir() string {
	return filepath.Join(m.dir, "pipelines")
}

func (m *Manager) savePipelineLocked(p *PublishPipeline) {
	if m.dir == "" || p == nil {
		return
	}
	p.UpdatedAt = time.Now()
	_ = os.MkdirAll(m.pipelinesDir(), 0o755)
	_ = writeJSONAtomic(filepath.Join(m.pipelinesDir(), p.ID+".json"), p)
}

func clonePipeline(p *PublishPipeline) *PublishPipeline {
	if p == nil {
		return nil
	}
	b, _ := json.Marshal(p)
	var cp PublishPipeline
	_ = json.Unmarshal(b, &cp)
	return &cp
}

func newPipelineID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "pub_" + hex.EncodeToString(b[:])
}

// RecoverPipelines loads persisted N9-08/N9-09 pipelines on startup:
//   - Any in-flight "publishing" pipeline is either resumed or transitioned to
//     "needs_action" with an audit log (never left as a zombie "publishing").
//   - Any active N9-09 recheck that hasn't expired resumes its read-only loop.
func (m *Manager) RecoverPipelines() {
	m.loadPublishConfig()
	if m.dir == "" {
		return
	}
	entries, err := os.ReadDir(m.pipelinesDir())
	if err != nil {
		return
	}
	ps := m.pub()
	now := time.Now()
	var toRecheck []string

	ps.mu.Lock()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(m.pipelinesDir(), e.Name()))
		if rerr != nil {
			continue
		}
		var p PublishPipeline
		if jerr := json.Unmarshal(data, &p); jerr != nil || p.ID == "" {
			continue
		}
		if p.State == PublishStatePublishing {
			// Check if the underlying JFrog task already succeeded before restart.
			if p.JFrogTaskID != "" {
				if jt, ok := m.Get(p.JFrogTaskID); ok && jt.State == StateDone {
					p.State = PublishStatePublished
					p.Stage = StageDone
					p.CompletedAt = now
					m.savePipelineLocked(&p)
					if m.audit != nil {
						m.audit(p.User, p.IP, "发布恢复", p.LayerRel, "服务重启后核对底层上传任务已完成，标记为已发布")
					}
					ps.pipelines[p.ID] = &p
					continue
				}
			}
			// Never leave a zombie "publishing" state after restart.
			p.State = PublishStateNeedsAction
			p.Reason = fmt.Sprintf("服务重启时发布在「%s」阶段中断，请确认状态后重试", stageLabel(p.Stage))
			m.savePipelineLocked(&p)
			if m.audit != nil {
				m.audit(p.User, p.IP, "发布恢复", p.LayerRel, p.Reason)
			}
		} else if p.State == PublishStateNeedsAction && p.Recheck != nil && p.Recheck.State == RecheckActive {
			if now.After(p.Recheck.ExpiresAt) {
				p.Recheck.State = RecheckExpired
				p.Recheck.Hint = "自动复检已超过 24 小时仍未清理，已停止复检，请清理后手动重试"
				m.savePipelineLocked(&p)
				if m.audit != nil {
					m.audit(p.User, p.IP, "自动复检超时", p.LayerRel, p.Recheck.Hint)
				}
			} else {
				toRecheck = append(toRecheck, p.ID)
			}
		}
		ps.pipelines[p.ID] = &p
	}
	ps.mu.Unlock()

	for _, pid := range toRecheck {
		m.startRecheckLoop(pid)
	}
}

func stageLabel(stage string) string {
	switch stage {
	case StageSealing:
		return "封版"
	case StagePrecheck:
		return "预检"
	case StageUploading:
		return "上传"
	case StageReconciling:
		return "核对"
	default:
		return stage
	}
}

// GetPipeline returns a copy of a pipeline by ID.
func (m *Manager) GetPipeline(id string) (*PublishPipeline, bool) {
	ps := m.pub()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p, ok := ps.pipelines[id]
	if !ok {
		return nil, false
	}
	return clonePipeline(p), true
}

// LatestPipelineForLayer returns the most recent publish pipeline for layerRel.
func (m *Manager) LatestPipelineForLayer(layerRel string) (*PublishPipeline, bool) {
	ps := m.pub()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var best *PublishPipeline
	for _, p := range ps.pipelines {
		if p.LayerRel != layerRel {
			continue
		}
		if best == nil || p.CreatedAt.After(best.CreatedAt) {
			best = p
		}
	}
	if best == nil {
		return nil, false
	}
	return clonePipeline(best), true
}

// BusyError: the layer is publishing other versions than the ones asked
// for. Answering with the running pipeline would make a caller believe
// its own versions had been published.
type BusyError struct{ Folders []string } // empty = the whole layer

func (e *BusyError) Error() string {
	what := "全部版本"
	if n := len(e.Folders); n > 0 {
		what = strings.Join(e.Folders[:min(n, 5)], "、")
		if n > 5 {
			what += fmt.Sprintf(" 等 %d 个版本", n)
		}
	}
	return "这一层正在发布 " + what + "，等它结束后再发布其他版本"
}

// sameFolders compares two folder selections; order does not matter and
// empty means the whole layer.
func sameFolders(a, b []string) bool {
	set := func(l []string) []string {
		l = slices.Clone(l)
		slices.Sort(l)
		return slices.Compact(l)
	}
	return slices.Equal(set(a), set(b))
}

// StartOneClickPublish starts an N9-08 one-click publish pipeline for layerRel:
// seal (full hash) -> precheck -> upload -> reconcile.
// Enforces single active pipeline per layer: the same request again gets
// the running one, a request for other folders a *BusyError.
func (m *Manager) StartOneClickPublish(op users.Operator, ip, layerRel string, folders []string) (*PublishPipeline, bool, error) {
	layerRel = strings.Trim(strings.TrimSpace(layerRel), "/")
	if layerRel == "" {
		return nil, false, errors.New("缺少版本层路径")
	}

	ps := m.pub()
	ps.mu.Lock()
	if activeID, ok := ps.activeByLayer[layerRel]; ok {
		if existing, exists := ps.pipelines[activeID]; exists && existing.State == PublishStatePublishing {
			cp := clonePipeline(existing)
			ps.mu.Unlock()
			if !sameFolders(cp.Folders, folders) {
				return cp, true, &BusyError{Folders: cp.Folders}
			}
			return cp, true, nil
		}
	}
	// Cancel any prior active recheck on this layer before starting a fresh run.
	for _, existing := range ps.pipelines {
		if existing.LayerRel == layerRel && existing.Recheck != nil && existing.Recheck.State == RecheckActive {
			if cancel, ok := ps.recheckCancels[existing.ID]; ok {
				cancel()
				delete(ps.recheckCancels, existing.ID)
			}
			existing.Recheck.State = RecheckStopped
			m.savePipelineLocked(existing)
		}
	}

	cfg := ps.cfg
	now := time.Now()
	p := &PublishPipeline{
		ID:          newPipelineID(),
		LayerRel:    layerRel,
		Folders:     append([]string(nil), folders...),
		User:        op.Login,
		UserDisplay: op.Display(),
		IP:          ip,
		State:       PublishStatePublishing,
		Stage:       StageSealing,
		AutoPublish: cfg.AutoPublish,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	ps.pipelines[p.ID] = p
	ps.activeByLayer[layerRel] = p.ID
	m.savePipelineLocked(p)
	cp := clonePipeline(p)
	ps.mu.Unlock()

	if m.audit != nil {
		m.audit(op.Login, ip, "一键发布开始", layerRel, fmt.Sprintf("pipeline=%s auto_publish=%v", p.ID, cfg.AutoPublish))
	}

	m.launch(func() {
		m.runPublishPipeline(p.ID, op)
	})
	return cp, false, nil
}

func (m *Manager) updatePipeline(id string, fn func(p *PublishPipeline)) {
	ps := m.pub()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p, ok := ps.pipelines[id]
	if !ok {
		return
	}
	fn(p)
	m.savePipelineLocked(p)
	if p.State != PublishStatePublishing && ps.activeByLayer[p.LayerRel] == id {
		delete(ps.activeByLayer, p.LayerRel)
	}
}

func (m *Manager) runPublishPipeline(pid string, op users.Operator) {
	p, ok := m.GetPipeline(pid)
	if !ok {
		return
	}
	defer func() {
		ps := m.pub()
		ps.mu.Lock()
		if ps.activeByLayer[p.LayerRel] == pid {
			if cur, exists := ps.pipelines[pid]; exists && cur.State != PublishStatePublishing {
				delete(ps.activeByLayer, p.LayerRel)
			}
		}
		ps.mu.Unlock()
	}()

	// Stage 1: Seal (or verify existing seal) with full SHA-256 verification.
	if m.seals == nil {
		m.failPipeline(pid, "封版模块未初始化")
		return
	}
	// v1.5: only StateSealed counts as sealed; a sealing or abnormal
	// layer stops the pipeline (the platform maps it to 需要处理).
	layerState := seal.StateUnsealed
	if lr := m.seals.LayerRecordOf(p.LayerRel); lr != nil {
		layerState = lr.State
	}
	if layerState == seal.StateSealing || layerState == seal.StateAbnormal {
		m.failPipeline(pid, "类型层正在封版或处于“需要处理”，已停止发布，远端零写入")
		return
	}
	sealedAlready := layerState == seal.StateSealed
	if sealedAlready {
		// Verify existing seal integrity (catches N9-08 ② seal hash
		// anomaly). Redesign v2 batch 5: by file identity, reading only
		// files changed since they were hashed; the folders actually
		// sent are still read in full by the pre-upload recheck.
		vr, verr := m.seals.VerifyLayerQuick(p.LayerRel)
		if verr != nil {
			m.failPipeline(pid, sealCheckReason(verr))
			return
		}
		if vr != nil && !vr.OK {
			m.failPipeline(pid, sealMismatchReason(vr))
			return
		}
	} else {
		serr := m.sealUnderOp(p.LayerRel, op.Display())
		if serr != nil {
			m.failPipeline(pid, fmt.Sprintf("自动封版失败：%v", serr))
			return
		}
		ps := m.pub()
		ps.mu.Lock()
		onSealed := ps.hooks.OnLayerSealed
		ps.mu.Unlock()
		if onSealed != nil {
			onSealed(p.LayerRel)
		}
	}

	// Check auto_publish toggle (N9-08 ④).
	if !p.AutoPublish {
		now := time.Now()
		m.updatePipeline(pid, func(cur *PublishPipeline) {
			cur.State = PublishStateSealed
			cur.Stage = StageDone
			cur.CompletedAt = now
			cur.TimeToPublishMS = now.Sub(cur.CreatedAt).Milliseconds()
			cur.Reason = "已完成封版（管理员已关闭自动上传 JFrog）"
		})
		if m.audit != nil {
			m.audit(p.User, p.IP, "一键发布封版完成", p.LayerRel, "自动上传已关闭，停在已封版")
		}
		return
	}

	// Stage 2–4: Precheck -> Upload -> Reconcile via Manager.StartLayerBy.
	m.runJFrogPhaseForPipeline(pid, op)
}

// sealCheckReason words a seal check that could not be finished. A file
// that cannot be read right now says nothing about the content.
func sealCheckReason(err error) string {
	if strings.Contains(err.Error(), seal.SealUnchanged) {
		return "没有发布：" + err.Error()
	}
	return "封版哈希校验失败：" + err.Error()
}

// sealUnderOp seals the layer while holding it as an operation, so the
// seal never runs beside a delete, a restore or an ingest landing.
func (m *Manager) sealUnderOp(layerRel, user string) error {
	if m.ops != nil {
		release, err := m.ops.WaitOp(context.Background(), layerRel, "自动封版", oplock.OpWait)
		if err != nil {
			return err
		}
		defer release()
	}
	_, _, err := m.seals.SealLayer(layerRel, user)
	return err
}

func (m *Manager) failPipeline(pid, reason string) {
	p, ok := m.GetPipeline(pid)
	if !ok {
		return
	}
	m.updatePipeline(pid, func(cur *PublishPipeline) {
		cur.State = PublishStateNeedsAction
		cur.Reason = reason
	})
	if m.audit != nil {
		m.audit(p.User, p.IP, "一键发布拦截", p.LayerRel, reason)
	}
}

func (m *Manager) runJFrogPhaseForPipeline(pid string, op users.Operator) {
	p, ok := m.GetPipeline(pid)
	if !ok {
		return
	}
	m.updatePipeline(pid, func(cur *PublishPipeline) {
		cur.State = PublishStatePublishing
		cur.Stage = StagePrecheck
		cur.Reason = ""
	})

	plan, perr := m.PlanLayer(p.LayerRel)
	if perr != nil {
		m.failPipeline(pid, fmt.Sprintf("生成发布计划失败：%v", perr))
		return
	}
	opts := LayerStartOptions{PlanDigest: plan.PlanDigest}
	if len(p.Folders) > 0 {
		fcopy := append([]string(nil), p.Folders...)
		opts.Folders = &fcopy
	}
	// Ensure transport matches current publish config.

	jt, _, err := m.StartLayerBy(op, p.LayerRel, opts)
	if err != nil {
		m.failPipeline(pid, fmt.Sprintf("启动 JFrog 预检/上传失败：%v", err))
		return
	}
	m.updatePipeline(pid, func(cur *PublishPipeline) {
		cur.JFrogTaskID = jt.ID
	})

	// Poll the JFrog task until terminal state or service shutdown.
	tk := time.NewTicker(50 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-tk.C:
			curTask, exists := m.Get(jt.ID)
			if !exists {
				m.failPipeline(pid, "底层 JFrog 上传任务丢失")
				return
			}
			// Sync stage from folder phases while running.
			if !terminal(curTask.State) {
				stage := StagePrecheck
				for _, fr := range curTask.Folders {
					switch fr.Phase {
					case "上传中":
						stage = StageUploading
					case "核对中":
						stage = StageReconciling
					}
				}
				m.updatePipeline(pid, func(cur *PublishPipeline) {
					cur.Stage = stage
				})
				continue
			}
			m.handleJFrogTaskTerminal(pid, curTask)
			return
		}
	}
}

func (m *Manager) handleJFrogTaskTerminal(pid string, jt *Task) {
	p, ok := m.GetPipeline(pid)
	if !ok {
		return
	}
	now := time.Now()
	hasBlocked := false
	for _, fr := range jt.Folders {
		if fr.Outcome == OutcomeBlocked {
			hasBlocked = true
			break
		}
	}
	switch {
	case jt.State == StateDone && !hasBlocked:
		m.updatePipeline(pid, func(cur *PublishPipeline) {
			cur.State = PublishStatePublished
			cur.Stage = StageDone
			cur.CompletedAt = now
			cur.TimeToPublishMS = now.Sub(cur.CreatedAt).Milliseconds()
			cur.Reason = ""
			if cur.Recheck != nil && cur.Recheck.State == RecheckActive {
				cur.Recheck.State = RecheckCleared
				cur.Recheck.Hint = "管理员清理完成，自动复检通过并已续传核对"
			}
		})
		if m.audit != nil {
			m.audit(p.User, p.IP, "一键发布成功", p.LayerRel, fmt.Sprintf("task=%s elapsed_ms=%d", jt.ID, now.Sub(p.CreatedAt).Milliseconds()))
		}
	case hasBlocked:
		sheet := BuildCleanupSheet(p.LayerRel, jt)
		cfg := m.PublishConfig()
		interval := time.Duration(cfg.RecheckIntervalSeconds) * time.Second
		if interval <= 0 {
			interval = 10 * time.Minute
		}
		maxDur := time.Duration(cfg.RecheckMaxHours) * time.Hour
		ps := m.pub()
		ps.mu.Lock()
		if ps.recheckMaxOverride > 0 {
			maxDur = ps.recheckMaxOverride
		}
		ps.mu.Unlock()
		if maxDur <= 0 {
			maxDur = 24 * time.Hour
		}

		reason := summarizeBlockedReason(jt)
		recheck := &RecheckStatus{
			State:           RecheckActive,
			IntervalSeconds: cfg.RecheckIntervalSeconds,
			StartedAt:       now,
			ExpiresAt:       now.Add(maxDur),
			NextCheckAt:     now.Add(interval),
			Hint:            fmt.Sprintf("已生成清理单并开启自动复检（每 %d 秒只读检查一次，最长 %d 小时）", cfg.RecheckIntervalSeconds, cfg.RecheckMaxHours),
		}
		m.updatePipeline(pid, func(cur *PublishPipeline) {
			cur.State = PublishStateNeedsAction
			cur.Reason = reason
			cur.Cleanup = sheet
			cur.Recheck = recheck
		})
		if m.audit != nil {
			m.audit(p.User, p.IP, "一键发布拦截", p.LayerRel, fmt.Sprintf("%s（清理项=%d，已开启自动复检）", reason, len(sheet.Items)))
		}
		m.startRecheckLoop(pid)
	default:
		reason := jt.Message
		if reason == "" {
			for _, fr := range jt.Folders {
				if fr.Message != "" {
					reason = fr.Message
					break
				}
			}
		}
		if reason == "" {
			reason = "发布未完成（状态：" + jt.State + "），请检查后重试"
		}
		m.failPipeline(pid, reason)
	}
}

func summarizeBlockedReason(jt *Task) string {
	var parts []string
	for _, fr := range jt.Folders {
		if fr.Outcome == OutcomeBlocked {
			if fr.Message != "" {
				parts = append(parts, fr.Name+": "+fr.Message)
			} else {
				parts = append(parts, fr.Name+": 远端存在不一致或多余文件")
			}
		}
	}
	if len(parts) == 0 {
		return "预检发现远端不一致或多余文件，已拦截且远端零写入"
	}
	return strings.Join(parts, "；")
}

// BuildCleanupSheet creates the N9-09 cleanup sheet from a blocked JFrog task.
// Strictly uses in-repo paths only (never credentials or local absolute paths).
func BuildCleanupSheet(layerRel string, jt *Task) *CleanupSheet {
	sheet := &CleanupSheet{
		LayerRel:    layerRel,
		GeneratedAt: time.Now(),
	}
	for _, fr := range jt.Folders {
		if fr.Outcome != OutcomeBlocked {
			continue
		}
		prefix := strings.TrimRight(fr.TargetPrefix, "/")
		for _, mm := range fr.Mismatches {
			relFile := strings.TrimLeft(mm.Rel, "/")
			relFile = strings.TrimPrefix(relFile, fr.Name+"/")
			repoPath := prefix + "/" + relFile
			reason := mm.Detail
			if reason == "" {
				switch mm.Kind {
				case "extra":
					reason = "远端存在本地清单外的多余文件"
				default:
					reason = "远端同名文件内容与本地不一致"
				}
			}
			sheet.Items = append(sheet.Items, CleanupItem{
				RepoPath:   repoPath,
				Folder:     fr.Name,
				FileName:   relFile,
				Reason:     reason,
				LocalSHA1:  mm.LocalSHA1,
				RemoteSHA1: mm.RemoteSHA1,
			})
		}
	}
	sort.Slice(sheet.Items, func(i, j int) bool {
		return sheet.Items[i].RepoPath < sheet.Items[j].RepoPath
	})

	var sb strings.Builder
	sb.WriteString("【JFrog 远端清理单】\n")
	sb.WriteString("版本层：" + layerRel + "\n")
	sb.WriteString("说明：以下仓库内路径存在不一致或多余文件，请 Artifactory 管理员核实并清理；清理完成后平台将在下一复检周期自动续传。\n\n")
	for i, it := range sheet.Items {
		sb.WriteString(fmt.Sprintf("%d. %s\n   原因：%s\n", i+1, it.RepoPath, it.Reason))
	}
	sheet.CopyText = sb.String()
	return sheet
}

// startRecheckLoop runs the N9-09 read-only auto-recheck loop in a background
// goroutine until cleared, expired, stopped, or Manager closed.
func (m *Manager) startRecheckLoop(pid string) {
	ps := m.pub()
	ps.mu.Lock()
	if oldCancel, ok := ps.recheckCancels[pid]; ok {
		oldCancel()
	}
	rctx, cancel := context.WithCancel(m.ctx)
	ps.recheckCancels[pid] = cancel
	ps.mu.Unlock()

	m.launch(func() {
		defer func() {
			ps.mu.Lock()
			delete(ps.recheckCancels, pid)
			ps.mu.Unlock()
		}()
		for {
			p, ok := m.GetPipeline(pid)
			if !ok || p.Recheck == nil || p.Recheck.State != RecheckActive {
				return
			}
			interval := time.Duration(p.Recheck.IntervalSeconds) * time.Second
			if interval <= 0 {
				interval = 10 * time.Minute
			}
			if time.Now().After(p.Recheck.ExpiresAt) {
				m.expireRecheck(pid)
				return
			}
			waitDur := interval
			if untilExp := time.Until(p.Recheck.ExpiresAt); untilExp < waitDur {
				waitDur = untilExp
			}
			if waitDur < 10*time.Millisecond {
				waitDur = 10 * time.Millisecond
			}
			timer := time.NewTimer(waitDur)
			select {
			case <-rctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			if cleared := m.RunRecheckOnce(rctx, pid); cleared {
				return
			}
		}
	})
}

func (m *Manager) expireRecheck(pid string) {
	p, ok := m.GetPipeline(pid)
	if !ok {
		return
	}
	hint := "自动复检已超过 24 小时仍未清理，已停止复检，请联系管理员清理后手动重试"
	m.updatePipeline(pid, func(cur *PublishPipeline) {
		if cur.Recheck != nil {
			cur.Recheck.State = RecheckExpired
			cur.Recheck.Hint = hint
		}
	})
	if m.audit != nil {
		m.audit(p.User, p.IP, "自动复检超时", p.LayerRel, hint)
	}
}

// RunRecheckOnce executes a single read-only N9-09 check against Artifactory.
// Returns true if the conflict has been cleared (and auto-resume triggered) or
// the recheck window expired.
func (m *Manager) RunRecheckOnce(ctx context.Context, pid string) bool {
	p, ok := m.GetPipeline(pid)
	if !ok || p.Recheck == nil || p.Recheck.State != RecheckActive {
		return true
	}
	now := time.Now()
	if now.After(p.Recheck.ExpiresAt) {
		m.expireRecheck(pid)
		return true
	}

	// Inspect the blocked JFrog task to know which folders and target prefixes
	// need to be re-verified via READ-ONLY SearchPrefix.
	jt, exists := m.Get(p.JFrogTaskID)
	if !exists {
		return false
	}

	allClear := true
	for _, fr := range jt.Folders {
		if fr.Outcome != OutcomeBlocked {
			continue
		}
		qctx, cancel := context.WithTimeout(ctx, m.SearchTimeout)
		remote, err := m.snapshotFolder(qctx, fr.TargetPrefix)
		cancel()
		if err != nil {
			allClear = false
			break
		}
		manifest := folderManifest(jt, fr.Name)
		cls := classifyFolder(manifest, remote)
		if cls.State == ClassBlocked {
			allClear = false
			break
		}
	}

	interval := time.Duration(p.Recheck.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	m.updatePipeline(pid, func(cur *PublishPipeline) {
		if cur.Recheck != nil {
			cur.Recheck.LastCheckAt = now
			cur.Recheck.CheckCount++
			cur.Recheck.NextCheckAt = now.Add(interval)
		}
	})

	if !allClear {
		return false
	}

	// Remote conflicts cleared! Stop recheck and auto-resume upload + reconcile.
	m.updatePipeline(pid, func(cur *PublishPipeline) {
		if cur.Recheck != nil {
			cur.Recheck.State = RecheckCleared
			cur.Recheck.Hint = "远端已清理，正在自动续传并核对"
		}
	})
	if m.audit != nil {
		m.audit(p.User, p.IP, "自动复检通过", p.LayerRel, "远端不一致已清理，自动续传并核对")
	}
	op := users.Operator{Login: p.User, Name: p.UserDisplay, IP: p.IP}
	m.runJFrogPhaseForPipeline(pid, op)
	return true
}

func writeJSONAtomic(dst string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, dst)
}

// sealMismatchReason says what the pre-publish check of a sealed layer
// found. When the manifest itself is wrong no file was compared, so
// there are no counts to give.
func sealMismatchReason(vr *seal.LayerDiff) string {
	switch {
	case vr.ManifestMissing:
		return "封版哈希异常：封版清单文件不见了，已停止发布，远端零写入"
	case vr.ManifestTampered:
		return "封版哈希异常：封版清单文件和封版时的记录对不上（清单被改动过，或数据目录恢复过旧备份），已停止发布，远端零写入"
	}
	return fmt.Sprintf("封版哈希异常：存在 %d 处不一致（修改 %d / 缺失 %d / 多余 %d），已停止发布，远端零写入",
		len(vr.Changed)+len(vr.Missing)+len(vr.Extra), len(vr.Changed), len(vr.Missing), len(vr.Extra))
}
