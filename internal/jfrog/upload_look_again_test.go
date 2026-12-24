package jfrog

// Review of PR 54: what may happen while files wait for a connection.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// everyFileAlone gives every file its own CLI call and every transfer
// its own look at the remote.
func everyFileAlone(t *testing.T) {
	size, age := bigFile, lookMaxAge
	bigFile, lookMaxAge = 1, 0
	t.Cleanup(func() { bigFile, lookMaxAge = size, age })
}

// Somebody puts a different file under a name whose upload still waits
// for a connection: it must stay, and the folder must say so.
func TestForeignFileWhileWaitingIsKept(t *testing.T) {
	for _, c := range []struct{ name, second string }{
		{"spec", "second.bin"},
		{"one by one", "second (1).bin"},
		{"http", "second.bin"},
	} {
		t.Run(c.name, func(t *testing.T) {
			everyFileAlone(t)
			starts := filepath.Join(t.TempDir(), "starts")
			t.Setenv("JFROG_STUB_UPLOAD_START_FILE", starts)
			fx := parallelFixture(t, map[string]string{
				"V1A/first.bin": strings.Repeat("a", 90), "V1A/" + c.second: strings.Repeat("b", 50),
				"V1B/first.bin": strings.Repeat("c", 90), "V1B/z.bin": strings.Repeat("d", 60),
			}, ParallelAuto)
			t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1500")
			fx.mgr.Connections = 2
			stubSeed(t, fx.stateEnv, map[string]string{})

			var mu sync.Mutex
			var puts []string
			if c.name == "http" {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Checksum-Deploy") == "true" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					mu.Lock()
					puts = append(puts, r.URL.Path)
					mu.Unlock()
					_, _ = io.Copy(io.Discard, r.Body)
					time.Sleep(1500 * time.Millisecond)
					w.WriteHeader(http.StatusCreated)
				}))
				defer srv.Close()
				fx.mgr.HTTP = b10Uploader(t, srv.URL+"/artifactory/")
			}
			started := func() int {
				if fx.mgr.HTTP == nil {
					return stubUploadStarts(t, starts)
				}
				mu.Lock()
				defer mu.Unlock()
				return len(puts)
			}
			task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; started() < 2; i++ {
				if tk, ok := fx.mgr.Get(task.ID); ok && terminal(tk.State) {
					t.Fatalf("the task ended before two files started: %s %+v", tk.State, tk.Folders)
				}
				if i > 3000 {
					t.Fatal("the first two files never started")
				}
				time.Sleep(10 * time.Millisecond)
			}
			foreign, _ := json.Marshal(strings.Repeat("d", 64))
			files := stubFilesRaw(t, fx.stateEnv)
			files["vr-test-repo/V1A/"+c.second] = foreign
			stubWriteFilesRaw(t, fx.stateEnv, files)

			done := waitTaskTerminal(t, fx.mgr, task.ID)
			fr := folderResult(t, done, "V1A")
			if fr.Outcome != OutcomeBlocked || !strings.Contains(fr.Message, "已拒绝覆盖：V1A/"+c.second) {
				t.Errorf("V1A: %s (%s), want it blocked", fr.Outcome, fr.Message)
			}
			if got := string(stubFilesRaw(t, fx.stateEnv)["vr-test-repo/V1A/"+c.second]); got != string(foreign) {
				t.Errorf("somebody else's file was overwritten: %s", got)
			}
			for _, p := range puts {
				if strings.HasSuffix(p, "V1A/"+c.second) {
					t.Errorf("sent %s", p)
				}
			}
		})
	}
}

// The same file placed there meanwhile is not sent again.
func TestSameFileWhileWaitingIsSkipped(t *testing.T) {
	everyFileAlone(t)
	starts := filepath.Join(t.TempDir(), "starts")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", starts)
	fx := parallelFixture(t, map[string]string{
		"V1A/first.bin": strings.Repeat("a", 90), "V1A/second.bin": strings.Repeat("b", 50),
		"V1B/first.bin": strings.Repeat("c", 90), "V1B/z.bin": strings.Repeat("d", 60),
	}, ParallelAuto)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "1500")
	fx.mgr.Connections = 2
	stubSeed(t, fx.stateEnv, map[string]string{})
	task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; stubUploadStarts(t, starts) < 2; i++ {
		if i > 1000 {
			t.Fatal("the first two files never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	files := stubFilesRaw(t, fx.stateEnv)
	files["vr-test-repo/V1A/second.bin"], _ = json.Marshal(fx.metaOf(t, "V1A/second.bin"))
	stubWriteFilesRaw(t, fx.stateEnv, files)
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	fr := folderResult(t, done, "V1A")
	if fr.Uploaded != 1 || fr.Skipped != 1 || done.DoneBytes != done.TotalBytes || stubUploads(t, fx.stateEnv) != 3 {
		t.Errorf("uploaded %d, skipped %d, %d of %d bytes, %d uploads", fr.Uploaded, fr.Skipped, done.DoneBytes, done.TotalBytes, stubUploads(t, fx.stateEnv))
	}
}

// Three versions hold the same file: it travels once, and the other two
// count as checksum deploys.
func TestSameContentTravelsOnce(t *testing.T) {
	everyFileAlone(t)
	same := strings.Repeat("s", 20<<10)
	fx := parallelFixture(t, map[string]string{"V1A/a.bin": same, "V1B/b.bin": same, "V1C/c.bin": same}, ParallelAuto)
	task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	if s := done.Speed; s == nil || s.Files != 1 || s.HitFiles != 2 {
		t.Errorf("speed %+v, want one file sent and two by checksum", s)
	}
	for _, a := range done.Files {
		for _, b := range done.Files {
			if !a.ChecksumHit && b.ChecksumHit && b.StartedAt.Before(a.FinishedAt) {
				t.Errorf("%s started before %s had arrived", b.Rel, a.Rel)
			}
		}
	}
}

// A CLI retry of a file sent on its own is counted, too.
func TestRetryOfSingleFileIsCounted(t *testing.T) {
	t.Setenv("JFROG_STUB_RETRY_WARN", "app (1).zip")
	fx := parallelFixture(t, map[string]string{"V1A/app (1).zip": "a", "V1B/b.bin": "b"}, ParallelAuto)
	task, _, err := startLayer(t, fx.mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range waitTask(t, fx.mgr, task.ID, StateDone).Files {
		if want := strings.Contains(f.Rel, "(1)"); want != (f.Retries == 1 && f.Attempts == 2 && f.RetryCause != "") {
			t.Errorf("%s: %d retries, %d attempts, cause %q", f.Rel, f.Retries, f.Attempts, f.RetryCause)
		}
	}
}

func TestJudgeSpeedSharedNetwork(t *testing.T) {
	for _, c := range []struct {
		d    SpeedDiag
		want string
	}{
		// The whole network, 4 MB/s, shared by four files.
		{SpeedDiag{UploadMBps: 4, ConnMBps: 1, SingleMBps: 4, QuadMBps: 4, DiskMBps: 300}, DiagNetworkLimit},
		// The only big file was sent twice.
		{SpeedDiag{UploadMBps: 0.5, Retried: true, SingleMBps: 1, QuadMBps: 4, DiskMBps: 300}, DiagRetried},
		{SpeedDiag{UploadMBps: 1, ConnMBps: 0.4, SingleMBps: 4, QuadMBps: 4, DiskMBps: 300}, DiagProgram},
	} {
		if judgeSpeed(&c.d); c.d.Verdict != c.want {
			t.Errorf("%s, want %s: %s", c.d.Verdict, c.want, c.d.Conclusion)
		}
	}
	cut := FileEntry{Rel: "V/a", Sub: "V", Size: 250 * mib, State: FileUploaded, DurationMS: 1, Retries: 1}
	ok := FileEntry{Rel: "V/b", Sub: "V", Size: 80 * mib, State: FileUploaded, DurationMS: 1}
	f, _, _ := diagnosisTarget(&Task{Files: []FileEntry{cut, ok}, Folders: []FolderResult{{Name: "V"}}})
	if f.Rel != "V/b" {
		t.Errorf("diagnosis took %s, whose time includes a lost attempt", f.Rel)
	}
}

// A fifth folder with the biggest file waiting comes before the second
// files of the folders already in.
func TestConnPoolAdmitsBiggestFirst(t *testing.T) {
	p := newConnPool(1)
	a := p.admit(24)
	_, free := a.acquire(connCall{size: 24})
	order := make(chan string, 2)
	go func() {
		_, done := a.acquire(connCall{size: 9})
		order <- "second file"
		done(true)
	}()
	go func() {
		b := p.admit(24)
		_, done := b.acquire(connCall{size: 24})
		order <- "next folder"
		done(true)
	}()
	for {
		p.mu.Lock()
		ready := len(p.waiting) == 1 && p.admitting == 24
		p.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	free(true)
	if first := <-order; first != "next folder" {
		t.Errorf("%s went first", first)
	}
	<-order
}

// The folder's own files arrive while its remote is read page by page:
// the look is repeated, it does not fail.
func TestLookAgainWhileOwnFilesArrive(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_SEARCH_GROW", "vr-test-repo/V9/aaa.bin")
	seed := map[string]string{}
	for i := range 250 {
		seed[fmt.Sprintf("vr-test-repo/V9/f%04d.bin", i)] = fmt.Sprintf("%064x", i+1)
	}
	stubSeed(t, fx.stateEnv, seed)
	share := newConnPool(1).admit(1)
	send, differ, err := fx.mgr.lookAgain("t", 0, FolderResult{Name: "V9", TargetPrefix: "vr-test-repo/V9/"},
		[]string{"new.bin", "f0001.bin"}, map[string]fileCheck{}, share)
	if err != nil || len(send) != 1 || len(differ) != 1 || len(share.remote) != 251 {
		t.Errorf("send %v, differ %v, %d seen, %v", send, differ, len(share.remote), err)
	}
}
