package jfrog

// JFrog status derivation (plan-0.8.0 §4, B2 + incremental R1)
// and the read-only "重新检查" (recheck) with its persisted records.
//
// Derivation is a pure function of: the layer's current seal record
// (per-folder §1.9 digests), the CURRENT effective target template,
// the layer's task history (per-folder sub-results), and the latest
// recheck record per folder. Nothing here is persisted as "status":
// the §4 priority table is re-evaluated on every read, so a template
// edit, a re-seal or a recheck takes effect immediately and exactly
// as the table prescribes.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/seal"
	"version-relay/internal/store"
)

// Derived folder statuses (the §4 status set). These strings
// are the derivation's internal vocabulary: through 0.8.3 they
// were also the wire values of the legacy `status` JSON field,
// which 0.8.4 drops — the front end matches
// on status_key and renders status_text, both resolved from
// these strings through the tables below.
const (
	StatusInProgress    = "进行中"
	StatusNotUploadable = "不可上传"
	StatusUploaded      = "已上传"
	StatusUploadedOld   = "已上传到旧路径"
	StatusStale         = "待重传"
	StatusBlocked       = "需先清理远端"
	StatusFailedRetry   = "失败（可重试）"
	StatusHasExtras     = "有多余文件"
	StatusNotUploaded   = "未上传"
	StatusRecheckOK     = "可上传（重新检查已通过）"
	// StatusStoppedResumable (M5, §4 row 3 per the §6 stop
	// decision): the newest sub-result is a mid-transfer stop —
	// orange, distinct from the red 失败（可重试）.
	StatusStoppedResumable = "已停止（可续传）"
	// StatusHistory (0.8.2, §0.5 close-out H1-7): a history
	// folder's status is FIXED to this text — the §4 derivation
	// result moves to LastResult, so summaries and filters never
	// special-case the folder's former outcome.
	StatusHistory = "已删除（历史记录）"
)

// StatusKeyHistory is the stable status key paired with
// StatusHistory (0.8.2, §0.5 close-out H1-7).
const StatusKeyHistory = "j-history"

// Stable status keys (0.8.3, third item #2):
// front-end matching keys on status_key, never on the Chinese
// display text. Keys are contract — once shipped they do not
// change even when display wording does. StatusKeyHistory
// predates this set (0.8.2) and keeps its "j-history" value.
const (
	StatusKeyInProgress       = "in_progress"
	StatusKeyNotUploadable    = "not_uploadable"
	StatusKeyUploaded         = "uploaded"
	StatusKeyUploadedOld      = "uploaded_old"
	StatusKeyStale            = "stale"
	StatusKeyBlocked          = "blocked"
	StatusKeyFailedRetry      = "failed_retry"
	StatusKeyHasExtras        = "extra"
	StatusKeyNotUploaded      = "not_uploaded"
	StatusKeyRecheckOK        = "recheck_ok"
	StatusKeyStoppedResumable = "stopped"
)

// statusKeyByStatus maps every legacy status string to its
// stable key. It must cover the whole §4 set plus StatusHistory
// (a test pins the coverage).
var statusKeyByStatus = map[string]string{
	StatusInProgress:       StatusKeyInProgress,
	StatusNotUploadable:    StatusKeyNotUploadable,
	StatusUploaded:         StatusKeyUploaded,
	StatusUploadedOld:      StatusKeyUploadedOld,
	StatusStale:            StatusKeyStale,
	StatusBlocked:          StatusKeyBlocked,
	StatusFailedRetry:      StatusKeyFailedRetry,
	StatusHasExtras:        StatusKeyHasExtras,
	StatusNotUploaded:      StatusKeyNotUploaded,
	StatusRecheckOK:        StatusKeyRecheckOK,
	StatusStoppedResumable: StatusKeyStoppedResumable,
	StatusHistory:          StatusKeyHistory,
}

// statusTextByKey is the display copy table (0.8.3): the only
// place display wording for a status key is decided. It differs
// from the internal legacy string exactly once — has-extras
// reads 「有清单外文件」 while the internal
// string stays 「有多余文件」.
var statusTextByKey = map[string]string{
	StatusKeyInProgress:       StatusInProgress,
	StatusKeyNotUploadable:    StatusNotUploadable,
	StatusKeyUploaded:         StatusUploaded,
	StatusKeyUploadedOld:      StatusUploadedOld,
	StatusKeyStale:            StatusStale,
	StatusKeyBlocked:          StatusBlocked,
	StatusKeyFailedRetry:      StatusFailedRetry,
	StatusKeyHasExtras:        "有清单外文件",
	StatusKeyNotUploaded:      StatusNotUploaded,
	StatusKeyRecheckOK:        StatusRecheckOK,
	StatusKeyStoppedResumable: StatusStoppedResumable,
	StatusKeyHistory:          StatusHistory,
}

// StatusKeyFor returns the stable key for a derived status
// string ("" for an unknown status).
func StatusKeyFor(status string) string { return statusKeyByStatus[status] }

// StatusTextFor returns the display text for a derived status
// string, resolved through the copy table; an unknown status
// renders as-is.
func StatusTextFor(status string) string {
	if key, ok := statusKeyByStatus[status]; ok {
		return statusTextByKey[key]
	}
	return status
}

// keyOf resolves a row's stable key, deriving it from the
// legacy status string when the row was built by hand (direct
// layerSummary calls in tests) and carries no key yet. Internal
// matching always goes through keys — never the Chinese string.
func keyOf(fs FolderStatus) string {
	if fs.StatusKey != "" {
		return fs.StatusKey
	}
	return StatusKeyFor(fs.Status)
}

// In-progress sub-phases (§4 row 1: 预检中 / 上传中 / 核对中）.
const (
	PhasePrecheck = "预检中"
	PhaseUpload   = "上传中"
	PhaseVerify   = "核对中"
	// PhaseWaiting (0.8.3, walkthrough fix batch for #18): a
	// folder the phase-2 precheck cleared (empty / resume) while
	// an earlier folder is still uploading. It replaces the
	// misleading long-lived 预检中 on waiting folders: the
	// precheck HAS passed; the folder is queued for its serial
	// turn. Folder-level display only — it is never written to
	// the task-level stop mirror (setFolderPhase), so §6 stop
	// semantics keep keying on the folder actually transferring.
	PhaseWaiting = "等待上传"
	// PhasePreparing (0.8.6, item 1): the task's preparation
	// stage — the remote-comparison values (SHA-1/MD5/size) of
	// the layer's files are being read from the sidecar or
	// computed. Folder-level display, like the phases above;
	// the task-level counterpart is Task.Phase.
	PhasePreparing = "准备中"
)

// BlockedInfo is the §5 interception presentation attached to a
// folder whose derived status is 需先清理远端.
type BlockedInfo struct {
	Mismatches []Mismatch `json:"mismatches"`
	Source     string     `json:"source"` // 本站上传 | 非本站上传
	SourceUser string     `json:"source_user,omitempty"`
	// SourceUserName / SourceUserIP (§13.9 item 4): the source
	// uploader's display name + IP frozen on the source task, so
	// the interception card renders the standard who-format
	// instead of the bare login (backend walkthrough risk 4).
	SourceUserName string    `json:"source_user_name,omitempty"`
	SourceUserIP   string    `json:"source_user_ip,omitempty"`
	SourceAt       time.Time `json:"source_at,omitempty"`
	Note           string    `json:"note"`
}

// blockedNote is the §5 fixed guidance text, verbatim.
const blockedNote = "请联系 JFrog 版本管理员在 JFrog 上删除以上路径后，点击『重新检查』"

// FailInfo is the failure presentation attached to a folder
// whose derived status is 失败（可重试） (0.8.1,
// §1.3): one plain-language reason plus the expandable technical
// detail (filtered CLI output tail) and when it happened. Sourced
// from the folder's newest failed / undetermined / interrupted
// sub-result.
type FailInfo struct {
	Reason string    `json:"reason"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at,omitempty"`
}

// FolderStatus is one version folder's derived JFrog status (§4).
type FolderStatus struct {
	Name string `json:"name"`
	// Status is the internal derivation result (one of the
	// Status* strings). It is NOT shipped: through 0.8.3 it was
	// the legacy `status` wire field, dropped in 0.8.4
	// once the front end had fully switched
	// to keys — the wire contract is StatusKey + StatusText.
	Status    string `json:"-"`
	StatusKey string `json:"status_key,omitempty"`
	// StatusText (0.8.3): the display text for
	// Status, generated from the copy table (statusTextByKey).
	// Identical to Status for every status except has-extras,
	// whose display reads 「有清单外文件」 while the internal
	// status string stays 「有多余文件」.
	StatusText   string `json:"status_text,omitempty"`
	TargetPrefix string `json:"target_prefix"`
	Digest       string `json:"digest,omitempty"`
	ActivePhase  string `json:"active_phase,omitempty"`
	LastResult   string `json:"last_result,omitempty"` // §4 row 2: previous outcome, worded as history
	LastUser     string `json:"last_user,omitempty"`
	// LastUserName / LastUserIP (0.8.2 backend gaps batch): the
	// last operator's display name and source IP, frozen on the
	// task at start (§13.4). Serving follows decision 2-3/H4
	// the display name may go to any reader,
	// but the login name (last_user) and the IP are authenticated-
	// only — the web layer strips them from anonymous responses
	// (see stripFolderStatusIdentity in internal/web).
	LastUserName  string       `json:"last_user_name,omitempty"`
	LastUserIP    string       `json:"last_user_ip,omitempty"`
	LastAt        time.Time    `json:"last_at,omitempty"`
	LastCheckedAt time.Time    `json:"last_checked_at,omitempty"` // 最近核对时间
	Blocked       *BlockedInfo `json:"blocked,omitempty"`
	Failed        *FailInfo    `json:"failed,omitempty"`
	// History (0.8.2+ §0.5 close-out):
	// the folder is not on disk and survives only through task
	// history — see the unified rule in FolderStatuses. The UI
	// renders such folders in the collapsed 「历史记录（已删除的
	// 文件夹）」 section, read-only, with no retry / recheck /
	// upload buttons; the server-side entry points (upload /
	// recheck / retry) refuse them because they are not in the
	// manifest. A History folder's Status is fixed to
	// StatusHistory (key StatusKeyHistory); its derived §4
	// outcome is carried by LastResult instead.
	History bool `json:"history,omitempty"`
	// LocalMissing (0.8.2, §0.5 close-out H2-1): the folder
	// IS in the current seal manifest but its directory is gone
	// from disk. NOT a history folder — the card renders
	// normally with a local-missing note and selection disabled;
	// the layer-level fingerprint disagreement behind it is
	// carried by layer-status's manifest_stale flag.
	LocalMissing bool `json:"local_missing,omitempty"`
	// NotInManifest (0.8.2, §0.5 H2-2): the folder is on
	// disk but absent from the current seal manifest of a
	// sealed/abnormal layer — it will NOT be uploaded. The UI
	// renders it as a standalone card 「不在封版清单中，不会上
	// 传」; the layer summary excludes it from the roll-up
	// counts (it is not a plan member). The fingerprint check
	// in seal.LayerStatus covers the on-disk folder list, so
	// such a folder also flips layer-status's manifest_stale.
	NotInManifest bool `json:"not_in_manifest,omitempty"`
}

// outcomeText renders a folder sub-result outcome as history text
// for §4 row 2 ("上次结果"), kept distinct from current status.
func outcomeText(o string) string {
	switch o {
	case OutcomeUploaded:
		return "上次结果：已上传"
	case OutcomeBlocked:
		return "上次结果：需先清理远端"
	case OutcomeHasExtras:
		// Display wording comes from the copy table (0.8.3):
		// 「上次结果：有清单外文件」.
		return "上次结果：" + StatusTextFor(StatusHasExtras)
	case OutcomeFailed:
		return "上次结果：失败"
	case OutcomeUndetermined:
		return "上次结果：失败（无法判定）"
	case OutcomeInterrupted:
		return "上次结果：已中断"
	case OutcomeStopped:
		return "上次结果：已停止（可续传）"
	}
	return ""
}

// ---------- recheck records (R1 precheck observations) ----------

// recheckRecord is the persisted outcome of one §4「重新检查」: a
// read-only precheck against the remote target. A Passed record IS
// the "预检观察" of R1 — (digest, target, time) — that invalidates
// an older interception for the same digest+target. A failed record
// carries the refreshed interception detail. Records never count as
// upload success: deriving 已上传 still requires a task sub-result
// whose own zero-transfer + full-snapshot comparison passed (§5).
type recheckRecord struct {
	LayerRel   string     `json:"layer_rel"`
	Folder     string     `json:"folder"`
	Target     string     `json:"target"`
	Digest     string     `json:"digest"`
	Passed     bool       `json:"passed"`
	At         time.Time  `json:"at"`
	ByUser     string     `json:"by_user"`
	Mismatches []Mismatch `json:"mismatches,omitempty"`
	Source     string     `json:"source,omitempty"`
	SourceUser string     `json:"source_user,omitempty"`
	// §13.9 item 4: frozen display name + IP of the source
	// uploader, mirroring FolderResult (backend walkthrough
	// risk 4). Absent on records written before this field.
	SourceUserName string    `json:"source_user_name,omitempty"`
	SourceUserIP   string    `json:"source_user_ip,omitempty"`
	SourceAt       time.Time `json:"source_at,omitempty"`
}

func recheckKey(layerRel, folder string) string { return layerRel + "\x00" + folder }

// loadRechecks reads the persisted recheck store (absent = empty).
func (m *Manager) loadRechecks() {
	m.rechecks = map[string]*recheckRecord{}
	data, err := os.ReadFile(m.recheckPath)
	if err != nil {
		return
	}
	var all map[string]*recheckRecord
	if json.Unmarshal(data, &all) == nil && all != nil {
		m.rechecks = all
	}
}

// saveRecheckLocked persists the whole recheck map. Callers hold m.mu.
func (m *Manager) saveRecheckLocked() {
	data, err := json.MarshalIndent(m.rechecks, "", "  ")
	if err != nil {
		return
	}
	tmp := m.recheckPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = atomicfile.ReplaceNoSync(tmp, m.recheckPath)
	}
}

// Recheck performs the §4 read-only precheck for one folder of a
// sealed layer: it creates NO task and transfers NOTHING. A query
// failure returns an error and leaves any existing interception
// untouched (R2: a failed recheck must not wash away a block). The
// persisted record is returned.
func (m *Manager) Recheck(user, layerRel, folder string) (*recheckRecord, error) {
	plan, err := m.buildLayerPlan(layerRel, false)
	if err != nil {
		return nil, err
	}
	var fp *FolderPlan
	for i := range plan.Folders {
		if plan.Folders[i].Name == folder {
			fp = &plan.Folders[i]
			break
		}
	}
	if fp == nil {
		return nil, fmt.Errorf("版本文件夹 %q %w", folder, ErrFolderNotInManifest)
	}
	ctx, cancel := m.callCtx(m.SearchTimeout)
	defer cancel()
	cls, err := m.classifyRemote(ctx, layerRel, *fp)
	if err != nil {
		return nil, fmt.Errorf("重新检查无法完成（远端查询失败），原拦截结论保持不变，请稍后重试: %w", err)
	}
	rec := &recheckRecord{
		LayerRel: layerRel, Folder: folder, Target: fp.TargetPrefix,
		Digest: fp.Digest, At: time.Now(), ByUser: user,
	}
	switch cls.State {
	case ClassBlocked:
		rec.Passed = false
		rec.Mismatches = cls.mismatches(folder)
		src, sUser, sName, sIP, sAt, _ := m.sourceFor(fp.TargetPrefix)
		rec.Source, rec.SourceUser, rec.SourceAt = src, sUser, sAt
		rec.SourceUserName, rec.SourceUserIP = sName, sIP
	default:
		// empty / consistent / resume: no inconsistency and no
		// extras — the folder is uploadable (§5: 转为可上传后即可
		// 随任务或单独上传）. The observation invalidates the old
		// interception for this digest+target (R1).
		rec.Passed = true
	}
	m.mu.Lock()
	if m.rechecks == nil {
		m.rechecks = map[string]*recheckRecord{}
	}
	m.rechecks[recheckKey(layerRel, folder)] = rec
	m.saveRecheckLocked()
	m.mu.Unlock()
	if m.audit != nil {
		res := "通过（可上传）"
		if !rec.Passed {
			res = "未通过（仍需先清理远端）"
		}
		m.audit(user, "", "JFrog 重新检查", layerRel+"/"+folder,
			fmt.Sprintf("目标 %s 结果：%s", fp.TargetPrefix, res))
	}
	return rec, nil
}

// ---------- derivation (§4 priority table) ----------

// folderHistory is the per-folder evidence the derivation reads.
type folderHistory struct {
	active      *FolderResult // non-terminal sub-result of a live task
	latestTD    *FolderResult // newest terminal sub-result at (target, digest)
	successHere *FolderResult // newest uploaded sub-result at target (any digest)
	successAny  *FolderResult // newest uploaded sub-result at any target
	failedAny   bool          // any failed / interrupted / undetermined sub-result
	lastFailed  *FolderResult // newest failed / interrupted / undetermined sub-result
	last        *FolderResult // newest terminal sub-result overall
	lastTask    *Task         // task owning `last`
	checkedAt   time.Time     // newest verification time (sub-result or recheck)
}

// FolderStatuses derives every version folder's §4 status for a
// type layer, plus the §4 layer summary. The folder universe is:
// the current seal record's folders (when sealed/abnormal), every
// folder named by this layer's task history, and the folders
// currently on disk — so cards survive unsealing and re-shaping.
func (m *Manager) FolderStatuses(layerRel string) ([]FolderStatus, string) {
	info := m.seals.LayerStatus(layerRel)
	sealed := info.Record != nil && (info.State == seal.StateSealed || info.State == seal.StateAbnormal)
	digests := map[string]string{}
	if sealed {
		for _, fd := range info.Record.Folders {
			digests[fd.Name] = fd.Digest
		}
	}
	base, baseErr := m.basePrefixForLayer(layerRel)

	m.mu.Lock()
	tasks := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		if t.ScopeRel() == layerRel {
			cp := *t
			tasks = append(tasks, &cp)
		}
	}
	rechecks := m.rechecks
	m.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })

	names := map[string]bool{}
	for n := range digests {
		names[n] = true
	}
	taskNames := map[string]bool{}
	for _, t := range tasks {
		for _, fr := range t.Folders {
			names[fr.Name] = true
			taskNames[fr.Name] = true
		}
	}
	diskSet := map[string]bool{}
	for _, n := range m.diskFolderNames(layerRel) {
		names[n] = true
		diskSet[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	out := make([]FolderStatus, 0, len(sorted))
	for _, name := range sorted {
		target := ""
		if baseErr == nil {
			target = base + name + "/"
		}
		h := collectHistory(tasks, name, target, digests[name])
		if rc := rechecks[recheckKey(layerRel, name)]; rc != nil && rc.At.After(h.checkedAt) {
			h.checkedAt = rc.At
		}
		fs := deriveOne(name, target, digests[name], info.State, h,
			rechecks[recheckKey(layerRel, name)])
		_, inManifest := digests[name]
		onDisk := diskSet[name]
		// H2-1 (§0.5 close-out): in the manifest but gone
		// from disk — a local-missing card, never history.
		fs.LocalMissing = inManifest && !onDisk
		// H2-2: on disk but not in the manifest of a sealed /
		// abnormal layer — listed, flagged, never uploaded.
		fs.NotInManifest = sealed && onDisk && !inManifest
		// Unified history rule (as widened by the
		// §0.5 close-out): a folder is history when it is
		// not on disk, survives only through task history, the
		// layer is not mid-sealing, and either the layer is
		// unsealed or the folder is absent from the current
		// manifest. Sealed AND abnormal layers judge by the
		// manifest; an unsealed layer has no manifest to be
		// absent from, so its deleted folders count too.
		fs.History = !onDisk && taskNames[name] &&
			info.State != seal.StateSealing &&
			(info.State == seal.StateUnsealed || !inManifest)
		if fs.History {
			// H1-7: the status is fixed; the §4 derivation
			// result moves to LastResult (deriveOne only fills
			// LastResult for unsealed layers, so derive it from
			// the newest terminal sub-result when missing).
			if fs.LastResult == "" && h.last != nil {
				fs.LastResult = outcomeText(h.last.Outcome)
			}
			fs.Status = StatusHistory
			fs.StatusKey = StatusKeyHistory
		}
		// 0.8.3: every row ships its stable
		// key + copy-table display text, whatever path derived
		// it. (0.8.4: the legacy status string itself is no
		// longer shipped — see the FolderStatus fields.)
		fs.StatusKey = StatusKeyFor(fs.Status)
		fs.StatusText = StatusTextFor(fs.Status)
		out = append(out, fs)
	}
	return out, layerSummary(out, info.State)
}

// collectHistory folds the layer's tasks (newest first) into one
// folder's evidence set.
func collectHistory(tasks []*Task, folder, target, digest string) folderHistory {
	var h folderHistory
	for _, t := range tasks {
		for i := range t.Folders {
			fr := &t.Folders[i]
			if fr.Name != folder {
				continue
			}
			if !terminal(t.State) && fr.Outcome == "" {
				if h.active == nil {
					h.active = fr
				}
				continue
			}
			if fr.Outcome == "" {
				continue
			}
			if h.last == nil {
				h.last, h.lastTask = fr, t
			}
			if fr.CheckedAt.After(h.checkedAt) {
				h.checkedAt = fr.CheckedAt
			}
			if fr.TargetPrefix == target && fr.Digest == digest && h.latestTD == nil {
				h.latestTD = fr
			}
			if fr.Outcome == OutcomeUploaded {
				if fr.TargetPrefix == target && h.successHere == nil {
					h.successHere = fr
				}
				if h.successAny == nil {
					h.successAny = fr
				}
			}
			switch fr.Outcome {
			case OutcomeFailed, OutcomeInterrupted, OutcomeUndetermined:
				h.failedAny = true
				if h.lastFailed == nil {
					h.lastFailed = fr
				}
			}
		}
	}
	return h
}

// deriveOne applies the §4 priority table to one folder.
func deriveOne(name, target, digest, layerState string, h folderHistory, rc *recheckRecord) FolderStatus {
	fs := FolderStatus{Name: name, TargetPrefix: target, Digest: digest, LastCheckedAt: h.checkedAt}
	if h.last != nil {
		fs.LastUser = h.lastTask.User
		fs.LastUserName = h.lastTask.InitiatorDisplay()
		fs.LastUserIP = h.lastTask.IP
		fs.LastAt = h.last.FinishedAt
	}
	// Row 1: a live task's unfinished sub-result.
	if h.active != nil {
		fs.Status = StatusInProgress
		fs.ActivePhase = h.active.Phase
		if fs.ActivePhase == "" {
			fs.ActivePhase = PhasePrecheck
		}
		return fs
	}
	// Row 2: layer not sealed (unsealed / sealing / abnormal) —
	// not uploadable; show the last outcome AS HISTORY.
	if layerState != seal.StateSealed {
		fs.Status = StatusNotUploadable
		if h.last != nil {
			fs.LastResult = outcomeText(h.last.Outcome)
		}
		return fs
	}
	// Row 3: newest sub-result at current target + current digest.
	if r := h.latestTD; r != nil {
		switch r.Outcome {
		case OutcomeUploaded:
			// Symmetric to R1 (found in the M5 condition check):
			// a FAILED recheck newer than the sub-result, for
			// the same target+digest, proves the remote has
			// diverged since the upload — the folder is blocked
			// again, carrying the recheck's own mismatch list.
			// Without this the card kept reporting 已上传 while
			// the newest verification said otherwise.
			if rc != nil && !rc.Passed && rc.Target == target && rc.Digest == digest && rc.At.After(r.FinishedAt) {
				fs.Status = StatusBlocked
				fs.Blocked = blockedInfoFromRecheck(rc)
				return fs
			}
			fs.Status = StatusUploaded
		case OutcomeBlocked:
			// R1: a later passing recheck observation for the same
			// digest+target invalidates the interception.
			if rc != nil && rc.Passed && rc.Target == target && rc.Digest == digest && rc.At.After(r.FinishedAt) {
				fs.Status = StatusRecheckOK
				return fs
			}
			fs.Status = StatusBlocked
			fs.Blocked = blockedInfoFor(r, rc, target, digest)
		case OutcomeHasExtras:
			fs.Status = StatusHasExtras
		case OutcomeStopped:
			// §6 stop decision (row-3 level, like its siblings): a
			// stopped folder is resumable work, not a failure.
			fs.Status = StatusStoppedResumable
		default: // failed / interrupted / undetermined
			fs.Status = StatusFailedRetry
			fs.Failed = failInfoFor(r)
		}
		return fs
	}
	// Row 3b: nothing was sent for this target and content yet, but the
	// recheck found other files there: blocked, with its list.
	if rc != nil && !rc.Passed && rc.Target == target && rc.Digest == digest {
		fs.Status = StatusBlocked
		fs.Blocked = blockedInfoFromRecheck(rc)
		return fs
	}
	// Row 4: success at the current target under an older digest.
	if h.successHere != nil {
		fs.Status = StatusStale
		return fs
	}
	// Row 5: success only at other targets.
	if h.successAny != nil {
		fs.Status = StatusUploadedOld
		return fs
	}
	// Row 6: failure history but never a success — never mask it
	// as 未上传.
	if h.failedAny {
		fs.Status = StatusFailedRetry
		fs.Failed = failInfoFor(h.lastFailed)
		return fs
	}
	// Row 7.
	fs.Status = StatusNotUploaded
	return fs
}

// failInfoFor builds the card's failure presentation from one
// terminal sub-result. Older task records (pre-0.8.1) carry no
// Reason/Detail fields — the reason is then re-derived from the
// message so an upgraded install still explains its old failures.
func failInfoFor(r *FolderResult) *FailInfo {
	if r == nil {
		return nil
	}
	reason := r.Reason
	if reason == "" {
		reason = humanReason(r.Outcome, r.Message)
	}
	detail := r.Detail
	if detail == "" {
		detail = r.Message
	}
	return &FailInfo{Reason: reason, Detail: detail, At: r.FinishedAt}
}

// blockedInfoFromRecheck builds the interception detail purely
// from a failed recheck record (used when the folder's task
// sub-result was a success and only the recheck knows about
// the divergence).
func blockedInfoFromRecheck(rc *recheckRecord) *BlockedInfo {
	bi := &BlockedInfo{
		Mismatches: rc.Mismatches, Source: rc.Source,
		SourceUser: rc.SourceUser, SourceUserName: rc.SourceUserName,
		SourceUserIP: rc.SourceUserIP,
		SourceAt:     rc.SourceAt, Note: blockedNote,
	}
	if bi.Source == "" {
		bi.Source = "非本站上传"
	}
	return bi
}

// blockedInfoFor picks the freshest interception detail: a failed
// recheck record for the same digest+target refreshes the task
// sub-result's list (R1: 未通过时刷新拦截明细）.
func blockedInfoFor(r *FolderResult, rc *recheckRecord, target, digest string) *BlockedInfo {
	bi := &BlockedInfo{
		Mismatches: r.Mismatches, Source: r.Source,
		SourceUser: r.SourceUser, SourceUserName: r.SourceUserName,
		SourceUserIP: r.SourceUserIP,
		SourceAt:     r.SourceAt, Note: blockedNote,
	}
	if bi.Source == "" {
		bi.Source = "非本站上传"
	}
	if rc != nil && !rc.Passed && rc.Target == target && rc.Digest == digest && rc.At.After(r.FinishedAt) {
		bi.Mismatches = rc.Mismatches
		if rc.Source != "" {
			bi.Source, bi.SourceUser, bi.SourceAt = rc.Source, rc.SourceUser, rc.SourceAt
			bi.SourceUserName, bi.SourceUserIP = rc.SourceUserName, rc.SourceUserIP
		}
	}
	return bi
}

// layerSummary implements the §4 type-layer roll-up, including the
// 「需处理」 state: any folder stale / blocked / failed / extras —
// or an abnormal layer — forces 需处理 over 部分上传. History
// folders never count (§0.5 close-out H1-1/H1-8): every
// consumer of the layer roll-up — the release page's
// layer_summary, the space page's per-layer jfrog_summary and
// the top-bar data behind them — funnels through FolderStatuses
// into this one function, so excluding here covers them all.
func layerSummary(statuses []FolderStatus, layerState string) string {
	needsWork := layerState == seal.StateAbnormal
	anyInProgress, anyUploaded, anyOther := false, false, false
	counted := 0
	for _, fs := range statuses {
		if fs.History || fs.NotInManifest {
			continue
		}
		counted++
		switch keyOf(fs) {
		case StatusKeyStale, StatusKeyBlocked, StatusKeyFailedRetry, StatusKeyHasExtras, StatusKeyStoppedResumable:
			needsWork = true
		case StatusKeyInProgress:
			anyInProgress = true
		case StatusKeyUploaded:
			anyUploaded = true
		default:
			anyOther = true
		}
	}
	allUploaded := counted > 0 && !needsWork && !anyInProgress && !anyOther
	switch {
	case needsWork:
		return "需处理"
	case counted == 0:
		// 0.8.2 (③ close-out item A): a layer whose folders
		// are ALL history (or all not-in-manifest extras) has no
		// live version folders — it must never read 「全部已上
		// 传」 (which would wrongly complete release step ④).
		return "没有版本文件夹"
	case anyInProgress:
		return "进行中"
	case allUploaded:
		return "全部已上传"
	case anyUploaded:
		return "部分上传"
	default:
		return "未上传"
	}
}

// LayerSummaryKey maps a layer summary sentence to its
// machine-readable key (0.8.2, S5-6 companion): the release
// page's step ④ judges completion by this key, never by
// comparing the Chinese sentence. Contract §0.5/§1.
func LayerSummaryKey(summary string) string {
	switch summary {
	case "全部已上传":
		return "all_uploaded"
	case "部分上传":
		return "partial"
	case "进行中":
		return "in_progress"
	case "需处理":
		return "needs_work"
	case "没有版本文件夹":
		return "no_folders"
	default:
		return "not_uploaded"
	}
}

// UploadCompletion answers N-03(b): when a
// layer is 全部已上传， who completed release step ④. The
// completer is the initiator of the task whose upload made the
// LAST outstanding folder uploaded — i.e. each counted folder
// contributes its deciding sub-result (the newest one at the
// current target + manifest digest, the same evidence deriveOne
// row 3 judges 已上传 by), and the completer is the initiator
// of the sub-result that finished last. When several tasks
// contributed folders, InitiatorCount > 1 and the name list
// carries every contributing initiator (completer first, then
// by finish time, newest first). The second return value is
// false unless the layer summary is all_uploaded AND every
// counted folder's deciding sub-result is an upload — callers
// then fall back to the latest task's initiator.
type UploadCompletion struct {
	CompleterName   string   `json:"completer_name"`
	CompleterLogin  string   `json:"completer_login,omitempty"`
	InitiatorCount  int      `json:"initiator_count"`
	InitiatorNames  []string `json:"initiator_names"`
	InitiatorLogins []string `json:"initiator_logins,omitempty"`
}

func (m *Manager) UploadCompletion(layerRel string) (UploadCompletion, bool) {
	statuses, summary := m.FolderStatuses(layerRel)
	if LayerSummaryKey(summary) != "all_uploaded" {
		return UploadCompletion{}, false
	}
	info := m.seals.LayerStatus(layerRel)
	digests := map[string]string{}
	if info.Record != nil {
		for _, fd := range info.Record.Folders {
			digests[fd.Name] = fd.Digest
		}
	}
	base, err := m.basePrefixForLayer(layerRel)
	if err != nil {
		return UploadCompletion{}, false
	}
	m.mu.Lock()
	tasks := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		if t.ScopeRel() == layerRel {
			cp := *t
			tasks = append(tasks, &cp)
		}
	}
	m.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })

	type hit struct {
		task *Task
		fr   *FolderResult
	}
	var hits []hit
	for _, fs := range statuses {
		if fs.History || fs.NotInManifest || keyOf(fs) != StatusKeyUploaded {
			continue
		}
		target := base + fs.Name + "/"
		found := false
		for _, t := range tasks {
			for i := range t.Folders {
				fr := &t.Folders[i]
				if fr.Name != fs.Name || fr.TargetPrefix != target || fr.Digest != digests[fs.Name] {
					continue
				}
				// The newest sub-result at the current target +
				// digest decides (collectHistory's latestTD); the
				// folder's derived status already proved it is an
				// upload, but re-check so a stale read can never
				// name a completer for a non-upload.
				if fr.Outcome == OutcomeUploaded {
					hits = append(hits, hit{task: t, fr: fr})
					found = true
				}
				break
			}
			if found {
				break
			}
		}
		if !found {
			return UploadCompletion{}, false
		}
	}
	if len(hits) == 0 {
		return UploadCompletion{}, false
	}
	// Completer: the sub-result that finished last (task
	// creation time breaks ties).
	best := hits[0]
	for _, h := range hits[1:] {
		if h.fr.FinishedAt.After(best.fr.FinishedAt) ||
			(h.fr.FinishedAt.Equal(best.fr.FinishedAt) && h.task.CreatedAt.After(best.task.CreatedAt)) {
			best = h
		}
	}
	// Distinct initiators: completer first, then the rest by
	// finish time, newest first.
	ordered := append([]hit{best}, hits...)
	sort.SliceStable(ordered[1:], func(i, j int) bool {
		return ordered[1:][i].fr.FinishedAt.After(ordered[1:][j].fr.FinishedAt)
	})
	seen := map[string]bool{}
	comp := UploadCompletion{
		CompleterName:  best.task.InitiatorDisplay(),
		CompleterLogin: best.task.User,
	}
	for _, h := range ordered {
		key := h.task.User
		if key == "" {
			key = "name:" + h.task.InitiatorDisplay()
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		comp.InitiatorNames = append(comp.InitiatorNames, h.task.InitiatorDisplay())
		comp.InitiatorLogins = append(comp.InitiatorLogins, h.task.User)
	}
	comp.InitiatorCount = len(comp.InitiatorNames)
	return comp, true
}

// diskFolderNames lists the version folders currently on disk under
// a layer (level-4 directories, hidden entries skipped), for the
// derivation's folder universe.
func (m *Manager) diskFolderNames(layerRel string) []string {
	abs, err := m.layerAbs(layerRel)
	if err != nil {
		return nil
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
			out = append(out, de.Name())
		}
	}
	return out
}

// basePrefixForLayer expands the layer's effective template.
func (m *Manager) basePrefixForLayer(layerRel string) (string, error) {
	segs := strings.Split(layerRel, "/")
	if len(segs) != 3 {
		return "", fmt.Errorf("目标必须是第 3 级类型层目录（业务线/批次/类型）")
	}
	targets, err := m.targets.Get()
	if err != nil {
		return "", err
	}
	return Expand(targets.EffectiveTemplate(segs[2]), segs[1], segs[2])
}

// layerAbs resolves a layer's slash path to its absolute path.
func (m *Manager) layerAbs(rel string) (string, error) {
	segs, err := store.SplitRel(rel)
	if err != nil {
		return "", err
	}
	return m.st.Resolve(segs)
}
