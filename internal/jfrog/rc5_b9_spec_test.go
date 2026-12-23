package jfrog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
)

// rc5 §16.1 Path A: a folder's missing files go up in ONE
// `rt upload --spec` call; spec-unsafe names fall back to single
// uploads; remote paths map one-to-one to local files.

const b9Layer = "DEMO-演示项目/DEMO-BATCH-009/正式版本"

func b9Files() map[string]string {
	files := map[string]string{
		"V9.0.0A/app.bin":         "demo-app\n",
		"V9.0.0A/report v2.pdf":   "demo-report\n",
		"V9.0.0A/setup (1).exe":   "demo-setup\n",
		"V9.0.0A/lib/core.so":     "demo-core\n",
		"V9.0.0A/说明.txt":          "虚构说明\n",
		"V9.0.0B/only-one.bin":    "demo-single\n",
		"V9.0.0C/c1.bin":          "demo-c1\n",
		"V9.0.0C/c2.bin":          "demo-c2\n",
		"V9.0.0C/c3 copy (2).bin": "demo-c3\n",
	}
	// "a*b.txt" (design §16.1 sample) cannot reach an upload: the
	// store refuses '*' in a path segment before sealing (and Windows
	// file names cannot hold it). The spec gate is still asserted on
	// it in TestRC5B9ValidateUploadSpec.
	return files
}

func b9Fixture(t *testing.T, files map[string]string) *fixture {
	t.Helper()
	stateFile := stubEnv(t)
	root := t.TempDir()
	layerAbs := filepath.Join(root, filepath.FromSlash(b9Layer))
	for rel, content := range files {
		p := filepath.Join(layerAbs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := seals.SealLayer(b9Layer, "tester"); err != nil {
		t.Fatalf("seal: %v", err)
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), cli, seals, st, "vr-test-repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.UploadBackoff = time.Millisecond
	if chk := mgr.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("stub self-check not available: %+v", chk)
	}
	return &fixture{mgr: mgr, seals: seals, root: root, layerAbs: layerAbs, stateEnv: stateFile}
}

type b9SpecCall struct {
	argv  string
	files []string
}

func b9SpecLog(t *testing.T, p string) []b9SpecCall {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var calls []b9SpecCall
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "argv: "):
			calls = append(calls, b9SpecCall{argv: strings.TrimPrefix(line, "argv: ")})
		case strings.HasPrefix(line, "file: ") && len(calls) > 0:
			calls[len(calls)-1].files = append(calls[len(calls)-1].files, strings.TrimPrefix(line, "file: "))
		}
	}
	return calls
}

func b9Run(t *testing.T, fx *fixture, want ...string) *Task {
	t.Helper()
	task, _, err := startLayer(t, fx.mgr, "tester", "192.0.2.10", b9Layer, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return waitTask(t, fx.mgr, task.ID, want...)
}

func TestRC5B9SpecUploadOneCallPerFolder(t *testing.T) {
	specLog := filepath.Join(t.TempDir(), "spec.log")
	t.Setenv("JFROG_STUB_SPEC_LOG", specLog)
	files := b9Files()
	fx := b9Fixture(t, files)
	fx.mgr.ParallelFolders = ParallelOff // side by side: TestAuditParallelFolders
	task := b9Run(t, fx, StateDone)

	calls := b9SpecLog(t, specLog)
	// A has 4 safe files (batch), C has 2 safe files (batch), B has
	// one file (single upload, no spec).
	if len(calls) != 2 {
		t.Fatalf("want one spec call per multi-file folder (2), got %d: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if !strings.Contains(c.argv, "--threads=4") || !strings.Contains(c.argv, "--retries=3") {
			t.Fatalf("spec call must carry --threads=4 --retries=3: %q", c.argv)
		}
		for _, f := range c.files {
			if strings.ContainsAny(f, "*?()[]{}") {
				t.Fatalf("spec-unsafe name went into the spec: %q", f)
			}
		}
	}

	// Every local file lands at exactly its own remote path.
	remote := stubLoad(t, fx.stateEnv)
	for rel := range files {
		folder, inner, _ := strings.Cut(rel, "/")
		fr := folderResult(t, task, folder)
		if _, ok := remote[fr.TargetPrefix+inner]; !ok {
			t.Fatalf("remote path for %s missing; remote=%v", rel, remote)
		}
	}
	if len(remote) != len(files) {
		t.Fatalf("remote holds %d files, local %d: %v", len(remote), len(files), remote)
	}
	for _, fr := range task.Folders {
		if fr.Outcome != OutcomeUploaded {
			t.Fatalf("folder %s outcome %s (%s)", fr.Name, fr.Outcome, fr.Message)
		}
	}
	for _, f := range task.Files {
		if f.State != FileUploaded {
			t.Fatalf("file %s state %s", f.Rel, f.State)
		}
	}
}

func TestRC5B9SpecEntryFailureFallsBackToSingle(t *testing.T) {
	specLog := filepath.Join(t.TempDir(), "spec.log")
	t.Setenv("JFROG_STUB_SPEC_LOG", specLog)
	t.Setenv("JFROG_STUB_SPEC_FAIL", "c2.bin")
	fx := b9Fixture(t, map[string]string{"V9.0.0C/c1.bin": "1\n", "V9.0.0C/c2.bin": "2\n", "V9.0.0C/c3.bin": "3\n"})
	task := b9Run(t, fx, StateDone)
	if fr := folderResult(t, task, "V9.0.0C"); fr.Outcome != OutcomeUploaded || fr.Uploaded != 3 {
		t.Fatalf("folder must end uploaded with 3 files: %+v", fr)
	}
	if calls := b9SpecLog(t, specLog); len(calls) != 1 {
		t.Fatalf("want exactly one spec call, got %+v", calls)
	}
	if n := stubUploads(t, fx.stateEnv); n != 3 {
		t.Fatalf("want 2 batch + 1 single upload = 3, got %d", n)
	}
}

func TestRC5B9SpecForeignContentBlocks(t *testing.T) {
	t.Setenv("JFROG_STUB_SPEC_CLOBBER", "c2.bin")
	fx := b9Fixture(t, map[string]string{"V9.0.0C/c1.bin": "1\n", "V9.0.0C/c2.bin": "2\n"})
	task := b9Run(t, fx, StatePartial, StateFailed, StateDone)
	fr := folderResult(t, task, "V9.0.0C")
	if fr.Outcome != OutcomeBlocked || !strings.Contains(fr.Message, "拒绝覆盖") {
		t.Fatalf("a same-named foreign file must block, never be overwritten: %+v", fr)
	}
}

func TestRC5B9SpecStopKillsBatch(t *testing.T) {
	startFile := filepath.Join(t.TempDir(), "starts.txt")
	t.Setenv("JFROG_STUB_UPLOAD_START_FILE", startFile)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "20000")
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_ONLY", "c2.bin")
	fx := b9Fixture(t, map[string]string{"V9.0.0C/c1.bin": "1\n", "V9.0.0C/c2.bin": "2\n"})
	task, _, err := startLayer(t, fx.mgr, "tester", "192.0.2.10", b9Layer, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for stubUploadStarts(t, startFile) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("batch upload never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t0 := time.Now()
	if err := fx.mgr.StopTask(task.ID, stopInitiator); err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateStopped)
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("stop took %v, want <= 5s", d)
	}
	// c1 landed before the stop and is booked; c2 was cut off and
	// left nothing on the remote.
	if n := stubUploads(t, fx.stateEnv); n != 1 {
		t.Fatalf("want exactly c1 on the remote, got %d uploads", n)
	}
	fr := folderResult(t, done, "V9.0.0C")
	if fr.Outcome != OutcomeStopped || fr.Uploaded != 1 {
		t.Fatalf("folder must read 已停止（可续传） with 1 uploaded: %+v", fr)
	}
}

func TestRC5B9ValidateUploadSpec(t *testing.T) {
	good := `{"files":[{"pattern":"/data/V1/a.bin","target":"repo/V1/a.bin","flat":"true"}]}`
	if err := ValidateUploadSpec([]byte(good)); err != nil {
		t.Fatalf("good spec refused: %v", err)
	}
	bad := map[string]string{
		"regexp":       `{"files":[{"pattern":"/d/a","target":"r/a","flat":"true","regexp":"true"}]}`,
		"flat false":   `{"files":[{"pattern":"/d/a","target":"r/a","flat":"false"}]}`,
		"no flat":      `{"files":[{"pattern":"/d/a","target":"r/a"}]}`,
		"wildcard":     `{"files":[{"pattern":"/d/*","target":"r/a","flat":"true"}]}`,
		"placeholder":  `{"files":[{"pattern":"/d/(a)","target":"r/{1}","flat":"true"}]}`,
		"dir target":   `{"files":[{"pattern":"/d/a","target":"r/","flat":"true"}]}`,
		"extra top":    `{"files":[{"pattern":"/d/a","target":"r/a","flat":"true"}],"syncDeletes":"r/"}`,
		"empty":        `{"files":[]}`,
		"not json":     `files`,
		"explode":      `{"files":[{"pattern":"/d/a","target":"r/a","flat":"true","explode":"true"}]}`,
		"non-string":   `{"files":[{"pattern":"/d/a","target":"r/a","flat":true}]}`,
		"recursive":    `{"files":[{"pattern":"/d/a","target":"r/a","flat":"true","recursive":"true"}]}`,
		"missing pttn": `{"files":[{"target":"r/a","flat":"true","x":"y"}]}`,
	}
	for name, spec := range bad {
		if err := ValidateUploadSpec([]byte(spec)); err == nil {
			t.Errorf("%s: spec accepted, want refusal", name)
		}
	}
	for _, p := range []string{"/d/setup (1).exe", "/d/a*b.txt", "/d/x?.bin", "r/[a].bin", "r/{1}.bin"} {
		if SpecSafePath(p) {
			t.Errorf("%q must fall back to a single upload", p)
		}
	}
	if !SpecSafePath("/d/report v2.pdf") {
		t.Errorf("a space is spec-safe")
	}
	if err := validateSpecUploadArgs([]string{"rt", "upload", "--spec=/x.json", "--threads=4", "--retries=3"}); err != nil {
		t.Fatalf("good argv refused: %v", err)
	}
	for _, argv := range [][]string{
		{"rt", "upload", "--spec=/x.json", "--regexp=true"},
		{"rt", "upload", "--spec=/x.json", "--sync-deletes=repo/"},
		{"rt", "upload", "--spec=/x.json", "src", "repo/x"},
		{"rt", "upload", "--threads=4"},
		{"rt", "upload", "--spec=/x.json", "--dry-run"},
	} {
		if err := validateSpecUploadArgs(argv); err == nil {
			t.Errorf("argv %v accepted, want refusal", argv)
		}
	}
}
