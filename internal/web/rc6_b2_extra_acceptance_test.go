package web

// rc6 batch 2 extra acceptance (Atlas, 2026-12-13, after PR #32
// merged): the two cases the first acceptance round only
// simulated —
//   1. a REAL process kill in the middle of the cleanup reseal,
//      then a restart on the same data dir, proving startup
//      recovery finishes the journal (this file, runs everywhere;
//      on Windows it is a TerminateProcess kill of a real child
//      process serving real HTTP);
//   2. a version file held open without delete sharing on Windows
//      so the move into trash fails, proving the version stays
//      complete in place (rc6_b2_extra_windows_test.go).
//
// Case 1's reseal window is made wide and observable without any
// test hook in production code: the surviving version holds
// thousands of small files, so the reseal's collect/open/identify
// passes take seconds, and the parent polls the persisted layer
// record until it reads state="sealing" with the old folder already
// in the trash and the cleanup journal still on disk — that is
// provably mid-reseal — then kills the child.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/seal"
)

const (
	b2xLayer = "DEMO-PROJ/DEMO-B62/功能版本"
	b2xOld   = "DEMO-G-APP_V01.1Y_B62.03"
	b2xCur   = "DEMO-G-APP_V01.1Y_B62.04"
	// b2xCurFiles widens the reseal window (see file comment).
	b2xCurFiles = 8000
)

// TestRC6B2ExtraHelperProcess is the child-process entry point. It
// only runs when re-executed by TestRC6B2ExtraKillDuringReseal with
// VR_B2X_HELPER set; in a normal suite run it skips.
//
// seed:  build the server, create the operator account, seal the
//
//	layer, then serve.
//
// serve: build the server on the same config (startup recovery runs
//
//	inside New), then serve.
//
// Both write the ready file once the listener is bound, then block
// until killed.
func TestRC6B2ExtraHelperProcess(t *testing.T) {
	mode := os.Getenv("VR_B2X_HELPER")
	if mode == "" {
		t.Skip("helper-process entry point; driven by TestRC6B2ExtraKillDuringReseal")
	}
	cfg, err := config.Load(os.Getenv("VR_B2X_CONFIG"), true)
	if err != nil {
		t.Fatalf("helper config: %v", err)
	}
	srv, err := New(cfg, "test-b2x-helper")
	if err != nil {
		t.Fatalf("helper New (startup recovery): %v", err)
	}
	if mode == "seed" {
		if err := srv.Users().Add(m2User, m2Pass, cfg.Login.PasswordMinLength); err != nil {
			t.Fatalf("helper useradd: %v", err)
		}
		// Loopback cannot be bound to an account (§13.2), so the
		// operator is a §13.8 transition account (the supported
		// migrated-account state that may log in without an IP
		// list) and the child serves on 127.0.0.1. The store
		// re-reads users.json when it changes on disk.
		usersPath := filepath.Join(cfg.Storage.DataDir, "users.json")
		raw, err := os.ReadFile(usersPath)
		if err != nil {
			t.Fatalf("helper read users.json: %v", err)
		}
		var uf struct {
			Version int              `json:"version,omitempty"`
			Users   []map[string]any `json:"users"`
		}
		if err := json.Unmarshal(raw, &uf); err != nil || len(uf.Users) != 1 {
			t.Fatalf("helper parse users.json: %v (%d users)", err, len(uf.Users))
		}
		uf.Users[0]["transition"] = true
		raw, err = json.Marshal(uf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(usersPath, raw, 0o600); err != nil {
			t.Fatalf("helper write users.json: %v", err)
		}
		if _, _, err := srv.Seals().SealLayer(b2xLayer, m2User); err != nil {
			t.Fatalf("helper initial seal: %v", err)
		}
	}
	if _, _, err := srv.StartBound(); err != nil {
		t.Fatalf("helper listen: %v", err)
	}
	if err := os.WriteFile(os.Getenv("VR_B2X_READY"), []byte(mode), 0o644); err != nil {
		t.Fatalf("helper ready file: %v", err)
	}
	select {} // serve until the parent kills this process
}

type b2xChild struct {
	cmd     *exec.Cmd
	logPath string
	exited  chan error
}

func b2xStartChild(t *testing.T, mode, cfgPath, readyPath, logPath string) *b2xChild {
	t.Helper()
	_ = os.Remove(readyPath)
	cmd := exec.Command(os.Args[0],
		"-test.run", "^TestRC6B2ExtraHelperProcess$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(),
		"VR_B2X_HELPER="+mode,
		"VR_B2X_CONFIG="+cfgPath,
		"VR_B2X_READY="+readyPath,
	)
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper (%s): %v", mode, err)
	}
	child := &b2xChild{cmd: cmd, logPath: logPath}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = logFile.Close()
	})
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	child.exited = exited
	deadline := time.Now().Add(180 * time.Second)
	for {
		select {
		case err := <-exited:
			raw, _ := os.ReadFile(logPath)
			t.Fatalf("helper %s exited before ready (%v); log:\n%s", mode, err, raw)
		default:
		}
		if _, err := os.Stat(readyPath); err == nil {
			t.Logf("helper %s ready: pid=%d", mode, cmd.Process.Pid)
			return child
		}
		if time.Now().After(deadline) {
			raw, _ := os.ReadFile(logPath)
			t.Fatalf("helper %s never became ready; log:\n%s", mode, raw)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// b2xRecord reads the persisted layer record straight from disk
// (data/seals/*.json), the same bytes a restart would reconcile.
func b2xRecord(t *testing.T, dataDir string) *seal.LayerRecord {
	t.Helper()
	recs, err := filepath.Glob(filepath.Join(dataDir, "seals", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range recs {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rec seal.LayerRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Format == 2 && rec.Rel == b2xLayer {
			return &rec
		}
	}
	return nil
}

func b2xDigest(rec *seal.LayerRecord, name string) string {
	if rec == nil {
		return ""
	}
	for _, f := range rec.Folders {
		if f.Name == name {
			return f.Digest
		}
	}
	return ""
}

func b2xJournals(dataDir string) []string {
	js, _ := filepath.Glob(filepath.Join(dataDir, "feature-cleanup", "*.json"))
	return js
}

func b2xLogin(t *testing.T, base string) (*http.Client, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}
	form := url.Values{"username": {m2User}, "password": {m2Pass}, "next": {"/browse/"}}
	req, err := http.NewRequest(http.MethodPost, base+"/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", base)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d %s", resp.StatusCode, body)
	}
	m := csrfRe.FindStringSubmatch(string(body))
	if m == nil {
		// The login redirect lands on /browse/; if the body is not
		// the browse page, fetch it explicitly.
		resp2, err := client.Get(base + "/browse/")
		if err != nil {
			t.Fatal(err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		m = csrfRe.FindStringSubmatch(string(body2))
		if m == nil {
			t.Fatalf("no CSRF token after login (status %d)", resp2.StatusCode)
		}
	}
	return client, m[1]
}

func b2xPost(t *testing.T, client *http.Client, base, path, csrf, payload string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader([]byte(payload)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", base)
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// TestRC6B2ExtraKillDuringReseal: sealed 功能版本 layer, cleanup of
// the old folder over real HTTP, child process killed (Process.Kill
// — TerminateProcess on Windows, SIGKILL elsewhere) while the
// persisted record reads "sealing", the old folder is already in
// the trash and the journal is still present. A fresh process on
// the same data dir must finish the recovery: layer sealed, guard
// cleared, surviving digest unchanged, old folder in the trash,
// journal gone, recovery audited.
func TestRC6B2ExtraKillDuringReseal(t *testing.T) {
	if os.Getenv("VR_B2X_HELPER") != "" {
		t.Skip("parent test; not run inside the helper")
	}
	root := t.TempDir()
	dataDir := t.TempDir()
	workDir := t.TempDir()

	oldAbs := filepath.Join(root, filepath.FromSlash(b2xLayer+"/"+b2xOld))
	curAbs := filepath.Join(root, filepath.FromSlash(b2xLayer+"/"+b2xCur))
	if err := os.MkdirAll(oldAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldAbs, "a.txt"), []byte("old-build"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The surviving version: many small files so the reseal takes
	// seconds (collect + open/identify + recheck per file).
	payload := bytes.Repeat([]byte("cur-build-"), 100)
	for i := 0; i < b2xCurFiles; i++ {
		dir := filepath.Join(curAbs, fmt.Sprintf("d%02d", i%40))
		if i < 40 {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		name := filepath.Join(dir, fmt.Sprintf("f%05d.bin", i))
		if err := os.WriteFile(name, payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)

	cfgPath := filepath.Join(workDir, "version-relay.yaml")
	cfgYAML := fmt.Sprintf("server:\n  listen: \"127.0.0.1:%d\"\nstorage:\n  root: %q\n  data_dir: %q\ndownload:\n  max_streams: 2\nupload:\n  chunk_size_mb: 1\n",
		port, root, dataDir)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(workDir, "ready")

	child := b2xStartChild(t, "seed", cfgPath, readyPath, filepath.Join(workDir, "child1.log"))
	before := b2xRecord(t, dataDir)
	if before == nil || before.State != seal.StateSealed {
		t.Fatalf("initial layer record = %+v, want sealed", before)
	}
	curDigestBefore := b2xDigest(before, b2xCur)
	if curDigestBefore == "" {
		t.Fatalf("surviving folder %s missing from initial seal record", b2xCur)
	}
	t.Logf("initial seal: state=%s cur digest=%s files=%d", before.State, curDigestBefore, before.FileCount)

	client, csrf := b2xLogin(t, base)
	code, body := b2xPost(t, client, base, "/api/feature-cleanup", csrf,
		`{"layer":"`+b2xLayer+`","folders":["`+b2xOld+`"],"reason":"已被新功能版替代","confirm":"`+b2xOld+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("cleanup start = %d %s, want 202", code, body)
	}
	t.Logf("cleanup accepted: %s", body)

	// Poll the persisted state until the kill point is provably
	// mid-reseal: old folder gone from the layer (already moved),
	// journal still present, record state "sealing".
	killDeadline := time.Now().Add(120 * time.Second)
	var atKill *seal.LayerRecord
	for {
		_, oldErr := os.Stat(oldAbs)
		rec := b2xRecord(t, dataDir)
		if os.IsNotExist(oldErr) && rec != nil && rec.State == seal.StateSealing && len(b2xJournals(dataDir)) == 1 {
			atKill = rec
			break
		}
		if time.Now().After(killDeadline) {
			raw, _ := os.ReadFile(child.logPath)
			t.Fatalf("never reached mid-reseal kill point (record=%+v journals=%v); child log:\n%s",
				rec, b2xJournals(dataDir), raw)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Logf("kill point: record state=%s guard=%v old-in-layer=false journals=%v pid=%d",
		atKill.State, atKill.Guard != nil, b2xJournals(dataDir), child.cmd.Process.Pid)

	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	waitErr := <-child.exited
	t.Logf("child killed: wait err = %v", waitErr)
	if waitErr == nil {
		t.Fatal("child exited cleanly; the kill did not land")
	}

	// The wreckage the restart must reconcile.
	wreck := b2xRecord(t, dataDir)
	if wreck == nil || wreck.State != seal.StateSealing {
		t.Fatalf("record after kill = %+v, want state sealing (kill landed mid-reseal)", wreck)
	}
	if len(b2xJournals(dataDir)) != 1 {
		t.Fatalf("journals after kill = %v, want exactly 1 left for recovery", b2xJournals(dataDir))
	}
	if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
		t.Fatal("old folder back in layer after kill; move had already happened")
	}
	trashOld := b2xFindInTrash(t, dataDir)
	t.Logf("after kill: state=%s journal=present old folder in trash at %s", wreck.State, trashOld)

	// Restart on the same data dir: New() runs the startup
	// reconciliation + journal recovery before serving.
	child2 := b2xStartChild(t, "serve", cfgPath, readyPath, filepath.Join(workDir, "child2.log"))
	_ = child2

	after := b2xRecord(t, dataDir)
	if after == nil || after.State != seal.StateSealed || after.Guard != nil {
		t.Fatalf("record after restart recovery = %+v, want sealed with no guard", after)
	}
	if got := b2xDigest(after, b2xCur); got != curDigestBefore {
		t.Fatalf("surviving digest changed across kill+recovery: %s -> %s", curDigestBefore, got)
	}
	if got := b2xDigest(after, b2xOld); got != "" {
		t.Fatalf("cleaned folder %s still in seal record with digest %s", b2xOld, got)
	}
	if js := b2xJournals(dataDir); len(js) != 0 {
		t.Fatalf("journal left after recovery: %v", js)
	}
	if _, err := os.Stat(filepath.Join(trashOld, "a.txt")); err != nil {
		t.Fatalf("old folder not intact in trash after recovery: %v", err)
	}
	if _, err := os.Stat(curAbs); err != nil {
		t.Fatalf("surviving folder missing after recovery: %v", err)
	}
	t.Logf("after restart: state=%s guard=nil cur digest unchanged=%s journal=gone", after.State, curDigestBefore)

	// The recovered server answers over HTTP and reports sealed.
	client2, csrf2 := b2xLogin(t, base)
	code, body = b2xPost(t, client2, base, "/api/seal/layer-status", csrf2,
		`{"path":"`+b2xLayer+`"}`)
	if code != http.StatusOK || !strings.Contains(string(body), `"state":"sealed"`) {
		t.Fatalf("layer-status after recovery = %d %s, want 200 sealed", code, body)
	}
	t.Logf("layer-status after recovery: %s", body)

	audit := b2xAuditText(t, dataDir)
	if !strings.Contains(audit, "启动恢复") || !strings.Contains(audit, "已重封") {
		t.Fatalf("audit lacks startup-recovery reseal record:\n%s", audit)
	}
	t.Logf("audit recovery line present (启动恢复/已重封)")
}

// b2xFindInTrash locates the cleaned old folder inside the trash
// area and returns its absolute path.
func b2xFindInTrash(t *testing.T, dataDir string) string {
	t.Helper()
	trashDir := filepath.Join(dataDir, "trash")
	ents, err := os.ReadDir(trashDir)
	if err != nil {
		t.Fatalf("read trash dir: %v", err)
	}
	for _, e := range ents {
		if !isFeatureCleanupSession(e.Name()) {
			continue
		}
		p := filepath.Join(trashDir, e.Name(), filepath.FromSlash(b2xLayer+"/"+b2xOld))
		if _, err := os.Stat(filepath.Join(p, "a.txt")); err == nil {
			return p
		}
	}
	t.Fatalf("old folder not found in any fclean trash session under %s", trashDir)
	return ""
}

func b2xAuditText(t *testing.T, dataDir string) string {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	var b strings.Builder
	for _, p := range logs {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
	}
	return b.String()
}
