package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/seal"
	"version-relay/internal/upload"
)

// 0.9.3: an API ingest lands under the operation lock and as an
// in-flight commit; a failure half way can be completed again.

func (e *p1aEnv) stage(tok, target string, files map[string]string) (sid string) {
	e.t.Helper()
	var specs []string
	for rel, body := range files {
		specs = append(specs, fmt.Sprintf(`{"rel":%q,"size":%d,"sha256":%q}`, rel, len(body), p1aSHA(body)))
	}
	c := e.v1(http.MethodPost, "/api/v1/ingest", fmt.Sprintf(`{"target_path":%q,"files":[%s]}`, target, strings.Join(specs, ",")), tok)
	if c.Code != http.StatusCreated {
		e.t.Fatalf("ingest = %d: %s", c.Code, c.Body.String())
	}
	sid = p1aDecode(e.t, c).SessionID
	for rel, body := range files {
		if r := e.v1(http.MethodPut, "/api/v1/ingest/"+sid+"/files/"+rel, body, tok); r.Code != http.StatusOK {
			e.t.Fatalf("put = %d: %s", r.Code, r.Body.String())
		}
	}
	return sid
}

func (e *p1aEnv) complete(tok, sid string) *httptest.ResponseRecorder {
	return e.v1(http.MethodPost, "/api/v1/ingest/"+sid+"/complete", "", tok)
}

func (e *p1aEnv) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(rel)))
	if err != nil {
		return "ERR"
	}
	return string(b)
}

func setV1OpWait(t *testing.T, d time.Duration) {
	old := v1OpWait
	v1OpWait = d
	t.Cleanup(func() { v1OpWait = old })
}

func setV1Move(t *testing.T, f func(src, dst string) error) {
	old := v1MoveFn
	v1MoveFn = f
	t.Cleanup(func() { v1MoveFn = old })
}

// A seal that starts while the files of a version are landing covers all
// of them.
func TestV1CommitSealWaitsForWholeVersion(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_C1.01"
	sid := e.stage(tok, target, map[string]string{"a.jar": "A", "b.jar": "B"})
	sealed := make(chan *seal.LayerRecord, 1)
	n := 0
	setV1Move(t, func(src, dst string) error {
		if n++; n == 2 { // one file is in, one is not
			go func() {
				rec, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin")
				if err != nil {
					t.Error(err)
				}
				sealed <- rec
			}()
			for i := 0; i < 200 && e.srv.Seals().LayerStatus(p1aLayer).State != seal.StateSealing; i++ {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
		}
		return upload.MoveFile(src, dst)
	})
	if r := e.complete(tok, sid); r.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", r.Code, r.Body.String())
	}
	if rec := <-sealed; rec == nil || rec.FileCount != 2 {
		t.Fatalf("the seal must cover both files: %+v", rec)
	}
}

func TestV1CommitWaitsForOtherOps(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","seal","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_C2.01"
	sid := e.stage(tok, target, map[string]string{"a.jar": "A"})
	setV1OpWait(t, 50*time.Millisecond)
	release, err := e.srv.ops.BeginOp(p1aLayer, "删除")
	if err != nil {
		t.Fatal(err)
	}
	if r := e.complete(tok, sid); r.Code != http.StatusConflict || p1aDecode(t, r).Code != "layer_busy" {
		t.Fatalf("complete under a running delete = %d: %s", r.Code, r.Body.String())
	}
	if e.read(target+"/a.jar") != "ERR" {
		t.Fatal("nothing may land while another operation runs")
	}
	release()
	if r := e.complete(tok, sid); r.Code != http.StatusOK {
		t.Fatalf("the session must stay usable: %d: %s", r.Code, r.Body.String())
	}
	release, _ = e.srv.ops.BeginOp(target, "恢复")
	body := fmt.Sprintf(`{"path":%q}`, p1aLayer)
	if r := e.v1(http.MethodPost, "/api/v1/seal", body, tok); r.Code != http.StatusConflict || p1aDecode(t, r).Code != "layer_busy" {
		t.Fatalf("seal under a running restore = %d: %s", r.Code, r.Body.String())
	}
	release()
	if r := e.v1(http.MethodPost, "/api/v1/seal", body, tok); r.Code != http.StatusOK {
		t.Fatalf("seal = %d: %s", r.Code, r.Body.String())
	}
}

func TestV1CommitCanBeCompletedAgain(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_C3.01"
	sid := e.stage(tok, target, map[string]string{"a.jar": "AAA", "sub/b.jar": "BB"})
	base := e.srv.space.Used()
	used := func() int64 { return e.srv.space.Used() - base }
	n := 0
	setV1Move(t, func(src, dst string) error {
		if n++; n == 2 {
			return errors.New("disk full at " + dst)
		}
		return upload.MoveFile(src, dst)
	})
	r := e.complete(tok, sid)
	if r.Code != http.StatusInternalServerError || p1aDecode(t, r).Code != "commit_failed" || strings.Contains(r.Body.String(), "disk full") {
		t.Fatalf("complete = %d: %s", r.Code, r.Body.String())
	}
	if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(target))); !os.IsNotExist(err) || used() != 0 {
		t.Fatalf("no half version may stay: %v, usage %d", err, used())
	}
	// What cannot be taken back stays, counts, and is said.
	n = 0
	setV1Move(t, func(src, dst string) error {
		if n++; n > 1 {
			return errors.New("disk full")
		}
		return upload.MoveFile(src, dst)
	})
	if r := e.complete(tok, sid); r.Code != http.StatusInternalServerError || !strings.Contains(r.Body.String(), "不完整") {
		t.Fatalf("complete = %d: %s", r.Code, r.Body.String())
	}
	if e.read(target+"/a.jar") != "AAA" || used() != 3 {
		t.Fatalf("only what landed counts: %d", used())
	}
	setV1Move(t, upload.MoveFile)
	if r := e.complete(tok, sid); r.Code != http.StatusOK {
		t.Fatalf("completing again = %d: %s", r.Code, r.Body.String())
	}
	if e.read(target+"/a.jar") != "AAA" || e.read(target+"/sub/b.jar") != "BB" || used() != 5 {
		t.Fatalf("version incomplete, usage %d", used())
	}
	if r := e.complete(tok, sid); r.Code != http.StatusOK {
		t.Fatalf("a finished session answers 200: %d", r.Code)
	}
}

func TestV1CommitNeverOverwritesOtherContent(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_C4.01"
	sid := e.stage(tok, target, map[string]string{"a.jar": "MINE", "z.jar": "Z"})
	abs := filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(target))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "z.jar"), []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.complete(tok, sid)
	if r.Code != http.StatusConflict || p1aDecode(t, r).Code != "file_conflict" {
		t.Fatalf("complete = %d: %s", r.Code, r.Body.String())
	}
	if e.read(target+"/z.jar") != "X" || e.read(target+"/a.jar") != "ERR" {
		t.Fatal("a conflict must leave the version as it was")
	}
}

// A client that timed out asks again while the first request is at work.
func TestV1CommitTwiceAtOnce(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	sid := e.stage(tok, p1aLayer+"/DEMO-G-APP_V01.1Y_C5.01", map[string]string{"a.jar": "A"})
	second := make(chan int, 1)
	setV1Move(t, func(src, dst string) error {
		go func() { second <- e.complete(tok, sid).Code }()
		time.Sleep(50 * time.Millisecond)
		return upload.MoveFile(src, dst)
	})
	if r := e.complete(tok, sid); r.Code != http.StatusOK {
		t.Fatalf("first = %d: %s", r.Code, r.Body.String())
	}
	if c := <-second; c != http.StatusOK {
		t.Fatalf("second = %d", c)
	}
}

// A browser upload of the same name waits for the ingest, and the other
// way round: neither overwrites the other unseen.
func TestV1CommitHoldsTheVersion(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_C6.01"
	sid := e.stage(tok, target, map[string]string{"a.jar": "MINE"})
	unlock := e.srv.uploads.LockVersion(target) // a browser upload is landing
	code := make(chan int, 1)
	go func() { code <- e.complete(tok, sid).Code }()
	select {
	case c := <-code:
		t.Fatalf("the ingest did not wait: %d", c)
	case <-time.After(100 * time.Millisecond):
	}
	abs := filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(target))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "a.jar"), []byte("THEIRS"), 0o644); err != nil {
		t.Fatal(err)
	}
	unlock()
	if c := <-code; c != http.StatusConflict {
		t.Fatalf("complete = %d", c)
	}
	if got := e.read(target + "/a.jar"); got != "THEIRS" {
		t.Fatalf("a.jar = %q", got)
	}
}

// With data_dir on another volume nothing is copied into the version:
// a stop during the copy leaves no part of a file there.
func TestV1CommitFromAnotherVolume(t *testing.T) {
	e := newP1aEnv(t)
	otherVolumeStaging(t, e.srv)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_C7.01"
	sid := e.stage(tok, target, map[string]string{"a.jar": "AAA", "sub/b.jar": "BB"})
	tmp := e.srv.cfg.Storage.TmpDir
	near := func() (n int) {
		entries, _ := os.ReadDir(tmp)
		for _, d := range entries {
			if strings.HasPrefix(d.Name(), v1NearPrefix) {
				n++
			}
		}
		return n
	}
	n := 0
	setV1Move(t, func(src, dst string) error {
		if n++; n == 1 {
			if !strings.HasPrefix(src, tmp) {
				t.Errorf("landing from %s is not a rename", src)
			}
			if e.read(target+"/a.jar") != "ERR" {
				t.Error("something is in the version before the first landing")
			}
		}
		if n == 2 {
			return errors.New("disk trouble")
		}
		return upload.MoveFile(src, dst)
	})
	if r := e.complete(tok, sid); r.Code != http.StatusInternalServerError {
		t.Fatalf("complete = %d: %s", r.Code, r.Body.String())
	}
	if e.read(target+"/a.jar") != "ERR" || near() != 0 {
		t.Fatalf("a failure must leave nothing: %q, %d folders", e.read(target+"/a.jar"), near())
	}
	if r := e.complete(tok, sid); r.Code != http.StatusOK {
		t.Fatalf("completing again = %d: %s", r.Code, r.Body.String())
	}
	if e.read(target+"/a.jar") != "AAA" || e.read(target+"/sub/b.jar") != "BB" || near() != 0 {
		t.Fatalf("version incomplete, %d folders left", near())
	}
	// What a stop during the copy leaves goes at the next start.
	if err := os.MkdirAll(filepath.Join(tmp, v1NearPrefix+"1", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if e.srv.cleanAPIV1Staging(); near() != 0 {
		t.Fatal("the leftover stays")
	}
}

func otherVolumeStaging(t *testing.T, srv *Server) {
	t.Helper()
	const shm = "/dev/shm"
	if _, err := os.Stat(shm); err != nil || config.SameVolume(shm, srv.cfg.Storage.Root) {
		t.Skip("no second volume here")
	}
	dir, err := os.MkdirTemp(shm, "vr-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	srv.apiV1().stagingRoot = dir
}

// Sessions the version refused for good give way to a new one; sessions
// still at work keep their place.
func TestV1RefusedSessionsGiveWay(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	open := func(v string) int {
		return e.v1(http.MethodPost, "/api/v1/ingest", fmt.Sprintf(`{"target_path":%q,"files":[{"rel":"a.jar","size":1,"sha256":%q}]}`, p1aLayer+"/"+v, p1aSHA("A")), tok).Code
	}
	var sids []string
	for _, v := range []string{"DEMO-G-APP_V01.1Y_D1.01", "DEMO-G-APP_V01.1Y_D2.01"} {
		sid := e.stage(tok, p1aLayer+"/"+v, map[string]string{"a.jar": "MINE"})
		sids = append(sids, sid)
		abs := filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(p1aLayer+"/"+v))
		if err := os.MkdirAll(abs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(abs, "a.jar"), []byte("THEIRS"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if c := open("DEMO-G-APP_V01.1Y_D3.01"); c != http.StatusTooManyRequests {
		t.Fatalf("two sessions at work: %d", c)
	}
	if r := e.complete(tok, sids[0]); r.Code != http.StatusConflict {
		t.Fatalf("complete = %d", r.Code)
	}
	if r := e.complete(tok, sids[0]); r.Code != http.StatusConflict {
		t.Fatalf("a refused session stays until its place is needed: %d", r.Code)
	}
	if c := open("DEMO-G-APP_V01.1Y_D3.01"); c != http.StatusCreated {
		t.Fatalf("the refused session must give way: %d", c)
	}
	if c := open("DEMO-G-APP_V01.1Y_D4.01"); c != http.StatusTooManyRequests {
		t.Fatalf("the limit still holds: %d", c)
	}
	if r := e.complete(tok, sids[0]); r.Code != http.StatusNotFound {
		t.Fatalf("the dropped session: %d", r.Code)
	}
}
