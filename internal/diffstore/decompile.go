package diffstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// rc6 batch 5: Vineflower 1.12+ bytecode decompilation for own .class files,
// using bundled tools/jre (Java 17) + tools/vineflower.jar with disk/memory
// cache (keyed by class SHA-256 + vineflower.jar SHA-256, caching both success
// and failure), batch JVM invocation, per-class and whole-report timeouts,
// concurrency cap, and graceful fallback to digest diff.

const (
	defaultDecompileTimeout       = 10 * time.Second
	defaultDecompileReportTimeout = 120 * time.Second
	defaultDecompileConcurrent    = 2
)

// DecompileRunFunc is an injectable hook for unit tests; when nil, Decompiler
// invokes JavaPath -jar VineflowerJar.
type DecompileRunFunc func(className string, raw []byte, timeout time.Duration) (string, error)

// DecompileConfig configures the bytecode decompiler.
type DecompileConfig struct {
	JavaPath      string
	VineflowerJar string
	CacheDir      string
	ClassTimeout  time.Duration
	ReportTimeout time.Duration
	MaxConcurrent int
	RunFunc       DecompileRunFunc
}

type decompileCacheEntry struct {
	Src string
	Err string
}

// DecompileItem represents one unique .class payload to decompile in a batch.
type DecompileItem struct {
	SHA       string
	ClassPath string
	Raw       []byte
}

// DecompileResult holds the outcome for one SHA in a batch.
type DecompileResult struct {
	Src            string
	Err            string
	BudgetExceeded bool
	Transient      bool
}

// Decompiler decompiles Java .class files to Java source with caching,
// batch JVM execution, whole-report & per-class timeouts, and bounded concurrency.
type Decompiler struct {
	cfg      DecompileConfig
	sem      chan struct{}
	memMu    sync.RWMutex
	mem      map[string]decompileCacheEntry
	hits     atomic.Int64
	misses   atomic.Int64
	vfOnce   sync.Once
	vfSHA256 string
}

// NewDecompiler constructs a Decompiler with safe defaults.
func NewDecompiler(cfg DecompileConfig) *Decompiler {
	if cfg.ClassTimeout <= 0 {
		cfg.ClassTimeout = defaultDecompileTimeout
	}
	if cfg.ReportTimeout <= 0 {
		cfg.ReportTimeout = defaultDecompileReportTimeout
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultDecompileConcurrent
	}
	return &Decompiler{
		cfg: cfg,
		sem: make(chan struct{}, cfg.MaxConcurrent),
		mem: map[string]decompileCacheEntry{},
	}
}

// ReportTimeout returns the configured whole-report decompilation budget.
func (d *Decompiler) ReportTimeout() time.Duration {
	if d == nil || d.cfg.ReportTimeout <= 0 {
		return defaultDecompileReportTimeout
	}
	return d.cfg.ReportTimeout
}

// DiscoverBundledDecompiler locates tools/jre/bin/java(.exe) and
// tools/vineflower.jar beside exeDir. Missing tools are allowed: calls
// fall back cleanly to digest comparison with a clear note.
func DiscoverBundledDecompiler(exeDir, cacheDir string) *Decompiler {
	javaBin := "java"
	if runtime.GOOS == "windows" {
		javaBin = "java.exe"
	}
	javaPath := filepath.Join(exeDir, "tools", "jre", "bin", javaBin)
	vfJar := filepath.Join(exeDir, "tools", "vineflower.jar")
	return NewDecompiler(DecompileConfig{
		JavaPath:      javaPath,
		VineflowerJar: vfJar,
		CacheDir:      cacheDir,
		ClassTimeout:  defaultDecompileTimeout,
		ReportTimeout: defaultDecompileReportTimeout,
		MaxConcurrent: defaultDecompileConcurrent,
	})
}

// Available reports whether the decompiler can execute (either RunFunc or both
// bundled Java and Vineflower jar exist on disk).
func (d *Decompiler) Available() bool {
	if d == nil {
		return false
	}
	if d.cfg.RunFunc != nil {
		return true
	}
	if d.cfg.JavaPath == "" || d.cfg.VineflowerJar == "" {
		return false
	}
	if st, err := os.Stat(d.cfg.JavaPath); err != nil || st.IsDir() {
		return false
	}
	if st, err := os.Stat(d.cfg.VineflowerJar); err != nil || st.IsDir() {
		return false
	}
	return true
}

// CacheStats returns (hits, misses).
func (d *Decompiler) CacheStats() (hits, misses int64) {
	if d == nil {
		return 0, 0
	}
	return d.hits.Load(), d.misses.Load()
}

// vineflowerHash returns the SHA-256 hex digest of cfg.VineflowerJar (cached once).
func (d *Decompiler) vineflowerHash() string {
	d.vfOnce.Do(func() {
		if d.cfg.VineflowerJar != "" {
			if f, err := os.Open(d.cfg.VineflowerJar); err == nil {
				defer f.Close()
				h := sha256.New()
				if _, err := io.Copy(h, f); err == nil {
					d.vfSHA256 = hex.EncodeToString(h.Sum(nil))
					return
				}
			}
		}
		if d.cfg.RunFunc != nil {
			d.vfSHA256 = "runfunc"
		}
	})
	return d.vfSHA256
}

// cacheKey combines class SHA-256 and vineflower.jar SHA-256 so upgrading
// Vineflower automatically invalidates stale cached decompilations.
func (d *Decompiler) cacheKey(classSHA string) string {
	clean := strings.ToLower(strings.TrimSpace(classSHA))
	if clean == "" {
		return ""
	}
	vf := d.vineflowerHash()
	if vf == "" {
		return clean
	}
	sum := sha256.Sum256([]byte(clean + ":" + vf))
	return hex.EncodeToString(sum[:])
}

func (d *Decompiler) cacheFiles(key string) (srcFile, errFile string) {
	if d.cfg.CacheDir == "" || len(key) < 8 {
		return "", ""
	}
	clean := strings.ToLower(strings.TrimSpace(key))
	for _, c := range clean {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", ""
		}
	}
	base := filepath.Join(d.cfg.CacheDir, clean[:2], clean)
	return base + ".java.gz", base + ".err"
}

func (d *Decompiler) loadCache(classSHA string) (decompileCacheEntry, bool) {
	key := d.cacheKey(classSHA)
	if key == "" {
		return decompileCacheEntry{}, false
	}
	d.memMu.RLock()
	if e, ok := d.mem[key]; ok {
		d.memMu.RUnlock()
		return e, true
	}
	d.memMu.RUnlock()

	srcFile, errFile := d.cacheFiles(key)
	if srcFile == "" {
		return decompileCacheEntry{}, false
	}
	if f, err := os.Open(srcFile); err == nil {
		defer f.Close()
		if gr, err := gzip.NewReader(f); err == nil {
			b, rerr := io.ReadAll(io.LimitReader(gr, 4<<20))
			_ = gr.Close()
			if rerr == nil {
				e := decompileCacheEntry{Src: string(b)}
				d.putMem(key, e)
				return e, true
			}
		}
	}
	if b, err := os.ReadFile(errFile); err == nil {
		e := decompileCacheEntry{Err: strings.TrimSpace(string(b))}
		if e.Err == "" {
			e.Err = "反编译失败，已退回按摘要比对"
		}
		d.putMem(key, e)
		return e, true
	}
	return decompileCacheEntry{}, false
}

func (d *Decompiler) putMem(key string, e decompileCacheEntry) {
	d.memMu.Lock()
	if len(d.mem) > 1024 {
		d.mem = map[string]decompileCacheEntry{}
	}
	d.mem[key] = e
	d.memMu.Unlock()
}

func (d *Decompiler) saveCache(classSHA, src string) {
	key := d.cacheKey(classSHA)
	if key == "" {
		return
	}
	d.putMem(key, decompileCacheEntry{Src: src})
	srcFile, _ := d.cacheFiles(key)
	if srcFile == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		return
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write([]byte(src))
	_ = gw.Close()
	tmp := srcFile + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err == nil {
		_ = os.Rename(tmp, srcFile)
	}
}

func (d *Decompiler) saveErrorCache(classSHA, errMsg string) {
	key := d.cacheKey(classSHA)
	if key == "" || errMsg == "" {
		return
	}
	d.putMem(key, decompileCacheEntry{Err: errMsg})
	_, errFile := d.cacheFiles(key)
	if errFile == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(errFile), 0o755); err != nil {
		return
	}
	tmp := errFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(errMsg), 0o644); err == nil {
		_ = os.Rename(tmp, errFile)
	}
}

// DecompileClass decompiles one .class byte slice, using class SHA-256 +
// vineflower.jar SHA-256 as cache key (caching both success and failure).
func (d *Decompiler) DecompileClass(sha, classPath string, raw []byte) (string, error) {
	if d == nil {
		return "", errors.New("未启用反编译工具，已退回按摘要比对")
	}
	if sha != "" {
		if e, ok := d.loadCache(sha); ok {
			d.hits.Add(1)
			if e.Err != "" {
				return "", errors.New(e.Err)
			}
			return e.Src, nil
		}
	}
	if !d.Available() {
		return "", errors.New("未找到随包反编译工具（tools/jre + tools/vineflower.jar），已退回按摘要比对")
	}
	d.misses.Add(1)
	d.sem <- struct{}{}
	defer func() { <-d.sem }()

	// Re-check cache after acquiring semaphore in case another goroutine finished it.
	if sha != "" {
		if e, ok := d.loadCache(sha); ok {
			d.hits.Add(1)
			if e.Err != "" {
				return "", errors.New(e.Err)
			}
			return e.Src, nil
		}
	}

	baseName := sanitizeClassBaseName(classPath)
	var src string
	var err error
	cacheableErr := true
	if d.cfg.RunFunc != nil {
		src, err = d.cfg.RunFunc(baseName, raw, d.cfg.ClassTimeout)
	} else {
		src, cacheableErr, err = d.runVineflowerSingle(context.Background(), baseName, raw)
	}
	if err != nil {
		if sha != "" && cacheableErr {
			d.saveErrorCache(sha, err.Error())
		}
		return "", err
	}
	if sha != "" {
		d.saveCache(sha, src)
	}
	return src, nil
}

// DecompileBatch decompiles a set of unique .class payloads under a whole-report
// context deadline (default 120s).
//   - Cache hits (both success and failure) return immediately with zero JVM cost.
//   - With real Vineflower, all cache misses are placed in isolated <sha>/<name>.class
//     subdirectories and decompiled in a SINGLE JVM invocation (avoiding per-class
//     JVM startup overhead and preventing old/new same-class collisions).
//   - With RunFunc (unit tests), misses execute concurrently up to MaxConcurrent.
//   - If ctx expires, unfinished items return BudgetExceeded=true (not cached as
//     permanent class errors) and fall back to digest diff.
func (d *Decompiler) DecompileBatch(ctx context.Context, items []DecompileItem) map[string]DecompileResult {
	out := make(map[string]DecompileResult, len(items))
	if d == nil {
		for _, it := range items {
			out[it.SHA] = DecompileResult{Err: "未启用反编译工具，已退回按摘要比对"}
		}
		return out
	}

	// Deduplicate by SHA and serve cache hits first.
	var misses []DecompileItem
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if it.SHA == "" || seen[it.SHA] {
			continue
		}
		seen[it.SHA] = true
		if e, ok := d.loadCache(it.SHA); ok {
			d.hits.Add(1)
			out[it.SHA] = DecompileResult{Src: e.Src, Err: e.Err}
			continue
		}
		misses = append(misses, it)
	}
	if len(misses) == 0 {
		return out
	}
	if !d.Available() {
		msg := "未找到随包反编译工具（tools/jre + tools/vineflower.jar），已退回按摘要比对"
		for _, it := range misses {
			out[it.SHA] = DecompileResult{Err: msg}
		}
		return out
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), d.ReportTimeout())
		defer cancel()
	}
	budgetMsg := fmt.Sprintf("反编译总耗时达到上限（%s），已退回按摘要比对", d.ReportTimeout())

	// Injectable RunFunc path: run misses concurrently bounded by d.sem.
	if d.cfg.RunFunc != nil {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, it := range misses {
			if ctx.Err() != nil {
				mu.Lock()
				out[it.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
				mu.Unlock()
				continue
			}
			select {
			case d.sem <- struct{}{}:
			case <-ctx.Done():
				mu.Lock()
				out[it.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
				mu.Unlock()
				continue
			}
			d.misses.Add(1)
			wg.Add(1)
			go func(item DecompileItem) {
				defer wg.Done()
				defer func() { <-d.sem }()
				if ctx.Err() != nil {
					mu.Lock()
					out[item.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
					mu.Unlock()
					return
				}
				baseName := sanitizeClassBaseName(item.ClassPath)
				timeout := d.cfg.ClassTimeout
				if dl, ok := ctx.Deadline(); ok {
					if rem := time.Until(dl); rem < timeout {
						timeout = rem
					}
				}
				if timeout <= 0 {
					mu.Lock()
					out[item.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
					mu.Unlock()
					return
				}
				type res struct {
					src string
					err error
				}
				ch := make(chan res, 1)
				go func() {
					s, e := d.cfg.RunFunc(baseName, item.Raw, timeout)
					ch <- res{src: s, err: e}
				}()
				select {
				case <-ctx.Done():
					mu.Lock()
					out[item.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
					mu.Unlock()
				case r := <-ch:
					if r.err != nil {
						d.saveErrorCache(item.SHA, r.err.Error())
						mu.Lock()
						out[item.SHA] = DecompileResult{Err: r.err.Error()}
						mu.Unlock()
					} else {
						d.saveCache(item.SHA, r.src)
						mu.Lock()
						out[item.SHA] = DecompileResult{Src: r.src}
						mu.Unlock()
					}
				}
			}(it)
		}
		wg.Wait()
		return out
	}

	// Real Vineflower path: Vineflower deduplicates by Java FQN within a single
	// JVM run, so split misses into conflict-free waves by class path (typically
	// 2 waves: old side + new side) and run waves concurrently up to MaxConcurrent.
	waves := splitConflictFreeWaves(misses)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, wave := range waves {
		if ctx.Err() != nil {
			mu.Lock()
			for _, it := range wave {
				out[it.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
			}
			mu.Unlock()
			continue
		}
		select {
		case d.sem <- struct{}{}:
		case <-ctx.Done():
			mu.Lock()
			for _, it := range wave {
				out[it.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
			}
			mu.Unlock()
			continue
		}
		d.misses.Add(int64(len(wave)))
		wg.Add(1)
		go func(w []DecompileItem) {
			defer wg.Done()
			defer func() { <-d.sem }()
			batchRes := d.runVineflowerBatch(ctx, w, budgetMsg)
			mu.Lock()
			for _, it := range w {
				r := batchRes[it.SHA]
				if r.BudgetExceeded || r.Transient {
					out[it.SHA] = r
					continue
				}
				if r.Err != "" {
					d.saveErrorCache(it.SHA, r.Err)
					out[it.SHA] = r
				} else {
					d.saveCache(it.SHA, r.Src)
					out[it.SHA] = r
				}
			}
			mu.Unlock()
		}(wave)
	}
	wg.Wait()
	return out
}

// splitConflictFreeWaves partitions items so no two items in the same wave
// share the same normalized class name (preventing Vineflower from skipping
// the second version of a modified class within one JVM run).
func splitConflictFreeWaves(items []DecompileItem) [][]DecompileItem {
	var waves [][]DecompileItem
	var waveKeys []map[string]bool
	for _, it := range items {
		k := strings.ToLower(classConflictKey(it.ClassPath))
		placed := false
		for i := range waves {
			if !waveKeys[i][k] {
				waves[i] = append(waves[i], it)
				waveKeys[i][k] = true
				placed = true
				break
			}
		}
		if !placed {
			waves = append(waves, []DecompileItem{it})
			waveKeys = append(waveKeys, map[string]bool{k: true})
		}
	}
	return waves
}

func classConflictKey(classPath string) string {
	p := strings.ReplaceAll(classPath, "\\", "/")
	if idx := strings.LastIndex(p, "!/"); idx >= 0 {
		p = p[idx+2:]
	}
	return p
}

func sanitizeClassBaseName(classPath string) string {
	baseName := path.Base(strings.ReplaceAll(classPath, "\\", "/"))
	if !strings.HasSuffix(strings.ToLower(baseName), ".class") || baseName == ".class" {
		return "Class.class"
	}
	// Strip any unsafe characters for Windows filenames.
	for _, bad := range []string{"<", ">", ":", "\"", "/", "\\", "|", "?", "*"} {
		baseName = strings.ReplaceAll(baseName, bad, "_")
	}
	return baseName
}

func (d *Decompiler) runVineflowerSingle(ctx context.Context, baseName string, raw []byte) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.ClassTimeout)
	defer cancel()
	res := d.runVineflowerBatch(ctx, []DecompileItem{{SHA: "single", ClassPath: baseName, Raw: raw}},
		fmt.Sprintf("反编译超时（超过 %s），已退回按摘要比对", d.cfg.ClassTimeout))
	r := res["single"]
	if r.Err != "" {
		return "", !r.BudgetExceeded && !r.Transient, errors.New(r.Err)
	}
	return r.Src, true, nil
}

func (d *Decompiler) runVineflowerBatch(ctx context.Context, items []DecompileItem, budgetMsg string) map[string]DecompileResult {
	out := make(map[string]DecompileResult, len(items))
	tmpDir, err := os.MkdirTemp("", "vr-vf-batch-*")
	if err != nil {
		msg := fmt.Sprintf("反编译临时目录创建失败，已退回按摘要比对: %v", err)
		for _, it := range items {
			out[it.SHA] = DecompileResult{Err: msg, Transient: true}
		}
		return out
	}
	defer os.RemoveAll(tmpDir)

	inDir := filepath.Join(tmpDir, "in")
	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		for _, it := range items {
			out[it.SHA] = DecompileResult{Err: err.Error(), Transient: true}
		}
		return out
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		for _, it := range items {
			out[it.SHA] = DecompileResult{Err: err.Error(), Transient: true}
		}
		return out
	}

	// Place each unique SHA into its own <inDir>/<sha>/<baseName> directory so
	// Vineflower preserves <outDir>/<sha>/... with zero collisions between old
	// and new versions of the same class.
	subNames := make(map[string]string, len(items))
	for _, it := range items {
		sub := it.SHA
		if len(sub) > 24 {
			sub = sub[:24]
		}
		baseName := sanitizeClassBaseName(it.ClassPath)
		dir := filepath.Join(inDir, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			out[it.SHA] = DecompileResult{Err: err.Error(), Transient: true}
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, baseName), it.Raw, 0o600); err != nil {
			out[it.SHA] = DecompileResult{Err: err.Error(), Transient: true}
			continue
		}
		subNames[it.SHA] = sub
	}

	cmd := exec.CommandContext(ctx, d.cfg.JavaPath,
		"-Xmx512m",
		"-jar", d.cfg.VineflowerJar,
		"--log-level=error",
		inDir,
		outDir,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	timedOut := ctx.Err() == context.DeadlineExceeded
	for _, it := range items {
		if _, already := out[it.SHA]; already {
			continue
		}
		sub := subNames[it.SHA]
		subOut := filepath.Join(outDir, sub)
		if src, ok := findFirstJavaFile(subOut); ok {
			out[it.SHA] = DecompileResult{Src: src}
			continue
		}
		if timedOut {
			out[it.SHA] = DecompileResult{Err: budgetMsg, BudgetExceeded: true}
		} else if runErr != nil {
			// Whole-JVM failure (crash/OOM/AV lock): do not poison per-class error cache.
			// Trade-off: a class that deterministically makes Vineflower exit non-zero
			// will retry on future diffs, bounded by the 120s whole-report timeout.
			out[it.SHA] = DecompileResult{Err: fmt.Sprintf("反编译失败，已退回按摘要比对: %v", runErr), Transient: true}
		} else {
			// JVM exited cleanly without producing .java for this class: cacheable per-class failure.
			out[it.SHA] = DecompileResult{Err: "反编译未生成源码文件，已退回按摘要比对"}
		}
	}
	return out
}

func findFirstJavaFile(dir string) (string, bool) {
	var found string
	_ = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(de.Name()), ".java") {
			found = p
			return io.EOF
		}
		return nil
	})
	if found == "" {
		return "", false
	}
	b, err := os.ReadFile(found)
	if err != nil {
		return "", false
	}
	return string(b), true
}
