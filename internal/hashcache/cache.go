// Package hashcache is the SHA256 cache of plan §6.4: it serves the
// everyday paths (browse-page hash display, on-demand manifests for
// unsealed directories) so repeated operations over a large directory
// do not re-read every byte from disk.
//
// The cache key binds a hash to the file's identity: relative path +
// size + mtime (nanoseconds) + file ID + change time (NTFS ChangeTime
// on Windows where obtainable, inode ctime on unix — see the per-OS
// fileIdentity). All key fields must match exactly for a hit; anything
// else recomputes and refills.
//
// Trust boundary (§6.4/§6.5, stated plainly): a file whose content
// changed while every key field stayed identical would defeat this
// cache. That was first accepted for the display/on-demand layer only.
// rc5 §11.2 lets the seal take a file's digests from here too, but only
// through LookupID with a real change time (identity.go) and with the
// seal's own second-pass identity check; "校验完整性" (VerifyLayer)
// still recomputes everything.
//
// One concrete way every field can stay identical on Windows: the
// change stamp is the NTFS ChangeTime, whose values come from the
// system clock and so advance only at the timer interval (up to
// ~15.6 ms). A same-size rewrite with the mtime rolled back,
// completed inside a single interval, reproduces the identical key
// and is served the stale hash. The risk window is exactly that —
// sub-interval, same-size, mtime forged back; any later change to
// the file re-keys and corrects the entry. No cheap key field closes
// it (the NTFS USN needs a volume handle with admin rights, which
// the ordinary service account must not have), so the bound is
// documented here and in plan §10.5 rather than engineered around.
// (Root-caused 2026-11-24: identical code passed Windows CI runs
// 45383479549 / 45385832209 and failed 45388250172 / 45392670390 on
// this test — a tick-boundary coin flip, not a logic error.) Storage is a self-rolled append-log JSON-lines file
// (<data_dir>/hashcache.db): the plan left the KV choice to development
// time (bbolt or a hand-rolled append-log KV); the append-log keeps the
// dependency surface at zero and a corrupt line costs one entry, never
// the whole cache.
package hashcache

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashman"
)

// key is the full cache identity of one file version.
type key struct {
	Rel         string `json:"rel"`
	Size        int64  `json:"size"`
	MtimeNanos  int64  `json:"mtime_ns"`
	FileID      uint64 `json:"file_id"`
	ChangeNanos int64  `json:"change_ns"`
}

type record struct {
	key
	Hash string `json:"hash"`
	// SHA1/MD5 ride along on records written by Hashes() (0.8.1,
	// the JFrog remote-comparison backfill needs
	// all three digests of the same file version). Older lines
	// lack them and simply miss on the Hashes() path.
	SHA1 string `json:"sha1,omitempty"`
	MD5  string `json:"md5,omitempty"`
}

// Hashes is the digest triple of one file version.
type Hashes struct {
	SHA256 string
	SHA1   string
	MD5    string
}

// Cache is a mutex-guarded in-memory map backed by the append log.
type Cache struct {
	path string

	mu      sync.Mutex
	entries map[key]string
	triples map[key]Hashes
	appends int // lines appended since load / last compaction
	hits    int
	misses  int
}

// compactAfter bounds the append log before a full rewrite.
const compactAfter = 4096

// Open loads (or lazily creates) the cache file at path. Unparseable
// lines are skipped: a damaged log degrades to cache misses, never to
// wrong hashes.
func Open(path string) (*Cache, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建哈希缓存目录失败: %w", err)
	}
	c := &Cache{path: path, entries: map[key]string{}, triples: map[key]Hashes{}}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return nil, fmt.Errorf("打开哈希缓存 %s 失败: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var rec record
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil || rec.Hash == "" {
			continue
		}
		c.entries[rec.key] = rec.Hash
		if rec.SHA1 != "" && rec.MD5 != "" {
			c.triples[rec.key] = Hashes{SHA256: rec.Hash, SHA1: rec.SHA1, MD5: rec.MD5}
		}
	}
	return c, nil
}

// keyFor stats abs and builds its current cache identity.
func keyFor(abs, rel string) (key, error) {
	fi, err := os.Stat(abs)
	if err != nil {
		return key{}, err
	}
	fid, change := fileIdentity(abs, fi)
	return key{
		Rel:         rel,
		Size:        fi.Size(),
		MtimeNanos:  fi.ModTime().UnixNano(),
		FileID:      fid,
		ChangeNanos: change,
	}, nil
}

// Hash returns the SHA256 of the file at abs, using the cache when the
// file's identity is unchanged and recomputing (then refilling) when
// it is not. rel is the slash path the entry is filed under.
func (c *Cache) Hash(abs, rel string) (string, error) {
	k, err := keyFor(abs, rel)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	if sum, ok := c.entries[k]; ok {
		c.hits++
		c.mu.Unlock()
		return sum, nil
	}
	c.misses++
	c.mu.Unlock()

	sum, err := hashman.HashFile(abs)
	if err != nil {
		return "", err
	}
	// The file may have changed while it was being hashed; only file
	// the result if the identity is still the one we keyed on.
	k2, err := keyFor(abs, rel)
	if err == nil && k2 == k {
		c.mu.Lock()
		c.entries[k] = sum
		c.appendLocked(record{key: k, Hash: sum})
		c.mu.Unlock()
	}
	return sum, nil
}

// Hashes returns the SHA256+SHA1+MD5 triple of the file at abs,
// using the cache when the file's identity is unchanged and
// recomputing all three in ONE read pass (then refilling) when it
// is not. Same trust boundary as Hash(): the seal/verify paths
// never consult this cache; it serves the JFrog precheck backfill
// of pre-0.8.1 layers, where every
// computed SHA256 is still verified against the seal manifest
// before the SHA1/MD5 are trusted for remote comparison.
func (c *Cache) Hashes(abs, rel string) (Hashes, error) {
	k, err := keyFor(abs, rel)
	if err != nil {
		return Hashes{}, err
	}
	c.mu.Lock()
	if h, ok := c.triples[k]; ok {
		c.hits++
		c.mu.Unlock()
		return h, nil
	}
	c.misses++
	c.mu.Unlock()

	s256, s1, smd5, err := hashman.HashFileMulti(abs)
	if err != nil {
		return Hashes{}, err
	}
	h := Hashes{SHA256: s256, SHA1: s1, MD5: smd5}
	k2, err := keyFor(abs, rel)
	if err == nil && k2 == k {
		c.mu.Lock()
		c.entries[k] = s256
		c.triples[k] = h
		c.appendLocked(record{key: k, Hash: s256, SHA1: s1, MD5: smd5})
		c.mu.Unlock()
	}
	return h, nil
}

// appendLocked adds one line to the log, compacting when it grows too
// long. Caller holds mu. Persistence failures are non-fatal: the
// in-memory entry still serves this process.
func (c *Cache) appendLocked(rec record) {
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	if _, err := f.Write(append(line, '\n')); err == nil {
		c.appends++
	}
	f.Close()
	if c.appends > compactAfter {
		c.compactLocked()
	}
}

// compactLocked rewrites the log from the live map (temp + rename).
func (c *Cache) compactLocked() {
	tmp := c.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	for k, sum := range c.entries {
		rec := record{key: k, Hash: sum}
		if h, ok := c.triples[k]; ok {
			rec.SHA1, rec.MD5 = h.SHA1, h.MD5
		}
		line, err := json.Marshal(rec)
		if err != nil {
			continue
		}
		w.Write(line)
		w.WriteByte('\n')
	}
	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := atomicfile.ReplaceNoSync(tmp, c.path); err == nil {
		c.appends = 0
	}
}

// Stats reports cumulative hit/miss counts (test and diagnostics).
func (c *Cache) Stats() (hits, misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// Len reports how many identities are currently cached.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Put files digests computed elsewhere (rc5 §11.1: an upload hashed
// its chunks while writing them) under the file's current identity.
// h.SHA1/MD5 may be empty: then only Hash() is served from it. The
// caller vouches that h belongs to the file as it is now — the upload
// manager calls it right after the rename that landed the bytes it
// hashed.
func (c *Cache) Put(abs, rel string, h Hashes) error {
	if h.SHA256 == "" {
		return nil
	}
	k, err := keyFor(abs, rel)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[k] = h.SHA256
	rec := record{key: k, Hash: h.SHA256}
	if h.SHA1 != "" && h.MD5 != "" {
		c.triples[k] = h
		rec.SHA1, rec.MD5 = h.SHA1, h.MD5
	}
	c.appendLocked(rec)
	return nil
}
