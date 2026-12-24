package pkgview

// Temp files for package browsing: nested archives too big for memory, and
// files taken out of them while they are being sent. Everything lives in
// one directory that belongs to this package alone and is emptied at
// startup.

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

const (
	// spoolIdle is how long an unused temp file is kept for the next click.
	spoolIdle = 10 * time.Minute
	// spoolKeyFactor: everyone together may use this many times the
	// share of one person.
	spoolKeyFactor = 4
	minSpoolPerKey = int64(1) << 30
)

var reSpoolFile = regexp.MustCompile(`^[0-9a-f]{32}\.spool$`)

type spoolFile struct {
	key    string // what it holds, "" once it may not be reused
	owner  string // whom it counts for
	path   string
	size   int64
	out    bool // a file on its way to a browser, not a nested archive
	f      *os.File
	refs   int
	ready  bool
	gone   bool
	unused time.Time
}

type spool struct {
	dir     string
	perKey  int64
	total   int64
	diskOK  func(need int64) error
	mu      sync.Mutex
	files   map[string]*spoolFile // by key, ready or being written
	all     map[*spoolFile]bool
	pending int64 // reserved but not written yet
	stuck   []*spoolFile
	timer   *time.Timer
	closed  bool
}

func newSpool(dir string, maxNested uint64, diskOK func(int64) error) (*spool, error) {
	per := max(minSpoolPerKey, 2*int64(maxNested))
	s := &spool{
		dir: dir, perKey: per, total: per * spoolKeyFactor, diskOK: diskOK,
		files: map[string]*spoolFile{}, all: map[*spoolFile]bool{},
	}
	if dir == "" {
		return s, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Type().IsRegular() && reSpoolFile.MatchString(e.Name()) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				log.Printf("pkgview: 清理上次留下的临时文件 %s 失败: %v", e.Name(), err)
			}
		}
	}
	return s, nil
}

// get returns a finished temp file for key and counts the caller as a user.
func (s *spool) get(key string) *spoolFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[key]
	if f == nil || !f.ready || f.gone {
		return nil
	}
	f.refs++
	return f
}

// create reserves room for size bytes and opens a new temp file. Files
// nobody is using are dropped at once when room is short.
func (s *spool) create(key, owner string, size int64, out bool) (*spoolFile, error) {
	if s.dir == "" {
		return nil, ErrTempSpace
	}
	s.sweep(false)
	var drop []*spoolFile
	s.mu.Lock()
	fits := func() bool {
		var mine, all, outs int64
		for f := range s.all {
			all += f.size
			if f.owner == owner {
				mine += f.size
			}
			if f.out {
				outs += f.size
			}
		}
		for _, f := range s.stuck {
			all += f.size
		}
		return mine+size <= s.perKey && all+size <= s.total && (!out || outs+size <= s.total/2)
	}
	// Files in use cannot make room. When they alone are too much, give
	// up before throwing away what other people have cached.
	possible := func() bool {
		var mine, all, outs int64
		for f := range s.all {
			if f.refs == 0 && f.ready {
				continue
			}
			all += f.size
			if f.owner == owner {
				mine += f.size
			}
			if f.out {
				outs += f.size
			}
		}
		for _, f := range s.stuck {
			all += f.size
		}
		return mine+size <= s.perKey && all+size <= s.total && (!out || outs+size <= s.total/2)
	}
	ok := !s.closed && possible()
	for ok && !fits() {
		// This person's own unused files first, then anyone's.
		v := s.oldestUnusedLocked(owner)
		if v == nil {
			v = s.oldestUnusedLocked("")
		}
		if v == nil {
			ok = false
			break
		}
		s.forgetLocked(v)
		drop = append(drop, v)
	}
	s.mu.Unlock()
	s.remove(drop)
	if !ok {
		return nil, ErrTempSpace
	}
	for {
		s.mu.Lock()
		if s.diskOK == nil || s.diskOK(s.pending+size) == nil {
			break // still locked
		}
		v := s.oldestUnusedLocked("")
		if v != nil {
			s.forgetLocked(v)
		}
		s.mu.Unlock()
		if v == nil {
			return nil, ErrTempSpace
		}
		s.remove([]*spoolFile{v})
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	f := &spoolFile{key: key, owner: owner, size: size, out: out, refs: 1,
		path: filepath.Join(s.dir, hex.EncodeToString(b[:])+".spool")}
	s.all[f] = true
	s.pending += size
	s.mu.Unlock()

	fh, err := os.OpenFile(f.path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		log.Printf("pkgview: 建临时文件失败: %v", err)
		s.mu.Lock()
		delete(s.all, f)
		s.pending -= size
		s.mu.Unlock()
		return nil, ErrTempSpace
	}
	f.f = fh
	return f, nil
}

// finish marks f as completely written (ok) or drops it.
func (s *spool) finish(f *spoolFile, ok bool) {
	s.mu.Lock()
	s.pending -= f.size
	if ok {
		f.ready = true
		if s.files[f.key] == nil {
			s.files[f.key] = f
		}
		s.mu.Unlock()
		return
	}
	s.forgetLocked(f)
	s.mu.Unlock()
	s.remove([]*spoolFile{f})
}

// ref counts one more user; false when the file is already gone.
func (s *spool) ref(f *spoolFile) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.gone || !f.ready {
		return false
	}
	f.refs++
	return true
}

func (s *spool) unref(f *spoolFile) {
	s.mu.Lock()
	f.refs--
	drop := f.refs == 0 && !f.gone && (s.closed || s.files[f.key] != f)
	if f.refs == 0 {
		f.unused = time.Now()
	}
	if drop {
		s.forgetLocked(f)
	} else if f.refs == 0 && !s.closed && s.timer == nil {
		s.timer = time.AfterFunc(spoolIdle+time.Second, func() { s.sweep(true) })
	}
	s.mu.Unlock()
	if drop {
		s.remove([]*spoolFile{f})
	}
}

func (s *spool) oldestUnusedLocked(owner string) *spoolFile {
	var best *spoolFile
	for f := range s.all {
		if f.refs > 0 || !f.ready || (owner != "" && f.owner != owner) {
			continue
		}
		if best == nil || f.unused.Before(best.unused) {
			best = f
		}
	}
	return best
}

func (s *spool) forgetLocked(f *spoolFile) {
	f.gone = true
	delete(s.all, f)
	if s.files[f.key] == f {
		delete(s.files, f.key)
	}
}

// remove deletes files from disk. One that cannot be deleted right now
// (a virus scanner may hold it for a moment) is kept in the count and
// tried again by the next sweep.
func (s *spool) remove(files []*spoolFile) {
	for _, f := range files {
		if f.f != nil {
			_ = f.f.Close()
		}
		var err error
		for i := 0; i < 3; i++ {
			if err = os.Remove(f.path); err == nil || os.IsNotExist(err) {
				err = nil
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			s.mu.Lock()
			s.stuck = append(s.stuck, f)
			if s.timer == nil && !s.closed {
				s.timer = time.AfterFunc(time.Minute, func() { s.sweep(true) })
			}
			s.mu.Unlock()
			log.Printf("pkgview: 临时文件暂时删不掉，稍后再试: %v", err)
		}
	}
}

// sweep drops files unused for spoolIdle and retries stuck ones.
func (s *spool) sweep(fromTimer bool) {
	s.mu.Lock()
	if fromTimer {
		s.timer = nil
	}
	drop := s.stuck
	s.stuck = nil
	left := false
	for f := range s.all {
		if f.refs == 0 && f.ready {
			if s.closed || time.Since(f.unused) >= spoolIdle {
				s.forgetLocked(f)
				drop = append(drop, f)
			} else {
				left = true
			}
		}
	}
	if left && s.timer == nil && !s.closed {
		s.timer = time.AfterFunc(time.Minute, func() { s.sweep(true) })
	}
	s.mu.Unlock()
	s.remove(drop)
}

func (s *spool) close() {
	s.mu.Lock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
	s.sweep(false)
}
