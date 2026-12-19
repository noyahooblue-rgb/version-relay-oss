// Package hashman computes SHA256 hashes and generates sha256sum-compatible
// manifests (plan §6.1 format rules).
package hashman

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"version-relay/internal/fsopen"
)

// readLimitBps is the optional seal-read rate limit
// (plan-0.8.0 §15: only engaged when the load criteria demand it;
// configured via seal.read_limit_mb_s, 0 = off). It throttles the
// hashing reads so a big seal cannot starve concurrent downloads
// of disk bandwidth.
var readLimitBps atomic.Int64

// SetReadLimit sets the hashing read limit in bytes per second
// (0 disables).
func SetReadLimit(bytesPerSec int64) { readLimitBps.Store(bytesPerSec) }

// rateReader paces reads to a byte rate with a token bucket
// (burst capacity = one second of rate).
type rateReader struct {
	r     io.Reader
	rate  float64
	allow float64
	last  time.Time
}

func (rr *rateReader) Read(p []byte) (int, error) {
	if rr.last.IsZero() {
		rr.last = time.Now()
		rr.allow = rr.rate
	}
	now := time.Now()
	rr.allow += now.Sub(rr.last).Seconds() * rr.rate
	if rr.allow > rr.rate {
		rr.allow = rr.rate
	}
	rr.last = now
	if rr.allow < float64(len(p)) {
		deficit := float64(len(p)) - rr.allow
		wait := time.Duration(deficit / rr.rate * float64(time.Second))
		if wait > 0 {
			time.Sleep(wait)
			rr.last = time.Now()
			rr.allow = 0
		}
	} else {
		rr.allow -= float64(len(p))
	}
	return rr.r.Read(p)
}

// HashFile streams a file through SHA256 and returns the lowercase hex digest.
func HashFile(path string) (string, error) {
	sha256Hex, _, _, err := HashFileMulti(path)
	return sha256Hex, err
}

// HashFileMulti streams a file ONCE and returns its SHA256, SHA1
// and MD5 hex digests (io.MultiWriter over a single read pass,
// throttled by the same read limit as HashFile). It exists for the
// 0.8.1 remote-comparison rule (plan §5): the
// local side of a JFrog comparison needs SHA1+MD5 alongside the
// manifest's SHA256, and computing them in the same pass as the
// seal/verify SHA256 read keeps the extra cost at one read total.
func HashFileMulti(path string) (sha256Hex, sha1Hex, md5Hex string, err error) {
	f, err := fsopen.Open(path)
	if err != nil {
		return "", "", "", err
	}
	defer f.Close()
	h256 := sha256.New()
	h1 := sha1.New()
	hmd5 := md5.New()
	var src io.Reader = f
	if bps := readLimitBps.Load(); bps > 0 {
		src = &rateReader{r: f, rate: float64(bps)}
	}
	if _, err := io.CopyBuffer(io.MultiWriter(h256, h1, hmd5), src, make([]byte, 256*1024)); err != nil {
		return "", "", "", err
	}
	return fmt.Sprintf("%x", h256.Sum(nil)),
		fmt.Sprintf("%x", h1.Sum(nil)),
		fmt.Sprintf("%x", hmd5.Sum(nil)), nil
}

// Entry is one manifest line: a file under a directory, slash-separated
// relative path.
type Entry struct {
	Rel  string // relative path with '/' separators
	Abs  string // filesystem path
	Size int64
}

// Collect lists all regular files under dirAbs recursively, sorted by
// slash-separated relative path (deterministic, diffable — §6.1).
// Hidden (dot-prefixed) entries are skipped (§3.4 invisibility), as is the
// manifest file itself when it sits at the top of dirAbs. Symlinks and
// other non-regular files abort the walk: a manifest must never silently
// cover a reparse point.
func Collect(dirAbs, manifestName string) ([]Entry, error) {
	var entries []Entry
	err := filepath.WalkDir(dirAbs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dirAbs, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("清单范围包含符号链接 %s，拒绝生成", rel)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("清单范围包含非普通文件 %s，拒绝生成", rel)
		}
		if rel == manifestName {
			return nil // the manifest never lists itself (§6.1)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries = append(entries, Entry{
			Rel:  filepath.ToSlash(rel),
			Abs:  path,
			Size: info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Rel < entries[j].Rel })
	return entries, nil
}

// Pair is one manifest line: a slash relative path and its SHA256.
type Pair struct {
	Rel  string
	Hash string
}

// Render formats pairs in `sha256sum -c` format (§6.1 hard rules):
// "<64-hex lowercase><two spaces><slash relative path>", LF endings,
// UTF-8, no BOM. Pairs are emitted in the order given; callers sort by
// Rel for a reproducible manifest.
func Render(pairs []Pair) string {
	var b strings.Builder
	for _, p := range pairs {
		b.WriteString(p.Hash)
		b.WriteString("  ")
		b.WriteString(p.Rel)
		b.WriteByte('\n')
	}
	return b.String()
}

// ManifestWith renders entries using a caller-supplied hash function
// (the hash cache on the on-demand path, a fresh full hash at seal
// time — §6.4/§6.5).
func ManifestWith(entries []Entry, hashFn func(Entry) (string, error)) (string, error) {
	pairs := make([]Pair, 0, len(entries))
	for _, e := range entries {
		sum, err := hashFn(e)
		if err != nil {
			return "", fmt.Errorf("计算 %s 的哈希失败: %w", e.Rel, err)
		}
		pairs = append(pairs, Pair{Rel: e.Rel, Hash: sum})
	}
	return Render(pairs), nil
}

// Manifest renders entries in `sha256sum -c` format, hashing every file
// fresh by streaming it.
func Manifest(entries []Entry) (string, error) {
	return ManifestWith(entries, func(e Entry) (string, error) { return HashFile(e.Abs) })
}

// Parse reads a manifest in the §6.1 format back into pairs. It is
// strict: CRLF/BOM pollution, malformed hashes and duplicate paths are
// all errors, because a manifest that does not parse cleanly must never
// be trusted as a verification baseline.
func Parse(text string) ([]Pair, error) {
	if strings.HasPrefix(text, "\ufeff") {
		return nil, fmt.Errorf("清单带 BOM，不符合 §6.1 格式")
	}
	var pairs []Pair
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		if strings.HasSuffix(line, "\r") {
			return nil, fmt.Errorf("清单含 CRLF 换行，不符合 §6.1 格式")
		}
		if len(line) < 67 || line[64] != ' ' || line[65] != ' ' {
			return nil, fmt.Errorf("清单行格式不合法: %q", line)
		}
		sum, rel := line[:64], line[66:]
		for _, c := range sum {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return nil, fmt.Errorf("清单行哈希不是小写十六进制: %q", line)
			}
		}
		if seen[rel] {
			return nil, fmt.Errorf("清单含重复路径: %s", rel)
		}
		seen[rel] = true
		pairs = append(pairs, Pair{Rel: rel, Hash: sum})
	}
	return pairs, nil
}

// HashReaderMulti is HashFileMulti over an already open reader (rc5
// §11.2: the seal hashes through the handle it holds the file with),
// under the same read limit.
func HashReaderMulti(r io.Reader) (sha256Hex, sha1Hex, md5Hex string, err error) {
	h256 := sha256.New()
	h1 := sha1.New()
	hmd5 := md5.New()
	src := r
	if bps := readLimitBps.Load(); bps > 0 {
		src = &rateReader{r: r, rate: float64(bps)}
	}
	if _, err := io.CopyBuffer(io.MultiWriter(h256, h1, hmd5), src, make([]byte, 256*1024)); err != nil {
		return "", "", "", err
	}
	return fmt.Sprintf("%x", h256.Sum(nil)),
		fmt.Sprintf("%x", h1.Sum(nil)),
		fmt.Sprintf("%x", hmd5.Sum(nil)), nil
}

// ReadLimited reports whether a hashing read limit is set.
func ReadLimited() bool { return readLimitBps.Load() > 0 }
