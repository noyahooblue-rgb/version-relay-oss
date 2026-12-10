package jfrog

// Visible preparation stage (0.8.6 item 1).
//
// Before a task can compare anything with the remote it needs every
// file's SHA-1 + MD5 + size (the remote-comparison triple). For a
// layer sealed with a sidecar these are one cheap read; for a legacy
// layer (or after a failed sidecar write) they must be COMPUTED, a
// full read of the layer's data that can take minutes — which the
// UI used to show as a total progress stuck at 0%.
//
// The computation is now an explicit phase of the task record:
//
//   - Task.Phase = "preparing" and every folder's Phase = 准备中 while
//     it runs; Task.Prep carries done/total counts (files and
//     bytes) and the current file, updated as files complete and
//     served by the unchanged status API;
//   - the task is created FIRST (it already holds the layer and target
//     locks, so a concurrent task cannot slip in), and the backfill
//     runs at the start of runTask instead of inside Start;
//   - the plan path never blocks on a backfill: the first plan call
//     starts it in the background, records its progress in the
//     manager (per-layer, under prepMu) and answers with
//     precheck "preparing" + plan.prep; the page polls plan until the
//     answer is no longer preparing;
//   - at most ONE backfill runs per layer at a time: a task and a
//     plan (or two plans) join the job in flight instead of
//     hashing the same files twice.
//
// When the sidecar is already present nothing is computed: the
// task log and Task.Prep (backfill=false) say so.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
	"version-relay/internal/seal"
)

// Task-level phases (Task.Phase). Empty before 0.8.6 and once the
// task is terminal.
const (
	TaskPhasePreparing = "preparing" // computing remote-comparison values
	TaskPhaseRunning   = "running"   // precheck / upload / verify
)

// PrecheckPreparing is FolderPlan.Precheck while the layer's
// comparison values are still being computed in the background.
const PrecheckPreparing = "preparing"

// errPrepStopped aborts a preparation because the task was stopped.
var errPrepStopped = errors.New("准备阶段已被停止")

// prepPollInterval is how often a job waiter mirrors the job's
// progress and re-checks stop/shutdown. A variable for tests.
var prepPollInterval = 250 * time.Millisecond

// PrepState is the progress of one preparation (task record and plan
// answer). Done/Total count files, BytesDone/BytesTotal their sizes
// (a single huge file keeps Done still while CurrentFile names it).
type PrepState struct {
	Active      bool      `json:"active"`
	Backfill    bool      `json:"backfill"` // true: values are being / were computed; false: sidecar already present
	Done        int       `json:"done"`
	Total       int       `json:"total"`
	BytesDone   int64     `json:"bytes_done"`
	BytesTotal  int64     `json:"bytes_total"`
	CurrentFile string    `json:"current_file,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
}

// endPhase leaves the task-level phase at a terminal state.
func (t *Task) endPhase() {
	t.Phase = ""
	if t.Prep != nil {
		t.Prep.Active = false
	}
}

// prepHook observes (and can abort) a backfill. Every field is
// optional.
type prepHook struct {
	OnBegin func(total int, totalBytes int64) // a backfill is about to start
	OnFile  func(rel string)                  // about to compute rel
	OnDone  func(done int, bytesDone int64)   // one more file completed
	Abort   func() error                      // non-nil error aborts before the next file
}

func (h prepHook) begin(total int, totalBytes int64) {
	if h.OnBegin != nil {
		h.OnBegin(total, totalBytes)
	}
}

func (h prepHook) file(rel string) {
	if h.OnFile != nil {
		h.OnFile(rel)
	}
}

func (h prepHook) done(done int, bytesDone int64) {
	if h.OnDone != nil {
		h.OnDone(done, bytesDone)
	}
}

func (h prepHook) check() error {
	if h.Abort != nil {
		return h.Abort()
	}
	return nil
}

// mergeHooks calls a then b for every event; the first Abort error wins.
func mergeHooks(a, b prepHook) prepHook {
	return prepHook{
		OnBegin: func(total int, totalBytes int64) { a.begin(total, totalBytes); b.begin(total, totalBytes) },
		OnFile:  func(rel string) { a.file(rel); b.file(rel) },
		OnDone:  func(done int, bytesDone int64) { a.done(done, bytesDone); b.done(done, bytesDone) },
		Abort: func() error {
			if err := a.check(); err != nil {
				return err
			}
			return b.check()
		},
	}
}

// fileHasher computes one file's SHA-256/SHA-1/MD5 (path absolute,
// rel = the manifest-relative path, the hash cache's key).
type fileHasher func(path, rel string) (hashcache.Hashes, error)

// computeChecks is the backfill loop: for every
// manifest pair compute the triple, verifying the SHA-256 against the
// authenticated manifest FIRST — a file whose content no longer
// matches goes down the seal-abnormality path and its values are
// never used. hook sees the progress; its Abort is polled before each
// file. It returns the per-rel values and the sidecar entries (in
// manifest order).
func computeChecks(abs string, pairs []hashman.Pair, hash fileHasher, hook prepHook) (map[string]fileCheck, []seal.CheckEntry, error) {
	var totalBytes int64
	for _, p := range pairs {
		if st, err := os.Stat(filepath.Join(abs, filepath.FromSlash(p.Rel))); err == nil {
			totalBytes += st.Size()
		}
	}
	hook.begin(len(pairs), totalBytes)
	out := map[string]fileCheck{}
	entries := make([]seal.CheckEntry, 0, len(pairs))
	var bytesDone int64
	for i, p := range pairs {
		if err := hook.check(); err != nil {
			return nil, nil, err
		}
		hook.file(p.Rel)
		fp := filepath.Join(abs, filepath.FromSlash(p.Rel))
		hashes, err := hash(fp, p.Rel)
		if err != nil {
			return nil, nil, err
		}
		if hashes.SHA256 != p.Hash {
			return nil, nil, fmt.Errorf("%w：文件 %s 的内容与封版清单不一致（首次补算校验值时发现），请先校验完整性或整层解封",
				seal.ErrSealAbnormal, p.Rel)
		}
		st, err := os.Stat(fp)
		if err != nil {
			return nil, nil, err
		}
		out[p.Rel] = fileCheck{SHA1: hashes.SHA1, MD5: hashes.MD5, Size: st.Size()}
		entries = append(entries, seal.CheckEntry{Rel: p.Rel, SHA1: hashes.SHA1, MD5: hashes.MD5, Size: st.Size()})
		bytesDone += st.Size()
		hook.done(i+1, bytesDone)
	}
	return out, entries, nil
}

// hashFile is the Manager's fileHasher: through the shared hash cache
// when wired, else a direct single-pass multi-hash.
func (m *Manager) hashFile(path, rel string) (hashcache.Hashes, error) {
	if m.hashes != nil {
		return m.hashes.Hashes(path, rel)
	}
	s256, s1, md, err := hashman.HashFileMulti(path)
	return hashcache.Hashes{SHA256: s256, SHA1: s1, MD5: md}, err
}

// ---------- per-layer job registry ----------

// prepSource says where a layer's comparison values came from.
type prepSource string

const (
	prepSrcSidecar  prepSource = "sidecar"  // read from the seal sidecar, nothing computed
	prepSrcMemory   prepSource = "memory"   // computed earlier this run; the sidecar write had failed
	prepSrcBackfill prepSource = "backfill" // computed now by this caller
	prepSrcJoined   prepSource = "joined"   // computed now by another caller; this one waited
)

// prepResult remembers a backfill whose sidecar write failed, so the
// next precheck does not hash the whole layer again.
type prepResult struct {
	bodyHash string
	checks   map[string]fileCheck
}

// prepJob is one running backfill of one layer.
type prepJob struct {
	layerRel string
	async    bool // started by a plan call: failure is kept for the next plan answer
	done     chan struct{}

	mu     sync.Mutex
	st     PrepState
	checks map[string]fileCheck
	err    error
}

func (j *prepJob) snapshot() PrepState {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.st
}

func (j *prepJob) update(fn func(p *PrepState)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	fn(&j.st)
}

// jobHook publishes backfill events into the job's state.
func jobHook(j *prepJob) prepHook {
	return prepHook{
		OnBegin: func(total int, totalBytes int64) {
			j.update(func(p *PrepState) {
				p.Active, p.Backfill = true, true
				p.Total, p.BytesTotal = total, totalBytes
				p.Done, p.BytesDone = 0, 0
			})
		},
		OnFile: func(rel string) { j.update(func(p *PrepState) { p.CurrentFile = rel }) },
		OnDone: func(done int, bytesDone int64) {
			j.update(func(p *PrepState) { p.Done, p.BytesDone = done, bytesDone })
		},
	}
}

// acquirePrepJob returns the layer's running job (owner=false) or
// registers a new one the caller must run (owner=true).
func (m *Manager) acquirePrepJob(layerRel string, total int, async bool) (job *prepJob, owner bool) {
	m.prepMu.Lock()
	defer m.prepMu.Unlock()
	if j := m.prepJobs[layerRel]; j != nil {
		return j, false
	}
	if m.prepJobs == nil {
		m.prepJobs = map[string]*prepJob{}
	}
	j := &prepJob{
		layerRel: layerRel, async: async, done: make(chan struct{}),
		st: PrepState{Active: true, Backfill: true, Total: total, StartedAt: time.Now()},
	}
	m.prepJobs[layerRel] = j
	return j, true
}

// finishPrepJob publishes the job's outcome, unregisters it and
// releases its waiters.
func (m *Manager) finishPrepJob(job *prepJob, out map[string]fileCheck, err error) {
	job.mu.Lock()
	job.checks, job.err = out, err
	job.st.Active = false
	job.st.FinishedAt = time.Now()
	job.st.CurrentFile = ""
	if err == nil {
		job.st.Done, job.st.BytesDone = job.st.Total, job.st.BytesTotal
	}
	job.mu.Unlock()

	m.prepMu.Lock()
	if m.prepJobs[job.layerRel] == job {
		delete(m.prepJobs, job.layerRel)
	}
	if err != nil && job.async {
		if m.prepFail == nil {
			m.prepFail = map[string]error{}
		}
		m.prepFail[job.layerRel] = err
	}
	m.prepMu.Unlock()
	close(job.done)
}

// waitPrepJob blocks until the job ends, mirroring its progress to
// tick every prepPollInterval and polling abort.
func (m *Manager) waitPrepJob(job *prepJob, tick func(PrepState), abort func() error) error {
	t := time.NewTicker(prepPollInterval)
	defer t.Stop()
	for {
		select {
		case <-job.done:
			if tick != nil {
				tick(job.snapshot())
			}
			return job.err
		case <-t.C:
			if tick != nil {
				tick(job.snapshot())
			}
			if abort != nil {
				if err := abort(); err != nil {
					return err
				}
			}
		}
	}
}

// rememberChecks / recalledChecks: the in-memory fallback used when a
// finished backfill could not be persisted as a sidecar.
func (m *Manager) rememberChecks(layerRel, bodyHash string, checks map[string]fileCheck) {
	m.prepMu.Lock()
	defer m.prepMu.Unlock()
	if m.prepDone == nil {
		m.prepDone = map[string]*prepResult{}
	}
	m.prepDone[layerRel] = &prepResult{bodyHash: bodyHash, checks: checks}
}

func (m *Manager) recalledChecks(layerRel, bodyHash string, want int) map[string]fileCheck {
	m.prepMu.Lock()
	defer m.prepMu.Unlock()
	if r := m.prepDone[layerRel]; r != nil && r.bodyHash == bodyHash && len(r.checks) == want {
		return r.checks
	}
	return nil
}

// ---------- reading / computing the layer's comparison values ----------

// readyChecks returns the layer's manifest pairs and body hash plus,
// when no computation is needed, the comparison values (sidecar
// bound to the current manifest and complete, or the in-memory
// fallback). out == nil means a backfill is required. It never hashes
// file contents.
func (m *Manager) readyChecks(layerRel string) (pairs []hashman.Pair, bodyHash string, out map[string]fileCheck, src prepSource, err error) {
	pairs, err = m.layerManifestPairs(layerRel)
	if err != nil {
		return nil, "", nil, "", err
	}
	body, err := m.seals.LayerManifestBody(layerRel)
	if err != nil {
		return nil, "", nil, "", err
	}
	bodyHash = manifestHashOf(body)
	sidecar, err := m.seals.LayerChecks(layerRel)
	if err != nil {
		return nil, "", nil, "", err
	}
	if sidecar != nil && sidecar.ManifestSHA256 == bodyHash && len(sidecar.Entries) == len(pairs) {
		byRel := map[string]seal.CheckEntry{}
		for _, e := range sidecar.Entries {
			byRel[e.Rel] = e
		}
		got := map[string]fileCheck{}
		complete := true
		for _, p := range pairs {
			e, ok := byRel[p.Rel]
			if !ok {
				complete = false
				break
			}
			got[p.Rel] = fileCheck{SHA1: e.SHA1, MD5: e.MD5, Size: e.Size}
		}
		if complete {
			return pairs, bodyHash, got, prepSrcSidecar, nil
		}
	}
	if c := m.recalledChecks(layerRel, bodyHash, len(pairs)); c != nil {
		return pairs, bodyHash, c, prepSrcMemory, nil
	}
	return pairs, bodyHash, nil, "", nil
}

// backfillChecks computes the values (hook sees the progress) and
// persists them as the layer's sidecar. A failed write must not fail
// the precheck that just succeeded: the values are kept in memory
// instead, so the next precheck does not recompute them.
func (m *Manager) backfillChecks(layerRel string, pairs []hashman.Pair, bodyHash string, hook prepHook) (map[string]fileCheck, error) {
	abs, err := m.layerAbs(layerRel)
	if err != nil {
		return nil, err
	}
	// The hash cache files entries under storage-root-relative paths
	// (browse page, upload landing, seal); manifest pairs are
	// layer-relative. rc5 §11.1: key them the same way so digests from
	// an upload or a seal are reused here.
	rootRel := func(path, rel string) (hashcache.Hashes, error) {
		return m.hashFile(path, layerRel+"/"+rel)
	}
	out, entries, err := computeChecks(abs, pairs, rootRel, hook)
	if err != nil {
		return nil, err
	}
	if serr := m.seals.SaveLayerChecks(layerRel, bodyHash, entries); serr != nil {
		m.rememberChecks(layerRel, bodyHash, out)
	}
	return out, nil
}

// runBackfillJob runs the registered job to completion on the
// calling goroutine and publishes its outcome. extra receives the
// same events as the job state (and supplies Abort).
func (m *Manager) runBackfillJob(job *prepJob, layerRel string, pairs []hashman.Pair, bodyHash string, extra prepHook) {
	out, err := m.backfillChecks(layerRel, pairs, bodyHash, mergeHooks(jobHook(job), extra))
	m.finishPrepJob(job, out, err)
}

// prepareLayerChecks returns the layer's comparison values, computing
// them when needed: an owner runs the backfill itself (synchronously),
// anyone arriving while one is running waits for it (tick mirrors its
// progress). extra.Abort aborts either path.
func (m *Manager) prepareLayerChecks(layerRel string, extra prepHook, tick func(PrepState)) (map[string]fileCheck, prepSource, error) {
	pairs, bodyHash, out, src, err := m.readyChecks(layerRel)
	if err != nil {
		return nil, "", err
	}
	if out != nil {
		return out, src, nil
	}
	job, owner := m.acquirePrepJob(layerRel, len(pairs), false)
	if owner {
		m.runBackfillJob(job, layerRel, pairs, bodyHash, extra)
		if job.err != nil {
			return nil, "", job.err
		}
		return job.checks, prepSrcBackfill, nil
	}
	if err := m.waitPrepJob(job, tick, extra.Abort); err != nil {
		return nil, "", err
	}
	return job.checks, prepSrcJoined, nil
}

// prepareAsync is the plan path (never blocks on a backfill): ready
// when the values are available; otherwise it makes sure a
// background job runs and returns its current progress. A background
// job's failure is returned once, then cleared so the next plan call
// tries again.
func (m *Manager) prepareAsync(layerRel string) (ready bool, st PrepState, err error) {
	pairs, bodyHash, out, _, err := m.readyChecks(layerRel)
	if err != nil {
		return false, st, err
	}
	if out != nil {
		return true, st, nil
	}
	m.prepMu.Lock()
	if ferr := m.prepFail[layerRel]; ferr != nil {
		delete(m.prepFail, layerRel)
		m.prepMu.Unlock()
		return false, st, ferr
	}
	m.prepMu.Unlock()
	job, owner := m.acquirePrepJob(layerRel, len(pairs), true)
	if owner {
		m.launch(func() {
			m.runBackfillJob(job, layerRel, pairs, bodyHash, prepHook{
				Abort: func() error { return m.ctx.Err() },
			})
		})
	}
	return false, job.snapshot(), nil
}

// prepNote is the plan row's note while the layer is preparing.
func prepNote(st PrepState) string {
	if st.Total <= 0 {
		return "正在准备：首次补算校验值，完成后自动继续预检"
	}
	return fmt.Sprintf("正在准备：首次补算校验值（%d/%d 个文件），完成后自动继续预检", st.Done, st.Total)
}

// fillPrechecks runs the display precheck for the plan's folders —
// or, when the layer's comparison values still have to be computed,
// answers "preparing" for every valid folder instead of blocking.
func (m *Manager) fillPrechecks(layerRel string, plan *LayerPlanResult) {
	ready, st, perr := m.prepareAsync(layerRel)
	switch {
	case perr != nil:
		for i := range plan.Folders {
			fp := &plan.Folders[i]
			if !fp.Valid {
				continue
			}
			fp.Precheck = "undetermined"
			fp.PrecheckNote = "远端查询失败，无法判定：" + perr.Error()
		}
	case !ready:
		plan.Prep = &st
		for i := range plan.Folders {
			fp := &plan.Folders[i]
			if !fp.Valid {
				continue
			}
			fp.Precheck = PrecheckPreparing
			fp.PrecheckNote = prepNote(st)
		}
	default:
		for i := range plan.Folders {
			m.fillPrecheck(layerRel, &plan.Folders[i])
		}
	}
}

// ---------- the task's preparation phase ----------

// updatePrep applies fn to the live task's Prep under lock. The task
// file is rewritten at most once a second unless force is set: a
// layer of thousands of files must not rewrite the whole task JSON
// per file.
func (m *Manager) updatePrep(id string, force bool, fn func(t *Task, p *PrepState)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return
	}
	if t.Prep == nil {
		t.Prep = &PrepState{Active: true, StartedAt: time.Now()}
	}
	fn(t, t.Prep)
	if now := time.Now(); force || now.Sub(t.progressSaved) >= time.Second {
		_ = m.saveLocked(t)
		t.progressSaved = now
	}
}

// taskPrepHook mirrors backfill events into the task record + log.
func (m *Manager) taskPrepHook(id string, abort func() error) prepHook {
	return prepHook{
		OnBegin: func(total int, totalBytes int64) {
			m.updatePrep(id, true, func(t *Task, p *PrepState) {
				p.Active, p.Backfill = true, true
				p.Total, p.BytesTotal = total, totalBytes
				p.Done, p.BytesDone = 0, 0
				m.logLocked(t, fmt.Sprintf("准备阶段：缺少远端比对校验值（封版附属数据），开始补算 %d 个文件（共 %d 字节）", total, totalBytes))
			})
		},
		OnFile: func(rel string) {
			m.updatePrep(id, false, func(t *Task, p *PrepState) { p.CurrentFile = rel })
		},
		OnDone: func(done int, bytesDone int64) {
			m.updatePrep(id, false, func(t *Task, p *PrepState) { p.Done, p.BytesDone = done, bytesDone })
		},
		Abort: abort,
	}
}

// runPrepPhase is the task's preparation phase (item 1): obtain the
// layer's comparison values — computing them visibly when missing —
// then fill the task's file rows and move the task and its folders
// on to the precheck. It returns false when the task must not
// continue (shutdown: left non-terminal; stop: finalized as stopped;
// failure: finalized as failed) — everything is already recorded.
func (m *Manager) runPrepPhase(id, layerRel string) bool {
	abort := func() error {
		if m.aborted() {
			return m.ctx.Err()
		}
		if m.stopRequested(id) {
			return errPrepStopped
		}
		return nil
	}
	tick := func(st PrepState) {
		m.updatePrep(id, false, func(t *Task, p *PrepState) {
			p.Backfill, p.Total, p.Done = st.Backfill, st.Total, st.Done
			p.BytesTotal, p.BytesDone, p.CurrentFile = st.BytesTotal, st.BytesDone, st.CurrentFile
		})
	}
	checks, src, err := m.prepareLayerChecks(layerRel, m.taskPrepHook(id, abort), tick)
	if err != nil {
		if m.aborted() {
			return false // stay non-terminal; restart marks interrupted
		}
		if m.stopRequested(id) {
			m.finishStopped(id)
			return false
		}
		m.finishTaskWith(id, "准备阶段补算校验值失败："+err.Error())
		return false
	}
	now := time.Now()
	m.mutate(id, func(t *Task) {
		for i := range t.Files {
			if c, ok := checks[t.Files[i].Rel]; ok {
				t.Files[i].SHA1, t.Files[i].MD5 = c.SHA1, c.MD5
			}
		}
		if t.Prep == nil {
			t.Prep = &PrepState{StartedAt: t.StartedAt}
		}
		p := t.Prep
		p.Active, p.FinishedAt, p.CurrentFile = false, now, ""
		p.Total, p.Done = len(checks), len(checks)
		p.BytesDone = p.BytesTotal
		p.Backfill = src == prepSrcBackfill || src == prepSrcJoined
		switch src {
		case prepSrcSidecar:
			m.logLocked(t, fmt.Sprintf("准备阶段：封版附属数据（SHA-1/MD5）已存在且与当前封版清单一致，无需补算（共 %d 个文件）", len(checks)))
		case prepSrcMemory:
			m.logLocked(t, fmt.Sprintf("准备阶段：沿用本次运行内已补算的校验值（此前写入附属数据失败），无需重新补算（共 %d 个文件）", len(checks)))
		case prepSrcJoined:
			m.logLocked(t, fmt.Sprintf("准备阶段完成：本层的补算由另一个预检完成，已等待其结束（共 %d 个文件，用时 %s）",
				len(checks), now.Sub(p.StartedAt).Round(time.Second)))
		default:
			m.logLocked(t, fmt.Sprintf("准备阶段完成：已补算 %d 个文件的校验值并保存，用时 %s",
				len(checks), now.Sub(p.StartedAt).Round(time.Second)))
		}
		t.Phase = TaskPhaseRunning
		for i := range t.Folders {
			if t.Folders[i].Outcome == "" {
				// The preparation span ends here. The folders keep
				// showing 预检中 while they wait their turn (as
				// before 0.8.6), but each folder's own precheck span
				// opens only when its precheck really starts
				// (setFolderPhase) — queue time must not be booked
				// as precheck time in the phase timeline.
				t.Folders[i].closeSpan(now)
				t.Folders[i].Phase = PhasePrecheck
			}
		}
	})
	return true
}
