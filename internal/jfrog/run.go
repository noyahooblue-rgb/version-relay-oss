package jfrog

// Layer task start + execution pipeline (plan-0.8.0 §3/§5/§6).
//
// Start: sealed check → plan recompute + digest anti-drift →
// selection → ONE critical section taking the layer lock, every
// folder target lock and the shared-oplock registration (§6 lock
// premise: no CLI call, no IO while holding locks — the audit line
// and the goroutine launch happen after release).
//
// Execution: §3 pre-verify of ALL selected folders before any
// PUT → §5 execution precheck of ALL folders before any transfer
// (#18 预检先行： every folder's decisive verdict lands up front)
// → per folder, serially: upload missing files only → post-
// upload FULL snapshot verification (§5/B4). Folders are
// independent: one folder's block or failure never stops the
// others.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"version-relay/internal/users"
)

// ErrNotReady marks task-start refusals caused by the solidified
// self-check (CLI missing / not v1 / repo unconfigured).
var ErrNotReady = fmt.Errorf("JFrog 一键上传未就绪")

// ErrPlanExpired marks a Start whose plan_digest no longer matches
// the current template/manifest/grouping: the web layer answers 409.
var ErrPlanExpired = fmt.Errorf("计划已过期，请重新打开确认面板核对")

// ErrPlanRequired marks a Start with NO plan_digest (0.8.2, H3 改严): web-initiated uploads must
// carry the digest of a plan they actually saw, so a start can
// never silently re-plan against a changed template/manifest.
// The web layer answers 400 with code plan_required.
var ErrPlanRequired = fmt.Errorf("缺少 plan_digest：发起上传前须先获取计划（确认面板或轻量 plan）")

// ErrFolderNotInManifest marks a start/recheck naming a folder
// the current seal manifest does not contain (§0.5 server-side
// backstop: history folders and post-seal additions alike).
var ErrFolderNotInManifest = fmt.Errorf("不在当前封版清单中")

// ErrTargetLocked marks a Start whose selected folder target prefix
// is held by another layer's non-terminal task (§6 target lock).
var ErrTargetLocked = fmt.Errorf("目标路径已被其他上传任务占用")

// LayerStartOptions carries the Start inputs: the folder selection
// (nil = all valid folders) and the plan digest from the panel.
type LayerStartOptions struct {
	Folders    *[]string
	PlanDigest string
}

// StartLayer creates and launches a task for a sealed type layer.
// When a non-terminal task already exists for the layer it is
// returned instead (§6: one task per layer at a time).
func (m *Manager) StartLayer(user, ip, layerRel string, opts LayerStartOptions) (*Task, bool, error) {
	return m.StartLayerBy(users.Operator{Login: user, IP: ip}, layerRel, opts)
}

// StartLayerBy is StartLayer with the initiator's frozen identity
// (§13.4) recorded on the task.
func (m *Manager) StartLayerBy(op users.Operator, layerRel string, opts LayerStartOptions) (*Task, bool, error) {
	user, ip := op.Login, op.IP
	m.mu.Lock()
	if id, ok := m.active[layerRel]; ok {
		m.mu.Unlock()
		cp, _ := m.getCopy(id)
		return cp, true, nil
	}
	ready := m.cliReady
	chkErr := m.selfChk.Error
	m.mu.Unlock()
	if !ready {
		if chkErr == "" {
			chkErr = "自检尚未完成"
		}
		return nil, false, fmt.Errorf("%w: %s", ErrNotReady, chkErr)
	}
	plan, err := m.buildLayerPlan(layerRel, false)
	if err != nil {
		return nil, false, err
	}
	// H3 （改严): a missing digest is refused outright —
	// the pre-0.8.2 lenient path (recompute the current plan and
	// proceed) is deleted, so a caller who never saw a plan can
	// no longer start an upload against a drifted target.
	if opts.PlanDigest == "" {
		return nil, false, ErrPlanRequired
	}
	if opts.PlanDigest != plan.PlanDigest {
		return nil, false, fmt.Errorf("%w（模板、封版内容或分组已变化）", ErrPlanExpired)
	}
	selected, err := selectFolders(plan, opts.Folders)
	if err != nil {
		return nil, false, err
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, false, err
	}
	t := &Task{
		ID:             hex.EncodeToString(idBytes),
		StructVersion:  TaskStructVersion,
		LayerRel:       layerRel,
		Target:         plan.BasePrefix,
		TargetTemplate: plan.Template,
		User:           user,
		IP:             ip,
		UserID:         op.UserID,
		UserName:       op.Name,
		State:          StateRunning,
		CreatedAt:      time.Now(),
		StartedAt:      time.Now(),
	}
	abs, err := m.layerAbs(layerRel)
	if err != nil {
		return nil, false, err
	}
	// Remote-comparison values for every file:
	// from the seal sidecar, or backfilled for legacy layers.
	// 0.8.6 (item 1): NOT computed here any more — a backfill can
	// take minutes and ran invisibly inside this request. The task
	// is created first (SHA1/MD5 empty), starts in its visible
	// preparation phase (runPrepPhase at the top of runTask fills
	// them in), and a backfill that finds content drift now fails
	// the task there with the seal-abnormality text instead of
	// refusing the start.
	now := time.Now()
	t.Phase = TaskPhasePreparing
	t.Prep = &PrepState{Active: true, StartedAt: now}
	sizes := layerFileSizes(abs, m.seals.ManifestName())
	for _, fp := range selected {
		fr := FolderResult{
			Name: fp.Name, TargetPrefix: fp.TargetPrefix, Digest: fp.Digest,
			FileCount: fp.FileCount, TotalBytes: fp.TotalBytes,
		}
		fr.enterPhase(PhasePreparing, now)
		t.Folders = append(t.Folders, fr)
		for _, p := range fp.group.Files {
			t.Files = append(t.Files, FileEntry{
				Rel: p.Rel, Sub: fp.Name, Size: sizes[p.Rel],
				SHA256: p.Hash, State: FilePending,
			})
			t.TotalBytes += sizes[p.Rel]
		}
	}
	// Lock acquisition in ONE critical section (§6): layer active
	// slot, every folder's target lock, and the shared-oplock task
	// registration (which also refuses when a seal/unseal/delete op
	// covers the layer — the §3 same-critical-section rule).
	m.mu.Lock()
	if id, ok := m.active[layerRel]; ok { // re-check under the lock
		m.mu.Unlock()
		cp, _ := m.getCopy(id)
		return cp, true, nil
	}
	for _, fr := range t.Folders {
		norm := NormalizeTargetPrefix(fr.TargetPrefix)
		for held, holderID := range m.targetLocks {
			if holderID == t.ID || !prefixesConflict(norm, held) {
				continue
			}
			holder := m.tasks[holderID]
			m.mu.Unlock()
			if holder != nil {
				return nil, false, fmt.Errorf("%w：版本文件夹 %q 的目标 %s 已被类型层 %s 的任务占用（任务 %s，发起人 %s，开始于 %s）",
					ErrTargetLocked, fr.Name, fr.TargetPrefix, holder.LayerRel,
					holder.ID, holder.InitiatorDisplay(), holder.CreatedAt.Format("2006-01-02 15:04"))
			}
			return nil, false, fmt.Errorf("%w：版本文件夹 %q 的目标 %s 已被其他任务占用", ErrTargetLocked, fr.Name, fr.TargetPrefix)
		}
	}
	// Same critical section (§3/§6): a version-level operation
	// (delete/unseal/re-seal via BeginVersionOp) anywhere inside
	// this layer — or covering it — refuses the task start, just
	// as a running task refuses those operations.
	for opRel := range m.versionOps {
		if opRel == layerRel || strings.HasPrefix(opRel, layerRel+"/") || strings.HasPrefix(layerRel, opRel+"/") {
			m.mu.Unlock()
			return nil, false, fmt.Errorf("该类型层范围内正在执行删除/解封/重新封版操作，操作结束前不能发起上传任务")
		}
	}
	if m.ops != nil {
		if err := m.ops.CheckTaskStart(t.ID, layerRel); err != nil {
			m.mu.Unlock()
			return nil, false, err
		}
	}
	m.tasks[t.ID] = t
	m.active[layerRel] = t.ID
	for _, fr := range t.Folders {
		m.targetLocks[NormalizeTargetPrefix(fr.TargetPrefix)] = t.ID
	}
	m.logLocked(t, fmt.Sprintf("任务创建：%s → JFrog %s（版本文件夹 %d 个，发起人 %s）",
		layerRel, t.Target, len(t.Folders), user))
	_ = m.saveLocked(t)
	m.mu.Unlock()
	if m.audit != nil {
		m.audit(user, ip, "JFrog 发起", layerRel, fmt.Sprintf("任务 %s 目标 %s 版本文件夹 [%s] 开始于 %s",
			t.ID, t.Target, strings.Join(sortedFolderNames(t.Folders), ", "),
			t.CreatedAt.Format("2006-01-02 15:04:05")))
	}
	m.registerTaskRuntime(t.ID)
	m.launch(func() { m.runTask(t.ID) })
	cp, _ := m.getCopy(t.ID)
	return cp, false, nil
}

// selectFolders resolves the requested selection against a plan:
// nil = all valid folders; otherwise every name must exist in the
// current seal grouping and be target-valid.
func selectFolders(plan *LayerPlanResult, want *[]string) ([]FolderPlan, error) {
	byName := map[string]FolderPlan{}
	for _, fp := range plan.Folders {
		byName[fp.Name] = fp
	}
	var names []string
	if want == nil {
		for _, fp := range plan.Folders {
			if fp.Valid {
				names = append(names, fp.Name)
			}
		}
		if len(names) == 0 {
			if len(plan.EmptyFolders) > 0 && len(plan.Folders) == 0 {
				return nil, fmt.Errorf("没有可上传的版本文件夹：类型层下的版本文件夹（%s）全部为空，空文件夹不上传",
					strings.Join(plan.EmptyFolders, "、"))
			}
			return nil, fmt.Errorf("没有可上传的版本文件夹：当前封版清单中没有目标路径合法的版本文件夹")
		}
	} else {
		seen := map[string]bool{}
		for _, n := range *want {
			if seen[n] {
				continue
			}
			seen[n] = true
			fp, ok := byName[n]
			if !ok {
				return nil, fmt.Errorf("版本文件夹 %q %w，拒绝发起上传", n, ErrFolderNotInManifest)
			}
			if !fp.Valid {
				return nil, fmt.Errorf("版本文件夹 %q 不能上传：%s", n, fp.InvalidReason)
			}
			names = append(names, n)
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("至少选择一个版本文件夹")
		}
	}
	sort.Strings(names)
	out := make([]FolderPlan, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out, nil
}

// pfResult is processFolder's verdict for runTask.
type pfResult int

const (
	pfDone     pfResult = iota // folder finished (outcome recorded, or none needed)
	pfShutdown                 // manager shutting down: task stays non-terminal
	pfStopped                  // stop requested (§6): runTask finalizes via finishStopped
)

// runTask is the execution pipeline (§3/§5).
//
// State flow (0.8.3, — 预检先行）:
//  1. Local re-verify (§3): ALL selected folders are re-hashed
//     against the layer manifest before anything else; a
//     disagreement refuses the whole task.
//  2. Execution precheck of ALL folders (§5 ②): one rt search
//     per folder, no transfers. Every folder's decisive verdict
//     lands HERE — blocked （需先清理远端）, consistent (zero-
//     transfer 已上传） and undetermined (query failed) outcomes
//     are recorded for all folders before the first PUT of the
//     first folder, so B/C's interceptions no longer wait for
//     A's upload to finish before they become visible.
//  3. Upload phase: folders still pending (empty / resume) are
//     processed in selection order, one at a time or side by side
//     within the same number of connections (parallel.go). Each one is
//     RE-CHECKED against a fresh snapshot immediately before
//     its transfer （传前复核， 0.8.3 fix batch): the
//     phase-2 classification only ever proved the remote state
//     at precheck time, and reusing it blindly would silently
//     overwrite a same-named file a third party placed in the
//     meantime whenever this site's account holds overwrite
//     permission (the account premise is operations-side and
//     NOT probed by the self-check). A folder whose fresh
//     verdict is blocked / consistent / undetermined is
//     finalized on THAT verdict and never uploads; an
//     empty/resume verdict uploads the FRESH classification's
//     missing files only, then the post-upload full-snapshot
//     verification runs (§5/B4, another fresh snapshot).
//
// Stop/shutdown semantics are unchanged: both are honored at
// every phase boundary in both phases; a stop during phase 2
// finalizes the whole task via finishStopped exactly as before.
func (m *Manager) runTask(id string) {
	t, _ := m.getCopy(id)
	layerRel := t.LayerRel

	// Phase 0 (0.8.6, item 1): the visible preparation stage — the
	// layer's remote-comparison values are read from the sidecar or
	// computed, with progress on the task record. It returns false
	// when the task ended (stopped / failed) or the service is
	// shutting down; everything is recorded there.
	if !m.runPrepPhase(id, layerRel) {
		return
	}

	// §3 execution pre-verify: re-hash ALL selected folders against
	// the layer manifest BEFORE any PUT (never interleaved with
	// transfers). A disagreement flips the layer to 封版异常 inside
	// the seal store and refuses the whole task.
	names := make([]string, 0, len(t.Folders))
	for _, fr := range t.Folders {
		names = append(names, fr.Name)
	}
	if err := m.seals.VerifyFoldersRecheck(layerRel, names); err != nil {
		if m.aborted() {
			return
		}
		if m.stopRequested(id) {
			m.finishStopped(id)
			return
		}
		m.finishTaskWith(id, "执行前重验不通过，已拒绝启动上传："+err.Error())
		return
	}
	if m.stopRequested(id) {
		m.finishStopped(id)
		return
	}
	abs, err := m.layerAbs(layerRel)
	if err != nil {
		m.finishTaskWith(id, "定位类型层目录失败："+err.Error())
		return
	}
	// Phase 2 (#18): precheck ALL folders up front. Verdicts that
	// are final (blocked / consistent / undetermined) are recorded
	// immediately; empty/resume classifications are stored for
	// the serial upload phase.
	classes := make([]remoteClass, len(t.Folders))
	pending := make([]bool, len(t.Folders))
	// rc5 §16.1: one merged remote query for every folder's
	// precheck instead of one search sequence per folder.
	prefixes := make([]string, 0, len(t.Folders))
	for _, fr := range t.Folders {
		prefixes = append(prefixes, fr.TargetPrefix)
	}
	for idx := range t.Folders {
		m.setFolderPhase(id, idx, PhasePrecheck)
	}
	pctx, pcancel := m.taskCallCtx(id, m.SearchTimeout)
	pre := m.snapshotPrefixes(pctx, prefixes)
	pcancel()
	for idx := range t.Folders {
		if m.aborted() {
			return // stay non-terminal; restart marks interrupted
		}
		if m.stopRequested(id) {
			m.finishStopped(id)
			return
		}
		snap, ok := pre[t.Folders[idx].TargetPrefix]
		var given *prefixSnapshot
		if ok {
			given = &snap
		}
		cls, handled, res := m.precheckFolder(id, idx, given)
		switch res {
		case pfShutdown:
			return // aborted mid-precheck
		case pfStopped:
			m.finishStopped(id)
			return
		}
		if handled {
			continue
		}
		classes[idx] = cls
		pending[idx] = true
	}
	// Waiting display (#18 fix batch): folders cleared by the
	// phase-2 precheck must not sit at 预检中 while earlier
	// folders upload — their precheck HAS passed. Folder-level
	// phase only (a direct mutate, NOT setFolderPhase): the
	// task-level stop mirror keeps tracking the folder actually
	// transferring, so §6 stop semantics are untouched.
	m.mutate(id, func(t *Task) {
		for idx := range t.Folders {
			if pending[idx] {
				t.Folders[idx].enterPhase(PhaseWaiting, time.Now())
			}
		}
	})
	// Phase 3: uploads for the folders phase 2 cleared, side by side
	// or one after another (parallel.go).
	switch m.uploadFolders(id, abs, classes, pending) {
	case pfShutdown:
		return // aborted; restart marks interrupted
	case pfStopped:
		m.finishStopped(id)
		return
	}
	if m.stopRequested(id) {
		m.finishStopped(id)
		return
	}
	m.finishTask(id)
	// rc6 B3: read-only speed self-diagnosis in the background.
	m.startSpeedDiag(id)
}

// precheckFolder runs the §5 ② execution precheck for ONE folder
// (remote snapshot + triple classification) and records the
// verdict when it is final: blocked / consistent / undetermined
// return handled=true. An empty/resume classification is returned
// unrecorded (handled=false) for the serial upload phase, which
// reuses it instead of re-querying the remote. Stop requests
// (§6) abort the phase at once — the snapshot runs under the
// task context, which StopTask cancels.
//
// given (rc5 §16.1) is this folder's slice of the task's merged
// remote query; nil queries the folder on its own.
func (m *Manager) precheckFolder(id string, idx int, given *prefixSnapshot) (cls remoteClass, handled bool, res pfResult) {
	t, _ := m.getCopy(id)
	fr := t.Folders[idx]
	manifest := folderManifest(t, fr.Name)

	m.setFolderPhase(id, idx, PhasePrecheck)
	var remote map[string]remoteEntry
	var err error
	if given != nil {
		remote, err = given.remote, given.err
	} else {
		ctx, cancel := m.taskCallCtx(id, m.SearchTimeout)
		remote, err = m.snapshotFolder(ctx, fr.TargetPrefix)
		cancel()
	}
	if m.aborted() {
		return cls, false, pfShutdown
	}
	if m.stopRequested(id) {
		return cls, false, pfStopped
	}
	if err != nil {
		// Boundary rule 1: a failed query is NEVER "remote empty".
		m.setFolderOutcome(id, idx, OutcomeUndetermined,
			"执行预检查询失败，无法判定（不按远端为空处理）: "+err.Error(),
			func(r *FolderResult) {
				if tail := searchErrTail(err); tail != "" {
					r.Detail = m.scrubDetail(tail)
				}
			})
		return cls, true, pfDone
	}
	cls = classifyFolder(manifest, remote)
	switch cls.State {
	case ClassBlocked:
		m.setBlocked(id, idx, cls)
		return cls, true, pfDone
	case ClassConsistent:
		// The precheck snapshot IS the full set (paged), and the
		// classification compared every entry: that is the §5
		// full-snapshot verification for the zero-transfer path.
		m.setFolderOutcome(id, idx, OutcomeUploaded,
			"远端已与封版清单完全一致，经全量快照比对确认，无需传输", func(r *FolderResult) {
				r.CheckedAt = time.Now()
				r.Skipped = len(manifest)
				r.DoneBytes = r.TotalBytes
			})
		m.mutate(id, func(t *Task) { t.DoneBytes += t.Folders[idx].TotalBytes - fr.DoneBytes })
		m.markFiles(id, fr.Name, func(f *FileEntry) { f.State = FileSkipped })
		return cls, true, pfDone
	case ClassEmpty, ClassResume:
		// The ONLY states handed to the serial upload phase
		// (0.8.3 fix batch: the switch is explicit — an unknown
		// classification must never fall through to "uploadable"
		// by default).
		return cls, false, pfDone
	default:
		// classifyFolder today returns only the four states
		// above; any future/unknown state is undetermined,
		// never a silent pass to the upload phase.
		m.setFolderOutcome(id, idx, OutcomeUndetermined,
			unknownClassReason("执行预检", cls.State), nil)
		return cls, true, pfDone
	}
}

// unknownClassReason renders the undetermined reason for a
// classification state outside the four known ones. The zero
// value "" — what classifyRemote returns together with an
// error, before any classification happened — gets its own
// human wording: 「未知状态 ""」 told the user nothing and
// matched no legend entry (0.8.3 batch 3, follow-up B of the
// batch-1 walkthrough). A genuinely unknown non-empty
// state keeps the quoted form so the offending value stays
// visible for diagnosis.
func unknownClassReason(stage, state string) string {
	if state == "" {
		return stage + "：远端状态未判定（预检未完成或出错），无法判定（不按可上传处理）"
	}
	return fmt.Sprintf("%s分类出现未知状态 %q，无法判定（不按可上传处理）", stage, state)
}

// folderManifest builds one folder's comparison map (folder-
// relative rel → local triple) from the task's file table.
func folderManifest(t *Task, folder string) map[string]fileCheck {
	manifest := map[string]fileCheck{}
	for _, f := range t.Files {
		if f.Sub == folder {
			manifest[strings.TrimPrefix(f.Rel, folder+"/")] = fileCheck{SHA1: f.SHA1, MD5: f.MD5, Size: f.Size}
		}
	}
	return manifest
}

// processFolder uploads one folder that the phase-2 precheck
// cleared (empty / resume). Before transferring anything it
// RE-CHECKS the folder against a FRESH snapshot （传前复核，
// 0.8.3 fix batch): the stored phase-2 classification
// (parameter cls) is superseded by the fresh verdict — a folder
// that turned blocked / consistent / undetermined since the
// precheck is finalized on the fresh verdict and uploads
// nothing. This closes the reuse window in which a third
// party's same-named different file could otherwise be
// silently overwritten (red line: never overwrite what JFrog
// already holds; the account's permission set is an
// operations-side premise the self-check does not probe, so
// the pipeline must not rely on a 403 to save it). After the
// transfer, the post-upload FULL snapshot verification runs
// (§5/B4). Stop requests (§6) are honored at every phase
// boundary: the upload phase finishes the file in flight
// first; the snapshots run under the task context, which
// StopTask cancels. share is the folder's access to the task's
// connections when folders run side by side, else nil.
func (m *Manager) processFolder(id, layerAbs string, idx int, cls remoteClass, share *connShare) pfResult {
	t, _ := m.getCopy(id)
	fr := t.Folders[idx]
	manifest := folderManifest(t, fr.Name)

	// --- pre-transfer re-check （传前复核） ---
	m.setFolderPhase(id, idx, PhasePrecheck)
	rctx, rcancel := m.taskCallCtx(id, m.SearchTimeout)
	remote, err := m.snapshotFolder(rctx, fr.TargetPrefix)
	rcancel()
	if m.aborted() {
		return pfShutdown
	}
	if m.stopRequested(id) {
		return pfStopped
	}
	if err != nil {
		// Boundary rule 1 again: a failed query is NEVER
		// "remote empty" — the folder does not upload.
		m.setFolderOutcome(id, idx, OutcomeUndetermined,
			"传前复核查询失败，无法判定（不按远端为空处理）: "+err.Error(),
			func(r *FolderResult) {
				if tail := searchErrTail(err); tail != "" {
					r.Detail = m.scrubDetail(tail)
				}
			})
		return pfDone
	}
	if share != nil {
		share.remote, share.seenAt = remote, time.Now()
	}
	cls = classifyFolder(manifest, remote)
	switch cls.State {
	case ClassBlocked:
		m.setBlocked(id, idx, cls)
		return pfDone
	case ClassConsistent:
		// Zero-transfer: the fresh snapshot is the full set
		// and every entry compared equal — the same §5
		// full-snapshot verification as the precheck path.
		m.setFolderOutcome(id, idx, OutcomeUploaded,
			"传前复核：远端已与封版清单完全一致，经全量快照比对确认，无需传输", func(r *FolderResult) {
				r.CheckedAt = time.Now()
				r.Skipped = len(manifest)
				r.DoneBytes = r.TotalBytes
			})
		m.mutate(id, func(t *Task) { t.DoneBytes += t.Folders[idx].TotalBytes - fr.DoneBytes })
		m.markFiles(id, fr.Name, func(f *FileEntry) { f.State = FileSkipped })
		return pfDone
	case ClassEmpty, ClassResume:
		// Proceed with the FRESH classification below.
	default:
		m.setFolderOutcome(id, idx, OutcomeUndetermined,
			unknownClassReason("传前复核", cls.State), nil)
		return pfDone
	}

	// --- upload the missing files only (empty / resume) ---
	// Files the precheck already found identical are skipped, not
	// re-uploaded (§5 resume semantics); record that on the file
	// entries so the folder counts reflect it.
	if len(cls.Missing) < len(manifest) {
		done := map[string]bool{}
		for rel := range manifest {
			done[rel] = true
		}
		for _, rel := range cls.Missing {
			delete(done, rel)
		}
		m.mutate(id, func(t *Task) {
			for i := range t.Files {
				f := &t.Files[i]
				if f.Sub == fr.Name && f.State == FilePending && done[strings.TrimPrefix(f.Rel, fr.Name+"/")] {
					f.State = FileSkipped
					t.Folders[idx].Skipped++
					t.Folders[idx].DoneBytes += f.Size
					t.DoneBytes += f.Size
				}
			}
		})
	}
	m.setFolderPhase(id, idx, PhaseUpload)
	folderAbs := filepath.Join(layerAbs, filepath.FromSlash(fr.Name))
	missing := cls.Missing
	// rc6 B3: the CLI deploys by checksum silently; find out which
	// files JFrog already holds by content so their time is never
	// taken for a transfer rate (read-only AQL; Path B knows itself).
	if m.HTTP == nil {
		m.markKnownContent(id, idx, fr, missing, manifest)
	}
	var settled map[string]remoteEntry
	if m.SpecUpload || m.HTTP != nil {
		bo := m.uploadBatch(id, idx, folderAbs, fr, missing, manifest, share)
		if bo.final {
			return bo.res
		}
		missing, settled = bo.rest, bo.settled
	}
	for _, rel := range missing {
		if m.aborted() {
			return pfShutdown
		}
		// §6: during the transfer phase a stop takes effect
		// BETWEEN files — the file in flight always finishes.
		if m.stopRequested(id) {
			return pfStopped
		}
		_, release := share.acquire(newConnCall([]string{rel}, manifest))
		if m.aborted() || m.stopRequested(id) {
			release(false)
			continue // the checks above end the folder
		}
		send, differ, err := m.lookAgain(id, idx, fr, []string{rel}, manifest, share)
		if len(send) == 0 {
			release(err == nil && len(differ) == 0)
			switch {
			case m.aborted() || m.stopRequested(id):
				continue
			case err != nil:
				m.setFolderOutcome(id, idx, OutcomeUndetermined, "无法判定（不按远端为空处理）："+err.Error(),
					func(r *FolderResult) {
						if tail := searchErrTail(err); tail != "" {
							r.Detail = m.scrubDetail(tail)
						}
					})
				return pfDone
			case len(differ) > 0:
				m.blockDifferent(id, idx, fr, differ, manifest, share.remote)
				return pfDone
			}
			continue // there already
		}
		m.markRepeated(id, fr, send, manifest, share)
		m.setFolderCurrentFile(id, idx, rel)
		sent := m.uploadOne(id, idx, folderAbs, fr, rel, manifest[rel])
		release(sent)
		if !sent {
			if m.aborted() {
				return pfShutdown
			}
			if m.stopRequested(id) {
				return pfStopped
			}
			return pfDone // failure / block already recorded
		}
	}
	if m.stopRequested(id) {
		return pfStopped
	}

	// --- post-upload full-snapshot verification (§5/B4) ---
	m.setFolderPhase(id, idx, PhaseVerify)
	if settled != nil && len(missing) == 0 {
		// rc5 §16.1: the batch's settling snapshot was taken after
		// the last transfer of this folder and is a full paged
		// snapshot: it IS the post-upload verification.
		remote, err = settled, nil
	} else {
		ctx, cancel := m.taskCallCtx(id, m.SearchTimeout)
		remote, err = m.snapshotFolder(ctx, fr.TargetPrefix)
		cancel()
	}
	if m.aborted() {
		return pfShutdown
	}
	if m.stopRequested(id) {
		return pfStopped
	}
	if err != nil {
		// R2: a failed/truncated snapshot must NOT pass as verified.
		m.setFolderOutcome(id, idx, OutcomeUndetermined,
			"上传后核对查询失败，无法判定（不判核对通过）: "+err.Error(),
			func(r *FolderResult) {
				if tail := searchErrTail(err); tail != "" {
					r.Detail = m.scrubDetail(tail)
				}
			})
		return pfDone
	}
	vcls := classifyFolder(manifest, remote)
	checkedAt := time.Now()
	switch {
	case len(vcls.Missing) == 0 && len(vcls.Different) == 0 && len(vcls.Extras) == 0:
		m.setFolderOutcome(id, idx, OutcomeUploaded, "已上传并经全量快照比对通过", func(r *FolderResult) {
			r.CheckedAt = checkedAt
		})
	case len(vcls.Missing) == 0 && len(vcls.Different) == 0:
		m.setFolderOutcome(id, idx, OutcomeHasExtras,
			fmt.Sprintf("本版本文件夹文件已全部上传并核对一致，但目标路径下存在 %d 个清单外文件（已逐项列出）", len(vcls.Extras)),
			func(r *FolderResult) {
				r.CheckedAt = checkedAt
				r.Mismatches = vcls.mismatches(fr.Name)
			})
	default:
		m.setFolderOutcome(id, idx, OutcomeFailed,
			fmt.Sprintf("上传后核对发现差异：远端缺失 %d、不一致 %d、清单外 %d（已逐项列出）",
				len(vcls.Missing), len(vcls.Different), len(vcls.Extras)),
			func(r *FolderResult) {
				r.CheckedAt = checkedAt
				r.Mismatches = vcls.mismatches(fr.Name)
			})
	}
	return pfDone
}

// setBlocked finalizes a folder as intercepted （需先清理远端） with
// the §5 presentation detail.
func (m *Manager) setBlocked(id string, idx int, cls remoteClass) {
	m.setBlockedReason(id, idx, cls,
		fmt.Sprintf("远端与封版清单不一致（不一致 %d 个、清单外 %d 个），已拦截不上传；%s",
			len(cls.Different), len(cls.Extras), blockedNote))
}

// setBlockedReason is setBlocked with a caller-composed conclusion
// sentence (the mismatch rows still come from cls). The PUT-403
// interception in uploadOne uses it: that verdict is not a generic
// precheck mismatch — JFrog refused the write because a same-named
// file is already on the remote — so its conclusion must carry the
// qualitative sentence 「远端已存在同名文件，已拒绝覆盖」 and name
// the file.
func (m *Manager) setBlockedReason(id string, idx int, cls remoteClass, reason string) {
	t, _ := m.getCopy(id)
	fr := t.Folders[idx]
	src, sUser, sName, sIP, sAt, _ := m.sourceFor(fr.TargetPrefix)
	m.setFolderOutcome(id, idx, OutcomeBlocked, reason,
		func(r *FolderResult) {
			r.Mismatches = cls.mismatches(fr.Name)
			r.Source, r.SourceUser, r.SourceAt = src, sUser, sAt
			r.SourceUserName, r.SourceUserIP = sName, sIP
		})
}

// explicit403Forbidden reports whether s carries an explicit
// HTTP 403 signal: the full "403 Forbidden" phrase (matched
// case-insensitively). A bare "403" substring is NEVER enough —
// CI: an ordinary upload failure whose error text carried a
// local temp path with "403" in its random suffix (the stub prints
// the source's absolute path, Client.run appends the stderr tail)
// was misjudged as a PUT 403 and the folder blocked. The phrase is
// the shape the in-repo stub emits for a genuine rejection
// (testdata/jfrogstub: "stub: upload rejected: 403 Forbidden") —
// and, measured, the shape the REAL CLI 1.39.7 emits too: for a
// PUT answered 403 its stderr carries "[Error] [Thread N]
// Artifactory response: 403 Forbidden" (the phrase comes from
// the HTTP status line, not the response body). Recorded as
// testdata/rt-upload-403-real-cli.golden.txt and replayed
// through this detection by TestGoldenUpload403Replay (C1,
// walkthrough).
func explicit403Forbidden(s string) bool {
	return strings.Contains(strings.ToLower(s), "403 forbidden")
}

// uploadRejected403 decides the §5 PUT-403 branch for one failed
// upload. The combined output is scrubbed of local absolute paths
// FIRST (Manager.scrubDetail: storage root, data dir, CLI dirs;
// plus the file's own path and the OS temp root in both written
// and symlink-resolved forms) so digits inside a local path can
// never pose as a status code, and only an explicit "403
// Forbidden" phrase in what remains counts as a rejection.
func (m *Manager) uploadRejected403(out string, upErr error, srcAbs string) bool {
	text := out
	if upErr != nil {
		text += "\n" + upErr.Error()
	}
	text = m.scrubDetail(text)
	if srcAbs != "" {
		text = scrubPathPrefix(text, srcAbs, "<path>")
		if dir := filepath.Dir(srcAbs); dir != "" && dir != srcAbs {
			text = scrubPathPrefix(text, dir, "<path>")
		}
	}
	if td := os.TempDir(); td != "" {
		text = scrubPathPrefix(text, td, "<path>")
		if resolved, err := filepath.EvalSymlinks(td); err == nil && resolved != td {
			text = scrubPathPrefix(text, resolved, "<path>")
		}
	}
	return explicit403Forbidden(text)
}

// uploadOne uploads one missing file with retries and the §5 PUT-403
// rule. It returns false when the FOLDER must stop (failure or
// block already recorded, or shutdown in progress — the caller
// distinguishes via m.aborted()).
func (m *Manager) uploadOne(id string, idx int, folderAbs string, fr FolderResult, rel string, want fileCheck) bool {
	fullRel := fr.Name + "/" + rel
	srcAbs := filepath.Join(folderAbs, filepath.FromSlash(rel))
	target := fr.TargetPrefix + rel
	var upErr error
	var out string
	attempts, retries := 0, 0
	// Transfer window of the attempt that decides the file (0.8.6,
	// items 3/4): recorded on the file row, averaged by the
	// remaining-time estimate.
	var attemptStart, attemptEnd time.Time
	var lastReported int64
	onProgress := func(sent, total int64) {
		delta := sent - lastReported
		if delta <= 0 {
			return
		}
		lastReported = sent
		m.mutateMemory(id, func(t *Task) {
			for i := range t.Files {
				if t.Files[i].Rel == fullRel {
					t.Files[i].SentBytes = sent
				}
			}
			r := &t.Folders[idx]
			r.DoneBytes += delta
			t.DoneBytes += delta
		})
	}
	for attempts = 1; attempts <= 3; attempts++ {
		if lastReported > 0 {
			rollback := lastReported
			lastReported = 0
			m.mutateMemory(id, func(t *Task) {
				for i := range t.Files {
					if t.Files[i].Rel == fullRel {
						t.Files[i].SentBytes = 0
					}
				}
				r := &t.Folders[idx]
				r.DoneBytes -= rollback
				t.DoneBytes -= rollback
			})
		}
		attemptStart = time.Now()
		m.beginAttempt(id, idx, fullRel, attempts, attemptStart)
		ctx, cancel := m.taskCallCtx(id, m.UploadTimeout)
		out, upErr = m.cli.UploadWithProgressCLI(ctx, srcAbs, target, folderAbs, onProgress, func(line string) {
			// As in callProgress.onLine: the CLI's own retries.
			if strings.Contains(line, retryLine) && !strings.Contains(line, lastAttempt) {
				retries++
				m.noteRetry(id, fullRel, retries, line)
			}
		})
		cancel()
		attemptEnd = time.Now()
		if upErr == nil {
			break
		}
		if m.aborted() {
			return false
		}
		if m.stopRequested(id) {
			if lastReported > 0 {
				rollback := lastReported
				lastReported = 0
				m.mutateMemory(id, func(t *Task) {
					for i := range t.Files {
						if t.Files[i].Rel == fullRel {
							t.Files[i].SentBytes = 0
							t.Files[i].State = FilePending
						}
					}
					r := &t.Folders[idx]
					r.DoneBytes -= rollback
					t.DoneBytes -= rollback
				})
			}
			return false
		}
		if attempts < 3 {
			time.Sleep(m.UploadBackoff * time.Duration(attempts))
		}
	}
	if upErr == nil {
		m.mutate(id, func(t *Task) {
			sz := fileSizeOf(t, fullRel)
			rem := sz - lastReported
			for i := range t.Files {
				if t.Files[i].Rel == fullRel {
					t.Files[i].State = FileUploaded
					setTransferWindow(&t.Files[i], attemptStart, attemptEnd)
					t.Files[i].SentBytes = sz
					t.Files[i].Attempts = attempts + retries
				}
			}
			r := &t.Folders[idx]
			r.Uploaded++
			if rem > 0 {
				r.DoneBytes += rem
				t.DoneBytes += rem
			}
		})
		return true
	}

	// PUT 403 (§5, suggestion adopted): the account has no
	// overwrite permission; someone may have placed the identical
	// file after our precheck. Re-read this file before judging:
	// hash-equal counts as success; a remote file that EXISTS but
	// differs is an interception. A file that is NOT on the remote
	// at all leaves nothing to intercept — the rejection is then
	// an ordinary upload failure and falls through to the failure
	// handling below (CI follow-up: the old code blocked
	// even for a never-landed file). Detection is structured —
	// uploadRejected403 scrubs local paths and requires the
	// explicit "403 Forbidden" phrase; a bare "403" substring in
	// a temp path no longer enters this branch at all.
	//
	// failMsg overrides the ordinary-failure message for the one
	// 403 sub-case that falls through to it (see below).
	var failMsg string
	if m.uploadRejected403(out, upErr, srcAbs) {
		ctx, cancel := m.taskCallCtx(id, m.SearchTimeout)
		remote, serr := m.snapshotFolder(ctx, fr.TargetPrefix)
		cancel()
		if serr == nil {
			if re, ok := remote[rel]; ok {
				if tripleEqual(want, re) {
					m.mutate(id, func(t *Task) {
						for i := range t.Files {
							if t.Files[i].Rel == fullRel {
								t.Files[i].State = FileSkipped
								t.Files[i].Attempts = attempts
							}
						}
						r := &t.Folders[idx]
						r.Skipped++
						r.DoneBytes += fileSizeOf(t, fullRel)
						t.DoneBytes += fileSizeOf(t, fullRel)
						m.logLocked(t, fmt.Sprintf("文件 %s 上传被拒（403）后重查远端三项比对一致，按已存在计", fullRel))
					})
					return true
				}
				// Fill the comparison maps so the mismatch row
				// names the exact differing item
				// instead of falling back to the generic wording
				// (walkthrough non-blocking note).
				cls := remoteClass{State: ClassBlocked, Different: []string{rel},
					local:  map[string]fileCheck{rel: want},
					remote: map[string]remoteEntry{rel: re}}
				m.setBlockedReason(id, idx, cls,
					fmt.Sprintf("远端已存在同名文件，已拒绝覆盖：%s 的远端内容与本地不一致，已拦截不上传；%s",
						fullRel, blockedNote))
				return false
			}
			// Remote has no such file: fall through to the
			// ordinary failure handling below — but the failure
			// message must name the permission cause
			// (walkthrough): the generic text sent users
			// into blind retries against an account that cannot
			// deploy at all. humanReason turns the marked
			// message into the plain-language permission reason.
			failMsg = fmt.Sprintf("文件 %s 上传被 JFrog 拒绝写入（403），远端没有这个文件（%d 次尝试）: %v",
				fullRel, attempts, upErr)
		} else {
			m.setFolderOutcome(id, idx, OutcomeUndetermined,
				"文件上传被拒（403）且重查远端失败，无法判定: "+upErr.Error(),
				func(r *FolderResult) {
					if tail := searchErrTail(serr); tail != "" {
						r.Detail = m.scrubDetail(tail)
					}
				})
			return false
		}
	}
	m.mutate(id, func(t *Task) {
		for i := range t.Files {
			if t.Files[i].Rel == fullRel {
				t.Files[i].State = FileFailed
				t.Files[i].Attempts = attempts
				t.Files[i].Error = upErr.Error()
				setTransferWindow(&t.Files[i], attemptStart, attemptEnd)
			}
		}
		t.Folders[idx].Failed++
	})
	if failMsg == "" {
		failMsg = fmt.Sprintf("文件 %s 上传失败（%d 次尝试）: %v", fullRel, attempts, upErr)
	}
	m.setFolderOutcome(id, idx, OutcomeFailed, failMsg, nil)
	return false
}

// markFiles applies fn to every file entry of one folder and persists.
func (m *Manager) markFiles(id, folder string, fn func(f *FileEntry)) {
	m.mutate(id, func(t *Task) {
		for i := range t.Files {
			if t.Files[i].Sub == folder {
				fn(&t.Files[i])
			}
		}
	})
}

// setTransferWindow records the deciding attempt's transfer window
// on a file row (0.8.6, item 3). The duration is at least 1 ms so a
// transferred file always counts in the remaining-time sample.
func setTransferWindow(f *FileEntry, start, end time.Time) {
	f.StartedAt, f.FinishedAt = start, end
	ms := end.Sub(start).Milliseconds()
	if ms < 1 {
		ms = 1
	}
	f.DurationMS = ms
}

// fileSizeOf reads a file entry's size from the task table.
func fileSizeOf(t *Task, rel string) int64 {
	for _, f := range t.Files {
		if f.Rel == rel {
			return f.Size
		}
	}
	return 0
}
