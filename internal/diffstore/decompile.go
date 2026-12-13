package diffstore

import (
	"bytes"
	"compress/gzip"
	"context"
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
// cache, per-class timeout, concurrency cap, and graceful fallback to digest diff.

const (
	defaultDecompileTimeout    = 10 * time.Second
	defaultDecompileConcurrent = 2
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
	MaxConcurrent int
	RunFunc       DecompileRunFunc
}

// Decompiler decompiles Java .class files to Java source with caching,
// per-class timeouts, and bounded concurrency.
type Decompiler struct {
	cfg    DecompileConfig
	sem    chan struct{}
	memMu  sync.RWMutex
	mem    map[string]string
	hits   atomic.Int64
	misses atomic.Int64
}

// NewDecompiler constructs a Decompiler with safe defaults.
func NewDecompiler(cfg DecompileConfig) *Decompiler {
	if cfg.ClassTimeout <= 0 {
		cfg.ClassTimeout = defaultDecompileTimeout
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultDecompileConcurrent
	}
	return &Decompiler{
		cfg: cfg,
		sem: make(chan struct{}, cfg.MaxConcurrent),
		mem: map[string]string{},
	}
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

func (d *Decompiler) cacheFile(sha string) string {
	if d.cfg.CacheDir == "" || len(sha) < 8 {
		return ""
	}
	clean := strings.ToLower(strings.TrimSpace(sha))
	for _, c := range clean {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return filepath.Join(d.cfg.CacheDir, clean[:2], clean+".java.gz")
}

func (d *Decompiler) loadCache(sha string) (string, bool) {
	d.memMu.RLock()
	if s, ok := d.mem[sha]; ok {
		d.memMu.RUnlock()
		return s, true
	}
	d.memMu.RUnlock()
	p := d.cacheFile(sha)
	if p == "" {
		return "", false
	}
	f, err := os.Open(p)
	if err != nil {
		return "", false
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return "", false
	}
	defer gr.Close()
	b, err := io.ReadAll(io.LimitReader(gr, 4<<20))
	if err != nil {
		return "", false
	}
	src := string(b)
	d.memMu.Lock()
	if len(d.mem) > 512 {
		d.mem = map[string]string{}
	}
	d.mem[sha] = src
	d.memMu.Unlock()
	return src, true
}

func (d *Decompiler) saveCache(sha, src string) {
	d.memMu.Lock()
	if len(d.mem) > 512 {
		d.mem = map[string]string{}
	}
	d.mem[sha] = src
	d.memMu.Unlock()
	p := d.cacheFile(sha)
	if p == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write([]byte(src))
	_ = gw.Close()
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err == nil {
		_ = os.Rename(tmp, p)
	}
}

// DecompileClass decompiles one .class byte slice, using sha256 as cache key.
func (d *Decompiler) DecompileClass(sha, classPath string, raw []byte) (string, error) {
	if d == nil {
		return "", errors.New("未启用反编译工具，已退回按摘要比对")
	}
	if sha != "" {
		if src, ok := d.loadCache(sha); ok {
			d.hits.Add(1)
			return src, nil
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
		if src, ok := d.loadCache(sha); ok {
			d.hits.Add(1)
			return src, nil
		}
	}

	baseName := path.Base(strings.ReplaceAll(classPath, "\\", "/"))
	if !strings.HasSuffix(strings.ToLower(baseName), ".class") {
		baseName = "Class.class"
	}

	var src string
	var err error
	if d.cfg.RunFunc != nil {
		src, err = d.cfg.RunFunc(baseName, raw, d.cfg.ClassTimeout)
	} else {
		src, err = d.runVineflower(baseName, raw)
	}
	if err != nil {
		return "", err
	}
	if sha != "" {
		d.saveCache(sha, src)
	}
	return src, nil
}

func (d *Decompiler) runVineflower(baseName string, raw []byte) (string, error) {
	tmpDir, err := os.MkdirTemp("", "vr-vf-*")
	if err != nil {
		return "", fmt.Errorf("反编译临时目录创建失败，已退回按摘要比对: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inDir := filepath.Join(tmpDir, "in")
	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	inFile := filepath.Join(inDir, baseName)
	if err := os.WriteFile(inFile, raw, 0o600); err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), d.cfg.ClassTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, d.cfg.JavaPath,
		"-Xmx256m",
		"-jar", d.cfg.VineflowerJar,
		"--log-level=error",
		inFile,
		outDir,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("反编译超时（超过 %s），已退回按摘要比对", d.cfg.ClassTimeout)
		}
		return "", fmt.Errorf("反编译失败，已退回按摘要比对: %w", err)
	}

	// Locate generated .java file in outDir.
	wantJava := strings.TrimSuffix(baseName, path.Ext(baseName)) + ".java"
	outFile := filepath.Join(outDir, wantJava)
	b, err := os.ReadFile(outFile)
	if err != nil {
		// Fallback: pick first .java file in outDir.
		entries, _ := os.ReadDir(outDir)
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".java") {
				b, err = os.ReadFile(filepath.Join(outDir, e.Name()))
				if err == nil {
					break
				}
			}
		}
	}
	if err != nil {
		return "", errors.New("反编译未生成源码文件，已退回按摘要比对")
	}
	return string(b), nil
}

// decompileClassDiff attempts to decompile one own .class change into a unified
// source diff; on any failure it returns Decompiled=false with a clear note.
func (s *Store) decompileClassDiff(oldRec, newRec *FileRecord) (lines []DiffLine, decompiled bool, note string) {
	if s.decompiler == nil {
		return nil, false, ""
	}
	var oldSrc, newSrc string
	if oldRec != nil {
		if !oldRec.HasBlob {
			return nil, false, "旧版 class 未留存字节内容，已退回按摘要比对"
		}
		raw, err := s.ReadBlob(oldRec.SHA256)
		if err != nil {
			return nil, false, "读取旧版 class 失败，已退回按摘要比对"
		}
		src, err := s.decompiler.DecompileClass(oldRec.SHA256, oldRec.Path, raw)
		if err != nil {
			return nil, false, err.Error()
		}
		oldSrc = src
	}
	if newRec != nil {
		if !newRec.HasBlob {
			return nil, false, "新版 class 未留存字节内容，已退回按摘要比对"
		}
		raw, err := s.ReadBlob(newRec.SHA256)
		if err != nil {
			return nil, false, "读取新版 class 失败，已退回按摘要比对"
		}
		src, err := s.decompiler.DecompileClass(newRec.SHA256, newRec.Path, raw)
		if err != nil {
			return nil, false, err.Error()
		}
		newSrc = src
	}
	diffLines, diffNote := computeLineDiff(oldSrc, newSrc)
	return diffLines, true, diffNote
}
