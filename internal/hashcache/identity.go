package hashcache

// rc5 §11.2: the seal records each file's identity around its hash and
// compares it again after the layer is re-walked, instead of reading
// every file a second time. It may also take a file's digests from
// this cache when the identity is unchanged — but only where the
// change time is a real one (NTFS ChangeTime / unix ctime), which
// content writes always move and os.Chtimes cannot put back.

import (
	"os"
)

// Identity is what a file version is recognised by.
type Identity struct {
	Size        int64
	MtimeNanos  int64
	FileID      uint64
	ChangeNanos int64
	// ChangeOK is false where no real change time was available (a
	// non-NTFS volume on Windows): ChangeNanos is then the last write
	// time, which os.Chtimes can roll back, and callers that need
	// integrity must read the file instead.
	ChangeOK bool
}

// IdentifyFile reads the identity of an open file.
func IdentifyFile(f *os.File) (Identity, error) {
	fi, err := f.Stat()
	if err != nil {
		return Identity{}, err
	}
	id, change, ok := handleIdentity(f, fi)
	return Identity{Size: fi.Size(), MtimeNanos: fi.ModTime().UnixNano(), FileID: id, ChangeNanos: change, ChangeOK: ok}, nil
}

// Identify reads the identity of the file at abs.
func Identify(abs string) (Identity, error) {
	f, err := os.Open(abs)
	if err != nil {
		return Identity{}, err
	}
	defer f.Close()
	return IdentifyFile(f)
}

func (id Identity) key(rel string) key {
	return key{Rel: rel, Size: id.Size, MtimeNanos: id.MtimeNanos, FileID: id.FileID, ChangeNanos: id.ChangeNanos}
}

// LookupID returns the digest triple filed for rel under exactly this
// identity. Only identities with a real change time are looked up.
func (c *Cache) LookupID(id Identity, rel string) (Hashes, bool) {
	if c == nil || !id.ChangeOK {
		return Hashes{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.triples[id.key(rel)]
	if ok {
		c.hits++
	} else {
		c.misses++
	}
	return h, ok
}

// PeekID returns the digest triple filed for rel under exactly this
// identity without updating hit/miss statistics (used by internal
// bookkeeping such as carrying an entry across a read-only toggle).
func (c *Cache) PeekID(id Identity, rel string) (Hashes, bool) {
	if c == nil || !id.ChangeOK {
		return Hashes{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.triples[id.key(rel)]
	return h, ok
}

// PutID files a triple computed from the file while it had identity id.
func (c *Cache) PutID(id Identity, rel string, h Hashes) {
	if c == nil || h.SHA256 == "" {
		return
	}
	k := id.key(rel)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[k] = h.SHA256
	rec := record{key: k, Hash: h.SHA256}
	if h.SHA1 != "" && h.MD5 != "" {
		c.triples[k] = h
		rec.SHA1, rec.MD5 = h.SHA1, h.MD5
	}
	c.appendLocked(rec)
}
