package upload

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"version-relay/internal/fsopen"
	"version-relay/internal/store"
	"version-relay/internal/zipseg"
)

// Sessions without a declared file hash ("parts" sessions, plan C1).
//
// The old protocol needs the hash of the whole file before the first
// byte is sent, so the browser reads the file twice and most of the
// time of a local-network upload is hashing. Here every chunk carries
// its own SHA-256, computed while the previous chunk is on the wire:
//
//   - Chunk refuses bytes that do not match their digest, at once,
//     instead of finding out after the whole file;
//   - the digests are kept in the session. A resuming browser compares
//     them with its file, so a changed file is noticed and only the
//     chunks that differ are sent again;
//   - Complete gets the digest of the ordered digest list, which binds
//     order and completeness: together they say as much as the hash of
//     the whole file does.
//
// On top of that a chunk may leave out bytes this server already has
// in an earlier build of the package (plan C2, see Known). The chunk is
// put together first and checked against its digest like any other, so
// nothing about finding the bytes has to be trusted.

var (
	// ErrChunkDigest: the chunk's bytes do not match its digest.
	ErrChunkDigest = errors.New("分块内容与校验值不一致，请重发这一块")
	// ErrReuse: a chunk refers to content the server cannot supply.
	ErrReuse = errors.New("引用的已有内容不可用，请发送完整分块")
)

// InitParts opens (or resumes) a session without a declared file hash.
// modified is the browser's time stamp of the file; it only helps to
// recognise the same file when resuming.
func (m *Manager) InitParts(username, targetRel string, size, modified, chunkSize int64, spaceID string) (*Meta, error) {
	return m.open(username, targetRel, size, "", modified, chunkSize, spaceID)
}

// FindResumableParts is FindResumable for parts sessions.
func (m *Manager) FindResumableParts(username, targetRel string, size, modified int64) (spaceID string, ok bool) {
	return m.findResumable(username, targetRel, size, "", modified)
}

// setSum records chunk index's digest (64 hex characters each).
func (m *Meta) setSum(index int, sum string) {
	if len(m.Sums) != 64*m.TotalChunks {
		m.Sums = strings.Repeat("0", 64*m.TotalChunks)
	}
	m.Sums = m.Sums[:64*index] + sum + m.Sums[64*(index+1):]
}

// listSum is the digest of the ordered chunk digests (raw bytes).
func (m *Meta) listSum() string {
	raw, _ := hex.DecodeString(m.Sums)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// verifyParts reads the temp file, checks every chunk against its
// digest and returns the file's digests. The bitmap can be ahead of the
// disk after a power loss; such chunks are marked missing again, so the
// browser sends just those.
func (m *Manager) verifyParts(sess *session) (Digests, error) {
	meta := &sess.meta
	f, err := os.Open(m.partPath(meta.ID))
	if err != nil {
		return Digests{}, err
	}
	defer f.Close()
	h256, h1, hm5 := sha256.New(), sha1.New(), md5.New()
	buf := make([]byte, min(meta.ChunkSize, max(meta.Size, 1)))
	bits, bad := []byte(meta.Bitmap), 0
	for i := range meta.TotalChunks {
		b := buf[:meta.chunkLen(i)]
		_, err := io.ReadFull(f, b)
		short := err == io.EOF || err == io.ErrUnexpectedEOF // the power loss cut the file
		if err != nil && !short {
			return Digests{}, err
		}
		sum := sha256.Sum256(b)
		if short || hex.EncodeToString(sum[:]) != meta.Sums[64*i:64*(i+1)] {
			bits[i] = '0'
			bad++
			continue
		}
		h256.Write(b)
		h1.Write(b)
		hm5.Write(b)
	}
	if bad > 0 {
		meta.Bitmap = string(bits)
		if err := m.saveMetaLocked(sess); err != nil {
			return Digests{}, err
		}
		return Digests{}, fmt.Errorf("%w：%d 块在服务器上不完整，需要重发", ErrIncomplete, bad)
	}
	return Digests{SHA256: hex.EncodeToString(h256.Sum(nil)), SHA1: hex.EncodeToString(h1.Sum(nil)), MD5: hex.EncodeToString(hm5.Sum(nil))}, nil
}

// --- content the server already has (plan C2) ---

const (
	maxSources    = 4    // earlier files looked at per upload
	maxSourceDirs = 2000 // version folders listed to find them
	// RefSize is the wire size of one reference in a chunk body:
	// offset in the chunk, key number, offset in the member, length
	// (little-endian uint32 each).
	RefSize = 16
)

type knownRef struct {
	src    int   // index in known.paths, -1 = not here
	header int64 // the member's local header in that file
	data   int64 // where its bytes start, once looked up
}

type known struct {
	paths []string
	keys  []zipseg.Key
	refs  []knownRef
}

// Known looks up which of the browser's zip members exist in earlier
// builds of the same package and remembers where. The answer has one
// entry per key.
func (m *Manager) Known(id, username string, keys []zipseg.Key) ([]bool, error) {
	sess, err := m.get(id, username)
	if err != nil {
		return nil, err
	}
	sm := sess.snapshot()
	if sm.SHA256 != "" {
		return nil, fmt.Errorf("%w: 这个上传会话不支持复用已有内容", store.ErrInvalid)
	}
	k := &known{keys: keys, refs: make([]knownRef, len(keys))}
	at := map[zipseg.Key]knownRef{}
	for _, p := range m.earlierBuilds(sm.TargetRel) {
		members, err := listMembers(p)
		if err != nil {
			continue // not a zip, or in use: another file may do
		}
		k.paths = append(k.paths, p)
		for _, mb := range members {
			if _, dup := at[mb.Key]; !dup {
				at[mb.Key] = knownRef{src: len(k.paths) - 1, header: mb.Header}
			}
		}
	}
	have := make([]bool, len(keys))
	for i, key := range keys {
		if r, ok := at[key]; ok {
			k.refs[i], have[i] = r, true
		} else {
			k.refs[i].src = -1
		}
	}
	sess.mu.Lock()
	sess.known = k
	sess.mu.Unlock()
	return have, nil
}

func listMembers(p string) ([]zipseg.Member, error) {
	f, err := fsopen.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return zipseg.List(f, fi.Size())
}

// earlierBuilds returns the files most likely to share content with the
// target: the same package (names compared without their digits) at the
// same place inside the project's other versions, newest first, and the
// file about to be replaced.
func (m *Manager) earlierBuilds(targetRel string) []string {
	segs, err := store.SplitRel(targetRel)
	if err != nil || len(segs) < 2 {
		return nil
	}
	name := segs[len(segs)-1]
	want := nameStem(name)
	dirs := [][]string{segs[:len(segs)-1]}
	if len(segs) >= 5 { // project/batch/type/version/…/file
		inside := segs[4 : len(segs)-1]
		for _, batch := range m.subdirs(segs[:1]) {
			for _, typ := range m.subdirs(batch) {
				for _, ver := range m.subdirs(typ) {
					if len(dirs) < maxSourceDirs {
						dirs = append(dirs, append(ver[:len(ver):len(ver)], inside...))
					}
				}
			}
		}
	}
	type cand struct {
		abs string
		mod time.Time
	}
	var found []cand
	seen := map[string]bool{}
	for _, d := range dirs {
		abs, err := m.st.Resolve(d)
		if err != nil || seen[abs] {
			continue
		}
		seen[abs] = true
		des, err := os.ReadDir(abs)
		if err != nil {
			continue
		}
		for _, de := range des {
			if !de.Type().IsRegular() || nameStem(de.Name()) != want {
				continue
			}
			if fi, err := de.Info(); err == nil {
				found = append(found, cand{filepath.Join(abs, de.Name()), fi.ModTime()})
			}
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].mod.After(found[j].mod) })
	var out []string
	for _, c := range found[:min(len(found), maxSources)] {
		out = append(out, c.abs)
	}
	return out
}

func (m *Manager) subdirs(segs []string) [][]string {
	abs, err := m.st.Resolve(segs)
	if err != nil {
		return nil
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out [][]string
	for _, de := range des {
		if de.IsDir() && !store.IsHidden([]string{de.Name()}) {
			out = append(out, append(segs[:len(segs):len(segs)], de.Name()))
		}
	}
	return out
}

// nameStem is a file name without digits and case, so that
// "app-1.2.war" and "app-1.10.war" compare equal.
func nameStem(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			return -1
		}
		return r
	}, strings.ToLower(name))
}

// ChunkParts stores one chunk that comes with its digest. body starts
// with refs references (RefSize bytes each, ascending, not
// overlapping); the bytes they do not cover follow in order.
func (m *Manager) ChunkParts(id, username string, index int, body []byte, refs int, sum string) (*Meta, error) {
	sess, err := m.get(id, username)
	if err != nil {
		return nil, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	data := body
	if refs > 0 {
		if index < 0 || index >= sess.meta.TotalChunks {
			return nil, fmt.Errorf("%w: 分块序号 %d 越界", store.ErrInvalid, index)
		}
		if data, err = sess.known.assemble(body, refs, sess.meta.chunkLen(index)); err != nil {
			return nil, err
		}
	}
	got := sha256.Sum256(data)
	if hex.EncodeToString(got[:]) != sum {
		return nil, ErrChunkDigest
	}
	return m.storeChunkLocked(sess, index, data, sum)
}

func (k *known) assemble(body []byte, refs int, size int64) ([]byte, error) {
	if k == nil {
		return nil, fmt.Errorf("%w（服务重启过）", ErrReuse)
	}
	if len(body) < refs*RefSize {
		return nil, fmt.Errorf("%w: 分块引用不完整", store.ErrInvalid)
	}
	table, literal := body[:refs*RefSize], bytes.NewReader(body[refs*RefSize:])
	files := map[int]*os.File{}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	out := make([]byte, size)
	pos := int64(0)
	le := binary.LittleEndian
	for ; len(table) > 0; table = table[RefSize:] {
		at, key := int64(le.Uint32(table)), int64(le.Uint32(table[4:]))
		off, n := int64(le.Uint32(table[8:])), int64(le.Uint32(table[12:]))
		if at < pos || at+n > size || key >= int64(len(k.refs)) || k.refs[key].src < 0 || off+n > int64(k.keys[key].CSize) {
			return nil, fmt.Errorf("%w: 分块引用不合法", store.ErrInvalid)
		}
		if _, err := io.ReadFull(literal, out[pos:at]); err != nil {
			return nil, fmt.Errorf("%w: 分块数据长度不符", store.ErrInvalid)
		}
		r := &k.refs[key]
		f := files[r.src]
		if f == nil {
			var err error
			if f, err = fsopen.Open(k.paths[r.src]); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrReuse, err)
			}
			files[r.src] = f
		}
		if r.data == 0 {
			d, err := zipseg.DataOffset(f, r.header)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrReuse, err)
			}
			r.data = d
		}
		if _, err := f.ReadAt(out[at:at+n], r.data+off); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrReuse, err)
		}
		pos = at + n
	}
	if _, err := io.ReadFull(literal, out[pos:]); err != nil || literal.Len() != 0 {
		return nil, fmt.Errorf("%w: 分块数据长度不符", store.ErrInvalid)
	}
	return out, nil
}
