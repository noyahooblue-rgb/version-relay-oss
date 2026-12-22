package seal

// rc5 batch 7b (design-rc5-field-fixes §11.2): sealing reads every file
// once. Each file is opened without write/delete sharing (Windows), its
// identity — file ID, size, modification time, change time — is read
// before and after its hash, and the second pass compares identities
// after re-walking the layer instead of hashing everything again. The
// change time (NTFS ChangeTime / unix ctime) moves on every content
// write and cannot be set back, so a write between the passes is caught
// just as the old second hash pass caught it. A file without a real
// change time (non-NTFS volume) is read again in the second pass.
// Files whose identity is unchanged since the hash cache filed them are
// not read at all; every pass files its results there.

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
)

var errFileBusy = errors.New("文件正被其他程序写入或占用")

// errChangedDuringSeal is the refusal of the old second hash pass,
// kept word for word.
var errChangedDuringSeal = errors.New("封版复核不一致：文件集合或内容在封版期间发生变化，请重试")

// errChangedDuringVerify: a file changed while a verification read it.
var errChangedDuringVerify = errors.New("校验期间有文件被修改，请稍后重试")

// sealReadHook runs while a file is open for its content read (tests).
var sealReadHook = func(abs string) {}

var contentReads atomic.Int64

// ContentReads counts file content reads made by the seal store
// (seal passes, layer verification, the pre-upload recheck).
func ContentReads() int64 { return contentReads.Load() }

// SetHashCache installs the shared hash cache (wiring layer).
func (s *Store) SetHashCache(c *hashcache.Cache) { s.cache = c }

// SetAfterHashHook installs a test hook that runs after the hash pass,
// before the second pass.
func (s *Store) SetAfterHashHook(f func()) { s.afterHashHook = f }

// sealJob is one file of the hash pass.
type sealJob struct {
	e       *ManifestEntry
	rootRel string // storage-root-relative, the hash cache's key
}

// hashTreeOnce fills Hash/SHA1/MD5 and the identity of every entry.
// fresh=true reads every file (full verification) and still files the
// results in the hash cache; fresh=false takes the digests of files
// whose identity is unchanged from the cache.
func (s *Store) hashTreeOnce(layerRel string, tree *layerTree, onFile func(size int64), fresh bool) error {
	var jobs []sealJob
	for name, list := range tree.Folders {
		for i := range list {
			jobs = append(jobs, sealJob{&list[i], layerRel + "/" + name + "/" + list[i].Rel})
		}
	}
	for i := range tree.Root {
		jobs = append(jobs, sealJob{&tree.Root[i], layerRel + "/" + tree.Root[i].Rel})
	}
	workers := min(runtime.NumCPU(), 4)
	if hashman.ReadLimited() {
		workers = 1 // the read limit is per reader
	}
	ch := make(chan sealJob)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				err := s.hashOne(j, fresh)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				if err == nil && onFile != nil {
					onFile(j.e.Size)
				}
				mu.Unlock()
			}
		}()
	}
	for _, j := range jobs {
		mu.Lock()
		if firstErr == nil && s.closing.Load() {
			firstErr = errClosing
		}
		stop := firstErr != nil
		mu.Unlock()
		if stop {
			break
		}
		ch <- j
	}
	close(ch)
	wg.Wait()
	return firstErr
}

func (s *Store) hashOne(j sealJob, fresh bool) error {
	e := j.e
	f, err := openForSeal(e.Abs)
	if err != nil {
		if errors.Is(err, errFileBusy) {
			return fmt.Errorf("计算 %s 的哈希失败: %w", e.Rel, errFileBusy)
		}
		return fmt.Errorf("计算 %s 的哈希失败: %w", e.Rel, err)
	}
	defer f.Close()
	before, err := hashcache.IdentifyFile(f)
	if err != nil {
		return fmt.Errorf("读取 %s 的文件信息失败: %w", e.Rel, err)
	}
	if before.Size != e.Size {
		return errChangedDuringSeal
	}
	if !fresh {
		if h, ok := s.cache.LookupID(before, j.rootRel); ok {
			e.Hash, e.SHA1, e.MD5, e.ident = h.SHA256, h.SHA1, h.MD5, before
			return nil
		}
	}
	sealReadHook(e.Abs)
	contentReads.Add(1)
	sum, sha1Hex, md5Hex, err := hashman.HashReaderMulti(f)
	if err != nil {
		return fmt.Errorf("计算 %s 的哈希失败: %w", e.Rel, err)
	}
	after, err := hashcache.IdentifyFile(f)
	if err != nil || after != before {
		return errChangedDuringSeal
	}
	e.Hash, e.SHA1, e.MD5, e.ident = sum, sha1Hex, md5Hex, before
	s.cache.PutID(before, j.rootRel, hashcache.Hashes{SHA256: sum, SHA1: sha1Hex, MD5: md5Hex})
	return nil
}

// recheckTree is the second pass: the same file set, every identity
// unchanged; files without a real change time are hashed again.
func (s *Store) recheckTree(abs string, tree *layerTree) error {
	tree2, err := s.collectLayer(abs)
	if err != nil {
		return err
	}
	same := func(a, b []ManifestEntry) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i].Rel != b[i].Rel || a[i].Size != b[i].Size {
				return false
			}
		}
		return true
	}
	if len(tree2.Folders) != len(tree.Folders) || !same(tree.Root, tree2.Root) {
		return errChangedDuringSeal
	}
	for name, list := range tree.Folders {
		if !same(list, tree2.Folders[name]) {
			return errChangedDuringSeal
		}
	}
	check := func(e ManifestEntry) error {
		now, err := hashcache.Identify(e.Abs)
		if err != nil || now != e.ident {
			return errChangedDuringSeal
		}
		if !e.ident.ChangeOK {
			sum, _, _, err := hashman.HashFileMulti(e.Abs)
			if err != nil || sum != e.Hash {
				return errChangedDuringSeal
			}
		}
		return nil
	}
	for _, list := range tree.Folders {
		for _, e := range list {
			if err := check(e); err != nil {
				return err
			}
		}
	}
	for _, e := range tree.Root {
		if err := check(e); err != nil {
			return err
		}
	}
	return nil
}

// setReadOnlyKeep toggles the read-only attribute and keeps the file's
// hash cache entry valid across it. The attribute change moves the
// change time, so the entry is moved to the new identity — only when
// the file had an entry under its identity just before (unchanged
// since it was hashed) and size, modification time and file ID are
// still the same afterwards. A content change while the file was
// read-only needs an attribute change first, which moves the change
// time and leaves no entry to carry over.
func (s *Store) setReadOnlyKeep(abs, rootRel string, ro bool) error {
	if s.cache == nil {
		return setReadOnly(abs, ro)
	}
	before, berr := hashcache.Identify(abs)
	h, ok := s.cache.PeekID(before, rootRel)
	err := setReadOnly(abs, ro)
	if err != nil || berr != nil || !ok {
		return err
	}
	after, aerr := hashcache.Identify(abs)
	if aerr == nil && after != before && after.ChangeOK && after.Size == before.Size &&
		after.MtimeNanos == before.MtimeNanos && after.FileID == before.FileID {
		s.cache.PutID(after, rootRel, h)
	}
	return nil
}

// hashFilesParallel returns the SHA-256 of every path (full reads),
// up to 4 at a time, one at a time under a read limit (the limit is
// per reader). Used by the pre-upload recheck.
func hashFilesParallel(paths []string) ([]string, error) {
	sums := make([]string, len(paths))
	workers := min(runtime.NumCPU(), 4)
	if hashman.ReadLimited() {
		workers = 1
	}
	var (
		wg       sync.WaitGroup
		next     atomic.Int64
		mu       sync.Mutex
		firstErr error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(paths) {
					return
				}
				mu.Lock()
				stop := firstErr != nil
				mu.Unlock()
				if stop {
					return
				}
				contentReads.Add(1)
				sum, err := hashman.HashFile(paths[i])
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				sums[i] = sum
			}
		}()
	}
	wg.Wait()
	return sums, firstErr
}
