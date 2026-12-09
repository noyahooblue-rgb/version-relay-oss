package jfrog

// Real-binary FULL TASK verification (0.8.1, P1's
// decisive evidence): the REAL JFrog CLI 1.39.7 binary drives a
// complete Manager task — precheck → upload → post-upload
// full-snapshot verification — against a storing fake
// Artifactory. Under the pre-decision code this could never pass:
// the real search answer carries no SHA-256, so every uploaded
// file verified as "different" and the task ended FAILED. With
// the triple rule (size + SHA-1 + MD5, the values the
// fake computes from the PUT bodies exactly as a real
// Artifactory would), the folders must end OutcomeUploaded.
//
// Skipped unless VR_REAL_JFROG names a real 1.39.7 binary:
//
//	VR_REAL_JFROG=/path/to/jfrog go test ./internal/jfrog/ -run RealCLIFullTask -v

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
)

// storingFake is a fake Artifactory that STORES PUTs: the item
// recorded for a PUT carries the checksums computed from the
// request body (what a real Artifactory reports back as
// actual_sha1/actual_md5), so later searches reflect the upload.
type storingFake struct {
	mu    sync.Mutex
	items []realItem
	puts  int
}

func (f *storingFake) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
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
			q := string(body)
			probe := &realFake{}
			f.mu.Lock()
			var matched []realItem
			for _, it := range f.items {
				if probe.match(q, it) {
					matched = append(matched, it)
				}
			}
			f.mu.Unlock()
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
			// URL: /artifactory/<repo>/<path>/<name>[;matrix...]
			p := r.URL.Path
			i := strings.Index(p, "/vrtest/")
			if i < 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rel := p[i+len("/vrtest/"):]
			if j := strings.Index(rel, ";"); j >= 0 {
				rel = rel[:j]
			}
			dir, name := filepath.Split(rel)
			dir = strings.TrimSuffix(dir, "/")
			s256 := sha256.Sum256(body)
			s1 := sha1.Sum(body)
			sm := md5.Sum(body)
			f.mu.Lock()
			f.puts++
			f.items = append(f.items, realItem{
				Repo: "vrtest", Path: dir, Name: name, Type: "file",
				Created: "2026-01-01T00:00:00.000Z", Modified: "2026-01-01T00:00:00.000Z",
				Size:       int64(len(body)),
				ActualSHA1: hex.EncodeToString(s1[:]),
				ActualMD5:  hex.EncodeToString(sm[:]),
				ActualSHA:  hex.EncodeToString(s256[:]),
			})
			// The folder entry for the parent dir, as AQL returns.
			f.items = append(f.items, realItem{
				Repo: "vrtest", Path: filepath.Dir(dir), Name: filepath.Base(dir), Type: "folder",
				Created: "2026-01-01T00:00:00.000Z", Modified: "2026-01-01T00:00:00.000Z",
			})
			sort.Slice(f.items, func(a, b int) bool {
				if f.items[a].Path != f.items[b].Path {
					return f.items[a].Path < f.items[b].Path
				}
				return f.items[a].Name < f.items[b].Name
			})
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"status":"created"}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errors":[{"status":404,"message":"not implemented in fake"}]}`)
		}
	})
	return mux
}

func runRealTaskScenario(t *testing.T, bin string, dropSidecar bool) {
	t.Helper()
	fake := &storingFake{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	home := t.TempDir()
	cfg := exec.Command(bin, "rt", "config",
		"--url="+srv.URL+"/artifactory/",
		"--user=probe", "--password=probe", "--interactive=false")
	cfg.Env = append(os.Environ(), "JFROG_CLI_HOME_DIR="+home, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
	if out, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("rt config against fake: %v\n%s", err, out)
	}

	root := t.TempDir()
	buildLayerTree(t, root)
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatalf("seal: %v", err)
	}
	if dropSidecar {
		// Legacy layer: sealed before comparison values existed —
		// the task's precheck must backfill them (decision §3b).
		seals.DropLayerChecks(testLayerRel)
		if doc, _ := seals.LayerChecks(testLayerRel); doc != nil {
			t.Fatal("precondition: sidecar should be gone")
		}
	}
	cli := &Client{Path: bin, HomeDir: home}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), cli, seals, st, "vrtest", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.UploadBackoff = time.Millisecond
	if chk := mgr.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("real CLI self-check not available: %+v", chk)
	}
	task, _, err := startLayer(t, mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(240 * time.Second)
	var done *Task
	for time.Now().Before(deadline) {
		got, ok := mgr.Get(task.ID)
		if ok && terminal(got.State) {
			done = got
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if done == nil {
		t.Fatal("task did not reach a terminal state in 240s")
	}
	if done.State != StateDone {
		t.Fatalf("task state = %q (%s), want done; folders: %+v", done.State, done.Message, done.Folders)
	}
	for _, fr := range done.Folders {
		if fr.Outcome != OutcomeUploaded {
			t.Fatalf("folder %s outcome = %q (%s), want uploaded", fr.Name, fr.Outcome, fr.Message)
		}
		if fr.CheckedAt.IsZero() {
			t.Fatalf("folder %s has no verification time — the post-upload snapshot check did not run", fr.Name)
		}
	}
	fake.mu.Lock()
	puts := fake.puts
	fake.mu.Unlock()
	if puts != folderFileCount {
		t.Fatalf("PUTs = %d, want %d (every manifest file exactly once)", puts, folderFileCount)
	}
	// A second task against the now-populated remote must take
	// the zero-transfer path: everything already consistent.
	task2, _, err := startLayer(t, mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(240 * time.Second)
	var done2 *Task
	for time.Now().Before(deadline) {
		got, ok := mgr.Get(task2.ID)
		if ok && terminal(got.State) {
			done2 = got
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if done2 == nil || done2.State != StateDone {
		t.Fatalf("second task = %+v, want done via zero-transfer", done2)
	}
	fake.mu.Lock()
	puts = fake.puts
	fake.mu.Unlock()
	if puts != folderFileCount {
		t.Fatalf("PUTs after the second task = %d, want still %d (zero-transfer)", puts, folderFileCount)
	}
}

func TestRealCLIFullTaskUploadVerifies(t *testing.T) {
	bin := os.Getenv("VR_REAL_JFROG")
	if bin == "" {
		t.Skip("VR_REAL_JFROG not set — real-binary full-task verification skipped (see file header)")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Run("sealed with sidecar", func(t *testing.T) { runRealTaskScenario(t, bin, false) })
	t.Run("legacy layer backfill", func(t *testing.T) { runRealTaskScenario(t, bin, true) })
}
