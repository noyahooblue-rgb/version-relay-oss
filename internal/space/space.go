// Package space implements plan-0.8.0 §14: the storage limit,
// usage accounting, upload reservations and the deleted-batch
// archive registry behind the space-management pages.
//
// Accounting model (§14.2): usage is the sum of logical file sizes
// under the storage root (the trash area lives outside the root
// and is NOT counted). Counters are maintained incrementally on
// upload / delete / restore and reconciled by a full calibration
// walk at startup, daily, and on demand. A generation counter
// voids a calibration whose walk overlapped a mutation.
//
// Reservations (§14.3) are per upload SESSION and live in memory
// only: a restart clears them all (the caller logs that, per plan
// it is a plain log line, not an audit entry). Opening a
// reservation decides, inside one critical section, "used + all
// outstanding reservations + this one ≤ limit"; the disk check
// (free − outstanding ≥ this + safety margin) runs FIRST and takes
// priority over the quota check.
package space

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// BatchStat is one batch's accounted size and last-update time.
type BatchStat struct {
	Rel     string    `json:"rel"` // "项目/批次"
	Size    int64     `json:"size"`
	Updated time.Time `json:"updated"`
}

// Archive is the §14.4 read-only record left behind when a batch
// or type layer is deleted: its seal history / task records stay
// queryable and are labelled with the deletion.
type Archive struct {
	Kind         string         `json:"kind"` // "batch" | "layer" | "project"
	Rel          string         `json:"rel"`  // original path
	TrashSession string         `json:"trash_session"`
	Size         int64          `json:"size"`
	DeletedAt    time.Time      `json:"deleted_at"`
	DeletedBy    users.Operator `json:"deleted_by"`
}

// Numbers is the §14.3 display set returned to the frontend when a
// reservation is opened or refused.
type Numbers struct {
	Used      int64 `json:"used"`
	Reserved  int64 `json:"reserved"` // outstanding before this request
	ThisTotal int64 `json:"this_total"`
	Limit     int64 `json:"limit"` // 0 when unset (with LimitSet=false)
	LimitSet  bool  `json:"limit_set"`
	Free      int64 `json:"free"`
}

// Refusal errors. The web layer maps them to status codes and
// user-facing text; each carries the Numbers snapshot.
var (
	ErrDisk     = errors.New("磁盘空间不足")
	ErrQuota    = errors.New("超过存储上限")
	ErrDeleting = errors.New("批次正在删除")
	ErrStale    = errors.New("校准期间用量发生变化")
	// ErrDiskUnknown: the free-space probe itself failed, so no
	// admission decision can be made. Both disk-watermark
	// admission points (ReserveInit, CheckRestoreDisk)
	// refuse with it instead of silently skipping the check
	// (M3 incremental item, R5 follow-up).
	ErrDiskUnknown = errors.New("暂时无法确认磁盘空间")
)

type Refusal struct {
	Kind    error
	Numbers Numbers
	Detail  string
}

func (e *Refusal) Error() string {
	if e.Detail != "" {
		return e.Kind.Error() + ": " + e.Detail
	}
	return e.Kind.Error()
}
func (e *Refusal) Unwrap() error { return e.Kind }

// FileDecl is one declared file of a reservation.
type FileDecl struct {
	Target string
	Size   int64
}

type resFile struct {
	declared int64
	landed   bool
	dropped  bool
	actual   int64
}

// Reservation is one §14.3 upload-session reservation.
type Reservation struct {
	ID         string
	Owner      string
	Files      map[string]*resFile
	Created    time.Time
	LastActive time.Time
	// Implicit marks a reservation the web layer opened for a
	// session-less init (rc3): no client holds its id, so a
	// later session-less init recognizes it via the upload
	// session it belongs to and resumes instead of holding the
	// same bytes twice.
	Implicit bool
}

// Outstanding returns the bytes this reservation still holds
// (declared for files neither landed nor dropped).
func (r *Reservation) Outstanding() int64 {
	var n int64
	for _, f := range r.Files {
		if !f.landed && !f.dropped {
			n += f.declared
		}
	}
	return n
}

type persisted struct {
	LimitSet   bool                 `json:"limit_set"`
	LimitBytes int64                `json:"limit_bytes"`
	Used       int64                `json:"used"`
	Batches    map[string]BatchStat `json:"batches"`
	Archives   []Archive            `json:"archives"`
}

// Manager owns the §14 state. All methods are mutex-guarded; the
// reservation decision and the batch-delete decision share this
// one critical section with the web layer's lock manager usage
// (§14.4: 决定与目录移动在同一临界区 — the web layer holds the
// oplock while calling into here and moving the directory).
type Manager struct {
	mu   sync.Mutex
	path string
	root string

	limitSet   bool
	limitBytes int64
	used       int64
	batches    map[string]BatchStat
	archives   []Archive

	reservations map[string]*Reservation
	deleting     map[string]bool
	gen          uint64

	safetyMargin int64
	idleTimeout  time.Duration
	// FreeBytes is injectable for tests.
	FreeBytes func() (uint64, error)
	Now       func() time.Time
}

// Open loads space.json (or starts empty). Reservations are NOT
// persisted: after a restart the table is empty, which is exactly
// the §14.3 restart rule.
func Open(path, root string, safetyMarginBytes int64, idleTimeout time.Duration) (*Manager, error) {
	m := &Manager{
		path:         path,
		root:         root,
		batches:      map[string]BatchStat{},
		reservations: map[string]*Reservation{},
		deleting:     map[string]bool{},
		safetyMargin: safetyMarginBytes,
		idleTimeout:  idleTimeout,
		Now:          time.Now,
	}
	m.FreeBytes = func() (uint64, error) { return upload.FreeSpace(root) }
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, fmt.Errorf("读取空间状态 %s 失败: %w", path, err)
	}
	if len(data) > 0 {
		var p persisted
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("解析空间状态 %s 失败: %w", path, err)
		}
		m.limitSet, m.limitBytes, m.used = p.LimitSet, p.LimitBytes, p.Used
		if p.Batches != nil {
			m.batches = p.Batches
		}
		m.archives = p.Archives
	}
	return m, nil
}

func (m *Manager) saveLocked() error {
	p := persisted{LimitSet: m.limitSet, LimitBytes: m.limitBytes, Used: m.used, Batches: m.batches, Archives: m.archives}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("写空间状态失败: %w", err)
	}
	if err := atomicfile.Replace(tmp, m.path); err != nil {
		return fmt.Errorf("替换空间状态失败: %w", err)
	}
	return nil
}

// BatchOf maps a storage-relative path to its batch key (first two
// segments); shallower paths map to their own prefix.
func BatchOf(rel string) string {
	segs := strings.Split(rel, "/")
	if len(segs) >= 2 {
		return segs[0] + "/" + segs[1]
	}
	return rel
}

// Limit returns the configured limit.
func (m *Manager) Limit() (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limitBytes, m.limitSet
}

// SetLimit sets (set=true, bytes>=0) or clears the limit. Returns
// the current usage and whether the new limit is already below it
// (allowed, with a warning — §14.1).
func (m *Manager) SetLimit(bytes int64, set bool) (used int64, belowUsage bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limitSet, m.limitBytes = set, bytes
	m.gen++
	if err := m.saveLocked(); err != nil {
		return 0, false, err
	}
	return m.used, set && bytes < m.used, nil
}

// Used returns the accounted usage.
func (m *Manager) Used() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used
}

// Alert is the §14.5 two-level signal: "" / "warn" (usage over
// 90% of the limit) / "over" (usage above the limit). No limit →
// always "".
func (m *Manager) Alert() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.limitSet || m.limitBytes <= 0 {
		return ""
	}
	if m.used > m.limitBytes {
		return "over"
	}
	if m.used*10 > m.limitBytes*9 {
		return "warn"
	}
	return ""
}

func (m *Manager) outstandingLocked() int64 {
	var n int64
	for _, r := range m.reservations {
		n += r.Outstanding()
	}
	return n
}

// ReservedOutstanding returns the total un-landed reserved bytes.
func (m *Manager) ReservedOutstanding() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.outstandingLocked()
}

func (m *Manager) numbersLocked(thisTotal int64) Numbers {
	free, _ := m.FreeBytes()
	return Numbers{
		Used:      m.used,
		Reserved:  m.outstandingLocked(),
		ThisTotal: thisTotal,
		Limit:     m.limitBytes,
		LimitSet:  m.limitSet,
		Free:      int64(free),
	}
}

// freeOrRefuse probes the disk's free bytes for an admission
// decision (ReserveInit). A probe failure is NOT a
// pass: it logs a warning and returns an ErrDiskUnknown refusal —
// the same posture CheckRestoreDisk takes, so no admission point
// silently skips the disk watermark (M3 incremental item).
func (m *Manager) freeOrRefuse(nums Numbers) (uint64, *Refusal) {
	free, err := m.FreeBytes()
	if err != nil {
		log.Printf("space: 读取磁盘剩余空间失败，准入按暂时无法确认磁盘空间拒绝: %v", err)
		return 0, &Refusal{Kind: ErrDiskUnknown, Numbers: nums,
			Detail: "读取磁盘剩余空间失败，请稍后重试"}
	}
	return free, nil
}

// Numbers snapshots the current display numbers.
func (m *Manager) Numbers() Numbers {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.numbersLocked(0)
}

// DiskStatus reports the volume's free bytes and whether the
// disk counts as LOW on space (M5, for the space page + top-bar
// hint): free below twice the configured safety margin. unknown
// is true when the probe failed — the caller must surface
// 「暂时无法确认磁盘空间」 rather than a number (§11 M5
// registration). Numbers() deliberately ignores probe errors for
// its own arithmetic; this accessor does not.
func (m *Manager) DiskStatus() (free int64, lowSpace bool, unknown bool) {
	f, err := m.FreeBytes()
	if err != nil {
		return 0, false, true
	}
	return int64(f), int64(f) < 2*m.safetyMargin, false
}

// SafetyMargin exposes the configured admission safety margin
// (bytes) for status display.
func (m *Manager) SafetyMargin() int64 { return m.safetyMargin }

// AddUsage applies an incremental delta for a landed upload
// (positive), a delete or restore (negative / positive). It also
// refreshes the batch's last-update time for landings and restores.
func (m *Manager) AddUsage(rel string, delta int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used += delta
	if m.used < 0 {
		m.used = 0
	}
	b := BatchOf(rel)
	bs := m.batches[b]
	bs.Rel = b
	bs.Size += delta
	if bs.Size < 0 {
		bs.Size = 0
	}
	if delta > 0 {
		bs.Updated = m.Now()
	}
	m.batches[b] = bs
	m.gen++
	_ = m.saveLocked()
}

// DropBatch removes a batch's counter entry after its deletion,
// subtracting exactly walked bytes (the caller walks the batch
// inside the delete critical section and passes the real size).
func (m *Manager) DropBatch(batchRel string, walkedSize int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used -= walkedSize
	if m.used < 0 {
		m.used = 0
	}
	delete(m.batches, batchRel)
	m.gen++
	_ = m.saveLocked()
}

// Batches lists the accounted batches, oldest-updated first
// (§14.4: 最后更新升序）.
func (m *Manager) Batches() []BatchStat {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]BatchStat, 0, len(m.batches))
	for _, b := range m.batches {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Updated.Equal(out[j].Updated) {
			return out[i].Rel < out[j].Rel
		}
		return out[i].Updated.Before(out[j].Updated)
	})
	return out
}

// ReserveInit opens a reservation after the §14.3 checks, in one
// critical section: disk first (priority over quota), then quota,
// then the deleting-batch refusal.
func (m *Manager) ReserveInit(owner string, files []FileDecl) (*Reservation, Numbers, error) {
	return m.reserveInit(owner, files, false)
}

// ReserveImplicit is ReserveInit for an upload the web layer
// admits without a client-held session (rc3, rc2 item):
// the reservation is marked implicit so a later session-less
// init can recognize the upload session it belongs to and
// resume it instead of holding the same bytes twice.
func (m *Manager) ReserveImplicit(owner string, files []FileDecl) (*Reservation, Numbers, error) {
	return m.reserveInit(owner, files, true)
}

// IsImplicit reports whether the named reservation exists and
// was opened implicitly (ReserveImplicit).
func (m *Manager) IsImplicit(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reservations[id]
	return ok && r.Implicit
}

func (m *Manager) reserveInit(owner string, files []FileDecl, implicit bool) (*Reservation, Numbers, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var total int64
	seen := map[string]bool{}
	for _, f := range files {
		if f.Size < 0 {
			return nil, Numbers{}, &Refusal{Kind: ErrQuota, Detail: "声明大小不能为负: " + f.Target}
		}
		if seen[f.Target] {
			return nil, Numbers{}, &Refusal{Kind: ErrQuota, Detail: "清单内目标重复: " + f.Target}
		}
		seen[f.Target] = true
		total += f.Size
		if b := BatchOf(f.Target); m.deleting[b] {
			return nil, m.numbersLocked(total), &Refusal{Kind: ErrDeleting, Numbers: m.numbersLocked(total), Detail: b}
		}
	}
	nums := m.numbersLocked(total)
	// Disk check FIRST (§14.3: 优先级高于配额检查）.
	free, dref := m.freeOrRefuse(nums)
	if dref != nil {
		return nil, nums, dref
	}
	if int64(free)-nums.Reserved < total+m.safetyMargin {
		return nil, nums, &Refusal{Kind: ErrDisk, Numbers: nums,
			Detail: fmt.Sprintf("剩余 %d, 未落定预留 %d, 本次 %d, 安全余量 %d", free, nums.Reserved, total, m.safetyMargin)}
	}
	// Quota check.
	if m.limitSet && m.used+nums.Reserved+total > m.limitBytes {
		return nil, nums, &Refusal{Kind: ErrQuota, Numbers: nums,
			Detail: fmt.Sprintf("已用 %d + 预留 %d + 本次 %d 超过上限 %d", m.used, nums.Reserved, total, m.limitBytes)}
	}
	var idb [12]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return nil, nums, err
	}
	r := &Reservation{
		ID:         hex.EncodeToString(idb[:]),
		Owner:      owner,
		Files:      make(map[string]*resFile, len(files)),
		Created:    m.Now(),
		LastActive: m.Now(),
		Implicit:   implicit,
	}
	for _, f := range files {
		r.Files[f.Target] = &resFile{declared: f.Size}
	}
	m.reservations[r.ID] = r
	return r, m.numbersLocked(total), nil
}

// Get returns a reservation by ID.
func (m *Manager) Get(id string) (*Reservation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reservations[id]
	return r, ok
}

// Touch records byte activity on a reservation (chunk arrival),
// resetting its idle expiry.
func (m *Manager) Touch(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.reservations[id]; ok {
		r.LastActive = m.Now()
	}
}

// Declared returns the declared size for one target of a
// reservation (ok=false when the target was never declared —
// post-start additions are refused, §14.3).
func (m *Manager) Declared(id, target string) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reservations[id]
	if !ok {
		return 0, false
	}
	f, ok := r.Files[target]
	if !ok || f.landed || f.dropped {
		return 0, false
	}
	return f.declared, true
}

// Landed converts one file's reservation at its ACTUAL size
// (§14.3: smaller than declared releases the difference; larger is
// refused — the caller aborts the file). It accounts the usage and
// closes the reservation when every file has settled.
func (m *Manager) Landed(id, target string, actual int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reservations[id]
	if !ok {
		return fmt.Errorf("预留会话不存在或已过期")
	}
	f, ok := r.Files[target]
	if !ok {
		return fmt.Errorf("文件不在预留清单内: %s", target)
	}
	if actual > f.declared {
		return fmt.Errorf("实际大小 %d 超过声明大小 %d", actual, f.declared)
	}
	f.landed, f.actual = true, actual
	r.LastActive = m.Now()
	done := true
	for _, x := range r.Files {
		if !x.landed && !x.dropped {
			done = false
		}
	}
	if done {
		delete(m.reservations, id)
	}
	// Account outside the reservation bookkeeping but inside the
	// same manager lock.
	m.used += actual
	b := BatchOf(target)
	bs := m.batches[b]
	bs.Rel = b
	bs.Size += actual
	bs.Updated = m.Now()
	m.batches[b] = bs
	m.gen++
	return m.saveLocked()
}

// Dropped settles one file without landing it (its upload was
// aborted before completion): the declared bytes are released.
func (m *Manager) Dropped(id, target string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reservations[id]
	if !ok {
		return
	}
	if f, ok := r.Files[target]; ok {
		f.dropped = true
	}
	for _, x := range r.Files {
		if !x.landed && !x.dropped {
			return
		}
	}
	delete(m.reservations, id)
}

// AbortReservation releases a whole reservation and returns the
// targets that never landed (the caller aborts their upload
// sessions and removes their temp files).
func (m *Manager) AbortReservation(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reservations[id]
	if !ok {
		return nil
	}
	delete(m.reservations, id)
	var out []string
	for t, f := range r.Files {
		if !f.landed && !f.dropped {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// ExpireIdle releases reservations with no byte activity for the
// configured idle timeout (§14.3), returning them with their
// un-landed targets so the caller can drop the temp files.
func (m *Manager) ExpireIdle() map[string][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Now()
	out := map[string][]string{}
	for id, r := range m.reservations {
		if now.Sub(r.LastActive) >= m.idleTimeout {
			var targets []string
			for t, f := range r.Files {
				if !f.landed && !f.dropped {
					targets = append(targets, t)
				}
			}
			out[id] = targets
			delete(m.reservations, id)
		}
	}
	return out
}

// ActiveForBatch reports whether any live reservation targets the
// batch (a §14.4 delete blocker: 指向该批的进行中上传会话）.
func (m *Manager) ActiveForBatch(batchRel string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.reservations {
		for t := range r.Files {
			if BatchOf(t) == batchRel {
				return true
			}
		}
	}
	return false
}

// ActiveForPrefix reports whether any live reservation targets a
// path at or below prefix (the single-layer delete blocker).
func (m *Manager) ActiveForPrefix(prefix string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.reservations {
		for t := range r.Files {
			if t == prefix || strings.HasPrefix(t, prefix+"/") {
				return true
			}
		}
	}
	return false
}

// MarkDeleting flags a batch as being deleted: new reservations
// into it are refused from this moment (§14.4). Returns false when
// already marked.
func (m *Manager) MarkDeleting(batchRel string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleting[batchRel] {
		return false
	}
	m.deleting[batchRel] = true
	return true
}

// UnmarkDeleting clears the flag (delete failed or finished —
// after a successful delete the batch no longer exists, but the
// flag must still go so a same-named new batch can receive
// uploads).
func (m *Manager) UnmarkDeleting(batchRel string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.deleting, batchRel)
}

// IsDeleting reports the flag.
func (m *Manager) IsDeleting(batchRel string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleting[batchRel]
}

// CheckRestore applies the §14.2 restore quota rule: restoring out
// of the trash counts toward usage again, so it must fit. Returns
// the shortfall in bytes when it does not.
func (m *Manager) CheckRestore(size int64) (shortfall int64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.limitSet {
		return 0, true
	}
	need := m.used + m.outstandingLocked() + size
	if need <= m.limitBytes {
		return 0, true
	}
	return need - m.limitBytes, false
}

// CheckRestoreDisk applies the §14.3 disk watermark to a trash
// restore (R5, M3 review): free bytes minus outstanding
// reservations must cover the restored size plus the safety
// margin — the same formula reservations are admitted under. It
// returns (0, nil) when the restore fits, (shortfall, ErrDisk)
// when the disk is short, and (0, ErrDiskUnknown) when the
// free-space probe itself failed: a failed probe refuses, it
// never silently passes (M3 incremental item).
func (m *Manager) CheckRestoreDisk(size int64) (shortfall int64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	free, ferr := m.FreeBytes()
	if ferr != nil {
		log.Printf("space: 读取磁盘剩余空间失败，回收区恢复按暂时无法确认磁盘空间拒绝: %v", ferr)
		return 0, ErrDiskUnknown
	}
	avail := int64(free) - m.outstandingLocked()
	if avail >= size+m.safetyMargin {
		return 0, nil
	}
	return size + m.safetyMargin - avail, ErrDisk
}

// AddArchive registers a §14.4 archive record.
func (m *Manager) AddArchive(a Archive) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.archives = append(m.archives, a)
	return m.saveLocked()
}

// Archives lists the archive records (newest last).
func (m *Manager) Archives() []Archive {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Archive, len(m.archives))
	copy(out, m.archives)
	return out
}

// TakeArchive removes and returns the archive record for one trash
// session (on restore).
func (m *Manager) TakeArchive(trashSession string) (Archive, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, a := range m.archives {
		if a.TrashSession == trashSession {
			m.archives = append(m.archives[:i], m.archives[i+1:]...)
			_ = m.saveLocked()
			return a, true
		}
	}
	return Archive{}, false
}

// Calibrate walks the storage root and reconciles the counters
// (§14.2): no symlink/junction following, manifest files counted
// (they are ordinary files inside layer dirs), temp files excluded
// (the temp area lives outside the root). A mutation during the
// walk bumps the generation and voids the result with ErrStale.
func (m *Manager) Calibrate() error {
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()

	batches := map[string]BatchStat{}
	var total int64
	root := m.root
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil // never follow links; link itself not counted
		}
		if d.IsDir() {
			rel, rerr := filepath.Rel(root, p)
			if rerr == nil && rel != "." {
				segs := strings.Split(filepath.ToSlash(rel), "/")
				if len(segs) == 2 {
					key := segs[0] + "/" + segs[1]
					if _, ok := batches[key]; !ok {
						batches[key] = BatchStat{Rel: key}
					}
				}
			}
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		total += info.Size()
		key := BatchOf(rel)
		bs := batches[key]
		bs.Rel = key
		bs.Size += info.Size()
		if info.ModTime().After(bs.Updated) {
			bs.Updated = info.ModTime()
		}
		batches[key] = bs
		return nil
	})
	if err != nil {
		return fmt.Errorf("重新统计失败: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen {
		return ErrStale
	}
	m.used = total
	m.batches = batches
	m.gen++
	return m.saveLocked()
}
