// jfrogstub is a test double for the JFrog CLI v1, used ONLY by the
// jfrog/web package tests (plan §10.4). It is never part of the
// shipped product: it lives under testdata/ and is built on demand
// by tests into a temp dir.
//
// It implements the command surface M4 uses — `--version`,
// `rt config show`, `rt ping`, `rt upload`, `rt search` — against a
// JSON state file, and accepts fault-injection knobs via env vars:
//
//	JFROG_STUB_STATE        state file path (required)
//	JFROG_STUB_VERSION      version string for --version (default 1.39.7)
//	JFROG_STUB_FAIL_PING    "1" makes rt ping fail
//	JFROG_STUB_FAIL_UPLOAD  substring: uploads whose target contains it fail
//	JFROG_STUB_UPLOAD_403   substring: uploads whose target contains it fail with a 403 text
//	JFROG_STUB_UPLOAD_DELAY_MS  sleep per upload (ms)
//	JFROG_STUB_UPLOAD_START_FILE  path: each upload appends its target as
//	                        one line when the transfer BEGINS (before the
//	                        delay sleep) — a synchronization point for
//	                        tests that must act while a transfer is in flight
//	JFROG_STUB_SPEC_LOG     path: every spec upload appends "argv: ..." and
//	                        one "file: <target>" line per spec entry (rc5 §16.1)
//	JFROG_STUB_SPEC_FAIL    substring: spec entries whose target contains it fail
//	                        (single uploads of the same file are unaffected)
//	JFROG_STUB_SPEC_CLOBBER substring: spec entries whose target contains it
//	                        land with foreign content (a third party's file)
//	JFROG_STUB_CORRUPT      rel path: rt search reports a wrong SHA-1 for it
//	JFROG_STUB_FAIL_SEARCH  substring: searches whose pattern contains it fail
//	JFROG_STUB_FAIL_SEARCH_TEXT  stderr text for the injected search failure
//	                        (default: a fixed line; the P2 scrub test puts
//	                        credential-shaped material here)
//	JFROG_STUB_EXTRA_FILE   full remote path: added to state on every successful upload
//	                        into its version folder
//	JFROG_STUB_RETRY_WARN   substring: a single upload of a matching path warns of one retry
//	JFROG_STUB_EMPTY_SHA    substring: rt search reports an EMPTY SHA-1 for matching paths
//	                        (0.8.1: the comparison field is SHA-1 now)
//	JFROG_STUB_OMIT_SIZE    substring: rt search OMITS the size field for
//	                        matching paths — the real CLI 1.39.7 shape for
//	                        0-byte artifacts (field-verified 2026-11-26);
//	                        the parser must record -1
//	JFROG_STUB_SEARCH_CAP   N: rt search never returns more than N items per page,
//	                        even when --limit asks for more (server cap below page size)
//	JFROG_STUB_SEARCH_GROW  full remote path: inserted into state from the SECOND
//	                        search call on (mid-pagination remote change)
//	JFROG_STUB_SEARCH_DELAY_MS  N: every rt search sleeps N ms before answering
//	                        (M5 post-review C7①: slow remote)
//	JFROG_STUB_SEARCH_GARBAGE   "1": rt search prints an HTML error page to
//	                        STDOUT and exits 0 — the client must classify
//	                        无法判定, never surface the raw page (C7②)
//	JFROG_STUB_SEARCH_HTML_ERR  "1": rt search prints an HTML error page to
//	                        STDERR and exits 1 (C7②)
//	JFROG_STUB_SEARCH_STDOUT_LOGS  "1": rt search prints its [Info]
//	                        log lines to STDOUT, ahead of the JSON
//	                        (0.8.1 tolerance-path variant)
//
// 0.8.1: like the real CLI v1, the stub
// writes [Info] log lines to STDERR on search ("Searching
// artifacts..." / "Found N artifacts.") and upload ("Uploading
// artifact: ..."). The 0.8.0 stub printed pure JSON only, which
// is exactly why the CombinedOutput parse defect reached the
// field. The stub deliberately IGNORES the JFROG_CLI_LOG_LEVEL
// the client injects: it must stay dirty so the client's
// stdout/stderr split — not the CLI's quiet mode — is what the
// tests exercise. Search results also include type=folder items
// for directories under the prefix, as real AQL does — their
// absence hid the client's folder-blind offset accounting.
//
// rt search honours --limit=N / --offset=M (AQL-style pagination,
// plan-0.8.0 §5): items are sorted by path, then sliced.
//
// Search output mirrors the REAL CLI v1 (1.39.7, measured
// 2026-11-26): file items carry exactly
// {path, type, size, created, modified, sha1, md5} — NO sha256
// field anywhere (/ P4: a stub that returns
// sha256 makes every "verification passed" test a lie against the
// real server). The state's sha256 is bookkeeping only (tests
// assert uploaded content by it) and never leaves the stub.
//
// State file format: {"files":{"<repo>/<ver>/<rel>": <meta>},
// "uploads":N, "searches":N} where <meta> is either the legacy
// bare "<sha256hex>" string (pre-0.8.1 test seeds; search
// synthesizes a sha1/md5 from it — such seeds can only model
// "some remote content", never content EQUAL to a local file) or
// an object {"sha256","sha1","md5","size"} with the real values
// (what uploads store, and what seeds that must classify as
// consistent use).
package main

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// fileMeta is one remote file's stored hashes. legacy marks a
// value seeded as a bare sha256 string; it round-trips as the
// bare string so older test seeds keep their shape.
type fileMeta struct {
	SHA256 string `json:"sha256,omitempty"`
	SHA1   string `json:"sha1,omitempty"`
	MD5    string `json:"md5,omitempty"`
	Size   int64  `json:"size"`
	legacy bool
}

// triple is the comparison view of a meta: legacy seeds synthesize
// deterministic sha1/md5 prefixes from their sha256 string (they
// cannot equal a real local file's values — by design).
func (m fileMeta) triple() (sha1Hex, md5Hex string, size int64) {
	if m.legacy {
		s1, md := m.SHA256, m.SHA256
		if len(s1) > 40 {
			s1 = s1[:40]
		}
		if len(md) > 32 {
			md = md[:32]
		}
		return s1, md, 0
	}
	return m.SHA1, m.MD5, m.Size
}

type state struct {
	Files    map[string]fileMeta
	Uploads  int
	Searches int
}

func (s *state) UnmarshalJSON(data []byte) error {
	var raw struct {
		Files    map[string]json.RawMessage `json:"files"`
		Uploads  int                        `json:"uploads"`
		Searches int                        `json:"searches"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.Files = map[string]fileMeta{}
	for k, v := range raw.Files {
		var str string
		if err := json.Unmarshal(v, &str); err == nil {
			s.Files[k] = fileMeta{SHA256: str, legacy: true}
			continue
		}
		var fm fileMeta
		if err := json.Unmarshal(v, &fm); err == nil {
			s.Files[k] = fm
		}
	}
	s.Uploads, s.Searches = raw.Uploads, raw.Searches
	return nil
}

func (s state) MarshalJSON() ([]byte, error) {
	files := map[string]any{}
	for k, fm := range s.Files {
		if fm.legacy {
			files[k] = fm.SHA256
		} else {
			files[k] = fm
		}
	}
	return json.Marshal(struct {
		Files    map[string]any `json:"files"`
		Uploads  int            `json:"uploads"`
		Searches int            `json:"searches"`
	}{files, s.Uploads, s.Searches})
}

func loadState() (*state, string) {
	p := os.Getenv("JFROG_STUB_STATE")
	if p == "" {
		fmt.Fprintln(os.Stderr, "stub: JFROG_STUB_STATE not set")
		os.Exit(3)
	}
	lockState(p)
	st := &state{Files: map[string]fileMeta{}}
	if data, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(data, st)
		if st.Files == nil {
			st.Files = map[string]fileMeta{}
		}
	}
	return st, p
}

func saveState(st *state, p string) {
	data, _ := json.Marshal(st)
	tmp := p + ".tmp"
	err := os.WriteFile(tmp, data, 0o644)
	if err == nil {
		err = os.Rename(tmp, p)
		// Windows refuses to replace a file that a test is reading.
		for i := 0; err != nil && i < 100; i++ {
			time.Sleep(10 * time.Millisecond)
			err = os.Rename(tmp, p)
		}
	}
	// Windows refuses to delete a file another process is looking at; a
	// lock left behind holds the next process up for two seconds.
	for i := 0; i < 100; i++ {
		if rerr := os.Remove(p + ".lock"); rerr == nil || os.IsNotExist(rerr) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "stub: cannot save state: %v\n", err)
		os.Exit(3)
	}
}

// sameFolder: both paths lie in one version folder, <repo>/<version>/.
// Folders go side by side, so an extra file dropped by another folder's
// upload could arrive before its own folder's pre-check.
func sameFolder(extra, target string) bool {
	e, t := strings.SplitN(extra, "/", 3), strings.SplitN(target, "/", 3)
	return len(e) == 3 && len(t) == 3 && e[0] == t[0] && e[1] == t[1]
}

// lockState keeps two stub processes from losing
// each other's state update: held from loadState to saveState. A lock
// older than two seconds belongs to a process that ended without
// saving.
func lockState(p string) {
	for {
		f, err := os.OpenFile(p+".lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_ = f.Close()
			return
		}
		if fi, serr := os.Stat(p + ".lock"); serr == nil && time.Since(fi.ModTime()) > 2*time.Second {
			_ = os.Remove(p + ".lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// hashFile computes the full stored meta (sha256 bookkeeping +
// the real comparison triple) in one read pass.
func hashFile(path string) (fileMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return fileMeta{}, err
	}
	defer f.Close()
	h256, h1, hm := sha256.New(), sha1.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(h256, h1, hm), f)
	if err != nil {
		return fileMeta{}, err
	}
	return fileMeta{
		SHA256: hex.EncodeToString(h256.Sum(nil)),
		SHA1:   hex.EncodeToString(h1.Sum(nil)),
		MD5:    hex.EncodeToString(hm.Sum(nil)),
		Size:   n,
	}, nil
}

func main() {
	args := os.Args[1:]
	if len(args) >= 2 && args[0] == "--sleep-child" {
		if ms, err := strconv.Atoi(args[1]); err == nil && ms > 0 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
		return
	}
	if len(args) == 0 {
		os.Exit(3)
	}
	switch args[0] {
	case "--version":
		v := os.Getenv("JFROG_STUB_VERSION")
		if v == "" {
			v = "1.39.7"
		}
		fmt.Printf("jfrog version %s\n", v)
		return
	case "rt":
		if len(args) < 2 {
			os.Exit(3)
		}
		switch args[1] {
		case "config":
			// rt config show [server-id] — output format mirrors the
			// real CLI v1 exactly (calibrated against 1.39.7).
			fmt.Println("Server ID: stub-server")
			fmt.Println("Url: http://stub.invalid/artifactory/")
			fmt.Println("User: stub-uploader")
			fmt.Println("Password: <redacted>")
			fmt.Println("Default:  true")
			return
		case "ping":
			if os.Getenv("JFROG_STUB_FAIL_PING") == "1" {
				fmt.Fprintln(os.Stderr, "stub: ping failed (injected)")
				os.Exit(1)
			}
			fmt.Println("OK")
			return
		case "upload":
			// rc5 §16.1: rt upload --spec=<file> --threads=N --retries=N
			for _, a := range args[2:] {
				if strings.HasPrefix(a, "--spec=") {
					os.Exit(stubSpecUpload(strings.TrimPrefix(a, "--spec="), args))
				}
			}
			// rt upload <src> <target> [--server-id=...]
			var pos []string
			for _, a := range args[2:] {
				if !strings.HasPrefix(a, "--") {
					pos = append(pos, a)
				}
			}
			if len(pos) != 2 {
				fmt.Fprintln(os.Stderr, "stub: upload needs <src> <target>")
				os.Exit(3)
			}
			// Real CLI v1 chatter (0.8.1): the "Uploading
			// artifact" line rides stderr.
			fmt.Fprintf(os.Stderr, "[Info] [Thread 2] Uploading artifact: %s\n", pos[0])
			// JFROG_STUB_UPLOAD_START_FILE: append the target as
			// one line the moment this transfer BEGINS (before the
			// delay sleep). Tests use it as a synchronization
			// point — "file N is in flight NOW" — which the
			// completion count in the state file cannot express.
			if sf := os.Getenv("JFROG_STUB_UPLOAD_START_FILE"); sf != "" {
				if f, ferr := os.OpenFile(sf, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); ferr == nil {
					fmt.Fprintln(f, pos[1])
					f.Close()
				}
			}
			delayOnly := os.Getenv("JFROG_STUB_UPLOAD_DELAY_ONLY")
			if d := os.Getenv("JFROG_STUB_UPLOAD_DELAY_MS"); d != "" && (delayOnly == "" || strings.Contains(pos[1], delayOnly)) {
				if ms, err := strconv.Atoi(d); err == nil && ms > 0 {
					if pidFile := os.Getenv("JFROG_STUB_SPAWN_CHILD_PID_FILE"); pidFile != "" {
						if exe, exErr := os.Executable(); exErr == nil {
							child := exec.Command(exe, "--sleep-child", "30000")
							if sErr := child.Start(); sErr == nil && child.Process != nil {
								_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o644)
								defer func() {
									_ = child.Process.Kill()
									_ = child.Wait()
								}()
							}
						}
					}
					if os.Getenv("JFROG_STUB_UPLOAD_STREAM") == "1" {
						streamFileOverLoopback(pos[0], time.Duration(ms)*time.Millisecond)
					} else {
						time.Sleep(time.Duration(ms) * time.Millisecond)
					}
				}
			}
			if fail := os.Getenv("JFROG_STUB_FAIL_UPLOAD"); fail != "" && strings.Contains(pos[1], fail) {
				fmt.Fprintln(os.Stderr, "stub: upload failed (injected) for "+pos[1])
				os.Exit(1)
			}
			if f403 := os.Getenv("JFROG_STUB_UPLOAD_403"); f403 != "" && strings.Contains(pos[1], f403) {
				// JFROG_STUB_UPLOAD_403_STORE=1 simulates the write
				// actually landing despite the 403 response (the
				// §5/B4 recheck-then-count-success case).
				if os.Getenv("JFROG_STUB_UPLOAD_403_STORE") == "1" {
					if meta, herr := hashFile(pos[0]); herr == nil {
						st, sp := loadState()
						st.Files[pos[1]] = meta
						st.Uploads++
						saveState(st, sp)
					}
				}
				fmt.Fprintln(os.Stderr, "stub: upload rejected: 403 Forbidden (injected) for "+pos[1])
				os.Exit(1)
			}
			meta, err := hashFile(pos[0])
			if err != nil {
				fmt.Fprintf(os.Stderr, "stub: cannot read source: %v\n", err)
				os.Exit(1)
			}
			st, sp := loadState()
			st.Files[pos[1]] = meta
			st.Uploads++
			if extra := os.Getenv("JFROG_STUB_EXTRA_FILE"); sameFolder(extra, pos[1]) {
				// Simulate a third party dropping a file into the
				// target tree while we upload (post-upload verify
				// must then report extras).
				st.Files[extra] = fileMeta{SHA256: strings.Repeat("e", 64), legacy: true}
			}
			saveState(st, sp)
			if r := os.Getenv("JFROG_STUB_RETRY_WARN"); r != "" && strings.Contains(pos[1], r) {
				fmt.Fprintln(os.Stderr, "[Warn] [Thread 0] Attempt 0 - Failure occurred while uploading to http://192.0.2.10/x - EOF")
			}
			fmt.Printf("stub: uploaded %s -> %s\n", filepath.Base(pos[0]), pos[1])
			return
		case "search":
			// rt search <repo>/<version>/* [--limit=N] [--offset=M] [--server-id=...]
			var pattern string
			limit, offset := -1, 0
			for _, a := range args[2:] {
				switch {
				case strings.HasPrefix(a, "--limit="):
					limit, _ = strconv.Atoi(strings.TrimPrefix(a, "--limit="))
				case strings.HasPrefix(a, "--offset="):
					offset, _ = strconv.Atoi(strings.TrimPrefix(a, "--offset="))
				case !strings.HasPrefix(a, "--"):
					pattern = a
				}
			}
			// Real CLI v1 chatter (0.8.1): "Searching artifacts..."
			// is printed before the query runs. It rides stderr,
			// or stdout ahead of the payload in the
			// JFROG_STUB_SEARCH_STDOUT_LOGS variant.
			logOut := os.Stderr
			if os.Getenv("JFROG_STUB_SEARCH_STDOUT_LOGS") == "1" {
				logOut = os.Stdout
			}
			fmt.Fprintln(logOut, "[Info] Searching artifacts...")
			if fail := os.Getenv("JFROG_STUB_FAIL_SEARCH"); fail != "" && strings.Contains(pattern, fail) {
				msg := os.Getenv("JFROG_STUB_FAIL_SEARCH_TEXT")
				if msg == "" {
					msg = "stub: search failed (injected) for " + pattern
				}
				fmt.Fprintln(os.Stderr, msg)
				os.Exit(1)
			}
			if os.Getenv("JFROG_STUB_SEARCH_GARBAGE") == "1" {
				// A proxy/LB error page where JSON was expected.
				fmt.Println("<html><head><title>502 Bad Gateway</title></head><body><h1>502 Bad Gateway</h1><p>nginx-stub</p></body></html>")
				return
			}
			if os.Getenv("JFROG_STUB_SEARCH_HTML_ERR") == "1" {
				fmt.Fprintln(os.Stderr, "<html><head><title>503 Service Unavailable</title></head><body><h1>503 Service Unavailable</h1></body></html>")
				os.Exit(1)
			}
			if dms, _ := strconv.Atoi(os.Getenv("JFROG_STUB_SEARCH_DELAY_MS")); dms > 0 {
				time.Sleep(time.Duration(dms) * time.Millisecond)
			}
			prefix := strings.TrimSuffix(pattern, "*")
			st, sp := loadState()
			// Count search calls; JFROG_STUB_SEARCH_GROW mutates the
			// remote set from the second call on, simulating a third
			// party adding a file while the client is mid-pagination.
			st.Searches++
			if grow := os.Getenv("JFROG_STUB_SEARCH_GROW"); grow != "" && st.Searches >= 2 {
				if _, ok := st.Files[grow]; !ok {
					st.Files[grow] = fileMeta{SHA256: strings.Repeat("9", 64), legacy: true}
				}
			}
			saveState(st, sp)
			corrupt := os.Getenv("JFROG_STUB_CORRUPT")
			emptySha := os.Getenv("JFROG_STUB_EMPTY_SHA")
			omitSize := os.Getenv("JFROG_STUB_OMIT_SIZE")
			// The item shape is the REAL 1.39.7 shape (see the
			// package comment): no sha256 key, ever.
			type item struct {
				Path     string `json:"path"`
				Type     string `json:"type"`
				Size     *int64 `json:"size,omitempty"`
				Created  string `json:"created,omitempty"`
				Modified string `json:"modified,omitempty"`
				SHA1     string `json:"sha1,omitempty"`
				MD5      string `json:"md5,omitempty"`
			}
			var items []item
			keys := make([]string, 0, len(st.Files))
			for k := range st.Files {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			// Folder items (0.8.1): like real AQL, every directory
			// under the prefix that holds files appears once as a
			// type=folder item. The 0.8.0 stub omitted them, which
			// hid the client's folder-blind offset accounting.
			folderSet := map[string]bool{}
			trimmedPrefix := strings.TrimSuffix(prefix, "/")
			for _, k := range keys {
				if !strings.HasPrefix(k, prefix) {
					continue
				}
				sha1Hex, md5Hex, size := st.Files[k].triple()
				if corrupt != "" && strings.HasSuffix(k, "/"+corrupt) {
					sha1Hex = strings.Repeat("0", 40)
				}
				if emptySha != "" && strings.Contains(k, emptySha) {
					sha1Hex = ""
				}
				sz := size
				var szp *int64
				if omitSize == "" || !strings.Contains(k, omitSize) {
					szp = &sz
				}
				items = append(items, item{
					Path: k, Type: "file", Size: szp,
					Created: "2026-11-20T00:00:00.000+08:00", Modified: "2026-11-20T00:00:00.000+08:00",
					SHA1: sha1Hex, MD5: md5Hex,
				})
				for dir := path.Dir(k); strings.HasPrefix(dir, trimmedPrefix+"/"); dir = path.Dir(dir) {
					folderSet[dir] = true
				}
			}
			for dir := range folderSet {
				items = append(items, item{Path: dir, Type: "folder"})
			}
			sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
			// AQL-style pagination over the sorted result set. A
			// server-side cap below the requested page size
			// (JFROG_STUB_SEARCH_CAP) shrinks every page.
			if capN := os.Getenv("JFROG_STUB_SEARCH_CAP"); capN != "" {
				if n, err := strconv.Atoi(capN); err == nil && n > 0 && (limit < 0 || n < limit) {
					limit = n
				}
			}
			if offset > 0 {
				if offset >= len(items) {
					items = nil
				} else {
					items = items[offset:]
				}
			}
			if limit >= 0 && len(items) > limit {
				items = items[:limit]
			}
			if items == nil {
				items = []item{}
			}
			// The real CLI reports the PAGE size in "Found N
			// artifacts." (measured on 1.39.7: a full 200 page
			// says Found 200, the 50-item tail page Found 50).
			fmt.Fprintf(logOut, "[Info] Found %d artifacts.\n", len(items))
			out, _ := json.Marshal(items)
			fmt.Println(string(out))
			return
		}
	}
	fmt.Fprintf(os.Stderr, "stub: unsupported command %v\n", args)
	os.Exit(3)
}

func streamFileOverLoopback(path string, total time.Duration) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		time.Sleep(total)
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		time.Sleep(total)
		return
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		time.Sleep(total)
		return
	}
	defer conn.Close()
	const steps = 12
	chunk := (len(data) + steps - 1) / steps
	stepDelay := total / steps
	for off := 0; off < len(data); off += chunk {
		end := off + chunk
		if end > len(data) {
			end = len(data)
		}
		_, _ = conn.Write(data[off:end])
		time.Sleep(stepDelay)
	}
}

// stubSpecUpload is `rt upload --spec=<file>` (rc5 §16.1 Path A): each
// entry goes through the same injection knobs as a single upload;
// failures do not stop the others; a JSON summary goes to stdout like
// the real CLI and the exit code is 1 when any entry failed.
func stubSpecUpload(specPath string, args []string) int {
	data, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stub: cannot read spec: %v\n", err)
		return 3
	}
	var spec struct {
		Files []struct {
			Pattern string `json:"pattern"`
			Target  string `json:"target"`
			Flat    string `json:"flat"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "stub: bad spec: %v\n", err)
		return 3
	}
	var logf *os.File
	if lp := os.Getenv("JFROG_STUB_SPEC_LOG"); lp != "" {
		if f, ferr := os.OpenFile(lp, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); ferr == nil {
			logf = f
			defer f.Close()
			fmt.Fprintln(f, "argv: "+strings.Join(args, " "))
		}
	}
	ok, failed := 0, 0
	for _, e := range spec.Files {
		if logf != nil {
			fmt.Fprintln(logf, "file: "+e.Target)
		}
		fmt.Fprintf(os.Stderr, "[Info] [Thread 1] Uploading artifact: %s\n", e.Pattern)
		if sf := os.Getenv("JFROG_STUB_UPLOAD_START_FILE"); sf != "" {
			if f, ferr := os.OpenFile(sf, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); ferr == nil {
				fmt.Fprintln(f, e.Target)
				f.Close()
			}
		}
		delayOnly := os.Getenv("JFROG_STUB_UPLOAD_DELAY_ONLY")
		if d := os.Getenv("JFROG_STUB_UPLOAD_DELAY_MS"); d != "" && (delayOnly == "" || strings.Contains(e.Target, delayOnly)) {
			if ms, err := strconv.Atoi(d); err == nil && ms > 0 {
				var child *exec.Cmd
				if pidFile := os.Getenv("JFROG_STUB_SPAWN_CHILD_PID_FILE"); pidFile != "" {
					if exe, exErr := os.Executable(); exErr == nil {
						child = exec.Command(exe, "--sleep-child", "30000")
						if sErr := child.Start(); sErr == nil && child.Process != nil {
							_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o644)
						} else {
							child = nil
						}
					}
				}
				time.Sleep(time.Duration(ms) * time.Millisecond)
				if child != nil {
					_ = child.Process.Kill()
					_ = child.Wait()
				}
			}
		}
		if fail := os.Getenv("JFROG_STUB_FAIL_UPLOAD"); fail != "" && strings.Contains(e.Target, fail) {
			fmt.Fprintln(os.Stderr, "stub: upload failed (injected) for "+e.Target)
			failed++
			continue
		}
		if f403 := os.Getenv("JFROG_STUB_UPLOAD_403"); f403 != "" && strings.Contains(e.Target, f403) {
			if os.Getenv("JFROG_STUB_UPLOAD_403_STORE") == "1" {
				if meta, herr := hashFile(e.Pattern); herr == nil {
					st, sp := loadState()
					st.Files[e.Target] = meta
					st.Uploads++
					saveState(st, sp)
				}
			}
			fmt.Fprintln(os.Stderr, "[Error] [Thread 1] Artifactory response: 403 Forbidden")
			failed++
			continue
		}
		if sf := os.Getenv("JFROG_STUB_SPEC_FAIL"); sf != "" && strings.Contains(e.Target, sf) {
			fmt.Fprintln(os.Stderr, "stub: spec entry failed (injected) for "+e.Target)
			failed++
			continue
		}
		meta, err := hashFile(e.Pattern)
		if err != nil {
			fmt.Fprintf(os.Stderr, "stub: cannot read source: %v\n", err)
			failed++
			continue
		}
		if sc := os.Getenv("JFROG_STUB_SPEC_CLOBBER"); sc != "" && strings.Contains(e.Target, sc) {
			// Someone else's same-named file lands instead of ours.
			meta = fileMeta{SHA256: strings.Repeat("c", 64), SHA1: strings.Repeat("c", 40), MD5: strings.Repeat("c", 32), Size: meta.Size}
		}
		st, sp := loadState()
		st.Files[e.Target] = meta
		st.Uploads++
		if extra := os.Getenv("JFROG_STUB_EXTRA_FILE"); sameFolder(extra, e.Target) {
			st.Files[extra] = fileMeta{SHA256: strings.Repeat("e", 64), legacy: true}
		}
		saveState(st, sp)
		ok++
	}
	status := "success"
	if failed > 0 {
		status = "failure"
	}
	fmt.Printf("{\n  \"status\": \"%s\",\n  \"totals\": {\n    \"success\": %d,\n    \"failure\": %d\n  }\n}\n", status, ok, failed)
	if failed > 0 {
		return 1
	}
	return 0
}
