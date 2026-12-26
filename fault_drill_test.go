package main

// Drills with the real exe for what everyday use never shows: the
// machine loses power in the middle of a release, or the data
// directory is put back from an older backup. JFrog is the stub.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/apitoken"
)

type drill struct {
	t                    *testing.T
	exe, dir, base, cfg  string
	token, jfrogState    string
	cmd                  *exec.Cmd
	client               *http.Client
	root, data, jfrogCLI string
}

func newDrill(t *testing.T) *drill {
	t.Helper()
	dir := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	d := &drill{
		t: t, dir: dir, client: &http.Client{Timeout: 60 * time.Second},
		exe: filepath.Join(dir, "vr"+suffix), jfrogCLI: filepath.Join(dir, "jfrog"+suffix),
		root: filepath.Join(dir, "root"), data: filepath.Join(dir, "data"),
		cfg: filepath.Join(dir, "vr.yaml"), jfrogState: filepath.Join(dir, "jfrog.json"),
	}
	for out, pkg := range map[string]string{d.exe: ".", d.jfrogCLI: "./internal/jfrog/testdata/jfrogstub"} {
		if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, b)
		}
	}
	for _, p := range []string{d.root, d.data} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d.pickPort()
	tokens, err := apitoken.Open(filepath.Join(d.data, "api_tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, d.token, err = tokens.Create(apitoken.CreateSpec{
		Name: "drill", AllowedIPs: []string{"127.0.0.1"},
		Scopes: []string{apitoken.ScopeRead, apitoken.ScopeIngest, apitoken.ScopeSeal, apitoken.ScopePublish},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.kill)
	return d
}

// pickPort writes the config for a port that is free right now.
func (d *drill) pickPort() {
	d.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		d.t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	d.base = "http://" + addr
	cfg := fmt.Sprintf("server:\n  listen: %q\nspace:\n  safety_margin_gb: 0\nstorage:\n  root: %q\n  data_dir: %q\njfrog:\n  cli_path: %q\n  repo_name: \"example-repo\"\n",
		addr, filepath.ToSlash(d.root), filepath.ToSlash(d.data), filepath.ToSlash(d.jfrogCLI))
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

// start runs the exe and waits until it answers. Another program can take
// the port while the service is down; then it starts on a new one.
func (d *drill) start() {
	d.t.Helper()
	for try := 0; ; try++ {
		out, ok := d.run()
		if ok {
			return
		}
		if try == 3 || !strings.Contains(out, "bind:") {
			d.t.Fatalf("the service does not start:\n%s", out)
		}
		d.t.Logf("%s is taken, trying another port:\n%s", d.base, out)
		d.kill()
		d.pickPort()
	}
}

// run starts the exe once. When it does not answer, out is its log.
func (d *drill) run() (out string, ok bool) {
	d.t.Helper()
	log, err := os.Create(filepath.Join(d.dir, "serve.log"))
	if err != nil {
		d.t.Fatal(err)
	}
	defer log.Close()
	d.cmd = exec.Command(d.exe, "serve", "-config", d.cfg)
	d.cmd.Stdout, d.cmd.Stderr = log, log
	d.cmd.Env = append(os.Environ(), "JFROG_STUB_STATE="+d.jfrogState, "JFROG_STUB_UPLOAD_DELAY_MS=30")
	if err := d.cmd.Start(); err != nil {
		d.t.Fatal(err)
	}
	probe := &http.Client{Timeout: 2 * time.Second} // whoever has the port may never answer
	defer probe.CloseIdleConnections()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(log.Name())
		if out = string(b); strings.Contains(out, "bind:") {
			return out, false
		}
		if r, err := probe.Get(d.base + "/api/health"); err == nil {
			r.Body.Close()
			if r.StatusCode == http.StatusOK {
				return "", true
			}
		}
	}
	return out, false
}

// kill ends the process at once, as a power cut would.
func (d *drill) kill() {
	if d.cmd == nil {
		return
	}
	_ = d.cmd.Process.Kill()
	_ = d.cmd.Wait()
	d.cmd = nil
	d.client.CloseIdleConnections()
}

type reply struct {
	Status   int
	Code     string `json:"code"`
	State    string `json:"status"`
	Session  string `json:"session_id"`
	Manifest string `json:"manifest_sha256"`
	Reason   string `json:"reason_code"`
	raw      string
}

// call returns an error only when no answer came.
func (d *drill) call(method, path string, body []byte) (reply, error) {
	req, err := http.NewRequest(method, d.base+"/api/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("Content-Type", "application/json")
	r, err := d.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return reply{}, err
	}
	out := reply{Status: r.StatusCode, raw: string(b)}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, fmt.Errorf("%s: %w", b, err)
	}
	return out, nil
}

func (d *drill) ingest(version string, files map[string][]byte) (reply, error) {
	type decl struct {
		Rel    string `json:"rel"`
		Size   int    `json:"size"`
		SHA256 string `json:"sha256"`
	}
	var list []decl
	for name, b := range files {
		sum := sha256.Sum256(b)
		list = append(list, decl{name, len(b), hex.EncodeToString(sum[:])})
	}
	body, _ := json.Marshal(map[string]any{"target_path": version, "idempotency_key": version, "files": list})
	r, err := d.call("POST", "ingest", body)
	if err != nil || r.Status >= 300 {
		return r, err
	}
	id := r.Session
	for name, b := range files {
		if r, err = d.call("PUT", "ingest/"+id+"/files/"+name, b); err != nil || r.Status >= 300 {
			return r, err
		}
	}
	return d.call("POST", "ingest/"+id+"/complete", nil)
}

func (d *drill) seal(layer string, publish bool) (reply, error) {
	body, _ := json.Marshal(map[string]any{"path": layer, "publish": publish})
	return d.call("POST", "seal", body)
}

func (d *drill) status(path string) reply {
	d.t.Helper()
	parts := strings.Split(path, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	r, err := d.call("GET", "versions/"+strings.Join(parts, "/"), nil)
	if err != nil {
		d.t.Fatal(err)
	}
	return r
}

// settled waits until nothing runs for this layer.
func (d *drill) settled(layer string) reply {
	d.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		r := d.status(layer)
		if r.State != "publishing" && r.State != "sealing" {
			return r
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("%s is still %s after a minute", layer, r.State)
		}
	}
}

func (d *drill) must(r reply, err error) reply {
	d.t.Helper()
	if err != nil || r.Status >= 300 {
		d.t.Fatalf("%v %d %s", err, r.Status, r.raw)
	}
	return r
}

func drillLayer(n int) string { return fmt.Sprintf("DEMO-PROJ/DEMO-B%d/功能版本", n) }

func drillVersion(n int) string { return fmt.Sprintf("%s/DEMO-ABC-APP_V01.1Y_B%d", drillLayer(n), n) }

// Whatever the service said was done is still so after it was killed in
// the middle of uploads, seals and pushes, and every push that was cut
// off can be finished.
func TestDrillPowerLossDuringReleases(t *testing.T) {
	d := newDrill(t)
	taken := map[string]map[string][]byte{}
	sealed := map[string]string{}
	var pushes []string
	var refused []string
	n := 0
	d.start()
	for round := 0; round < 8; round++ {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				n++
				layer, version := drillLayer(n), drillVersion(n)
				files := map[string][]byte{}
				for i := 0; i < 3; i++ {
					b := make([]byte, 1+mrand.IntN(400_000))
					_, _ = rand.Read(b)
					files[fmt.Sprintf("f%d.jar", i)] = b
				}
				r, err := d.ingest(version, files)
				if err != nil {
					return
				}
				if r.Status != http.StatusOK {
					refused = append(refused, r.raw)
					continue
				}
				taken[version] = files
				if r, err = d.seal(layer, false); err != nil {
					return
				}
				if r.Status != http.StatusOK {
					refused = append(refused, r.raw)
					continue
				}
				sealed[layer] = r.Manifest
				if n%2 == 0 {
					pushes = append(pushes, layer)
					if _, err = d.seal(layer, true); err != nil {
						return
					}
				}
			}
		}()
		time.Sleep(time.Duration(100+mrand.IntN(700)) * time.Millisecond)
		_ = d.cmd.Process.Kill()
		close(stop)
		wg.Wait()
		d.kill()
		d.start()
	}
	if len(refused) > 0 {
		t.Errorf("%d requests were refused, e.g. %s", len(refused), refused[0])
	}
	if len(sealed) == 0 {
		t.Fatal("nothing was sealed, the drill proved nothing")
	}
	for version, files := range taken {
		for name, want := range files {
			got, err := os.ReadFile(filepath.Join(d.root, filepath.FromSlash(version), name))
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s/%s was reported as taken in and is not intact (%v)", version, name, err)
			}
		}
	}
	for layer, manifest := range sealed {
		if r := d.status(layer); r.Manifest != manifest {
			t.Errorf("%s was reported as sealed and is now: %s", layer, r.raw)
		}
	}
	for _, layer := range pushes {
		r := d.settled(layer)
		for try := 0; r.State != "published" && try < 3; try++ {
			d.must(d.seal(layer, true))
			r = d.settled(layer)
		}
		if r.State != "published" {
			t.Errorf("the push of %s cannot be finished: %s", layer, r.raw)
		}
	}
	t.Logf("%d versions taken in, %d sealed, %d pushed", len(taken), len(sealed), len(pushes))
}

// The port is free when it is picked and can be taken before the exe
// listens on it.
func TestDrillStartsWhenItsPortIsTaken(t *testing.T) {
	d := newDrill(t)
	taken := strings.TrimPrefix(d.base, "http://")
	l, err := net.Listen("tcp", taken)
	if err != nil {
		t.Skipf("someone else has the port already: %v", err)
	}
	defer l.Close()
	d.start()
	if d.base == "http://"+taken {
		t.Fatal("still on the port that is taken")
	}
	d.must(d.ingest(drillVersion(1), map[string][]byte{"a.jar": []byte("x")}))
}

// The data directory comes back from a backup that is older than the
// versions on the disk. Nothing may be overwritten, and nothing that
// differs from the old record may reach JFrog.
func TestDrillOldBackupOfTheDataDirectory(t *testing.T) {
	d := newDrill(t)
	d.start()
	const unchanged, grown, removed, later = 1, 2, 3, 4
	jar := func(s string) map[string][]byte { return map[string][]byte{"a.jar": []byte(s)} }
	for _, n := range []int{unchanged, grown, removed} {
		d.must(d.ingest(drillVersion(n), jar("first")))
		d.must(d.seal(drillLayer(n), false))
	}
	d.kill()
	backup := filepath.Join(d.dir, "backup")
	if err := os.CopyFS(backup, os.DirFS(d.data)); err != nil {
		t.Fatal(err)
	}

	d.start()
	d.must(d.ingest(drillVersion(grown)+".01", jar("second")))
	d.must(d.seal(drillLayer(grown), false))
	d.must(d.ingest(drillVersion(later), jar("later")))
	manifest := d.must(d.seal(drillLayer(later), false)).Manifest
	d.kill()
	gone := filepath.Join(d.root, filepath.FromSlash(drillVersion(removed)))
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Rename(d.data, d.data+"-lost"), os.CopyFS(d.data, os.DirFS(backup))); err != nil {
		t.Fatal(err)
	}
	d.start()

	if r, err := d.ingest(drillVersion(later), jar("other content")); err != nil || r.Status != http.StatusConflict {
		t.Errorf("a file of a version that the backup does not know was replaced: %v %s", err, r.raw)
	}
	if got := d.must(d.seal(drillLayer(later), false)).Manifest; got != manifest {
		t.Errorf("sealed again, the same files give another manifest: %s, was %s", got, manifest)
	}
	for n, want := range map[int]bool{unchanged: true, later: true, grown: false, removed: false} {
		if _, err := d.seal(drillLayer(n), true); err != nil {
			t.Fatal(err)
		}
		if r := d.settled(drillLayer(n)); (r.State == "published") != want {
			t.Errorf("layer %d: pushed is %v, want %v: %s", n, !want, want, r.raw)
		}
	}
	state, err := os.ReadFile(d.jfrogState)
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]bool{unchanged: true, later: true, grown: false, removed: false} {
		if got := bytes.Contains(state, []byte(filepath.Base(drillVersion(n)))); got != want {
			t.Errorf("version %d in JFrog: %v, want %v", n, got, want)
		}
	}
}
