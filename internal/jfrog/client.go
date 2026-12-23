// Package jfrog wraps the JFrog CLI v1 (target machine: 1.39.7, plan
// §7.6) and implements the one-click upload pipeline of plan §7.
//
// Fixed points from the plan:
//   - ONLY the v1 command system exists here (executable "jfrog",
//     `jfrog rt ...`（v1 的配置命令也在 rt 下：`jfrog rt config`）); the CLI version is probed
//     once at startup / jfrog-ping time and solidified — a non-v1 CLI
//     refuses the upload flow instead of being guessed at (§7.6);
//   - credentials live in the JFrog CLI's OWN configuration, written
//     once by operations with `jfrog rt config` (§7.5, user decision
//     2026-11-24: keep it simple); the service only points
//     JFROG_CLI_HOME_DIR at <data_dir>/jfrog-cli-home and optionally
//     passes --server-id. Relay stores no credentials and never shows
//     any on a page (§7.4);
//   - subprocess output is logged as-is (§7.4: no special redaction,
//     by the same user decision); this service's own passwords and
//     session IDs never enter these commands (§8.3).
package jfrog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Client invokes one resolved jfrog executable.
// UploadProgressFunc receives cumulative bytes sent and total file size.
type UploadProgressFunc func(sentBytes, totalBytes int64)

type Client struct {
	Path             string        // absolute path of the jfrog executable
	HomeDir          string        // JFROG_CLI_HOME_DIR for every invocation
	ServerID         string        // optional --server-id ("" = CLI default config)
	ProgressInterval time.Duration // outer-layer CLI progress poll cadence (default 250ms)
}

// BundledCLIDir is where the release package ships its own JFrog CLI
// (rc6 R6-4): tools\jfrog\ next to version-relay.exe, the same v1
// 1.39.7 that passed G-B. It reads the same CLI home (credentials are
// never entered twice).
const BundledCLIDir = "tools/jfrog"

// bundledCLI returns the packaged CLI next to the running executable,
// or "" when the package has none.
func bundledCLI() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Join(filepath.Dir(exe), filepath.FromSlash(BundledCLIDir))
	for _, name := range []string{"jfrog.exe", "jfrog"} {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// IsBundledCLI reports whether path is the packaged CLI.
func IsBundledCLI(path string) bool {
	b := bundledCLI()
	return b != "" && strings.EqualFold(filepath.Clean(b), filepath.Clean(path))
}

// ResolvePath finds the CLI: the configured absolute path when given
// (the field can point back at an installed jfrog.exe), otherwise the
// packaged tools\jfrog\jfrog.exe (rc6), otherwise a PATH lookup for
// jfrog / jfrog.exe.
func ResolvePath(configured string) (string, error) {
	if configured != "" {
		p, fi, err := statExecutable(configured)
		if err != nil {
			return "", fmt.Errorf("配置的 jfrog.cli_path %s 不可访问: %w", configured, err)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("配置的 jfrog.cli_path %s 是目录，不是可执行文件", configured)
		}
		return p, nil
	}
	if b := bundledCLI(); b != "" {
		return b, nil
	}
	for _, name := range []string{"jfrog", "jfrog.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("未找到 jfrog 可执行文件：请把 JFrog CLI v1（1.39.7）放到 PATH 中，或在配置里填写 jfrog.cli_path 绝对路径")
}

// cmd builds one invocation with the fixed CLI home (and working
// directory when given, §7.4: uploads run with Dir = version dir).
func (c *Client) cmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Path, args...)
	configureCmdProcessGroup(cmd)
	if dir != "" {
		cmd.Dir = dir
	}
	env := os.Environ()
	filtered := env[:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, "JFROG_CLI_HOME_DIR=") {
			continue
		}
		// 0.8.1: the log level is OURS
		// to set — an inherited value must not re-enable the
		// [Info] chatter the run() split defends against.
		if strings.HasPrefix(kv, "JFROG_CLI_LOG_LEVEL=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	cmd.Env = append(filtered,
		"JFROG_CLI_HOME_DIR="+c.HomeDir,
		// Second line of defense: at ERROR level
		// the real v1 CLI keeps its [Info]/[Warn] log lines off
		// stderr entirely (verified against the real 1.39.7
		// binary). It only quiets the CLI — the stdout/stderr
		// split in run() stays the primary fix, because a future
		// CLI or a proxy may still write to either stream.
		"JFROG_CLI_LOG_LEVEL=ERROR")
	return cmd
}

// stderrCap bounds the captured stderr (N1, 0.8.1):
// a pathological CLI run must not grow memory without limit; the
// diagnosis tail only ever uses the last few hundred bytes.
const stderrCap = 1 << 20

// cappedWriter keeps at most cap bytes, dropping the head.
type cappedWriter struct {
	buf []byte
	cap int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.cap {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-w.cap:]...)
	}
	return len(p), nil
}

func (w *cappedWriter) String() string { return string(w.buf) }

// secretPatterns redact credential-shaped material from any text
// that is about to be persisted or shown (P2, 0.8.1).
// The CLI's own messages are already redacted for ITS config, but
// the failure Detail also captures server responses and URL-shaped
// material; belt and braces: structural patterns first, then the
// exact secret values known from the CLI config (see below).
var secretPatterns = []*regexp.Regexp{
	// Authorization: Bearer/Basic <token>
	regexp.MustCompile(`(?i)(authorization\s*:\s*)(bearer|basic)\s+\S+`),
	// userinfo inside a URL: userinfo (user name and password) before the host
	regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`),
	// "password": "value" / password=value / apiKey: value …
	regexp.MustCompile(`(?i)((?:password|passwd|pwd|api[-_ ]?key|access[-_ ]?token|secret|identity[-_ ]?token)\s*["']?\s*[:=]\s*["']?)[^\s"',}]+`),
}

// knownSecretValues reads the CLI's own config file in HomeDir and
// returns every string value stored under a credential-shaped key,
// so the exact values (API key, password) can be scrubbed wherever
// they appear — including inside text the structural patterns
// miss. Best effort: a missing/unreadable config yields nothing.
func (c *Client) knownSecretValues() []string {
	data, err := os.ReadFile(filepath.Join(c.HomeDir, "jfrog-cli.conf"))
	if err != nil {
		return nil
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, val := range t {
				lk := strings.ToLower(k)
				if s, ok := val.(string); ok && s != "" &&
					(strings.Contains(lk, "password") || strings.Contains(lk, "apikey") ||
						strings.Contains(lk, "api_key") || strings.Contains(lk, "token") ||
						strings.Contains(lk, "secret")) {
					out = append(out, s)
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(doc)
	return out
}

// scrubPathPrefix replaces every written form of the absolute
// directory p in s with placeholder. The forms come from
// pathForms, a pure string expansion anchored at the registered
// root: the CI version gated on filepath.IsAbs and built its
// variants with filepath calls, so its coverage depended on the
// HOST platform's path semantics — on Windows a rooted but
// volume-less base ("\srv\vr-root", which is what a slash-rooted
// path looks like there) was judged non-absolute and skipped
// wholesale, and the UNC and volume-stripped written forms of a
// registered root were never generated at all (CI,
// TestScrubPathPrefixForms). A base that is not absolute in any
// written form (a bare "jfrog" resolved through PATH, ".") yields
// no forms and leaves the text alone — replacing "." or "jfrog"
// would mangle ordinary words.
func scrubPathPrefix(s, p, placeholder string) string {
	for _, v := range pathForms(p) {
		s = strings.ReplaceAll(s, v, placeholder)
	}
	return s
}

// pathForms expands one absolute path into every written form it
// can take in CLI output and error text:
//
//   - drive form:      C:\a\b   C:/a/b   \\?\C:\a\b   //?/C:/a/b
//   - volume-stripped: \a\b     /a/b     (same root, current drive)
//   - UNC form:        \\srv\share\a   //srv/share/a
//     \\?\UNC\srv\share\a   //?/UNC/srv/share/a
//   - rooted form:     \a\b     /a/b
//
// It is pure string surgery — no filepath calls — so the forms of
// a root written for one platform are scrubbed on every platform:
// output captured on Windows must still scrub when a test (or a
// log review) runs on Linux, and vice versa. Only forms anchored
// at this registered root are produced; ordinary text is safe
// because no expansion yields a bare "//" or a relative fragment
// (a URL in the text is untouched unless it literally contains
// the root). Returns nil when p is not absolute in any form —
// relative bases ("jfrog", ".", "C:foo") and bare roots ("/",
// "C:\", whose forms would be single separators) are left alone.
// Forms are sorted longest-first: the extended-length forms
// contain the plain form as a substring, so replacing the plain
// form first would leave a dangling "\\?\" behind.
func pathForms(p string) []string {
	if p == "" {
		return nil
	}
	q := p
	unc := false
	drive := byte(0)
	// Peel the extended-length prefixes first; their forms are
	// re-added from the decomposition below.
	if rest, ok := cutFoldPrefix(q, `\\?\UNC\`); ok {
		unc, q = true, rest
	} else if rest, ok := cutFoldPrefix(q, "//?/UNC/"); ok {
		unc, q = true, rest
	} else if rest, ok := strings.CutPrefix(q, `\\?\`); ok {
		q = rest
	} else if rest, ok := strings.CutPrefix(q, "//?/"); ok {
		q = rest
	}
	if !unc && (strings.HasPrefix(q, `\\`) || strings.HasPrefix(q, "//")) {
		unc, q = true, q[2:]
	}
	if !unc && len(q) >= 3 && isASCIILetter(q[0]) && q[1] == ':' &&
		(q[2] == '\\' || q[2] == '/') {
		drive, q = q[0], q[2:]
	}
	segs := splitPathSegs(q)
	if drive == 0 && !unc && (q == "" || (q[0] != '/' && q[0] != '\\')) {
		return nil // relative base: "jfrog", ".", "C:foo", "a/b"
	}
	if len(segs) == 0 {
		return nil // a bare root is never a registered directory
	}
	if unc && len(segs) < 2 {
		return nil // a UNC root needs at least server + share
	}
	bs := strings.Join(segs, `\`)
	fs := strings.Join(segs, "/")
	seen := map[string]bool{}
	var forms []string
	add := func(f string) {
		if f != "" && !seen[f] {
			seen[f] = true
			forms = append(forms, f)
		}
	}
	switch {
	case drive != 0:
		for _, d := range []byte{drive, swapASCIICase(drive)} {
			add(string(d) + `:\` + bs)
			add(string(d) + ":/" + fs)
		}
		add(`\\?\` + string(drive) + `:\` + bs)
		add("//?/" + string(drive) + ":/" + fs)
		// Volume-stripped forms: a tool printing the path
		// relative to the current drive drops the letter.
		add(`\` + bs)
		add("/" + fs)
	case unc:
		add(`\\` + bs)
		add("//" + fs)
		add(`\\?\UNC\` + bs)
		add("//?/UNC/" + fs)
	default: // rooted (POSIX absolute or volume-less rooted)
		add(`\` + bs)
		add("/" + fs)
	}
	sort.Slice(forms, func(i, j int) bool {
		if len(forms[i]) != len(forms[j]) {
			return len(forms[i]) > len(forms[j])
		}
		return forms[i] < forms[j]
	})
	return forms
}

// cutFoldPrefix is strings.CutPrefix with an ASCII
// case-insensitive prefix (the \\?\UNC\ marker is written both
// ways by Windows tooling).
func cutFoldPrefix(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

func isASCIILetter(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z')
}

func swapASCIICase(b byte) byte {
	switch {
	case 'a' <= b && b <= 'z':
		return b - 'a' + 'A'
	case 'A' <= b && b <= 'Z':
		return b - 'A' + 'a'
	}
	return b
}

// splitPathSegs splits p on both separator spellings and drops
// the empty pieces (leading, trailing and doubled separators).
func splitPathSegs(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
}

// scrubPaths removes the absolute directory prefixes the client
// itself knows — the CLI home (its config lives there) and the
// CLI binary's directory — from text headed for a persisted task
// record or the web UI (P2; CI follow-up: the
// scrub only knew credential shapes and the storage root, so a
// failing call's text could still carry the deployment layout).
func (c *Client) scrubPaths(s string) string {
	s = scrubPathPrefix(s, c.HomeDir, "<path>")
	if c.Path != "" {
		s = scrubPathPrefix(s, filepath.Dir(c.Path), "<path>")
	}
	return s
}

// scrubText removes credential-shaped material from s. Applied to
// every CLI output tail before it can reach a persisted task
// record or the web UI (P2). The Manager additionally replaces
// the storage-root absolute path (its own knowledge, not the
// client's) at the call sites that persist Detail.
func (c *Client) scrubText(s string) string {
	for _, re := range secretPatterns {
		s = re.ReplaceAllString(s, "${1}***")
	}
	for _, v := range c.knownSecretValues() {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	return c.scrubPaths(s)
}

// argvSummary renders only the leading subcommand words of a CLI
// call for error text — "rt search", "rt upload" — never the
// arguments: search patterns, local source paths and targets are
// deployment layout, and the full argv used to be embedded in the
// run() error, which lands in persisted task records and the
// failure Detail (P2; CI follow-up). Words stop at the
// first token that is a flag or carries path/value punctuation.
func argvSummary(args []string) string {
	var words []string
	for _, a := range args {
		if a == "" || strings.HasPrefix(a, "-") || strings.ContainsAny(a, `/\=*.`) {
			break
		}
		words = append(words, a)
	}
	return strings.Join(words, " ")
}

// run executes and returns the command's STDOUT; failures carry
// the stderr tail so the task log shows the CLI's own words
// (§7.4). Every argv passes the deletion-gate whitelist first
// (plan-0.8.0 §9, B7): a refused call never reaches exec.
//
// 0.8.1 (field defect): stdout and
// stderr are captured SEPARATELY. The real CLI v1 writes its
// [Info]/[Warn] log lines to stderr; the previous CombinedOutput
// merged them into the text callers parse as JSON, so every real
// `rt search` answer began "[Info] Searching artifacts..." and
// failed parsing — the precheck could never determine the remote
// state against a real server (the test stub printed pure JSON,
// so no test saw it). Parsing now only ever sees stdout; on
// failure the error text carries the STDERR tail (falling back
// to stdout when stderr is empty), still passed through the
// errorOutput web-page filter.
func (c *Client) run(ctx context.Context, dir string, args ...string) (string, error) {
	if err := ValidateRTArgs(args); err != nil {
		return "", err
	}
	cmd := c.cmd(ctx, dir, args...)
	var stdout bytes.Buffer
	stderr := &cappedWriter{cap: stderrCap}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	text := strings.TrimRight(stdout.String(), "\n")
	if err != nil {
		tail := strings.TrimRight(stderr.String(), "\n")
		if tail == "" {
			tail = text
		}
		// The tail lands in task records and the failure Detail:
		// scrub credential-shaped material first (P2). The
		// call itself is named by subcommand only (argvSummary):
		// the full argv echoes search patterns and local paths.
		summary := argvSummary(args)
		if summary != "" {
			summary = " " + summary
		}
		return text, fmt.Errorf("jfrog%s 执行失败: %w（输出: %s）",
			summary, err, tailText(errorOutput(c.scrubText(tail)), 800))
	}
	return text, nil
}

// errorOutput prepares CLI output for embedding in an error
// message (M5 condition C7②): when a proxy/gateway in
// front of the real server answers instead, the "CLI output"
// is a whole HTML error page — dumping it into the UI helps
// nobody and leaks markup into pages and logs. HTML-ish
// output is replaced by a fixed note; genuine CLI text passes
// through untouched.
func errorOutput(s string) string {
	t := strings.TrimSpace(s)
	lower := strings.ToLower(t)
	if strings.HasPrefix(lower, "<!doctype") || strings.HasPrefix(lower, "<html") || strings.Contains(lower, "<html") {
		return "（远端返回了网页内容而非命令行输出，未展示原文；多为代理或网关错误页）"
	}
	return s
}

func tailText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return "…" + s[len(s)-max:]
}

// withServer appends --server-id when one is configured (§7.4).
func (c *Client) withServer(args ...string) []string {
	if c.ServerID != "" {
		return append(args, "--server-id="+c.ServerID)
	}
	return args
}

var versionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// Version runs `jfrog --version` and returns the dotted version
// (e.g. "1.39.7").
func (c *Client) Version(ctx context.Context) (string, error) {
	out, err := c.run(ctx, "", "--version")
	if err != nil {
		return "", err
	}
	m := versionRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("无法从 jfrog --version 输出中解析版本号: %q", tailText(out, 200))
	}
	return m[0], nil
}

// CheckV1 enforces the §7.6 fixed point: only CLI v1 is supported.
func CheckV1(version string) error {
	parts := strings.SplitN(version, ".", 2)
	if len(parts) == 0 || parts[0] != "1" {
		return fmt.Errorf("检测到 JFrog CLI 版本 %s：本服务按定版只支持 v1（目标机 1.39.7），拒绝进入上传流程；如目标机更换 CLI 大版本需另行评审", version)
	}
	return nil
}

// ServerInfo is the non-secret part of `jfrog rt config show` — the API
// key / password lines are never extracted (§7.4: credentials are not
// displayed anywhere in this service).
type ServerInfo struct {
	ServerID       string
	ArtifactoryURL string
	User           string
}

// ConfigShow reads the CLI's own configuration summary.
func (c *Client) ConfigShow(ctx context.Context) (*ServerInfo, error) {
	// CLI v1 keeps its configuration commands under `rt`: the show
	// form is `jfrog rt config show [server ID]` (verified against
	// the real 1.39.7 binary — there is no top-level `jfrog config`
	// in v1; that arrived with CLI v2). Real v1 output:
	//   Server ID: vr-local
	//   Url: http://host/artifactory/
	//   User: admin
	//   Password: <redacted>
	//   Default:  true
	args := []string{"rt", "config", "show"}
	if c.ServerID != "" {
		args = append(args, c.ServerID)
	}
	out, err := c.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	if strings.Contains(out, "configuration could not be found") {
		return nil, fmt.Errorf("JFrog CLI 中不存在该服务器配置（请先执行 jfrog rt config 完成一次性配置）")
	}
	info := &ServerInfo{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "Server ID":
			info.ServerID = v
		case "Url", "Artifactory URL", "JFrog Platform URL", "URL":
			if info.ArtifactoryURL == "" {
				info.ArtifactoryURL = v
			}
		case "User":
			info.User = v
		}
	}
	if info.ServerID == "" && info.ArtifactoryURL == "" {
		return nil, fmt.Errorf("JFrog CLI 尚无可用配置（请先执行 jfrog rt config 完成一次性配置）")
	}
	return info, nil
}

// Ping runs `jfrog rt ping`; success means the configured server
// answered and the credentials were accepted.
func (c *Client) Ping(ctx context.Context) (string, error) {
	return c.run(ctx, "", c.withServer("rt", "ping")...)
}

// RemoteFile is one file already present under a target path, as
// reported by a batch search (§7.3/§7.7: one search per snapshot,
// never one query per file).
type RemoteFile struct {
	Path string // full repo path: "<repo>/<version>/<rel>"
	// SHA256 is filled only when the transport reports one — the
	// real CLI v1 never does (see the note on Search). The §5
	// comparison does NOT use it since 0.8.1; SHA1/MD5/
	// Size are the comparison fields.
	SHA256 string
	SHA1   string
	MD5    string
	Size   int64 // -1 when the output carries no size field
}

// Search lists every file under "<repo>/<version>/" in ONE rt search
// call and returns their paths + sha256. The parser tolerates the
// v1 output variants (§7.6): the hash may ride in "sha256" or
// "actual_sha256", and the path may be complete or split into
// repo/path/name fields.
//
// ⚠ Measured against the REAL 1.39.7 binary (0.8.1, see
// realcli_test.go): `rt search` stdout items are actually
// {"path": "<repo>/<path>/<name>" (joined), "type", "size",
// "created", "modified", "sha1", "md5"} — the v1 CLI's result
// record has NO sha256 field at all (its AQL include list asks
// only for actual_md5/actual_sha1). resolves
// this: remote comparison uses size + SHA-1 + MD5 (plan §5
// 「远端比对口径」); the parser keeps accepting the sha256 forms
// for the day the transport gains a hash-bearing query.
func (c *Client) Search(ctx context.Context, repo, version string) ([]RemoteFile, error) {
	return c.SearchPrefix(ctx, repo+"/"+version+"/")
}

// SearchPrefix lists every file under an arbitrary target prefix
// (plan-0.7.0 §4.6): the pattern is prefix + "*", the same mechanism
// as the historical repo/version/* search, with a longer prefix.
//
// Pagination (plan-0.8.0 §5 boundary rule 2, decision — fixed,
// not optional): the server-side AQL userQueryLimit (default 1000
// for non-admin accounts) silently truncates a single search, and a
// truncated snapshot would misjudge both precheck and post-upload
// verification. The search therefore pages with --limit/--offset at
// SearchPageSize — far below any plausible server limit.
// Completeness is judged by PAGE BEHAVIOUR, never by a magic total.
// Any page erroring fails the whole search: callers must treat that
// as "cannot determine", never as "remote is empty". (The CLI v1
// search --limit/--offset flags ride its AQL backend; their
// behaviour on the real 1.39.7 binary is on the M2 field-verification
// list.)
//
// Termination + change detection (M2 review hardening):
//   - The loop does NOT stop at the first short page. A server-side
//     cap BELOW SearchPageSize would make every page "short" while
//     more results remain, silently truncating the snapshot. Pages
//     are fetched until one returns ZERO items — the only end mark
//     that cannot be faked by a smaller server cap — and the offset
//     advances by the number of items actually returned, so a
//     capped page size cannot skip a range either. (The caller's
//     context bounds the total work, so a misbehaving server cannot
//     spin this forever.)
//   - Offset pagination has no stable snapshot guarantee: if the
//     remote set changes while paging, offsets shift and a path can
//     surface on two different pages. A path reappearing on a LATER
//     page therefore fails the whole search as "cannot determine"
//     instead of silently merging two different remote states.
//   - Deterministic order: whether the CLI honours --sort-by on the
//     real 1.39.7 binary is unverified (M8 list), so no sort flag is
//     sent; the merged result is sorted by path here, which gives
//     callers the same deterministic order without depending on an
//     unverified flag.
func (c *Client) SearchPrefix(ctx context.Context, prefix string) ([]RemoteFile, error) {
	pattern := prefix + "*"
	repo := prefix
	if i := strings.Index(prefix, "/"); i >= 0 {
		repo = prefix[:i]
	}
	byPath := map[string]RemoteFile{}
	pageOf := map[string]int{}
	// The offset advances by the number of items ACTUALLY returned,
	// never by the requested page size: a server cap below
	// SearchPageSize makes pages shorter than requested, and
	// advancing by the request size would skip the gap entirely.
	for pageIdx, offset := 0, 0; ; pageIdx++ {
		args := c.withServer("rt", "search", pattern,
			fmt.Sprintf("--limit=%d", SearchPageSize),
			fmt.Sprintf("--offset=%d", offset))
		out, err := c.run(ctx, "", args...)
		if err != nil {
			return nil, err
		}
		page, rawCount, err := ParseSearchOutput(out, repo)
		if err != nil {
			// Carry the raw page output's tail along: it becomes
			// the folder's 「失败详情」.
			return nil, &searchError{err: err, tail: cliTail(c.scrubText(out))}
		}
		if rawCount == 0 {
			break // zero items: the confirmed end (see header note)
		}
		for _, rf := range page {
			if prev, seen := pageOf[rf.Path]; seen && prev != pageIdx {
				return nil, fmt.Errorf("%w：路径 %s 在第 %d 页与第 %d 页重复出现，无法判定远端全量状态", errRemoteChanged, rf.Path, prev+1, pageIdx+1)
			}
			pageOf[rf.Path] = pageIdx
			byPath[rf.Path] = rf
		}
		// The offset advances by the ITEM count (folders
		// included), not the file count: that is what the
		// server paginated over (0.8.1, measured on the real
		// CLI — see ParseSearchOutput).
		offset += rawCount
	}
	files := make([]RemoteFile, 0, len(byPath))
	for _, rf := range byPath {
		files = append(files, rf)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// errRemoteChanged: files arrived between two pages of a search.
var errRemoteChanged = errors.New("分页期间远端发生变化")

// SearchPageSize is the per-page row count of SearchPrefix: small
// enough to stay far below the server-side query limit it defends
// against, large enough that a 10k-file folder costs ~50 round
// trips.
const SearchPageSize = 200

// searchError wraps an rt search output parse failure together
// with the (filtered) tail of the raw output, so the task layer
// can show it under 「失败详情」: the parse error
// text alone ("invalid character ...") does not tell the user
// WHAT the remote actually answered.
type searchError struct {
	err  error
	tail string
}

func (e *searchError) Error() string { return e.err.Error() }
func (e *searchError) Unwrap() error { return e.err }

// searchErrTail extracts the raw-output tail carried by a
// searchError, "" for any other error.
func searchErrTail(err error) string {
	var se *searchError
	if errors.As(err, &se) {
		return se.tail
	}
	return ""
}

// cliTail renders CLI output for the 「失败详情」 fold: the
// errorOutput web-page filter first (an HTML error page is never
// shown raw), then the last ~20 lines.
func cliTail(s string) string {
	s = strings.TrimRight(errorOutput(s), "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return tailText(strings.Join(lines, "\n"), 4000)
}

// isJSONStartLine reports whether a trimmed line can begin the
// search payload: a bare "[" / "{" (the real CLI pretty-prints
// the array opener on its own line), "[]", or an opener directly
// followed by an element/key. A log line such as "[Info] ..."
// must NOT qualify — it starts with "[I", which is exactly the
// byte sequence that broke parsing in the field.
func isJSONStartLine(t string) bool {
	if t == "[" || t == "{" {
		return true
	}
	if len(t) < 2 {
		return false
	}
	switch t[0] {
	case '[':
		return t[1] == '{' || t[1] == '"' || t[1] == ']'
	case '{':
		return t[1] == '"'
	}
	return false
}

// ParseSearchOutput decodes `jfrog rt search` JSON output. The
// returned count is the number of ITEMS in the payload, folders
// included: SearchPrefix advances its offset by it, because the
// server's pagination counts every item it returned — advancing
// by the file count alone drifts the offset whenever a folder
// item rides a page, and the next page then repeats files (the
// duplicate guard would call a healthy remote "changed
// mid-pagination"). Measured against the real 1.39.7 binary:
// folder items DO appear in the output (0.8.1, realcli_test.go).
func ParseSearchOutput(out, repo string) ([]RemoteFile, int, error) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		// 0.8.1 (P-review N2): an EMPTY
		// stdout with a zero exit is NOT "remote is empty" — the
		// real CLI prints "[]" for an empty result, so no output
		// at all means the answer never arrived: 无法判定.
		return nil, 0, fmt.Errorf("解析 rt search 输出失败: 输出为空，无法判定（不按远端为空处理）")
	}
	// 0.8.1 tolerance: should log lines ever reach
	// stdout anyway (a future CLI, a wrapper script, a merged
	// stream upstream), skip the leading non-JSON lines and start
	// at the first JSON-looking line. Skipped lines go to the
	// service log — silently swallowing them would hide exactly
	// the drift this tolerance exists for. A text with NO
	// JSON-looking line falls through whole: it fails parsing and
	// the caller classifies 无法判定， never "remote empty"
	// (§5 boundary rule 1 unchanged).
	lines := strings.Split(trimmed, "\n")
	if len(lines) > 0 && !isJSONStartLine(strings.TrimSpace(lines[0])) {
		for i, ln := range lines {
			if isJSONStartLine(strings.TrimSpace(ln)) {
				log.Printf("jfrog: rt search 输出前部有 %d 行非 JSON 内容，已跳过（首行: %q）", i, lines[0])
				trimmed = strings.Join(lines[i:], "\n")
				break
			}
		}
	}
	// The v1 CLI prints a bare JSON array; tolerate a wrapping object
	// with a "results" array as well.
	var items []map[string]any
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, 0, fmt.Errorf("解析 rt search 输出失败: %w", err)
		}
	} else {
		var wrap struct {
			Results []map[string]any `json:"results"`
		}
		if err := json.Unmarshal([]byte(trimmed), &wrap); err != nil {
			return nil, 0, fmt.Errorf("解析 rt search 输出失败: %w", err)
		}
		items = wrap.Results
	}
	var files []RemoteFile
	for _, it := range items {
		typ, _ := it["type"].(string)
		if typ == "folder" {
			continue
		}
		path := searchItemPath(it, repo)
		if path == "" {
			continue
		}
		sha, _ := it["sha256"].(string)
		if sha == "" {
			sha, _ = it["actual_sha256"].(string)
		}
		// The comparison fields of the triple rule: sha1/md5/size
		// are what the real CLI v1 actually returns. Size stays
		// -1 when the field is absent or not a number — "not
		// reported" must never alias a real 0-byte file.
		sha1Hex, _ := it["sha1"].(string)
		if sha1Hex == "" {
			sha1Hex, _ = it["actual_sha1"].(string)
		}
		md5Hex, _ := it["md5"].(string)
		if md5Hex == "" {
			md5Hex, _ = it["actual_md5"].(string)
		}
		size := int64(-1)
		if raw, ok := it["size"]; ok {
			if f, isNum := raw.(float64); isNum {
				size = int64(f)
			}
		}
		files = append(files, RemoteFile{
			Path:   path,
			SHA256: strings.ToLower(sha),
			SHA1:   strings.ToLower(sha1Hex),
			MD5:    strings.ToLower(md5Hex),
			Size:   size,
		})
	}
	return files, len(items), nil
}

// searchItemPath assembles the full repo path of one search item.
func searchItemPath(it map[string]any, repo string) string {
	p, _ := it["path"].(string)
	name, _ := it["name"].(string)
	r, _ := it["repo"].(string)
	if r == "" {
		r = repo
	}
	switch {
	case p == "":
		return ""
	case name != "" && !strings.HasSuffix(p, "/"+name):
		// Split form: path is the containing folder (possibly "."
		// or the repo itself).
		if p == "." {
			return r + "/" + name
		}
		if p == r || strings.HasPrefix(p, r+"/") {
			return p + "/" + name
		}
		return r + "/" + p + "/" + name
	default:
		if p == r || strings.HasPrefix(p, r+"/") {
			return p
		}
		return r + "/" + p
	}
}

// Upload sends ONE local file to its explicit target path (§7.3:
// per-file explicit source + target, manifest never uploaded). dir
// is the version directory (§7.4 working-directory convention).
func (c *Client) Upload(ctx context.Context, absSrc, target, dir string) (string, error) {
	return c.run(ctx, dir, c.withServer("rt", "upload", absSrc, target)...)
}

// UploadWithProgressCLI executes the v0.8.6 `jfrog rt upload` CLI invocation
// while polling the child process's OS write-byte counter (Linux /proc/<pid>/io
// wchar; Windows GetProcessIoCounters WriteTransferCount) so live SentBytes and
// realtime ETA work in default CLI mode without modifying CLI upload semantics.
func (c *Client) UploadWithProgressCLI(ctx context.Context, absSrc, target, dir string, onProgress UploadProgressFunc, onLine func(line string)) (string, error) {
	args := c.withServer("rt", "upload", absSrc, target)
	if onProgress == nil {
		return c.run(ctx, dir, args...)
	}
	fi, statErr := os.Stat(absSrc)
	if statErr != nil || fi.Size() <= 0 {
		return c.run(ctx, dir, args...)
	}
	totalSize := fi.Size()
	if err := ValidateRTArgs(args); err != nil {
		return "", err
	}
	cmd := c.cmd(ctx, dir, args...)
	var stdout bytes.Buffer
	stderr := &cappedWriter{cap: stderrCap}
	cmd.Stdout = &stdout
	cmd.Stderr = &lineTap{cap: stderr, fn: onLine}
	// The CLI's warnings name its retries.
	cmd.Env = append(cmd.Env, "JFROG_CLI_LOG_LEVEL=WARN")
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("jfrog rt upload 启动失败: %w", err)
	}

	interval := c.ProgressInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	pid := cmd.Process.Pid
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		tk := time.NewTicker(interval)
		defer tk.Stop()
		var lastSent int64
		for {
			select {
			case <-stopPoll:
				return
			case <-ctx.Done():
				return
			case <-tk.C:
				w, ok := readProcessWriteBytes(pid)
				if !ok || w <= 0 {
					continue
				}
				sent := w
				if totalSize > 1 && sent >= totalSize {
					sent = totalSize - 1
				}
				if sent > lastSent {
					lastSent = sent
					onProgress(sent, totalSize)
				}
			}
		}
	}()

	err := cmd.Wait()
	close(stopPoll)
	<-pollDone

	text := strings.TrimRight(stdout.String(), "\n")
	if err != nil {
		tail := strings.TrimRight(stderr.String(), "\n")
		if tail == "" {
			tail = text
		}
		summary := argvSummary(args)
		if summary != "" {
			summary = " " + summary
		}
		return text, fmt.Errorf("jfrog%s 执行失败: %w（输出: %s）",
			summary, err, tailText(errorOutput(c.scrubText(tail)), 800))
	}
	onProgress(totalSize, totalSize)
	return text, nil
}

// HomeDirFor returns the fixed JFrog CLI home under the data dir
// (§7.4/§8.1), creating it when needed.
func HomeDirFor(dataDir string) (string, error) {
	home := filepath.Join(dataDir, "jfrog-cli-home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", fmt.Errorf("创建 JFrog CLI 配置目录失败: %w", err)
	}
	return home, nil
}
