// Package upload implements the chunked, resumable upload protocol of
// plan §4 (write path, login required — the web layer enforces auth).
//
// Fixed points from the plan:
//   - chunks are fixed-size (default 8 MiB, §4.2); a session's progress
//     is a per-chunk bitmap persisted atomically (temp + rename) after
//     every chunk, so a browser refresh or a service restart resumes
//     from the bitmap alone (status endpoint);
//   - chunk payloads land with WriteAt at their offset under the
//     session's own mutex, so concurrent chunks of one upload never
//     corrupt each other;
//   - completion order is fixed (§4.2/§4.3): all chunks present → Sync
//     → full SHA-256 of the temp file compared against the
//     client-declared value → sealed-state re-check under the
//     version-level lock → rename into place. A hash mismatch never
//     lands the file; the temp file is kept for inspection;
//   - landing never assumes an atomic overwrite (§4.3, Windows file
//     locking): an existing target is first moved to the trash area
//     (only after the caller's explicit overwrite confirmation), and
//     any failure in that dance is a 409 conflict with the temp file
//     and bitmap preserved for a later retry;
//   - init refuses with 507 when the temp volume cannot hold the file
//     plus a safety margin (§4.2 disk watermark);
//   - sealed directories reject writes at init and again at complete
//     (TOCTOU double-check). The seal state machine itself is M3; M2
//     codes against the SealChecker hook with a never-sealed default.
package upload

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashman"
	"version-relay/internal/store"
)

// SealChecker reports whether a directory (slash relative path) is
// sealed. M3 supplies the real implementation.
type SealChecker interface {
	IsSealed(dirRel string) bool
}

// CommitGate is the plan-0.8.0 §3 commit-point recheck: at the
// landing (atomic rename) the upload asks the shared lock manager
// whether the target's type layer is frozen. Frozen refuses the
// commit (the caller drops the session temp file — a half file must
// never enter a seal manifest); otherwise the commit registers as
// in-flight until the rename is done, so a seal starting meanwhile
// waits for it instead of racing it. internal/oplock.Manager
// implements this interface.
type CommitGate interface {
	BeginCommit(dirRel string) (release func(), frozen bool)
}

// TypeNameChecker judges a NEW level-3 directory name against the
// plan-0.8.0 §1.1 whitelist (creation only — existing directories
// are never blocked). The web layer wires it to the seal package's
// whitelist; nil disables the check.
type TypeNameChecker func(name string) bool

// NeverSealed is the M2 placeholder: nothing is sealed until M3.
type NeverSealed struct{}

// IsSealed always returns false.
func (NeverSealed) IsSealed(string) bool { return false }

var (
	ErrSessionNotFound = errors.New("上传会话不存在或已过期")
	ErrInsufficient    = errors.New("磁盘空间不足")
	ErrSealed          = errors.New("目标目录已封版，禁止写入")
	ErrHashMismatch    = errors.New("文件 SHA256 与声明值不一致，未落位（临时文件已保留供排查）")
	ErrIncomplete      = errors.New("分块尚未传齐")
	ErrTargetExists    = errors.New("目标文件已存在，需要确认覆盖")
	ErrConflict        = errors.New("落位冲突")
)

// safetyMargin is the free-space headroom init requires on top of the
// declared file size (§4.2 watermark).
const safetyMargin = 64 << 20 // 64 MiB

// Meta is the persisted upload-session state (§4.2).
type Meta struct {
	ID          string    `json:"id"`
	Username    string    `json:"username"`
	TargetRel   string    `json:"target_rel"` // slash path of the final file
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256"` // client-declared, lowercase hex
	ChunkSize   int64     `json:"chunk_size"`
	TotalChunks int       `json:"total_chunks"`
	Bitmap      string    `json:"bitmap"` // one '0'/'1' per chunk
	State       string    `json:"state"`  // "active" | "hash_mismatch"
	CreatedAt   time.Time `json:"created_at"`
	LastActive  time.Time `json:"last_active"`
	// SpaceID links the session to its §14.3 storage reservation
	// ("" = uploaded without a reservation; the web layer then
	// accounts the landed bytes ad hoc).
	SpaceID string `json:"space_id,omitempty"`
	// ExistedAtInit records whether the target file already existed
	// when this session was created (R4, M3 review). A Complete
	// that then fails with ErrTargetExists belongs to the
	// overwrite-confirmation flow — the target was there all along
	// and the client may retry with overwrite=true. A target that
	// appeared only meanwhile is a same-name race: the loser must
	// release its reservation and temp file, never convert into an
	// overwrite of the winner's file.
	ExistedAtInit bool `json:"existed_at_init,omitempty"`
	// Parts sessions only (parts.go; SHA256 is ""): the browser's
	// time stamp of the file and the digest of every received chunk.
	Modified int64  `json:"modified,omitempty"`
	Sums     string `json:"sums,omitempty"`
}

// Received counts completed chunks.
func (m *Meta) Received() int {
	n := 0
	for i := 0; i < len(m.Bitmap); i++ {
		if m.Bitmap[i] == '1' {
			n++
		}
	}
	return n
}

func (m *Meta) chunkLen(index int) int64 {
	start := int64(index) * m.ChunkSize
	end := start + m.ChunkSize
	if end > m.Size {
		end = m.Size
	}
	return end - start
}

// session.meta is written under mu. A Complete holds mu for as long as
// it hashes and lands the file, so readers that only list or match
// sessions use snapshot() instead of waiting (audit A4: they used to
// read meta without any lock). ID, Username, TargetRel, Size, SHA256
// and SpaceID never change after creation.
type session struct {
	meta   Meta
	view   atomic.Pointer[Meta] // copy of meta after the last change
	mu     sync.Mutex
	file   *os.File
	stream *streamHash // nil after a restart: Complete reads again
	known  *known      // reusable content, see Known
}

// publish makes the current meta visible to snapshot. Caller holds mu
// (or owns the session alone).
func (s *session) publish() {
	cp := s.meta
	s.view.Store(&cp)
}

// snapshot is the session state after its last change.
func (s *session) snapshot() Meta {
	if v := s.view.Load(); v != nil {
		return *v
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

// Digests is the digest triple of a landed file (rc5 §11.1). SHA1
// and MD5 are empty when Complete had to read the file again.
type Digests struct{ SHA256, SHA1, MD5 string }

// rereadHash is Complete's full-file hash pass (a variable so tests
// can count the passes).
var rereadHash = hashman.HashFile

// HashSink receives the digests of every landed file.
type HashSink func(rel, abs string, h Digests)

// SetHashSink installs the sink (the web layer files the digests in
// the hash cache for the seal, prechecks and JFrog).
func (m *Manager) SetHashSink(f HashSink) {
	m.mu.Lock()
	m.sink = f
	m.mu.Unlock()
}

// streamHash hashes chunks as they are written, as long as they come
// strictly in order (rc5 §11.1). The three digests run on a goroutine
// of the session, so the chunk response does not wait for them
// (SHA-256 + SHA-1 + MD5 of an 8 MB chunk is about 23 ms of CPU). Any
// other order, a chunk sent twice or a restart (the state lives only
// in memory) turns it off and Complete reads the file again, as
// before. All methods run under the session mutex.
type streamHash struct {
	next  int
	off   bool
	ch    chan []byte
	done  chan struct{}
	res   Digests
	final bool
}

func newStreamHash() *streamHash {
	sh := &streamHash{ch: make(chan []byte, 4), done: make(chan struct{})}
	go func(ch <-chan []byte) {
		h256, h1, hm5 := sha256.New(), sha1.New(), md5.New()
		for b := range ch {
			h256.Write(b)
			h1.Write(b)
			hm5.Write(b)
		}
		sh.res = Digests{
			SHA256: hex.EncodeToString(h256.Sum(nil)),
			SHA1:   hex.EncodeToString(h1.Sum(nil)),
			MD5:    hex.EncodeToString(hm5.Sum(nil)),
		}
		close(sh.done)
	}(sh.ch)
	return sh
}

// stop turns streaming off for good and lets the goroutine end.
func (sh *streamHash) stop() {
	if sh == nil || sh.off {
		return
	}
	sh.off = true
	if !sh.final {
		close(sh.ch)
	}
}

// add takes chunk index's data after it was written successfully. The
// slice is not modified afterwards (each request reads a fresh one).
func (sh *streamHash) add(index int, data []byte) {
	if sh == nil || sh.off {
		return
	}
	// final: a Complete that did not land already took the result, and
	// this chunk may hold other bytes.
	if sh.final || index != sh.next {
		sh.stop()
		return
	}
	sh.ch <- data
	sh.next++
}

// result is the triple when every chunk came in order. It may be asked
// again after a Complete that failed later (overwrite confirmation).
func (sh *streamHash) result(total int) (Digests, bool) {
	if sh == nil || sh.off || sh.next != total {
		sh.stop()
		return Digests{}, false
	}
	if !sh.final {
		sh.final = true
		close(sh.ch)
	}
	<-sh.done
	return sh.res, true
}

// Manager owns all upload sessions under the temp directory.
type Manager struct {
	tmpDir       string
	trashDir     string
	st           *store.Store
	seal         SealChecker
	manifestName string

	// gate and typeName are plan-0.8.0 hooks, installed by the
	// wiring layer via SetCommitGate / SetTypeNameChecker.
	gate     CommitGate
	typeName TypeNameChecker

	mu       sync.Mutex
	sessions map[string]*session
	locks    *keyedMutex
	sink     HashSink
}

// SetCommitGate installs the §3 commit-point gate.
func (m *Manager) SetCommitGate(g CommitGate) { m.gate = g }

// SetTypeNameChecker installs the §1.1 creation whitelist.
func (m *Manager) SetTypeNameChecker(f TypeNameChecker) { m.typeName = f }

// New builds a Manager and recovers live sessions from tmpDir (service
// restart keeps resumable uploads, §4.2/T18). Sessions idle past the
// TTL and orphan temp files are removed by CleanupExpired.
func New(tmpDir, trashDir string, st *store.Store, seal SealChecker, manifestName string) (*Manager, error) {
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建上传临时目录失败: %w", err)
	}
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建回收区目录失败: %w", err)
	}
	if seal == nil {
		seal = NeverSealed{}
	}
	m := &Manager{
		tmpDir: tmpDir, trashDir: trashDir, st: st, seal: seal,
		manifestName: manifestName,
		sessions:     map[string]*session{},
		locks:        newKeyedMutex(),
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("读取上传临时目录失败: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(tmpDir, name))
		if err != nil {
			continue
		}
		var meta Meta
		if err := json.Unmarshal(data, &meta); err != nil || !validID(meta.ID) {
			continue
		}
		f, err := os.OpenFile(m.partPath(meta.ID), os.O_RDWR, 0o644)
		if err != nil {
			continue // temp data gone; the session is unrecoverable
		}
		sess := &session{meta: meta, file: f}
		sess.publish()
		m.sessions[meta.ID] = sess
	}
	return m, nil
}

var idRe = regexp.MustCompile(`^[a-f0-9]{32}$`)

func validID(id string) bool { return idRe.MatchString(id) }

func (m *Manager) partPath(id string) string { return filepath.Join(m.tmpDir, id+".part") }
func (m *Manager) metaPath(id string) string { return filepath.Join(m.tmpDir, id+".json") }

// saveMetaLocked persists the session meta atomically (temp + rename).
// Caller holds the session mutex.
func (m *Manager) saveMetaLocked(sess *session) error {
	sess.publish()
	data, err := json.MarshalIndent(&sess.meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.metaPath(sess.meta.ID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("写上传会话元数据失败: %w", err)
	}
	if err := atomicfile.ReplaceNoSync(tmp, m.metaPath(sess.meta.ID)); err != nil {
		return fmt.Errorf("替换上传会话元数据失败: %w", err)
	}
	return nil
}

func (m *Manager) get(id, username string) (*session, error) {
	if !validID(id) {
		return nil, ErrSessionNotFound
	}
	m.mu.Lock()
	sess, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok || sess.meta.Username != username {
		// Ownership is not leaked: other users' sessions look absent.
		return nil, ErrSessionNotFound
	}
	return sess, nil
}

// dirOf returns the slash directory part of a slash file path.
func dirOf(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
}

// versionKey identifies the version-level lock scope (§4.2): the
// four-level version directory (§8.0) when the path is that deep,
// otherwise the target directory itself.
func versionKey(dirRel string) string {
	if dirRel == "" {
		return ""
	}
	segs := strings.Split(dirRel, "/")
	if len(segs) > 4 {
		segs = segs[:4]
	}
	return strings.Join(segs, "/")
}

// Init opens (or resumes) an upload session.
func (m *Manager) Init(username, targetRel string, size int64, sha256Hex string, chunkSize int64, spaceID string) (*Meta, error) {
	sha256Hex = strings.ToLower(strings.TrimSpace(sha256Hex))
	if len(sha256Hex) != 64 {
		return nil, fmt.Errorf("%w: SHA256 声明值必须是 64 位十六进制", store.ErrInvalid)
	}
	if _, err := hex.DecodeString(sha256Hex); err != nil {
		return nil, fmt.Errorf("%w: SHA256 声明值必须是 64 位十六进制", store.ErrInvalid)
	}
	return m.open(username, targetRel, size, sha256Hex, 0, chunkSize, spaceID)
}

func (m *Manager) open(username, targetRel string, size int64, sha256Hex string, modified, chunkSize int64, spaceID string) (*Meta, error) {
	if size < 0 {
		return nil, fmt.Errorf("%w: 文件大小不能为负", store.ErrInvalid)
	}
	segs, err := store.SplitRel(targetRel)
	if err != nil {
		return nil, err
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("%w: 上传目标必须是文件路径", store.ErrInvalid)
	}
	if store.IsHidden(segs) {
		return nil, store.ErrNotFound
	}
	if segs[len(segs)-1] == m.manifestName {
		return nil, fmt.Errorf("%w: 清单文件 %s 不允许经上传覆盖", store.ErrInvalid, m.manifestName)
	}
	if chunkSize <= 0 {
		return nil, fmt.Errorf("%w: 分块大小不合法", store.ErrInvalid)
	}

	// Resume: an identical live session (same user/target/size/hash)
	// continues where it left off (§4.2).
	m.mu.Lock()
	for _, sess := range m.sessions {
		sm := sess.snapshot()
		if sm.Username == username && sm.TargetRel == targetRel &&
			sm.Size == size && sm.SHA256 == sha256Hex && sm.Modified == modified && sm.State == "active" &&
			sm.SpaceID == spaceID {
			cp := sm
			m.mu.Unlock()
			return &cp, nil
		}
	}
	m.mu.Unlock()

	dirRel := dirOf(targetRel)
	unlock := m.locks.Lock(versionKey(dirRel))
	sealed := m.seal.IsSealed(dirRel)
	unlock()
	if sealed {
		return nil, fmt.Errorf("%w: %s", ErrSealed, dirRel)
	}

	// R4: snapshot whether the target already exists, so a later
	// ErrTargetExists can be told apart (overwrite confirmation vs
	// same-name race). A resolve failure simply reads as "not
	// there"; Complete re-checks under the commit lock anyway.
	existedAtInit := false
	if abs, rerr := m.st.Resolve(segs); rerr == nil {
		if _, serr := os.Stat(abs); serr == nil {
			existedAtInit = true
		}
	}

	// Disk watermark (§4.2): the temp volume must hold the whole file
	// plus the safety margin before a session is created.
	free, err := FreeSpace(m.tmpDir)
	if err != nil {
		return nil, fmt.Errorf("检查磁盘空间失败: %w", err)
	}
	if free < uint64(size)+safetyMargin {
		return nil, fmt.Errorf("%w: 临时区可用空间 %d 字节，文件需 %d 字节并保留 %d 字节安全余量",
			ErrInsufficient, free, size, safetyMargin)
	}

	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, fmt.Errorf("生成上传会话 ID 失败: %w", err)
	}
	id := hex.EncodeToString(idBytes)
	total := 0
	if size > 0 {
		total = int((size + chunkSize - 1) / chunkSize)
	}
	sess := &session{meta: Meta{
		ID: id, Username: username, TargetRel: targetRel,
		Size: size, SHA256: sha256Hex, ChunkSize: chunkSize,
		TotalChunks: total, Bitmap: strings.Repeat("0", total),
		State: "active", CreatedAt: time.Now(), LastActive: time.Now(),
		SpaceID: spaceID, ExistedAtInit: existedAtInit, Modified: modified,
	}}
	f, err := os.OpenFile(m.partPath(id), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("创建上传临时文件失败: %w", err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		os.Remove(m.partPath(id))
		return nil, fmt.Errorf("预分配上传临时文件失败: %w", err)
	}
	sess.file = f
	if err := m.saveMetaLocked(sess); err != nil {
		f.Close()
		os.Remove(m.partPath(id))
		return nil, err
	}
	sess.stream = newStreamHash()
	m.mu.Lock()
	m.sessions[id] = sess
	m.mu.Unlock()
	cp := sess.meta
	return &cp, nil
}

// Status returns a copy of the session meta (the resume bitmap source).
// FindResumable reports the SpaceID of the live session an
// Init with the same (user, target, size, hash) would resume
// (§4.2), without creating or touching anything. ok is false
// when no such session exists. The web layer uses it to reuse
// an implicit §14.3 reservation on a session-less retry
// instead of holding the same bytes twice (rc3).
func (m *Manager) FindResumable(username, targetRel string, size int64, sha256Hex string) (spaceID string, ok bool) {
	return m.findResumable(username, targetRel, size, strings.ToLower(strings.TrimSpace(sha256Hex)), 0)
}

func (m *Manager) findResumable(username, targetRel string, size int64, sha256Hex string, modified int64) (spaceID string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sess := range m.sessions {
		sm := sess.snapshot()
		if sm.Username == username && sm.TargetRel == targetRel &&
			sm.Size == size && sm.SHA256 == sha256Hex && sm.Modified == modified && sm.State == "active" {
			return sm.SpaceID, true
		}
	}
	return "", false
}

func (m *Manager) Status(id, username string) (*Meta, error) {
	sess, err := m.get(id, username)
	if err != nil {
		return nil, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	cp := sess.meta
	return &cp, nil
}

// Chunk stores one chunk at its bitmap position.
func (m *Manager) Chunk(id, username string, index int, data []byte) (*Meta, error) {
	sess, err := m.get(id, username)
	if err != nil {
		return nil, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.meta.SHA256 == "" {
		return nil, fmt.Errorf("%w: 这个上传会话的分块必须带校验值", store.ErrInvalid)
	}
	return m.storeChunkLocked(sess, index, data, "")
}

func (m *Manager) storeChunkLocked(sess *session, index int, data []byte, sum string) (*Meta, error) {
	meta := &sess.meta
	if meta.State != "active" {
		return nil, fmt.Errorf("%w: 会话状态为 %s，不能继续上传", ErrConflict, meta.State)
	}
	if sess.file == nil { // a failed Complete attempt closed it pre-rename
		f, err := os.OpenFile(m.partPath(meta.ID), os.O_RDWR, 0o644)
		if err != nil {
			return nil, fmt.Errorf("重开上传临时文件失败: %w", err)
		}
		sess.file = f
	}
	if index < 0 || index >= meta.TotalChunks {
		return nil, fmt.Errorf("%w: 分块序号 %d 越界（共 %d 块）", store.ErrInvalid, index, meta.TotalChunks)
	}
	if want := meta.chunkLen(index); int64(len(data)) != want {
		return nil, fmt.Errorf("%w: 第 %d 块大小应为 %d 字节，实际 %d 字节", store.ErrInvalid, index, want, len(data))
	}
	if _, err := sess.file.WriteAt(data, int64(index)*meta.ChunkSize); err != nil {
		sess.stream.stop()
		return nil, fmt.Errorf("写上传临时文件失败: %w", err)
	}
	sess.stream.add(index, data)
	b := []byte(meta.Bitmap)
	b[index] = '1'
	meta.Bitmap = string(b)
	if sum != "" {
		meta.setSum(index, sum)
	}
	meta.LastActive = time.Now()
	if err := m.saveMetaLocked(sess); err != nil {
		return nil, err
	}
	cp := *meta
	return &cp, nil
}

// Complete verifies and lands the file (§4.2/§4.3 fixed order). With
// overwrite=false an existing target yields ErrTargetExists so the UI
// can ask the user first; with overwrite=true the old file is backed up
// to the trash area before the rename.
// ReplaceInfo describes a landing that replaced an existing
// file (M5, R4): the old file was moved into the
// trash area under Session (a "<ts>-<id8>" directory below the
// trash root, holding the file at its original relative path) and
// was OldSize bytes. The web layer registers the session in the
// trash index with a 「由 <姓名> 替换」 note, migrates the old
// file's uploader metadata to the trash key and audits a 「替换」
// action; the file stays restorable like any deletion.
type ReplaceInfo struct {
	Session string
	OldSize int64
}

// Complete lands a fully received session (see completeWithInfo).
func (m *Manager) Complete(id, username string, overwrite bool) (string, error) {
	landed, _, err := m.completeWithInfo(id, username, "", overwrite)
	return landed, err
}

// CompleteWithInfo is Complete plus the replacement bookkeeping
// for overwrite landings (nil *ReplaceInfo when nothing was
// replaced).
func (m *Manager) CompleteWithInfo(id, username string, overwrite bool) (string, *ReplaceInfo, error) {
	return m.completeWithInfo(id, username, "", overwrite)
}

// CompleteParts lands a parts session; listSum is the digest of the
// ordered chunk digests.
func (m *Manager) CompleteParts(id, username, listSum string, overwrite bool) (string, *ReplaceInfo, error) {
	return m.completeWithInfo(id, username, listSum, overwrite)
}

func (m *Manager) completeWithInfo(id, username, listSum string, overwrite bool) (string, *ReplaceInfo, error) {
	var rep *ReplaceInfo
	sess, err := m.get(id, username)
	if err != nil {
		return "", nil, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	meta := &sess.meta
	if sess.file == nil { // a previous Complete attempt closed it pre-rename
		f, err := os.OpenFile(m.partPath(meta.ID), os.O_RDWR, 0o644)
		if err != nil {
			return "", nil, fmt.Errorf("重开上传临时文件失败: %w", err)
		}
		sess.file = f
	}
	if meta.Received() != meta.TotalChunks {
		return "", nil, fmt.Errorf("%w：已收到 %d/%d 块", ErrIncomplete, meta.Received(), meta.TotalChunks)
	}
	// Fixed order: Sync → full hash → compare (§4.2). The hash pass uses
	// its own read handle; the write handle stays open so a 409 below
	// (overwrite confirmation, landing conflict) can simply be retried.
	if err := sess.file.Sync(); err != nil {
		return "", nil, fmt.Errorf("刷盘失败: %w", err)
	}
	// rc5 §11.1: chunks that all came in order were hashed while
	// they were written; otherwise read the file once more.
	dg, streamed := sess.stream.result(meta.TotalChunks)
	parts := meta.SHA256 == ""
	if parts && listSum != meta.listSum() {
		// Not the file the received chunks came from. Nothing is lost:
		// the browser compares the chunk list and sends what differs.
		return "", nil, ErrHashMismatch
	}
	if !streamed && parts {
		if dg, err = m.verifyParts(sess); err != nil {
			return "", nil, err
		}
	} else if !streamed {
		sum, err := rereadHash(m.partPath(meta.ID))
		if err != nil {
			return "", nil, fmt.Errorf("计算临时文件哈希失败: %w", err)
		}
		dg = Digests{SHA256: sum}
	}
	if !parts && dg.SHA256 != meta.SHA256 {
		meta.State = "hash_mismatch"
		meta.LastActive = time.Now()
		_ = m.saveMetaLocked(sess)
		return "", nil, ErrHashMismatch
	}

	segs, err := store.SplitRel(meta.TargetRel)
	if err != nil {
		return "", nil, err
	}
	dirRel := dirOf(meta.TargetRel)
	unlock := m.locks.Lock(versionKey(dirRel))
	defer unlock()
	if m.seal.IsSealed(dirRel) {
		return "", nil, fmt.Errorf("%w: %s", ErrSealed, dirRel)
	}
	// §1.1 whitelist at CREATION time: if landing this file would
	// create a new level-3 directory, its name must be 正式版本 or
	// 功能版本. Existing directories are never blocked here (the
	// checker runs only for a segment that does not exist yet).
	if m.typeName != nil && len(segs) >= 3 {
		thirdAbs, err := m.st.Resolve(segs[:3])
		if err != nil {
			return "", nil, err
		}
		if _, err := os.Stat(thirdAbs); os.IsNotExist(err) && !m.typeName(segs[2]) {
			return "", nil, fmt.Errorf("%w: 第 3 级目录名必须是「正式版本」或「功能版本」，不能新建 %q", store.ErrInvalid, segs[2])
		}
	}
	// §3 commit point: re-check the freeze through the shared lock
	// manager and register this landing as in-flight until the
	// rename below is done. A layer that entered sealing after the
	// IsSealed check above refuses the commit here — the session's
	// temp data never lands (it expires unlanded or is aborted), so
	// no half file can enter the manifest.
	if m.gate != nil {
		release, frozen := m.gate.BeginCommit(dirRel)
		if frozen {
			return "", nil, fmt.Errorf("%w: %s（封版已开始，落位被拒绝）", ErrSealed, dirRel)
		}
		defer release()
	}
	if err := m.checkCaseCollisions(segs); err != nil {
		return "", nil, err
	}
	parentSegs := segs[:len(segs)-1]
	parentAbs, err := m.st.Resolve(parentSegs)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(parentAbs, 0o755); err != nil {
		return "", nil, fmt.Errorf("创建目标目录失败: %w", err)
	}
	// Re-resolve now that the parent exists, so reparse checks apply to
	// the final components too.
	parentAbs, err = m.st.Resolve(parentSegs)
	if err != nil {
		return "", nil, err
	}
	targetAbs := filepath.Join(parentAbs, segs[len(segs)-1])

	if fi, err := os.Lstat(targetAbs); err == nil {
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return "", nil, fmt.Errorf("%w: 目标路径已存在且不是普通文件", ErrConflict)
		}
		if !overwrite {
			return "", nil, ErrTargetExists
		}
		// Back the old file up to the trash area before touching it
		// (§4.3: a mistaken overwrite must be recoverable).
		repSession := time.Now().Format("20060102-150405") + "-" + meta.ID[:8]
		trashAbs := filepath.Join(m.trashDir,
			repSession,
			filepath.FromSlash(meta.TargetRel))
		if err := os.MkdirAll(filepath.Dir(trashAbs), 0o755); err != nil {
			return "", nil, fmt.Errorf("创建回收区目录失败: %w", err)
		}
		if err := moveFile(targetAbs, trashAbs); err != nil {
			removeEmptyTree(filepath.Join(m.trashDir, repSession)) // nothing was moved
			return "", nil, fmt.Errorf("%w: 备份旧文件失败（目标可能正被占用）: %v", ErrConflict, err)
		}
		rep = &ReplaceInfo{Session: repSession, OldSize: fi.Size()}
	} else if !os.IsNotExist(err) {
		return "", nil, fmt.Errorf("检查目标文件失败: %w", err)
	}

	// Close before the rename: Windows refuses to rename a file whose
	// handle lacks delete sharing in some configurations; a failed
	// rename reopens the handle on the next Complete attempt.
	sess.file.Close()
	sess.file = nil
	if err := commitRename(m.partPath(meta.ID), targetAbs); err != nil {
		if rep == nil {
			return "", nil, fmt.Errorf("%w: 落位重命名失败（目标可能正被占用），临时文件已保留: %v", ErrConflict, err)
		}
		// Audit A2: put the old file back; a failed replacement must
		// leave the version as it was.
		trashAbs := filepath.Join(m.trashDir, rep.Session, filepath.FromSlash(meta.TargetRel))
		if uerr := undoMove(trashAbs, targetAbs); uerr != nil {
			// The caller registers the trash session (rep), so the old
			// file is listed and restorable.
			return "", rep, fmt.Errorf("%w: 新文件落位失败，旧文件也没能放回原位，已保留在回收区 %s，可从那里恢复: %v", ErrConflict, rep.Session, err)
		}
		removeEmptyTree(filepath.Join(m.trashDir, rep.Session))
		return "", nil, fmt.Errorf("%w: 新文件落位失败（目标可能正被占用），旧文件已放回原位，临时文件已保留: %v", ErrConflict, err)
	}
	os.Remove(m.metaPath(meta.ID))
	m.mu.Lock()
	delete(m.sessions, meta.ID)
	sink := m.sink
	m.mu.Unlock()
	if sink != nil {
		sink(meta.TargetRel, targetAbs, dg)
	}
	return meta.TargetRel, rep, nil
}

// commitRename moves the finished temp file into place, riding out the
// short locks a virus scanner takes on fresh files; undoMove brings a
// replaced file back. Seams for fault-injection tests.
var (
	commitRename = atomicfile.ReplaceNoSync // the data was flushed before hashing
	undoMove     = moveBack
)

func moveBack(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return errors.New("原位置已有文件")
	}
	if err := atomicfile.ReplaceNoSync(from, to); err == nil {
		return nil
	}
	return moveFile(from, to) // the trash area may be on another drive
}

// removeEmptyTree removes dir and its subdirectories only as far as
// they are empty; a file in there stays.
func removeEmptyTree(dir string) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range des {
		if de.IsDir() {
			removeEmptyTree(filepath.Join(dir, de.Name()))
		}
	}
	_ = os.Remove(dir)
}

// Close releases every live session's temp-file handle WITHOUT
// discarding any session: meta and .part stay on disk untouched, so
// a later New over the same tmpDir recovers the sessions exactly
// like a service restart (§4.2), and even within this Manager the
// next Chunk/Complete lazily reopens the handle (both already handle
// a nil sess.file). Close exists because on Windows an open handle
// blocks deletion of the file — before this method the Manager had
// NO shutdown path at all: Server.Close stopped the cleanup loop
// and flushed login sessions but never let go of upload handles, so
// any session still active at shutdown kept its .part locked until
// process exit (Windows CI run 45382354960: upload/web tests could
// not remove their temp dirs, "being used by another process").
func (m *Manager) Close() {
	m.mu.Lock()
	sessions := make([]*session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		sessions = append(sessions, sess)
	}
	m.mu.Unlock()
	for _, sess := range sessions {
		sess.mu.Lock()
		if sess.file != nil {
			sess.file.Close()
			sess.file = nil
		}
		sess.stream.stop()
		sess.mu.Unlock()
	}
}

// Abort discards a session and its temp data.
func (m *Manager) Abort(id, username string) error {
	sess, err := m.get(id, username)
	if err != nil {
		return err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.file != nil {
		sess.file.Close()
		sess.file = nil
	}
	sess.stream.stop()
	os.Remove(m.partPath(id))
	os.Remove(m.metaPath(id))
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
	return nil
}

// AbortBySpaceID aborts every session linked to one §14.3 storage
// reservation (reservation aborted or expired): their temp files
// are removed. Returns the aborted sessions' target paths.
func (m *Manager) AbortBySpaceID(spaceID string) []string {
	if spaceID == "" {
		return nil
	}
	m.mu.Lock()
	var ids []string
	usersByID := map[string]string{}
	for id, sess := range m.sessions {
		if sess.meta.SpaceID == spaceID {
			ids = append(ids, id)
			usersByID[id] = sess.meta.Username
		}
	}
	m.mu.Unlock()
	var targets []string
	for _, id := range ids {
		if meta, err := m.Status(id, usersByID[id]); err == nil {
			targets = append(targets, meta.TargetRel)
		}
		_ = m.Abort(id, usersByID[id])
	}
	return targets
}

// TempExists reports whether the session's partial file is still
// on disk (0.8.2 Q3-2: a session whose temp file was cleaned up
// out from under it can no longer be resumed, even while its
// meta survives).
func (m *Manager) TempExists(id string) bool {
	_, err := os.Stat(m.partPath(id))
	return err == nil
}

// ListUnfinished returns the caller's own sessions that can still
// be resumed (0.8.2, Q3): state "active" and idle less
// than ttl. Sessions in "hash_mismatch" are NOT resumable — their
// temp file is kept for investigation, not for continuation — so
// they are excluded here. Expired sessions are dropped by the
// cleanup loop, not by this read. Sorted by LastActive, newest
// first; the capsule only needs the count, the drawer the list.
func (m *Manager) ListUnfinished(username string, now time.Time, ttl time.Duration) []Meta {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Meta
	for _, sess := range m.sessions {
		sm := sess.snapshot()
		if sm.Username != username || sm.State != "active" || now.Sub(sm.LastActive) > ttl {
			continue
		}
		out = append(out, sm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastActive.After(out[j].LastActive) })
	return out
}

// CleanupExpired removes sessions idle past ttl and orphan temp files
// left by crashes (§4.2). Returns how many entries were removed.
func (m *Manager) CleanupExpired(now time.Time, ttl time.Duration) int {
	removed := 0
	m.mu.Lock()
	var stale []*session
	for id, sess := range m.sessions {
		if now.Sub(sess.snapshot().LastActive) > ttl {
			stale = append(stale, sess)
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()
	for _, sess := range stale {
		sess.mu.Lock()
		if sess.file != nil {
			sess.file.Close()
			sess.file = nil
		}
		sess.stream.stop()
		os.Remove(m.partPath(sess.meta.ID))
		os.Remove(m.metaPath(sess.meta.ID))
		sess.mu.Unlock()
		removed++
	}
	// Orphans: temp files with no live session (crash leftovers).
	entries, err := os.ReadDir(m.tmpDir)
	if err != nil {
		return removed
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".part") && !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".part"), ".json")
		m.mu.Lock()
		_, live := m.sessions[id]
		m.mu.Unlock()
		if live {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > ttl {
			if os.Remove(filepath.Join(m.tmpDir, name)) == nil {
				removed++
			}
		}
	}
	return removed
}

// checkCaseCollisions enforces §4.4.7: a path segment that would be
// created must not differ only in case from an existing sibling
// (Windows filesystems are case-insensitive; a case-variant is the same
// directory wearing a disguise).
func (m *Manager) checkCaseCollisions(segs []string) error {
	cur := m.st.Root()
	for _, seg := range segs {
		entries, err := os.ReadDir(cur)
		if err != nil {
			return nil // deeper levels do not exist yet; nothing to collide with
		}
		found := false
		for _, e := range entries {
			if e.Name() == seg {
				found = true
				cur = filepath.Join(cur, seg)
				break
			}
			if strings.EqualFold(e.Name(), seg) {
				return fmt.Errorf("%w: 路径段 %q 与已有条目 %q 仅大小写不同", ErrConflict, seg, e.Name())
			}
		}
		if !found {
			return nil
		}
	}
	return nil
}

// moveFile renames, falling back to copy+remove across volumes (the
// trash area may live on a different drive than the storage root).
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		in.Close()
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		in.Close()
		os.Remove(dst)
		return err
	}
	// The source goes next: the copy must be on the disk by then.
	err = out.Sync()
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = atomicfile.SyncDir(filepath.Dir(dst))
	}
	if err != nil {
		in.Close()
		os.Remove(dst)
		return err
	}
	// Close the source before removing it: Windows refuses to delete a
	// file that is still open. If the source cannot be removed, drop
	// the copy so the file exists exactly once (still at src).
	in.Close()
	if err := os.Remove(src); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// MoveFile lands a file of an API ingest, whose contents were flushed
// before: when it returns, the file is at dst for good, and one that did
// not arrive whole is never left there. The caller holds LockVersion and
// knows that dst is free.
func MoveFile(src, dst string) error {
	err := renameDurableFn(src, dst)
	if errors.Is(err, errCrossDevice) {
		return moveFile(src, dst)
	}
	return err
}

// LockVersion takes the lock under which browser uploads land in the
// version folder dirRel is in or below.
func (m *Manager) LockVersion(dirRel string) (unlock func()) {
	return m.locks.Lock(versionKey(dirRel))
}

// keyedMutex is a refcounted per-key mutex (version-level locks, §4.2).
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*refMutex
}

type refMutex struct {
	mu   sync.Mutex
	refs int
}

func newKeyedMutex() *keyedMutex { return &keyedMutex{m: map[string]*refMutex{}} }

// Lock takes the lock for key and returns the unlock function.
func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	rm, ok := k.m[key]
	if !ok {
		rm = &refMutex{}
		k.m[key] = rm
	}
	rm.refs++
	k.mu.Unlock()
	rm.mu.Lock()
	return func() {
		rm.mu.Unlock()
		k.mu.Lock()
		rm.refs--
		if rm.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
