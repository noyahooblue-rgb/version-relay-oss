// Command vrstress drives a real version-relay exe through the rc5
// batch 2 stress scenarios that the Windows CI runs (review qm7zsdrk
// #390; design-rc5-field-fixes §12.3):
//
//	vrstress killloop   -exe X -fixture DIR -work DIR [-n 10]
//	    Kill the process (TerminateProcess on Windows) during the
//	    state.json -> vr.db migration, n times; after every kill the
//	    legacy state.json and its backups are unchanged and any vr.db
//	    passes diff-fsck; a final start completes the migration.
//	vrstress gckill     -exe X -fixture DIR -work DIR [-n 10]
//	    Grace period 0: on start the service recycles every snapshot no
//	    baseline needs. Kill it at random points of that pass n times;
//	    after every kill diff-fsck is clean; a final start finishes the
//	    pass with exactly the needed snapshots left on disk.
//	vrstress trashrace  -exe X -work DIR -ip IP [-port 18764]
//	    Delete never-sealed versions while the trash is emptied over
//	    and over, killing the service with captures pending; every
//	    deleted version ends with a pre_delete snapshot (trashrace.go).
//	vrstress concurrent -exe X -work DIR -ip IP [-port 18760]
//	    Start degraded (corrupt state.json); downloads, seals and
//	    snapshot reads run while the administrator fixes the data and
//	    retries the migration. No request may fail on a locked
//	    database, every sealed version gets its snapshot, and diff-fsck
//	    passes afterwards.
//
// Test tooling only: it touches nothing but its own -work directory
// and never talks to JFrog.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/diffstore"
	"version-relay/internal/vrdb"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: vrstress killloop|gckill|trashrace|concurrent [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "killloop":
		err = killLoop(os.Args[2:])
	case "concurrent":
		err = concurrent(os.Args[2:])
	case "gckill":
		err = gcKill(os.Args[2:])
	case "trashrace":
		err = trashRace(os.Args[2:])
	default:
		err = fmt.Errorf("unknown scenario %q", os.Args[1])
	}
	if err != nil {
		fmt.Println("FAIL:", err)
		os.Exit(1)
	}
}

// ---------- shared helpers ----------

func writeConfig(work, listen string) (string, error) {
	root := filepath.Join(work, "root")
	data := filepath.Join(work, "data")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	cfg := filepath.Join(work, "version-relay.yaml")
	body := fmt.Sprintf("server:\n  listen: %q\nstorage:\n  root: %q\n  data_dir: %q\n",
		listen, filepath.ToSlash(root), filepath.ToSlash(data))
	return cfg, os.WriteFile(cfg, []byte(body), 0o644)
}

func startServe(exe, cfg, logPath string) (*exec.Cmd, error) {
	lf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "serve", "-config", cfg)
	cmd.Stdout, cmd.Stderr = lf, lf
	if err := cmd.Start(); err != nil {
		lf.Close()
		return nil, err
	}
	go func() { _ = cmd.Wait(); lf.Close() }()
	return cmd, nil
}

// kill terminates the process (TerminateProcess on Windows, SIGKILL
// elsewhere) and waits until its handles are gone.
func kill(cmd *exec.Cmd) {
	_ = cmd.Process.Kill()
	for i := 0; i < 200; i++ {
		if cmd.ProcessState != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitHealth(base string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if r, err := http.Get(base + "/api/health"); err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("no healthy server at %s within %s", base, d)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// freshTemp: the temp database exists and was written after t.
func freshTemp(p string, t time.Time) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.ModTime().After(t)
}

func fileSHA(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "missing: " + err.Error()
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		if fi.IsDir() {
			return os.MkdirAll(t, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(t, b, 0o644)
	})
}

// removeAll clears a directory, retrying while Windows releases handles.
func removeAll(p string) error {
	var err error
	for i := 0; i < 50; i++ {
		if err = os.RemoveAll(p); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

func randDur(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(max)))
	return time.Duration(n.Int64())
}

// snapshotCount reads vr.db read-only (the server is not running).
func snapshotCount(dbPath string) (int, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var n int
	err = db.QueryRow("SELECT COUNT(*) FROM snapshots").Scan(&n)
	return n, err
}

var _ = vrdb.FileName // links the sqlite driver

func fsck(exe, cfg string) error {
	out, err := exec.Command(exe, "diff-fsck", "-config", cfg).CombinedOutput()
	if err != nil {
		return fmt.Errorf("diff-fsck: %v\n%s", err, out)
	}
	return nil
}

func legacyCount(statePath string) (int, error) {
	var st struct {
		Snapshots []json.RawMessage `json:"snapshots"`
	}
	b, err := os.ReadFile(statePath)
	if err != nil {
		return 0, err
	}
	err = json.Unmarshal(b, &st)
	return len(st.Snapshots), err
}

// ---------- killloop ----------

func killLoop(args []string) error {
	fs := flag.NewFlagSet("killloop", flag.ExitOnError)
	exe := fs.String("exe", "", "version-relay exe")
	fixture := fs.String("fixture", "", "legacy data_dir (diff/state.json + snapshots)")
	work := fs.String("work", "", "scratch directory (wiped)")
	n := fs.Int("n", 10, "kills")
	port := fs.Int("port", 18761, "listen port on 127.0.0.1")
	_ = fs.Parse(args)
	if *exe == "" || *fixture == "" || *work == "" {
		return errors.New("-exe, -fixture and -work are required")
	}
	if err := removeAll(*work); err != nil {
		return err
	}
	cfg, err := writeConfig(*work, fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	data := filepath.Join(*work, "data")
	dbPath := filepath.Join(data, "vr.db")
	tmpDB := dbPath + ".migrating"
	statePath := filepath.Join(data, "diff", "state.json")
	origSHA := fileSHA(filepath.Join(*fixture, "diff", "state.json"))
	want, err := legacyCount(filepath.Join(*fixture, "diff", "state.json"))
	if err != nil {
		return err
	}
	reset := func() error {
		if err := removeAll(data); err != nil {
			return err
		}
		return copyTree(*fixture, data)
	}
	logDir := filepath.Join(*work, "logs")
	_ = os.MkdirAll(logDir, 0o755)

	// Dry run: how long the migration window is on this machine.
	if err := reset(); err != nil {
		return err
	}
	cmd, err := startServe(*exe, cfg, filepath.Join(logDir, "dry.log"))
	if err != nil {
		return err
	}
	t0 := time.Now()
	var tMig, tDone time.Duration
	for time.Since(t0) < 60*time.Second {
		if tMig == 0 && freshTemp(tmpDB, t0) {
			tMig = time.Since(t0)
		}
		if exists(dbPath) {
			tDone = time.Since(t0)
			break
		}
		time.Sleep(time.Millisecond)
	}
	kill(cmd)
	if tDone == 0 {
		return errors.New("dry run: migration did not finish within 60s")
	}
	window := tDone - tMig
	if tMig == 0 {
		window = 0
	}
	fmt.Printf("fixture: %d legacy snapshots; dry run: temp db at %s, vr.db at %s (migration window %s)\n",
		want, tMig.Round(time.Millisecond), tDone.Round(time.Millisecond), window.Round(time.Millisecond))

	if err := reset(); err != nil {
		return err
	}
	var mid, before, after, restarts int
	for i := 1; i <= *n; i++ {
		cmd, err := startServe(*exe, cfg, filepath.Join(logDir, fmt.Sprintf("kill-%02d.log", i)))
		if err != nil {
			return err
		}
		start := time.Now()
		phase := ""
		if i == 1 {
			// One kill before the migration starts.
			time.Sleep(5 * time.Millisecond)
		} else {
			// Wait for THIS process's temp db: the previous kill may
			// have left an orphan, which the new process removes and
			// recreates, so look at the modification time.
			for time.Since(start) < 60*time.Second && !freshTemp(tmpDB, start) && !exists(dbPath) {
				time.Sleep(500 * time.Microsecond)
			}
			time.Sleep(randDur(window))
		}
		switch {
		case exists(dbPath):
			phase = "after (vr.db already in place)"
		case freshTemp(tmpDB, start):
			phase = "during (vr.db.migrating being written)"
		default:
			phase = "before (no temp db yet)"
		}
		kill(cmd)
		at := time.Since(start).Round(time.Millisecond)
		switch {
		case strings.HasPrefix(phase, "during"):
			mid++
		case strings.HasPrefix(phase, "before"):
			before++
		default:
			after++
		}
		// Invariants after every kill.
		if got := fileSHA(statePath); got != origSHA {
			return fmt.Errorf("kill %d: state.json changed (%s)", i, got)
		}
		baks, _ := filepath.Glob(filepath.Join(data, "migrate-backup-*", "state.json"))
		for _, b := range baks {
			if got := fileSHA(b); got != origSHA {
				return fmt.Errorf("kill %d: backup %s differs from the original state.json", i, b)
			}
		}
		dbState := "no vr.db"
		if exists(dbPath) {
			if err := fsck(*exe, cfg); err != nil {
				return fmt.Errorf("kill %d: %v", i, err)
			}
			c, err := snapshotCount(dbPath)
			if err != nil || c != want {
				return fmt.Errorf("kill %d: vr.db has %d snapshots (%v), want %d", i, c, err, want)
			}
			dbState = fmt.Sprintf("vr.db complete, fsck clean, %d snapshots", c)
		}
		fmt.Printf("kill %2d at %7s: %-34s -> state.json unchanged, %d backup(s) identical, %s\n",
			i, at, phase, len(baks), dbState)
		if exists(dbPath) {
			// Migration finished before the kill: start over so the
			// next kill again lands in a migration.
			restarts++
			if err := reset(); err != nil {
				return err
			}
		}
	}
	// Final start without a kill: migration completes, temp db gone.
	cmd, err = startServe(*exe, cfg, filepath.Join(logDir, "final.log"))
	if err != nil {
		return err
	}
	if err := waitHealth(fmt.Sprintf("http://127.0.0.1:%d", *port), 60*time.Second); err != nil {
		kill(cmd)
		return err
	}
	kill(cmd)
	left, _ := filepath.Glob(tmpDB + "*")
	if len(left) > 0 {
		return fmt.Errorf("orphan temp database left after a clean start: %v", left)
	}
	if err := fsck(*exe, cfg); err != nil {
		return err
	}
	c, err := snapshotCount(dbPath)
	if err != nil || c != want {
		return fmt.Errorf("final vr.db has %d snapshots (%v), want %d", c, err, want)
	}
	if got := fileSHA(statePath); got != origSHA {
		return errors.New("state.json changed by the final migration")
	}
	fmt.Printf("summary: %d kills (%d during migration, %d before, %d after); %d reset(s); final start migrated %d/%d snapshots, fsck clean, no orphan temp db\n",
		*n, mid, before, after, restarts, c, want)
	if mid < *n/2 {
		return fmt.Errorf("only %d of %d kills landed during the migration", mid, *n)
	}
	fmt.Println("KILLLOOP PASS")
	return nil
}

// ---------- concurrent ----------

type client struct {
	base string
	hc   *http.Client
	csrf string
	tok  string
}

func (c *client) do(method, path string, body []byte, hdr map[string]string) (int, []byte, error) {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Origin", c.base)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	r, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return r.StatusCode, b, err
}

// doLen is a GET that also returns the announced Content-Length.
func (c *client) doLen(method, p string) (int, int64, []byte, error) {
	req, err := http.NewRequest(method, c.base+p, nil)
	if err != nil {
		return 0, 0, nil, err
	}
	r, err := c.hc.Do(req)
	if err != nil {
		return 0, 0, nil, err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return r.StatusCode, r.ContentLength, b, err
}

func (c *client) api(path string, v any) (int, []byte, error) {
	b, _ := json.Marshal(v)
	return c.do("POST", path, b, map[string]string{"Content-Type": "application/json", "X-CSRF-Token": c.csrf})
}

func (c *client) v1(method, path string, body []byte, ctype string) (int, []byte, error) {
	h := map[string]string{"Authorization": "Bearer " + c.tok}
	if ctype != "" {
		h["Content-Type"] = ctype
	}
	return c.do(method, path, body, h)
}

func encPath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func concurrent(args []string) error {
	fs := flag.NewFlagSet("concurrent", flag.ExitOnError)
	exe := fs.String("exe", "", "version-relay exe")
	work := fs.String("work", "", "scratch directory (wiped)")
	ip := fs.String("ip", "", "non-loopback IPv4 of this machine")
	port := fs.Int("port", 18760, "listen port")
	seals := fs.Int("seals", 40, "type layers to ingest and seal")
	_ = fs.Parse(args)
	if *exe == "" || *work == "" || *ip == "" {
		return errors.New("-exe, -work and -ip are required")
	}
	if err := removeAll(*work); err != nil {
		return err
	}
	base := fmt.Sprintf("http://%s:%d", *ip, *port)
	cfg, err := writeConfig(*work, fmt.Sprintf("%s:%d", *ip, *port))
	if err != nil {
		return err
	}
	data := filepath.Join(*work, "data")
	// A file to download all the time (8 MiB).
	dlRel := "DEMO-PROJ/DEMO-DL/正式版本/DEMO-G-APP_V01.1Y_B40/demo.bin"
	payload := make([]byte, 8<<20)
	_, _ = rand.Read(payload)
	dlAbs := filepath.Join(*work, "root", filepath.FromSlash(dlRel))
	_ = os.MkdirAll(filepath.Dir(dlAbs), 0o755)
	if err := os.WriteFile(dlAbs, payload, 0o644); err != nil {
		return err
	}
	dlSHA := sha256.Sum256(payload)
	// Degraded start: a state.json that does not parse.
	_ = os.MkdirAll(filepath.Join(data, "diff"), 0o755)
	if err := os.WriteFile(filepath.Join(data, "diff", "state.json"), []byte(`{"snapshots": [`), 0o644); err != nil {
		return err
	}
	pwBytes := make([]byte, 12)
	_, _ = rand.Read(pwBytes)
	pw := fmt.Sprintf("Stress-%x-Aa1!", pwBytes)
	for _, a := range [][]string{
		{"useradd", "-config", cfg, "--password-stdin", "stressadmin"},
		{"user", "role", "-config", cfg, "stressadmin", "admin"},
		{"user", "ip", "add", "-config", cfg, "stressadmin", *ip},
	} {
		cmd := exec.Command(*exe, a...)
		cmd.Stdin = strings.NewReader(pw + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %v\n%s", a, err, out)
		}
	}
	logPath := filepath.Join(*work, "serve.log")
	srv, err := startServe(*exe, cfg, logPath)
	if err != nil {
		return err
	}
	defer kill(srv)
	if err := waitHealth(base, 30*time.Second); err != nil {
		return err
	}

	jar, _ := cookiejar.New(nil)
	c := &client{base: base, hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	form := url.Values{"username": {"stressadmin"}, "password": {pw}, "next": {"/browse/"}}
	if st, _, err := c.do("POST", "/login", []byte(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); err != nil || st >= 400 {
		return fmt.Errorf("login: %d %v", st, err)
	}
	_, page, err := c.do("GET", "/diff", nil, nil)
	if err != nil {
		return err
	}
	if !bytes.Contains(page, []byte(`id="diff-paused"`)) {
		return errors.New("server did not start degraded (no #diff-paused banner)")
	}
	m := regexp.MustCompile(`csrf:\s*"([^"]+)"`).FindSubmatch(page)
	if m == nil {
		_, page, _ = c.do("GET", "/browse/", nil, nil)
		m = regexp.MustCompile(`csrf:\s*"([^"]+)"`).FindSubmatch(page)
	}
	if m == nil {
		return errors.New("no CSRF token")
	}
	c.csrf = string(m[1])
	st, b, err := c.api("/api/admin/tokens/create", map[string]any{
		"name": "stress-bot", "scopes": []string{"ingest", "seal", "read"}, "allowed_ips": []string{*ip}, "ttl_days": 1,
	})
	if err != nil || st != 200 {
		return fmt.Errorf("token create: %d %v %s", st, err, b)
	}
	var tok struct {
		Plaintext string `json:"plaintext"`
	}
	_ = json.Unmarshal(b, &tok)
	c.tok = tok.Plaintext
	fmt.Println("degraded start confirmed; admin session and API token ready")

	var (
		mu       sync.Mutex
		failures []string
		stop     atomic.Bool
		nDL      atomic.Int64
		nList    atomic.Int64
		sealed   atomic.Int64
		wg       sync.WaitGroup
	)
	fail := func(f string, a ...any) {
		mu.Lock()
		failures = append(failures, fmt.Sprintf(f, a...))
		mu.Unlock()
	}
	isLocked := func(b []byte) bool {
		s := strings.ToLower(string(b))
		return strings.Contains(s, "locked") || strings.Contains(s, "busy")
	}
	// 4 downloaders. rc5 batch 8: with zero-copy (TransmitFile) on,
	// they rotate through a whole file, a resumed range and the
	// folder zip, whose announced length must match what arrives.
	for d := 0; d < 4; d++ {
		wg.Add(1)
		go func(d int) {
			defer wg.Done()
			for i := d; !stop.Load(); i++ {
				switch i % 3 {
				case 0:
					st, b, err := c.do("GET", "/dl/"+encPath(dlRel), nil, nil)
					if err != nil || st != 200 || sha256.Sum256(b) != dlSHA {
						fail("download: %d %v (len %d)", st, err, len(b))
						continue
					}
				case 1:
					from := (i * 104729) % len(payload)
					st, b, err := c.do("GET", "/dl/"+encPath(dlRel), nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-", from)})
					if err != nil || st != 206 || !bytes.Equal(b, payload[from:]) {
						fail("range download from %d: %d %v (len %d)", from, st, err, len(b))
						continue
					}
				case 2:
					st, n, b, err := c.doLen("GET", "/zip/"+encPath(path.Dir(dlRel)))
					if err != nil || st != 200 || n != int64(len(b)) {
						fail("zip download: %d %v (Content-Length %d, body %d)", st, err, n, len(b))
						continue
					}
				}
				nDL.Add(1)
			}
		}(d)
	}
	// Snapshot list readers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			st, b, err := c.do("GET", "/api/diff/snapshots", nil, nil)
			if err != nil || st != 200 || isLocked(b) {
				fail("snapshots list: %d %v %.200s", st, err, b)
			}
			nList.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
	}()
	// Two sealers: ingest + seal one type layer each round.
	versions := make([]string, *seals)
	for i := range versions {
		versions[i] = fmt.Sprintf("DEMO-G-APP_V01.1Y_B44.%02d", i+1)
	}
	var sealWG sync.WaitGroup
	for w := 0; w < 2; w++ {
		sealWG.Add(1)
		go func(w int) {
			defer sealWG.Done()
			for i := w; i < *seals; i += 2 {
				target := fmt.Sprintf("DEMO-PROJ/DEMO-SB-%02d/正式版本/%s", i+1, versions[i])
				body := []byte(fmt.Sprintf("DEMO-%d-%d", i, time.Now().UnixNano()))
				sum := sha256.Sum256(body)
				ing, _ := json.Marshal(map[string]any{"target_path": target, "idempotency_key": fmt.Sprintf("stress-%d-%d", i, time.Now().UnixNano()),
					"files": []map[string]any{{"rel": "demo-app.jar", "size": len(body), "sha256": fmt.Sprintf("%x", sum)}}})
				st, b, err := c.v1("POST", "/api/v1/ingest", ing, "application/json; charset=utf-8")
				var sess struct {
					SessionID string `json:"session_id"`
				}
				_ = json.Unmarshal(b, &sess)
				if err != nil || st >= 300 || sess.SessionID == "" {
					fail("ingest %s: %d %v %.200s", target, st, err, b)
					continue
				}
				if st, b, err = c.v1("PUT", "/api/v1/ingest/"+sess.SessionID+"/files/demo-app.jar", body, ""); err != nil || st >= 300 {
					fail("upload %s: %d %v %.200s", target, st, err, b)
					continue
				}
				if st, b, err = c.v1("POST", "/api/v1/ingest/"+sess.SessionID+"/complete", nil, ""); err != nil || st >= 300 {
					fail("complete %s: %d %v %.200s", target, st, err, b)
					continue
				}
				sb, _ := json.Marshal(map[string]any{"path": target, "publish": false})
				st, b, err = c.v1("POST", "/api/v1/seal", sb, "application/json; charset=utf-8")
				if err != nil || st >= 300 || !bytes.Contains(b, []byte(`"sealed"`)) || isLocked(b) {
					fail("seal %s: %d %v %.200s", target, st, err, b)
					continue
				}
				sealed.Add(1)
			}
		}(w)
	}
	// Administrator: after a few seals, fix the data and retry until it
	// succeeds, then keep retrying (no-op) while seals continue.
	var retryFails, retryOK atomic.Int64
	var tFixed, tRetried time.Time
	var sealedAtRetry int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		// While the data is still broken, retries fail (and must not
		// disturb anything else).
		for sealed.Load() < int64(*seals)/4 && !stop.Load() {
			st, b, err := c.api("/api/diff/migrate-retry", map[string]any{})
			if err != nil || st != 500 || isLocked(b) {
				fail("retry before the fix: %d %v %.200s", st, err, b)
			}
			retryFails.Add(1)
			time.Sleep(30 * time.Millisecond)
		}
		fixed := `{"next_seq":1,"snapshots":[],"chain_baselines":{},"cards":{}}`
		if err := os.WriteFile(filepath.Join(data, "diff", "state.json"), []byte(fixed), 0o644); err != nil {
			fail("fix state.json: %v", err)
			return
		}
		tFixed = time.Now()
		for i := 0; i < 400 && !stop.Load(); i++ {
			st, b, err := c.api("/api/diff/migrate-retry", map[string]any{})
			if err != nil || isLocked(b) {
				fail("retry: %d %v %.200s", st, err, b)
			}
			if st == 200 {
				if retryOK.Load() == 0 {
					tRetried = time.Now()
					sealedAtRetry = sealed.Load()
				}
				if retryOK.Add(1) >= 5 {
					return
				}
			} else {
				fail("retry after the fix: HTTP %d %.200s", st, b)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}()
	sealWG.Wait()
	// Every sealed version must end up with a snapshot (paused ones are
	// captured after the retry, later ones directly).
	deadline := time.Now().Add(90 * time.Second)
	var missing []string
	for {
		_, b, _ := c.do("GET", "/api/diff/snapshots", nil, nil)
		var resp struct {
			Snapshots []struct {
				VersionName string `json:"version_name"`
			} `json:"snapshots"`
		}
		_ = json.Unmarshal(b, &resp)
		have := map[string]bool{}
		for _, s := range resp.Snapshots {
			have[s.VersionName] = true
		}
		missing = missing[:0]
		for _, v := range versions {
			if !have[v] {
				missing = append(missing, v)
			}
		}
		if len(missing) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	if len(missing) > 0 {
		fail("no snapshot for %d sealed version(s): %v", len(missing), missing)
	}
	if retryOK.Load() == 0 {
		fail("migration retry never succeeded")
	}
	if left, _ := filepath.Glob(filepath.Join(data, "vr.db.migrating*")); len(left) > 0 {
		fail("temp database left while the service runs: %v", left)
	}
	// Handles: the backup directory made by the retry can be renamed
	// while the service still runs (nothing holds it open).
	if baks, _ := filepath.Glob(filepath.Join(data, "migrate-backup-*")); len(baks) > 0 {
		if err := os.Rename(baks[0], baks[0]+"-renamed"); err != nil {
			fail("rename %s while serving: %v", baks[0], err)
		}
	}
	// Let the comparisons started by the last seals finish first: this
	// test is about concurrent use, not about a kill while a report is
	// written. No scenario covers that kill (killloop kills during the
	// migration, gckill during retention); the start-up sweep of half
	// written reports has unit tests only.
	if err := waitReportsSettled(data, 60*time.Second); err != nil {
		fail("%v", err)
	}
	kill(srv)
	if logb, _ := os.ReadFile(logPath); bytes.Contains(bytes.ToLower(logb), []byte("database is locked")) {
		fail("server log mentions 'database is locked'")
	}
	if err := fsck(*exe, cfg); err != nil {
		fail("%v", err)
	}
	if err := os.Rename(data, data+"-moved"); err != nil {
		fail("data dir still held after the service stopped: %v", err)
	}
	fmt.Printf("downloads %d (8 MiB file whole / resumed range / folder zip with exact length, all match), snapshot reads %d, seals %d/%d (%d sealed before the retry succeeded), retries: %d failed before the fix, %d succeeded (first %s after the fix)\n",
		nDL.Load(), nList.Load(), sealed.Load(), *seals, sealedAtRetry, retryFails.Load(), retryOK.Load(), tRetried.Sub(tFixed).Round(time.Millisecond))
	if len(failures) > 0 {
		for _, f := range failures {
			fmt.Println("  -", f)
		}
		return fmt.Errorf("%d failure(s)", len(failures))
	}
	fmt.Println("CONCURRENT PASS")
	return nil
}

// waitReportsSettled waits until the comparison reports have not changed
// for two seconds and none is half written.
func waitReportsSettled(data string, limit time.Duration) error {
	dir := filepath.Join(data, "diff", "reports")
	state := func() string {
		var b strings.Builder
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if fi, err := e.Info(); err == nil {
				fmt.Fprintf(&b, "%s %d %d\n", e.Name(), fi.Size(), fi.ModTime().UnixNano())
			}
		}
		return b.String()
	}
	last, since := state(), time.Now()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if now := state(); now != last {
			last, since = now, time.Now()
		}
		if time.Since(since) >= 2*time.Second && !strings.Contains(last, ".tmp ") {
			return nil
		}
	}
	return fmt.Errorf("comparison reports still changing after %s", limit)
}

// ---------- gckill ----------

func snapshotFiles(data string) int {
	m, _ := filepath.Glob(filepath.Join(data, "diff", "snapshots", "*.json.gz"))
	return len(m)
}

func canaries(data string, n int) []string {
	m, _ := filepath.Glob(filepath.Join(data, "diff", "snapshots", "*.json.gz"))
	if len(m) <= n {
		return m
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, m[i*len(m)/n])
	}
	return out
}

func anyGone(paths []string) bool {
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return true
		}
	}
	return false
}

func recycledCount(dbPath string) (int, int, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	var all, rec int
	if err := db.QueryRow("SELECT COUNT(*) FROM snapshots").Scan(&all); err != nil {
		return 0, 0, err
	}
	err = db.QueryRow(`SELECT COUNT(*) FROM snapshots WHERE json_extract(meta, '$.retain_state') = 'recycled'`).Scan(&rec)
	return all, rec, err
}

func gcKill(args []string) error {
	fs := flag.NewFlagSet("gckill", flag.ExitOnError)
	exe := fs.String("exe", "", "version-relay exe")
	fixture := fs.String("fixture", "", "legacy data_dir (one formal snapshot per batch)")
	work := fs.String("work", "", "scratch directory (wiped)")
	n := fs.Int("n", 10, "kills")
	keep := fs.Int("keep", 2, "snapshots a baseline still needs (latest two batches)")
	port := fs.Int("port", 18762, "listen port on 127.0.0.1")
	_ = fs.Parse(args)
	if *exe == "" || *fixture == "" || *work == "" {
		return errors.New("-exe, -fixture and -work are required")
	}
	if err := removeAll(*work); err != nil {
		return err
	}
	cfg, err := writeConfig(*work, fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	data := filepath.Join(*work, "data")
	if err := copyTree(*fixture, data); err != nil {
		return err
	}
	dc := diffstore.DefaultConfig()
	dc.GraceDays = 0
	raw, _ := json.Marshal(dc)
	if err := os.WriteFile(filepath.Join(data, "diff", "config.json"), raw, 0o644); err != nil {
		return err
	}
	dbPath := filepath.Join(data, "vr.db")
	total := snapshotFiles(data)
	logDir := filepath.Join(*work, "logs")
	_ = os.MkdirAll(logDir, 0o755)
	// Migrate first (no kill) so every kill below lands in the recycle
	// pass, not in the migration (killloop covers that).
	cmd, err := startServe(*exe, cfg, filepath.Join(logDir, "migrate.log"))
	if err != nil {
		return err
	}
	for i := 0; i < 600 && !exists(dbPath); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	kill(cmd)
	fmt.Printf("fixture: %d snapshot files; vr.db present: %v\n", total, exists(dbPath))
	var killedMid int
	for i := 1; i <= *n; i++ {
		before := snapshotFiles(data)
		cmd, err := startServe(*exe, cfg, filepath.Join(logDir, fmt.Sprintf("gc-%02d.log", i)))
		if err != nil {
			return err
		}
		// Kill as soon as the pass starts removing files. A full Glob of
		// 1500 files is too slow to catch a fast disk, so watch a few
		// canary files spread over the list and kill on the first one
		// that is gone (or after a timeout if nothing moves).
		canary := canaries(data, 48)
		start := time.Now()
		for time.Since(start) < 20*time.Second {
			if anyGone(canary) {
				break
			}
			time.Sleep(200 * time.Microsecond)
		}
		kill(cmd)
		after := snapshotFiles(data)
		if after < before && after > *keep {
			killedMid++
		}
		if err := fsck(*exe, cfg); err != nil {
			return fmt.Errorf("kill %d: %v", i, err)
		}
		all, rec, err := recycledCount(dbPath)
		if err != nil {
			return fmt.Errorf("kill %d: %v", i, err)
		}
		fmt.Printf("kill %2d at %6s: snapshot files %4d -> %4d, rows %d (recycled %d), fsck clean\n",
			i, time.Since(start).Round(time.Millisecond), before, after, all, rec)
		if after == *keep {
			break // the pass finished before we could kill it again
		}
	}
	cmd, err = startServe(*exe, cfg, filepath.Join(logDir, "final.log"))
	if err != nil {
		return err
	}
	if err := waitHealth(fmt.Sprintf("http://127.0.0.1:%d", *port), 60*time.Second); err != nil {
		kill(cmd)
		return err
	}
	for i := 0; i < 600 && snapshotFiles(data) > *keep; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	kill(cmd)
	if err := fsck(*exe, cfg); err != nil {
		return err
	}
	all, rec, err := recycledCount(dbPath)
	if err != nil {
		return err
	}
	left := snapshotFiles(data)
	fmt.Printf("summary: %d kill(s) during the recycle pass; final: %d rows, %d recycled, %d files left (want %d), fsck clean\n",
		killedMid, all, rec, left, *keep)
	if left != *keep || all-rec != *keep {
		return fmt.Errorf("after the final pass %d files and %d live rows, want %d", left, all-rec, *keep)
	}
	if killedMid == 0 {
		return errors.New("no kill landed inside the recycle pass")
	}
	fmt.Println("GCKILL PASS")
	return nil
}
