package jfrog

// rc5 §16.1 Path A: `jfrog rt upload --spec=<file> --threads=N
// --retries=3` for many files instead of one jfrog.exe per file. The spec
// lists only the files the pre-transfer re-check found missing, each
// with an explicit source and target and "flat": "true"; no wildcard,
// regexp or overwrite material (ValidateUploadSpec). Files whose path
// holds a character the CLI's pattern handling treats specially stay
// on the per-file path.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// SpecThreads is the default number of files sent at once, SpecRetries
// the CLI's own retries per file (v1 1.39.7: `rt upload` accepts --spec,
// --threads, --retries).
const (
	SpecThreads = 4
	SpecRetries = 3
)

// SpecEntry is one generated file spec line.
type SpecEntry struct {
	Pattern string `json:"pattern"`
	Target  string `json:"target"`
	Flat    string `json:"flat"`
}

// BuildUploadSpec renders the spec JSON for entries (flat forced).
func BuildUploadSpec(entries []SpecEntry) ([]byte, error) {
	files := make([]SpecEntry, len(entries))
	for i, e := range entries {
		e.Flat = "true"
		files[i] = e
	}
	data, err := json.MarshalIndent(struct {
		Files []SpecEntry `json:"files"`
	}{files}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := ValidateUploadSpec(data); err != nil {
		return nil, err
	}
	return data, nil
}

// uploadingLinePrefix is the v1 CLI's INFO line at the start of each
// file transfer ("[Info] [Thread N] Uploading artifact: <local path>").
const uploadingLinePrefix = "Uploading artifact:"

// lineTap forwards complete stderr lines to fn and keeps a capped copy.
type lineTap struct {
	mu   sync.Mutex
	cap  *cappedWriter
	part []byte
	fn   func(line string)
}

func (w *lineTap) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.cap.Write(p)
	w.part = append(w.part, p...)
	for {
		i := strings.IndexByte(string(w.part), '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.part[:i]), "\r")
		w.part = w.part[i+1:]
		if w.fn != nil {
			w.fn(line)
		}
	}
	if len(w.part) > 64<<10 {
		w.part = w.part[len(w.part)-(64<<10):]
	}
	return len(p), nil
}

// specCall is one spec upload: the spec file, the directory to run in,
// how many files to send at once, and who follows it.
type specCall struct {
	specPath, dir string
	threads       int
	// onLine receives every stderr log line: the per-file "Uploading
	// artifact: <local path>" start line, "Attempt N - Failure …"
	// warnings and "[Thread N] Artifactory response: 403 …" refusals.
	onLine func(line string)
	// onRead receives the process's read counter about once a second,
	// where the system has one.
	onRead func(bytes int64)
}

// UploadSpec runs one spec upload. Its hooks are for display only: the
// post-upload snapshot decides what landed. The spec file is validated
// as read from disk right before the exec.
func (c *Client) UploadSpec(ctx context.Context, call specCall) (string, error) {
	data, err := os.ReadFile(call.specPath)
	if err != nil {
		return "", fmt.Errorf("读取上传清单失败: %w", err)
	}
	if err := ValidateUploadSpec(data); err != nil {
		return "", err
	}
	args := c.withServer("rt", "upload", "--spec="+call.specPath,
		fmt.Sprintf("--threads=%d", call.threads), fmt.Sprintf("--retries=%d", SpecRetries))
	if err := validateSpecUploadArgs(args); err != nil {
		return "", err
	}
	cmd := c.cmd(ctx, call.dir, args...)
	// INFO level for this call only: the per-file "Uploading
	// artifact" line is the heartbeat. It rides stderr; stdout keeps
	// the JSON summary.
	cmd.Env = append(cmd.Env, "JFROG_CLI_LOG_LEVEL=INFO")
	var stdout strings.Builder
	tap := &lineTap{cap: &cappedWriter{cap: stderrCap}, fn: call.onLine}
	cmd.Stdout = &stdout
	cmd.Stderr = tap
	runErr := cmd.Start()
	if runErr == nil {
		stop := watchReads(cmd.Process.Pid, call.onRead)
		runErr = cmd.Wait()
		stop()
	}
	text := strings.TrimRight(stdout.String(), "\n")
	if runErr != nil {
		tail := strings.TrimRight(tap.cap.String(), "\n")
		if tail == "" {
			tail = text
		}
		return text, fmt.Errorf("jfrog rt upload（批量）执行失败: %w（输出: %s）",
			runErr, tailText(errorOutput(c.scrubText(tail)), 800))
	}
	return text, nil
}

// watchReads reports pid's read counter every second until the returned
// function is called; that function returns once reporting has ended.
func watchReads(pid int, fn func(int64)) (stop func()) {
	if fn == nil {
		return func() {}
	}
	quit, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		tk := time.NewTicker(time.Second)
		defer tk.Stop()
		for {
			select {
			case <-quit:
				return
			case <-tk.C:
				if n, ok := readProcessReadBytes(pid); ok {
					fn(n)
				}
			}
		}
	}()
	return func() { close(quit); <-ended }
}

// writeSpecFile writes data to a fresh file under dir and returns its
// path; the caller removes it (a local scratch file, never remote).
func writeSpecFile(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, name+"-*.json")
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, strings.NewReader(string(data))); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return filepath.Clean(f.Name()), nil
}

// maxSpecTimeout caps the timeout of one spec upload call.
const maxSpecTimeout = 24 * time.Hour

// specStopSettle bounds the read-only query that records what landed
// when a stop interrupts a batch (the stop itself is already done:
// the CLI process tree was killed with the task context).
const specStopSettle = 5 * time.Second

// threadTag extracts "[Thread N]" from a CLI log line ("" if none).
func threadTag(line string) string {
	i := strings.Index(line, "[Thread ")
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(line[i:], ']')
	if j < 0 {
		return ""
	}
	return line[i : i+j+1]
}

// batchOutcome is what uploadBatch hands back to processFolder.
type batchOutcome struct {
	rest    []string               // still to upload one by one
	settled map[string]remoteEntry // fresh post-batch snapshot (reusable as the verification when rest is empty)
	res     pfResult
	final   bool // folder (or task) decided; processFolder returns res
}

// uploadBatch is the Path A step of processFolder. It uploads the
// spec-safe files of missing through the CLI — in one call, or, when
// folders share the task's connections, in one call per connection used
// (splitCalls) — then settles every one of them against a FRESH remote
// snapshot: equal triple = uploaded; present but different = the folder
// is intercepted (someone placed a same-named file; never overwritten);
// absent = handed back, with the spec-unsafe files, to the per-file loop
// (which keeps its retries and 403 rule).
func (m *Manager) uploadBatch(id string, idx int, folderAbs string, fr FolderResult, missing []string, manifest map[string]fileCheck, share *connShare) batchOutcome {
	if m.HTTP != nil {
		if len(missing) == 0 {
			return batchOutcome{rest: missing}
		}
		m.logTask(id, fmt.Sprintf("文件夹 %s：%d 个文件经实验传输（HTTP，先秒传）上传", fr.Name, len(missing)))
		prog := m.newBatchProgress(id, idx, fr.Name, missing, manifest)
		windows := map[string]fileWindow{}
		return m.settleBatch(id, idx, fr, missing, manifest, missing, prog, windows, func(ctx context.Context) error {
			return m.httpTransferTimed(ctx, id, folderAbs, fr, missing, manifest, prog, windows, share)
		})
	}
	var batch []string
	for _, rel := range missing {
		if SpecSafePath(filepath.Join(folderAbs, filepath.FromSlash(rel))) && SpecSafePath(fr.TargetPrefix+rel) {
			batch = append(batch, rel)
		}
	}
	if len(batch) == 0 || len(batch) < 2 && share == nil {
		return batchOutcome{rest: missing}
	}
	calls, threads := [][]string{bySizeDesc(batch, manifest)}, m.connections()
	how := fmt.Sprintf("批量上传（--threads=%d --retries=%d）", threads, SpecRetries)
	if share != nil {
		calls, threads = splitCalls(batch, manifest), 1
		how = fmt.Sprintf("分 %d 次批量上传（每次 --threads=1 --retries=%d）", len(calls), SpecRetries)
	}
	var specs []specFile
	defer func() {
		for _, s := range specs {
			_ = os.Remove(s.path)
		}
	}()
	for _, rels := range calls {
		s, err := m.writeCallSpec(id, folderAbs, fr.TargetPrefix, rels)
		if err != nil {
			m.logTask(id, "批量上传清单未能生成，改为逐个上传："+err.Error())
			return batchOutcome{rest: missing}
		}
		specs = append(specs, s)
	}
	m.logTask(id, fmt.Sprintf("文件夹 %s：%d 个文件%s，其余 %d 个逐个上传", fr.Name, len(batch), how, len(missing)-len(batch)))
	prog := m.newBatchProgress(id, idx, fr.Name, batch, manifest)
	windows := map[string]fileWindow{}
	return m.settleBatch(id, idx, fr, missing, manifest, batch, prog, windows, func(ctx context.Context) error {
		var wg sync.WaitGroup
		var errs, failed []error // failed is guarded by prog.mu
		left := make([]connCall, len(specs))
		for i, s := range specs {
			left[i] = newConnCall(s.rels, manifest)
		}
		todo := slices.Clone(specs)
		for len(todo) > 0 {
			// One after another, biggest first: the folder asks for its
			// next connection only when this call has one.
			i, release := share.acquire(left...)
			s := todo[i]
			todo, left = slices.Delete(todo, i, i+1), slices.Delete(slices.Clone(left), i, i+1)
			if ctx.Err() != nil || m.stopRequested(id) || m.aborted() {
				release(false)
				break
			}
			send, differ, err := m.lookAgain(id, idx, fr, s.rels, manifest, share)
			if err == nil && len(differ) == 0 && len(send) < len(s.rels) {
				prog.present(s.rels, send)
				if len(send) > 0 {
					if s, err = m.writeCallSpec(id, folderAbs, fr.TargetPrefix, send); err == nil {
						defer os.Remove(s.path)
					}
				}
			}
			if err != nil || len(differ) > 0 {
				// The snapshot after the calls in flight decides: it
				// blocks the folder for a different file; what a
				// failed look left is looked at again one by one.
				release(false)
				errs = append(errs, err)
				break
			}
			if len(send) == 0 {
				release(true)
				continue
			}
			prog.hit(m.markRepeated(id, fr, s.rels, manifest, share))
			wg.Add(1)
			go func() {
				defer wg.Done()
				follow := prog.newCall(s.byLocal)
				start := time.Now()
				_, err := m.cli.UploadSpec(ctx, specCall{specPath: s.path, dir: folderAbs, threads: threads, onLine: follow.onLine, onRead: follow.onRead})
				end := time.Now()
				follow.end(err == nil)
				release(err == nil)
				prog.mu.Lock()
				defer prog.mu.Unlock()
				failed = append(failed, err)
				for _, rel := range s.rels {
					windows[rel] = fileWindow{start: start, end: end, shared: len(s.rels) > 1}
				}
			}()
		}
		wg.Wait()
		return errors.Join(append(errs, failed...)...)
	})
}

// specFile is the written spec of one CLI call.
type specFile struct {
	path    string
	rels    []string
	byLocal map[string]string // specLocalKey(local path) -> rel
}

func (m *Manager) writeCallSpec(id, folderAbs, targetPrefix string, rels []string) (specFile, error) {
	s := specFile{rels: rels, byLocal: map[string]string{}}
	entries := make([]SpecEntry, 0, len(rels))
	for _, rel := range rels {
		src := filepath.Join(folderAbs, filepath.FromSlash(rel))
		entries = append(entries, SpecEntry{Pattern: src, Target: targetPrefix + rel})
		s.byLocal[specLocalKey(src)] = rel
	}
	data, err := BuildUploadSpec(entries)
	if err != nil {
		return s, err
	}
	s.path, err = writeSpecFile(filepath.Join(m.dir, "specs"), id, data)
	return s, err
}

// fileWindow is the transfer window of one file, or of the CLI call
// that carried it together with others.
type fileWindow struct {
	start, end time.Time
	hit        bool // deployed by checksum (Path B sees it)
	shared     bool // the window covers several files
}

// settleBatch runs one folder's transfer (Path A's CLI calls or Path B's
// HTTP transfer) under the batch timeout, then settles every file of
// batch against a fresh remote snapshot. prog collects the files the
// server answered 403; windows (guarded by prog.mu) the transfer times.
func (m *Manager) settleBatch(id string, idx int, fr FolderResult, missing []string, manifest map[string]fileCheck, batch []string, prog *batchProgress, windows map[string]fileWindow, transfer func(ctx context.Context) error) batchOutcome {
	timeout := m.UploadTimeout * time.Duration(len(batch))
	if timeout <= 0 || timeout > maxSpecTimeout {
		timeout = maxSpecTimeout
	}
	ctx, cancel := m.taskCallCtx(id, timeout)
	upErr := transfer(ctx) // returns once every call and worker has ended
	cancel()
	refused := prog.refused
	if m.aborted() {
		return batchOutcome{res: pfShutdown, final: true}
	}

	landed, unverified := map[string]bool{}, map[string]bool{}
	markLanded := func(remote map[string]remoteEntry) (diff []string) {
		for _, rel := range batch {
			re, ok := remote[rel]
			switch {
			case ok && tripleEqual(manifest[rel], re):
				landed[rel] = true
			case ok && (re.SHA1 == "" || re.MD5 == ""):
				// JFrog names no comparison value: neither ours nor
				// someone else's. The verification says so.
				unverified[rel] = true
			case ok:
				diff = append(diff, rel)
			}
		}
		m.mutate(id, func(t *Task) {
			r := &t.Folders[idx]
			for i := range t.Files {
				f := &t.Files[i]
				rel := strings.TrimPrefix(f.Rel, fr.Name+"/")
				if f.Sub != fr.Name || f.State != FilePending || !landed[rel] {
					continue
				}
				if refused[rel] {
					// PUT refused (403) yet the identical file is
					// there: already present, as on the per-file
					// path (§5).
					f.State = FileSkipped
					f.Attempts = 1
					r.Skipped++
					r.DoneBytes += f.Size
					t.DoneBytes += f.Size
					m.logLocked(t, fmt.Sprintf("文件 %s 上传被拒（403）后重查远端三项比对一致，按已存在计", f.Rel))
					continue
				}
				f.State = FileUploaded
				if w, ok := windows[rel]; ok {
					setTransferWindow(f, w.start, w.end)
					f.ChecksumHit = f.ChecksumHit || w.hit
					f.BatchWindow = w.shared
				}
				f.SentBytes = f.Size
				f.Attempts = 1 + f.Retries
				r.Uploaded++
				r.DoneBytes += f.Size
				t.DoneBytes += f.Size
			}
			r.clearLive()
			r.CurrentFile = ""
		})
		return diff
	}

	if m.stopRequested(id) {
		// The CLI and its process tree are gone (task context
		// cancelled); an interrupted PUT leaves no artifact.
		// Record what did land with one bounded read-only query
		// so the folder reads 已停止（可续传） truthfully; if it
		// fails, the resume pre-check finds it instead.
		sctx, scancel := context.WithTimeout(m.ctx, specStopSettle)
		remote, serr := m.snapshotFolder(sctx, fr.TargetPrefix)
		scancel()
		if serr == nil && !m.aborted() {
			markLanded(remote)
		}
		if m.aborted() {
			return batchOutcome{res: pfShutdown, final: true}
		}
		return batchOutcome{res: pfStopped, final: true}
	}

	sctx, scancel := m.taskCallCtx(id, m.SearchTimeout)
	remote, serr := m.snapshotFolder(sctx, fr.TargetPrefix)
	scancel()
	if m.aborted() {
		return batchOutcome{res: pfShutdown, final: true}
	}
	if m.stopRequested(id) {
		return batchOutcome{res: pfStopped, final: true}
	}
	if serr != nil {
		m.setFolderOutcome(id, idx, OutcomeUndetermined,
			"批量上传后查询远端失败，无法判定（不判上传成功）: "+serr.Error(),
			func(r *FolderResult) {
				if tail := searchErrTail(serr); tail != "" {
					r.Detail = m.scrubDetail(tail)
				}
			})
		return batchOutcome{res: pfDone, final: true}
	}
	if diff := markLanded(remote); len(diff) > 0 {
		m.blockDifferent(id, idx, fr, diff, manifest, remote)
		return batchOutcome{res: pfDone, final: true}
	}
	var rest []string
	for _, rel := range missing {
		if !landed[rel] && !unverified[rel] {
			rest = append(rest, rel)
		}
	}
	if upErr != nil || len(rest) > 0 {
		msg := fmt.Sprintf("文件夹 %s：批量上传完成 %d/%d", fr.Name, len(landed), len(batch))
		if upErr != nil {
			msg += "（传输报错：" + m.scrubDetail(upErr.Error()) + "）"
		}
		if len(rest) > 0 {
			msg += fmt.Sprintf("，剩余 %d 个逐个上传", len(rest))
		}
		m.logTask(id, msg)
	}
	out := batchOutcome{rest: rest, res: pfDone}
	if len(rest) == 0 {
		out.settled = remote
	}
	return out
}

// specLocalKey normalizes a local path for matching the CLI's
// "Uploading artifact" line back to a file (case-insensitive on
// Windows, separators unified).
func specLocalKey(p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// logTask appends one line to the task log.
func (m *Manager) logTask(id, line string) {
	m.mutate(id, func(t *Task) { m.logLocked(t, m.scrubDetail(line)) })
}
