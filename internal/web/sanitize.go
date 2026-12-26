package web

// G2 / N9-02: unified public-response path sanitization.
//
// No HTTP response (HTML page, JSON error or status payload, plain-text
// download/manifest/hash error) may expose a server-side absolute path
// (Windows drive-letter path, UNC path, or configured storage.root /
// storage.data_dir / storage.tmp_dir prefix). Local server and audit logs
// keep the full path for operators; this layer strips server prefixes
// down to relative/version paths and scrubs any remaining OS absolute
// paths right at the HTTP boundary.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"version-relay/internal/config"
)

const redactedServerPath = "[服务端路径]"

type rootPrefix struct {
	raw        string // cleaned form (native or slash)
	lower      string // lower-cased for case-insensitive matching
	ignoreCase bool   // true for Windows drive/UNC prefixes
	sep        byte   // '\\' or '/'
}

// pathSanitizer strips configured server directory prefixes and scrubs
// any remaining Windows drive-letter, UNC, or OS-level absolute paths
// from text destined for HTTP responses.
type pathSanitizer struct {
	prefixes []rootPrefix
}

// defaultPathSanitizer handles drive-letter, UNC, and OS-error Unix paths
// even when a helper is invoked directly in a unit test without Server's
// middleware.
var defaultPathSanitizer = &pathSanitizer{}

func newPathSanitizer(cfg *config.Config) *pathSanitizer {
	ps := &pathSanitizer{}
	if cfg == nil {
		return ps
	}
	var dirs []string
	addDir := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		// Separator-agnostic matching (revision):
		// a Windows-style absolute prefix must survive verbatim on a
		// non-Windows host, where filepath.Abs would treat it as a
		// relative path and prepend the working directory.
		if isWindowsAbsPrefix(p) && filepath.Separator == '/' {
			dirs = append(dirs, strings.TrimRight(p, `\/`))
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			dirs = append(dirs, abs)
			if eval, err := filepath.EvalSymlinks(abs); err == nil && eval != abs {
				dirs = append(dirs, eval)
			}
		} else {
			dirs = append(dirs, filepath.Clean(p))
		}
	}
	addDir(cfg.Storage.Root)
	addDir(cfg.Storage.DataDir)
	addDir(cfg.Storage.TmpDir)
	if cli := strings.TrimSpace(cfg.JFrog.CLIPath); cli != "" {
		if filepath.IsAbs(cli) {
			addDir(filepath.Dir(cli))
		} else if isWindowsAbsPrefix(cli) {
			// Same separator-agnostic rule as addDir above.
			if i := strings.LastIndexAny(cli, `\/`); i > 0 {
				addDir(cli[:i])
			}
		}
	}

	seen := map[string]bool{}
	for _, d := range dirs {
		clean := filepath.Clean(d)
		if clean == "" || clean == "." || clean == string(filepath.Separator) {
			continue
		}
		variants := []struct {
			val string
			sep byte
		}{
			{strings.TrimRight(clean, `\/`), filepath.Separator},
			{strings.TrimRight(strings.ReplaceAll(clean, `\`, "/"), "/"), '/'},
			{strings.TrimRight(strings.ReplaceAll(clean, "/", `\`), `\`), '\\'},
		}
		for _, v := range variants {
			if v.val == "" || len(v.val) <= 2 && strings.HasSuffix(v.val, ":") {
				continue
			}
			ic := isWindowsAbsPrefix(v.val)
			key := v.val
			if ic {
				key = strings.ToLower(key)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			ps.prefixes = append(ps.prefixes, rootPrefix{
				raw:        v.val,
				lower:      strings.ToLower(v.val),
				ignoreCase: ic,
				sep:        v.sep,
			})
		}
	}
	// Longest prefix first so <data_dir>/tmp matches before <data_dir>.
	sort.Slice(ps.prefixes, func(i, j int) bool {
		return len(ps.prefixes[i].raw) > len(ps.prefixes[j].raw)
	})
	return ps
}

func isWindowsAbsPrefix(p string) bool {
	if len(p) >= 2 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' {
		return true
	}
	return strings.HasPrefix(p, `\\`)
}

var (
	// Go *os.PathError / *os.LinkError style: "open C:\some dir\file.txt: access denied"
	// or "open /var/lib/app/file.txt: permission denied".
	reOSVerbWinPath = regexp.MustCompile(`(?i)\b(open|openat|stat|lstat|remove|removeall|rename|mkdir|read|write|create|chmod|chtimes|link|symlink|readlink|readdir)\s+([A-Za-z]:[\\/][^:\r\n]+?):`)
	reOSVerbUNCPath = regexp.MustCompile(`(?i)\b(open|openat|stat|lstat|remove|removeall|rename|mkdir|read|write|create|chmod|chtimes|link|symlink|readlink|readdir)\s+(\\\\[^\\\r\n:]+\\[^\\\r\n:]+(?:\\[^:\r\n]+)?):`)
	reOSVerbUnixAbs = regexp.MustCompile(`(?i)\b(open|openat|stat|lstat|remove|removeall|rename|mkdir|read|write|create|chmod|chtimes|link|symlink|readlink|readdir)\s+(/[^:\r\n]+?):`)

	// Catch-all UNC paths (\\host\share\...) and Windows drive paths (C:\... or C:/...).
	reUNCPath      = regexp.MustCompile(`\\\\[^\s"'<>|:,;)\]}/\\]+\\[^\s"'<>|:,;)\]}/\\]+(?:[\\/][^\s"'<>|:,;)\]}]*)?`)
	reWinDrivePath = regexp.MustCompile(`(^|[^\p{L}\p{N}_])([A-Za-z]:[\\/][^\s"'<>|:,;)\]}]*)`)

	// Catch-all Unix OS absolute roots (never touches web routes like /api/, /browse/, /dl/, /zip/, /static/).
	reUnixOSAbsPath = regexp.MustCompile(`(^|[^\p{L}\p{N}_./:])(/(?:tmp|var|home|root|opt|etc|usr|Users|private|mnt|srv|proc|sys)/[^\s"'<>|:,;)\]}]*)`)
)

func safeBaseOfPath(p string) string {
	slash := strings.ReplaceAll(strings.TrimRight(p, `\/`), `\`, "/")
	base := path.Base(slash)
	if base == "" || base == "." || base == "/" || strings.Contains(base, ":") {
		return redactedServerPath
	}
	return base
}

// diskFullWords puts the operating system's (and SQLite's) words for a
// full disk into Chinese: this is what an uploader sees.
var diskFullWords = strings.NewReplacer(
	"no space left on device", "服务器磁盘已满，请管理员腾出空间后重试",
	"There is not enough space on the disk.", "服务器磁盘已满，请管理员腾出空间后重试",
	"database or disk is full", "服务器磁盘已满，请管理员腾出空间后重试",
)

// Sanitize removes configured server directory prefixes (turning them into
// relative paths) and scrubs any remaining drive-letter, UNC, or OS absolute
// paths from text.
func (ps *pathSanitizer) Sanitize(text string) string {
	if text == "" {
		return text
	}
	out := text
	if ps != nil {
		for _, pf := range ps.prefixes {
			out = stripPrefix(out, pf)
		}
	}
	out = reOSVerbUNCPath.ReplaceAllStringFunc(out, func(m string) string {
		sub := reOSVerbUNCPath.FindStringSubmatch(m)
		if len(sub) != 3 {
			return redactedServerPath
		}
		return sub[1] + " " + safeBaseOfPath(sub[2]) + ":"
	})
	out = reOSVerbWinPath.ReplaceAllStringFunc(out, func(m string) string {
		sub := reOSVerbWinPath.FindStringSubmatch(m)
		if len(sub) != 3 {
			return redactedServerPath
		}
		return sub[1] + " " + safeBaseOfPath(sub[2]) + ":"
	})
	out = reOSVerbUnixAbs.ReplaceAllStringFunc(out, func(m string) string {
		sub := reOSVerbUnixAbs.FindStringSubmatch(m)
		if len(sub) != 3 {
			return redactedServerPath
		}
		return sub[1] + " " + safeBaseOfPath(sub[2]) + ":"
	})
	out = reUNCPath.ReplaceAllString(out, redactedServerPath)
	out = reWinDrivePath.ReplaceAllString(out, "${1}"+redactedServerPath)
	out = reUnixOSAbsPath.ReplaceAllString(out, "${1}"+redactedServerPath)
	return diskFullWords.Replace(out)
}

// stripPrefix replaces every occurrence of pf in s. When followed by a
// path separator and a relative tail, the prefix+separator is removed
// and backslashes in the immediately following path segment are normalized
// to forward slashes; when matched bare (no relative tail), it is replaced
// with redactedServerPath.
func stripPrefix(s string, pf rootPrefix) string {
	n := len(pf.raw)
	if n == 0 || len(s) < n {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	hay := s
	needle := pf.raw
	if pf.ignoreCase {
		hay = strings.ToLower(s)
		needle = pf.lower
	}
	changed := false
	i := 0
	for i < len(s) {
		idx := strings.Index(hay[i:], needle)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		pos := i + idx
		// Guard against matching in the middle of an identifier/word.
		if pos > 0 && isPathWordChar(s[pos-1]) {
			b.WriteString(s[i : pos+1])
			i = pos + 1
			continue
		}
		end := pos + n
		// Must be followed by separator or end-of-token so /data does not
		// partially match /database.
		if end < len(s) && s[end] != '/' && s[end] != '\\' && !isPathBoundary(s[end]) {
			b.WriteString(s[i : pos+1])
			i = pos + 1
			continue
		}
		changed = true
		b.WriteString(s[i:pos])
		if end < len(s) && (s[end] == '/' || s[end] == '\\') {
			// Skip trailing separators after the stripped prefix.
			j := end
			for j < len(s) && (s[j] == '/' || s[j] == '\\') {
				j++
			}
			// If there is a relative tail, emit it with normalized slashes.
			if j < len(s) && !isPathBoundary(s[j]) {
				k := j
				for k < len(s) && !isPathStop(s[k]) {
					k++
				}
				tail := strings.ReplaceAll(s[j:k], `\`, "/")
				b.WriteString(tail)
				i = k
				continue
			}
			b.WriteString(redactedServerPath)
			i = j
			continue
		}
		b.WriteString(redactedServerPath)
		i = end
	}
	if !changed {
		return s
	}
	return b.String()
}

func isPathWordChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func isPathBoundary(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ':', ';', ',', '"', '\'', ')', ']', '}', '>', '<', '|':
		return true
	}
	return false
}

func isPathStop(c byte) bool {
	switch c {
	case '\r', '\n', ':', ';', ',', '"', '\'', ')', ']', '}', '>', '<', '|':
		return true
	}
	return false
}

// SanitizeJSON walks a JSON document and sanitizes every JSON string VALUE
// (leaving object keys, numbers, booleans, and structure untouched).
func (ps *pathSanitizer) SanitizeJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	var out bytes.Buffer
	out.Grow(len(raw))
	changed := false
	n := len(raw)
	for i := 0; i < n; {
		if raw[i] != '"' {
			out.WriteByte(raw[i])
			i++
			continue
		}
		// Find the end of the JSON string literal.
		start := i
		i++
		for i < n {
			if raw[i] == '\\' {
				i += 2
				continue
			}
			if raw[i] == '"' {
				i++
				break
			}
			i++
		}
		tok := raw[start:i]
		// Check whether this string token is an object key (followed by whitespace + ':').
		j := i
		for j < n && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
			j++
		}
		if j < n && raw[j] == ':' {
			out.Write(tok)
			continue
		}
		var s string
		if err := json.Unmarshal(tok, &s); err != nil {
			out.Write(tok)
			continue
		}
		clean := ps.Sanitize(s)
		if clean == s {
			out.Write(tok)
			continue
		}
		changed = true
		var encBuf bytes.Buffer
		enc := json.NewEncoder(&encBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(clean); err != nil {
			out.Write(tok)
			continue
		}
		out.Write(bytes.TrimSuffix(encBuf.Bytes(), []byte{'\n'}))
	}
	if !changed {
		return raw
	}
	return out.Bytes()
}

// sanitizingWriter attaches a *pathSanitizer to an http.ResponseWriter so
// package-level error helpers (writeCodedError, writeJSON, writePlainError)
// automatically use the Server's configured roots.
type sanitizingWriter struct {
	http.ResponseWriter
	san *pathSanitizer
}

func (w *sanitizingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *sanitizingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) withSanitizer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&sanitizingWriter{ResponseWriter: w, san: s.sanitizer}, r)
	})
}

func sanitizerOf(w http.ResponseWriter) *pathSanitizer {
	for w != nil {
		if sw, ok := w.(*sanitizingWriter); ok && sw.san != nil {
			return sw.san
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = u.Unwrap()
	}
	return defaultPathSanitizer
}

// sanitizePublic cleans text using the server's path sanitizer.
func (s *Server) sanitizePublic(text string) string {
	if s != nil && s.sanitizer != nil {
		return s.sanitizer.Sanitize(text)
	}
	return defaultPathSanitizer.Sanitize(text)
}

// writePlainError is the unified plain-text HTTP error exit (G2 / N9-02).
func writePlainError(w http.ResponseWriter, status int, msg string) {
	http.Error(w, sanitizerOf(w).Sanitize(msg), status)
}
