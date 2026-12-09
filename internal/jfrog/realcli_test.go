package jfrog

// Real-binary verification (0.8.1): the
// tests in this file drive the REAL JFrog CLI v1 binary — not
// the stub — against an in-process fake Artifactory, through
// this package's own Client. They are skipped unless
// VR_REAL_JFROG names a real CLI binary (1.39.7):
//
//	VR_REAL_JFROG=/path/to/jfrog go test ./internal/jfrog/ -run RealCLI
//
// Measured facts these tests pin (2026-11-26, binary 1.39.7
// against this same fake):
//   - rt search writes "[Info] Searching artifacts..." and
//     "[Info] Found N artifacts." to STDERR; stdout is pure
//     JSON. (The 0.8.0 CombinedOutput client merged the streams
//     and every real search failed parsing — the field defect.)
//   - JFROG_CLI_LOG_LEVEL=ERROR silences the stderr lines.
//   - --limit/--offset page as the client assumes: 200/200/50
//     for 450 items, a zero-item page past the end; "Found N"
//     reports the PAGE size, not the total.
//   - rt search stdout items are {"path": joined, "type",
//     "size", "created", "modified", "sha1", "md5"} — there is
//     NO sha256 field (the CLI's AQL include list asks only for
//     actual_md5/actual_sha1), so SearchPrefix returns every
//     SHA256 empty against a real server. See the plan §16
//     pending decision.
//   - rt upload prints a JSON summary to stdout and
//     "[Info] [Thread N] Uploading artifact: ..." to stderr;
//     the PUT carries X-Checksum-Md5 but no X-Checksum-Sha256.
//   - The CLI's AQL response reader needs "results" BEFORE
//     "range" in the response object (its token scanner stops
//     at the first nested object) — the fake below therefore
//     encodes with a struct, never a map.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const realCLIFiles = 1200 // >1000: crosses the AQL userQueryLimit scale

type realItem struct {
	Repo       string `json:"repo"`
	Path       string `json:"path"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Created    string `json:"created"`
	Modified   string `json:"modified"`
	Size       int64  `json:"size"`
	ActualMD5  string `json:"actual_md5"`
	ActualSHA1 string `json:"actual_sha1"`
	ActualSHA  string `json:"actual_sha256"`
}

type realFake struct {
	mu        sync.Mutex
	items     []realItem
	lastPUT   string
	putMD5    string
	putSHA    string
	putSHA1   string
	searches  int
	forbidPUT bool // PUT answers 403 (C1: a deploy-forbidden account)
}

var (
	reAqlOffset = regexp.MustCompile(`\.offset\((\d+)\)`)
	reAqlLimit  = regexp.MustCompile(`\.limit\((\d+)\)`)
	reAqlRepo   = regexp.MustCompile(`"repo"\s*:\s*"([^"]+)"`)
	reAqlPathEq = regexp.MustCompile(`"path"\s*:\s*"([^"]+)"`)
	reAqlPathMt = regexp.MustCompile(`"path"\s*:\s*\{\s*"\$match"\s*:\s*"([^"]+)"`)
)

func globMatchReal(pat, s string) bool {
	rx, err := regexp.Compile("^" + strings.ReplaceAll(regexp.QuoteMeta(pat), `\*`, ".*") + "$")
	return err == nil && rx.MatchString(s)
}

func (f *realFake) match(body string, it realItem) bool {
	if m := reAqlRepo.FindStringSubmatch(body); m != nil && m[1] != it.Repo {
		return false
	}
	if m := reAqlPathEq.FindStringSubmatch(body); m != nil && it.Path == m[1] {
		return true
	}
	if m := reAqlPathMt.FindStringSubmatch(body); m != nil && globMatchReal(m[1], it.Path) {
		return true
	}
	return false
}

func (f *realFake) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/system/ping"):
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "OK")
		case strings.HasSuffix(r.URL.Path, "/api/system/version"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"version":"7.49.3","revision":"74903900","addons":[],"license":"fake"}`)
		case strings.HasSuffix(r.URL.Path, "/api/security/encryptedPassword"):
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "fakeEncryptedPasswordValue")
		case strings.HasSuffix(r.URL.Path, "/api/security/token"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"`+fakeAccessToken()+`","expires_in":3600,"scope":"member-of-groups:*","token_type":"Bearer","refresh_token":"fake-refresh-token"}`)
		case strings.HasSuffix(r.URL.Path, "/api/search/aql"):
			f.mu.Lock()
			f.searches++
			f.mu.Unlock()
			q := string(body)
			var matched []realItem
			for _, it := range f.items {
				if f.match(q, it) {
					matched = append(matched, it)
				}
			}
			offset, limit := 0, len(matched)
			if m := reAqlOffset.FindStringSubmatch(q); m != nil {
				offset, _ = strconv.Atoi(m[1])
			}
			if m := reAqlLimit.FindStringSubmatch(q); m != nil {
				limit, _ = strconv.Atoi(m[1])
			}
			total := len(matched)
			if offset > total {
				offset = total
			}
			end := offset + limit
			if end > total {
				end = total
			}
			page := matched[offset:end]
			if page == nil {
				page = []realItem{}
			}
			// Key order is load-bearing (see file header): a
			// struct emits "results" before "range".
			type resp struct {
				Results []realItem     `json:"results"`
				Range   map[string]int `json:"range"`
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp{
				Results: page,
				Range:   map[string]int{"start_pos": offset, "end_pos": end, "total": total},
			})
		case r.Method == http.MethodPut:
			f.mu.Lock()
			f.lastPUT = r.URL.Path
			f.putMD5 = r.Header.Get("X-Checksum-Md5")
			f.putSHA = r.Header.Get("X-Checksum-Sha256")
			f.putSHA1 = r.Header.Get("X-Checksum-Sha1")
			forbid := f.forbidPUT
			f.mu.Unlock()
			if forbid {
				// The refusal shape a real Artifactory gives a
				// deploy-forbidden account (C1 recording fake).
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"errors":[{"status":403,"message":"Forbidden"}]}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"repo":"vrtest","path":"V9.9/probe.txt","name":"probe.txt","status":"created"}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errors":[{"status":404,"message":"not implemented in fake"}]}`)
		}
	})
	return mux
}

func newRealFake() *realFake {
	f := &realFake{}
	add := func(path, name, typ string) {
		h := sha256.Sum256([]byte("vrtest/" + path + "/" + name))
		s := hex.EncodeToString(h[:])
		f.items = append(f.items, realItem{
			Repo: "vrtest", Path: path, Name: name, Type: typ,
			Created: "2026-01-01T00:00:00.000Z", Modified: "2026-01-01T00:00:00.000Z",
			Size: 1234, ActualMD5: s[:32], ActualSHA1: s[:40], ActualSHA: s,
		})
	}
	for i := 1; i <= realCLIFiles; i++ {
		add("V1.0", fmt.Sprintf("f%04d.txt", i), "file")
	}
	add("V1.0", "sub", "folder")
	for i := 1; i <= 3; i++ {
		add("V1.0/sub", fmt.Sprintf("g%d.bin", i), "file")
	}
	sort.Slice(f.items, func(i, j int) bool {
		a, b := f.items[i], f.items[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Name < b.Name
	})
	return f
}

func TestRealCLIEndToEnd(t *testing.T) {
	bin := os.Getenv("VR_REAL_JFROG")
	if bin == "" {
		t.Skip("VR_REAL_JFROG not set — real-binary verification skipped (see file header)")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	fake := newRealFake()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	home := t.TempDir()
	cfg := exec.Command(bin, "rt", "config",
		"--url="+srv.URL+"/artifactory/",
		"--user=probe", "--password=probe", "--interactive=false")
	cfg.Env = append(os.Environ(), "JFROG_CLI_HOME_DIR="+home)
	if out, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("rt config against fake: %v\n%s", err, out)
	}

	cli := &Client{Path: bin, HomeDir: home}
	ctx := context.Background()

	ver, err := cli.Version(ctx)
	if err != nil || !strings.HasPrefix(ver, "1.") {
		t.Fatalf("Version = %q, %v; want a v1 version", ver, err)
	}
	info, err := cli.ConfigShow(ctx)
	if err != nil || info == nil || !strings.Contains(info.ArtifactoryURL, "127.0.0.1") {
		t.Fatalf("ConfigShow = %+v, %v", info, err)
	}
	pong, err := cli.Ping(ctx)
	if err != nil || !strings.Contains(pong, "OK") {
		t.Fatalf("Ping = %q, %v", pong, err)
	}

	// Full-prefix snapshot over 1203 files: real pagination at
	// SearchPageSize=200 must return every file exactly once.
	files, err := cli.SearchPrefix(ctx, "vrtest/V1.0/")
	if err != nil {
		t.Fatalf("SearchPrefix: %v", err)
	}
	if len(files) != realCLIFiles+3 {
		t.Fatalf("SearchPrefix returned %d files, want %d", len(files), realCLIFiles+3)
	}
	for _, rf := range files {
		if rf.SHA256 != "" {
			t.Fatalf("file %s has SHA256 %q — the real v1 search output gained a hash field?", rf.Path, rf.SHA256)
		}
	}
	if !sort.SliceIsSorted(files, func(i, j int) bool { return files[i].Path < files[j].Path }) {
		t.Fatal("SearchPrefix result not sorted by path")
	}

	// Empty prefix: a clean empty result, not an error.
	files, err = cli.SearchPrefix(ctx, "vrtest/NOPE/")
	if err != nil || len(files) != 0 {
		t.Fatalf("empty SearchPrefix = %d files, %v", len(files), err)
	}

	// Upload: succeeds, and the PUT checksum headers are the
	// measured ones (MD5 present, SHA-256 absent).
	dir := t.TempDir()
	src := filepath.Join(dir, "probe.txt")
	if err := os.WriteFile(src, []byte("real-cli probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Upload(ctx, src, "vrtest/V9.9/probe.txt", dir); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	// The CLI appends ";;" (empty matrix params) to the PUT
	// URL — measured on the real binary, so match by contains.
	if !strings.Contains(fake.lastPUT, "/vrtest/V9.9/probe.txt") {
		t.Fatalf("PUT path = %q", fake.lastPUT)
	}
	if fake.putMD5 == "" {
		t.Fatal("PUT carried no X-Checksum-Md5 header")
	}
	if fake.putSHA != "" {
		t.Fatalf("PUT unexpectedly carried X-Checksum-Sha256 %q", fake.putSHA)
	}
}
