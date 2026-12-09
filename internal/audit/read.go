package audit

// Read-only audit viewer (0.8.2, F5): the operation log
// (§8.3) lives in daily files <dir>/audit-YYYY-MM-DD.log, one
// line per operation. From 0.8.2 (S8-1)
// new lines are one JSON object per line (see Record in
// audit.go); pre-0.8.2 lines are plain text:
//
//	<RFC3339> <login> <display-name> <ip> <action...> <path> <result...>
//
// login / display-name / path are EscapeField-encoded (no spaces,
// backslash escapes); action and result are EscapeControl-encoded
// (spaces preserved, only line-structure breakers escaped). The
// reader parses JSON lines directly and text lines best-effort:
// the timestamp, login, display name and IP are positional; the
// path token is located by shape (a lone "-", a slash path, a
// doubled-backslash Windows path, or a 32-hex task id) and
// everything between the IP and the path is the action,
// everything after it the result. A text line that does not
// parse still surfaces as a Legacy raw entry when its leading
// timestamp parses — never fatal, and a corrupt line must not
// hide the rest of the day.
//
// Filtering is substring-based (user matches login OR display
// name; action matches the parsed action, falling back to the raw
// remainder when the action could not be isolated; object matches
// the path). Results are newest-first, returned one page at a
// time (S8-2: page parameter, fixed page size); Total is the
// count of matching lines across the scanned files.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Entry is one parsed audit-log line. The JSON field names
// match the log line's Record fields exactly (login / object —
// the two naming surfaces were unified in the 0.8.2
// confirmation batch; the viewer response no longer renames
// them to user / path).
type Entry struct {
	Time   time.Time `json:"time"`
	Login  string    `json:"login"` // login name
	Name   string    `json:"name"`  // display name
	IP     string    `json:"ip"`
	Action string    `json:"action"`
	Object string    `json:"object"`
	Result string    `json:"result"`
	// Legacy marks a pre-0.8.2 text line that could NOT be
	// parsed into fields: the viewer
	// shows Raw verbatim with an 「旧格式」 badge. Lines that
	// parse — old text format or new JSON — carry Legacy=false.
	Legacy bool `json:"legacy"`
	// Raw is the original line, set only for Legacy entries.
	Raw string `json:"raw,omitempty"`
}

// Filter selects audit entries. Zero From/To means unbounded;
// ReadEntries applies the 7-day default only when the caller
// asks for it via DefaultRange.
type Filter struct {
	From   time.Time
	To     time.Time
	User   string // substring, login or display name
	Action string // substring
	Object string // substring, object/path
	// Page is 1-based (<=0 means 1). PageSize <=0 means the
	// standard viewer page (DefaultPageSize).
	Page     int
	PageSize int
}

// DefaultRange is the viewer's default window when the caller
// passes no range: the last 7 days.
const DefaultRange = 7 * 24 * time.Hour

// MaxRange caps one viewer query (S8-2):
// at most 90 days per request; the handler refuses beyond it.
const MaxRange = 90 * 24 * time.Hour

// DefaultPageSize is the viewer's fixed page size (S8-2).
const DefaultPageSize = 100

// unescape reverses EscapeField / EscapeControl: \\ → \, \s →
// space, \t → tab, \r → CR, \n → LF. A trailing lone backslash
// and unknown escapes pass through unchanged.
func unescape(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '\\':
			b.WriteByte('\\')
		case 's':
			b.WriteByte(' ')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		default:
			b.WriteByte(s[i])
			b.WriteByte(s[i+1])
		}
		i++
	}
	return b.String()
}

// isPathToken reports whether a raw token can be the path field:
// a lone "-", a slash path, a Windows path (escaped backslashes),
// or a 32-hex task id.
func isPathToken(tok string) bool {
	if tok == "-" {
		return true
	}
	if strings.Contains(tok, "/") {
		return true
	}
	if strings.Contains(tok, "\\\\") {
		return true
	}
	if len(tok) == 32 {
		hex := true
		for i := 0; i < len(tok); i++ {
			c := tok[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				hex = false
				break
			}
		}
		if hex {
			return true
		}
	}
	return false
}

// parseJSONLine parses a 0.8.2+ JSON audit line (S8-1). ok=false
// means the line is not a well-formed Record (the caller falls
// back to the legacy text parse).
func parseJSONLine(line string) (Entry, bool) {
	var rec Record
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		return Entry{}, false
	}
	ts, err := time.Parse(time.RFC3339, rec.Time)
	if err != nil {
		return Entry{}, false
	}
	return Entry{
		Time: ts, Login: rec.Login, Name: rec.Name, IP: rec.IP,
		Action: rec.Action, Object: rec.Object, Result: rec.Result,
	}, true
}

// parseLine parses one audit-log line. A JSON line (0.8.2+) is
// decoded directly; a pre-0.8.2 text line is parsed best-effort.
// ok=false means the line is unusable (bad timestamp or too few
// fields); the caller decides whether it still surfaces as a
// legacy raw entry (see ReadEntries).
func parseLine(line string) (Entry, bool) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "{") {
		if e, ok := parseJSONLine(trimmed); ok {
			return e, true
		}
	}
	var e Entry
	rest := strings.TrimRight(line, "\r\n")
	if rest == "" {
		return e, false
	}
	toks := strings.Split(rest, " ")
	if len(toks) < 5 {
		return e, false
	}
	ts, err := time.Parse(time.RFC3339, toks[0])
	if err != nil {
		return e, false
	}
	e.Time = ts
	e.Login = unescape(toks[1])
	e.Name = unescape(toks[2])
	e.IP = toks[3]
	// Locate the path token; action is everything before it,
	// result everything after it.
	pathIdx := -1
	for i := 4; i < len(toks); i++ {
		if isPathToken(toks[i]) {
			pathIdx = i
			break
		}
	}
	if pathIdx < 0 {
		// No path-shaped token: the whole remainder is the
		// action; the result is unknown. The line is still
		// usable for time/user/action filtering.
		e.Action = unescape(strings.Join(toks[4:], " "))
		return e, true
	}
	e.Action = unescape(strings.Join(toks[4:pathIdx], " "))
	e.Object = unescape(toks[pathIdx])
	if pathIdx+1 < len(toks) {
		e.Result = unescape(strings.Join(toks[pathIdx+1:], " "))
	}
	return e, true
}

// entryMatches applies the Filter to one parsed entry; raw is
// the unparsed line, used by the action filter's fallback (an
// action that could not be isolated is matched against the raw
// remainder).
func entryMatches(e Entry, raw string, f Filter) bool {
	if !f.From.IsZero() && e.Time.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && e.Time.After(f.To) {
		return false
	}
	if f.User != "" && !strings.Contains(e.Login, f.User) && !strings.Contains(e.Name, f.User) {
		return false
	}
	if f.Action != "" && !strings.Contains(e.Action, f.Action) && !strings.Contains(raw, f.Action) {
		return false
	}
	if f.Object != "" && !strings.Contains(e.Object, f.Object) && !strings.Contains(raw, f.Object) {
		return false
	}
	return true
}

// maxAuditLineBytes bounds how much of one audit line is held
// in memory (walkthrough, B4 follow-up): real
// records are far below it; a longer line is corrupt by
// construction and is dropped whole, never parsed.
const maxAuditLineBytes = 4 << 20

// readLineCapped reads one '\n'-terminated line from rd,
// retaining at most maxAuditLineBytes. Once the cap is hit the
// rest of the line is still consumed (so the next call starts
// at the next line) but discarded, and truncated reports true.
// The error is the underlying read error — io.EOF when the
// stream ends with (or within) this line, mirroring
// bufio.Reader.ReadString's contract.
func readLineCapped(rd *bufio.Reader) (line string, truncated bool, err error) {
	var buf []byte
	for {
		frag, ferr := rd.ReadSlice('\n')
		if len(frag) > 0 {
			if truncated {
				// Discard mode: consume without retaining.
			} else if room := maxAuditLineBytes - len(buf); len(frag) <= room {
				buf = append(buf, frag...)
			} else {
				if room > 0 {
					buf = append(buf, frag[:room]...)
				}
				truncated = true
			}
		}
		if ferr == bufio.ErrBufferFull {
			continue
		}
		return string(buf), truncated, ferr
	}
}

// ReadEntries scans audit-*.log under dir (newest file first) and
// returns ONE PAGE of matching entries newest-first plus the
// total match count (S8-2 pagination: fixed page size, page
// parameter — this replaces the pre-0.8.2 Limit truncation;
// 口径变更来源). Files outside [From, To]
// are skipped by filename date when both bounds are set; the
// per-line timestamp is the authority. An unreadable directory
// yields an empty result, not an error — the viewer must never
// fail the admin page when the log directory is absent.
//
// A pre-0.8.2 text line that cannot be parsed into fields still
// surfaces — as a Legacy entry carrying the raw line — provided
// its leading timestamp parses (every line the DailyWriter ever
// wrote carries one), so the viewer can show it verbatim with an
// 「旧格式」 badge instead of silently dropping history.
// Lines without a parseable timestamp cannot
// be placed in any time window and are skipped, as are blank
// lines and over-cap lines (dropped whole by readLineCapped).
func ReadEntries(dir string, f Filter) (entries []Entry, total int, err error) {
	page := f.Page
	if page <= 0 {
		page = 1
	}
	pageSize := f.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	files, _ := filepath.Glob(filepath.Join(dir, "audit-*.log"))
	sort.Strings(files)
	// Newest first.
	for i, j := 0, len(files)-1; i < j; i, j = i+1, j-1 {
		files[i], files[j] = files[j], files[i]
	}
	var all []Entry
	for _, path := range files {
		base := filepath.Base(path)
		if len(base) >= len("audit-2006-01-02.log") {
			if day, perr := time.Parse("2006-01-02", base[len("audit-"):len("audit-")+10]); perr == nil {
				// A file holds one calendar day; skip it wholly
				// only when it cannot overlap the window.
				if !f.From.IsZero() && day.Add(24*time.Hour).Before(f.From) {
					continue
				}
				if !f.To.IsZero() && day.After(f.To) {
					continue
				}
			}
		}
		fh, ferr := os.Open(path)
		if ferr != nil {
			continue
		}
		// Line reading goes through readLineCapped, NOT
		// bufio.Scanner: a Scanner has a hard token-length cap
		// (64KB by default; any raised cap still exists), and
		// hitting it aborts the scan — one over-long line would
		// take the whole day's remaining records with it
		// (walkthrough, B4). ReadString has no such cap
		// but holds the WHOLE line in memory, so a multi-GB
		// corrupt line would be read in full
		// (follow-up). readLineCapped keeps at most
		// maxAuditLineBytes of a line: the remainder is read
		// and discarded, the truncated line is never parsed,
		// and the next line reads normally. Only a genuine
		// I/O error aborts the read.
		rd := bufio.NewReaderSize(fh, 64*1024)
		for {
			raw, truncated, rerr := readLineCapped(rd)
			if raw != "" && !truncated {
				if e, ok := parseLine(raw); ok {
					if entryMatches(e, raw, f) {
						all = append(all, e)
					}
				} else if e, ok := rawLegacyEntry(raw); ok && entryMatches(e, raw, f) {
					all = append(all, e)
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				_ = fh.Close()
				return nil, 0, fmt.Errorf("读取审计日志 %s 失败: %w", path, rerr)
			}
		}
		_ = fh.Close()
	}
	// Newest first across files.
	sort.SliceStable(all, func(i, j int) bool { return all[i].Time.After(all[j].Time) })
	total = len(all)
	start := (page - 1) * pageSize
	if start > len(all) {
		start = len(all)
	}
	end := start + pageSize
	if end > len(all) {
		end = len(all)
	}
	pageEntries := all[start:end]
	if pageEntries == nil {
		pageEntries = []Entry{}
	}
	return pageEntries, total, nil
}

// rawLegacyEntry builds the Legacy entry for a text line that
// failed field parsing: the leading RFC3339 timestamp (which the
// DailyWriter always prepended) places it in time; the line
// itself is carried verbatim in Raw/Result for display. Lines
// without a parseable leading timestamp yield ok=false.
func rawLegacyEntry(raw string) (Entry, bool) {
	trimmed := strings.TrimRight(raw, "\r\n")
	if trimmed == "" {
		return Entry{}, false
	}
	first := trimmed
	if i := strings.IndexByte(trimmed, ' '); i >= 0 {
		first = trimmed[:i]
	}
	ts, err := time.Parse(time.RFC3339, first)
	if err != nil {
		return Entry{}, false
	}
	return Entry{Time: ts, Legacy: true, Raw: trimmed, Result: trimmed}, true
}
