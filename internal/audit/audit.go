// Package audit writes the access log with daily rotation (plan §8.3).
// The writer is self-rolled on the standard library (no heavy dependency),
// mutex-guarded for concurrent handlers, and degrades to stderr on failure
// so logging never takes the service down.
package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// EscapeField makes an IDENTITY field (login / display name) safe
// for the space-separated plain-text log format (plan-0.8.0 §11 M3,
// hardening item S1): a display name containing spaces would
// otherwise shift the field columns and could make a forged name
// look like a different user; control characters could forge whole
// lines. Backslash is escaped first so the encoding stays
// unambiguous; values without any of these characters pass through
// byte-identical.
func EscapeField(s string) string {
	if !strings.ContainsAny(s, "\\ \t\r\n") {
		return s
	}
	r := strings.NewReplacer(
		"\\", "\\\\",
		" ", "\\s",
		"\t", "\\t",
		"\r", "\\r",
		"\n", "\\n",
	)
	return r.Replace(s)
}

// EscapeControl escapes only the line-structure breakers
// (backslash + control characters) in server-composed fields
// (action / path / result). Those fields legitimately contain
// spaces in the established log format (e.g. the action "JFrog
// 目标路径设置" and file names), so spaces stay readable; what S1
// must guarantee everywhere is that no field can forge a new line
// or fake the escape encoding.
func EscapeControl(s string) string {
	if !strings.ContainsAny(s, "\\\t\r\n") {
		return s
	}
	r := strings.NewReplacer(
		"\\", "\\\\",
		"\t", "\\t",
		"\r", "\\r",
		"\n", "\\n",
	)
	return r.Replace(s)
}

// DailyWriter appends lines to <dir>/<prefix>YYYY-MM-DD.log, rotating when
// the calendar day changes.
type DailyWriter struct {
	dir    string
	prefix string

	mu  sync.Mutex
	day string
	f   *os.File
}

// NewDailyWriter creates the log directory if needed.
func NewDailyWriter(dir, prefix string) (*DailyWriter, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建日志目录 %s 失败: %w", dir, err)
	}
	return &DailyWriter{dir: dir, prefix: prefix}, nil
}

// WriteLine appends one line (without trailing newline) stamped for today.
func (w *DailyWriter) WriteLine(line string) {
	now := time.Now()
	w.appendLine(now, fmt.Sprintf("%s %s", now.Format(time.RFC3339), line))
}

// Record is one structured audit entry (0.8.2,
// S8-1): from 0.8.2 the operation log's NEW lines are
// one JSON object per line with exactly these fields, so a name
// or path containing spaces can no longer shift columns or forge
// fields (the S1 concern the old space-separated format needed
// EscapeField for). The reader (read.go) still parses pre-0.8.2
// text lines best-effort.
type Record struct {
	Time   string `json:"time"`
	Login  string `json:"login"`
	Name   string `json:"name"`
	IP     string `json:"ip"`
	Action string `json:"action"`
	Object string `json:"object"`
	Result string `json:"result"`
}

// WriteRecord appends one Record as a single JSON line. The
// timestamp lives inside the JSON (no text prefix); an empty
// Time is stamped with the current time.
func (w *DailyWriter) WriteRecord(rec Record) {
	now := time.Now()
	if rec.Time == "" {
		rec.Time = now.Format(time.RFC3339)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		fmt.Fprintf(os.Stderr, "审计记录序列化失败: %v（降级 stderr）\n", err)
		return
	}
	w.appendLine(now, strings.TrimRight(buf.String(), "\n"))
}

// appendLine appends one fully-formed line (no trailing newline
// in line) to today's file, rotating at the calendar day.
func (w *DailyWriter) appendLine(now time.Time, line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	day := now.Format("2006-01-02")
	if w.f == nil || w.day != day {
		if w.f != nil {
			w.f.Close()
			w.f = nil
		}
		path := filepath.Join(w.dir, w.prefix+day+".log")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "访问日志打开失败 %s: %v（降级 stderr）\n", path, err)
			fmt.Fprintf(os.Stderr, "%s\n", line)
			return
		}
		w.f = f
		w.day = day
	}
	// ONE Write call for the whole line, newline included
	// (confirmation batch, audit item): concurrent
	// appenders — the service plus the account/cleanup/target
	// CLIs — must never interleave half-lines; a single Write
	// under O_APPEND is the atomic unit, and the mutex above
	// serializes writers inside this process.
	if _, err := w.f.Write([]byte(line + "\n")); err != nil {
		fmt.Fprintf(os.Stderr, "访问日志写入失败: %v\n", err)
	}
}

// Close flushes/closes the current file.
func (w *DailyWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		w.f.Close()
		w.f = nil
	}
}
