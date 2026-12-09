package jfrog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
	"version-relay/internal/seal"
)

// makeLayer writes files under a temp dir and returns it with the
// manifest pairs (sorted by rel) the way a layer manifest lists them.
func makeLayer(t *testing.T, files map[string]string) (string, []hashman.Pair) {
	t.Helper()
	abs := t.TempDir()
	var pairs []hashman.Pair
	for rel, body := range files {
		p := filepath.Join(abs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		pairs = append(pairs, hashman.Pair{Rel: rel, Hash: hex.EncodeToString(sum[:])})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Rel < pairs[j].Rel })
	return abs, pairs
}

// fakeHasher hashes the real file for SHA-256 and derives SHA-1/MD5
// stand-ins from the rel path; calls records the order.
func fakeHasher(calls *[]string) fileHasher {
	return func(path, rel string) (hashcache.Hashes, error) {
		*calls = append(*calls, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			return hashcache.Hashes{}, err
		}
		sum := sha256.Sum256(data)
		return hashcache.Hashes{SHA256: hex.EncodeToString(sum[:]), SHA1: "sha1:" + rel, MD5: "md5:" + rel}, nil
	}
}

type prepEvent struct {
	kind  string
	rel   string
	done  int
	bytes int64
}

// recordingHook captures every hook event in order.
func recordingHook(events *[]prepEvent) prepHook {
	return prepHook{
		OnBegin: func(total int, totalBytes int64) {
			*events = append(*events, prepEvent{kind: "begin", done: total, bytes: totalBytes})
		},
		OnFile: func(rel string) { *events = append(*events, prepEvent{kind: "file", rel: rel}) },
		OnDone: func(done int, bytesDone int64) {
			*events = append(*events, prepEvent{kind: "done", done: done, bytes: bytesDone})
		},
	}
}

// 0.8.6 item 1 (b): a backfill is visible — the total is announced
// first, then every file is named before it is computed and counted
// when done, with monotonic counts and bytes.
func TestComputeChecksReportsProgress(t *testing.T) {
	abs, pairs := makeLayer(t, map[string]string{
		"v1/a.bin": "aaaa",       // 4
		"v1/b.bin": "bbbbbbbb",   // 8
		"v2/c.bin": "cccccccccc", // 10
	})
	var calls []string
	var ev []prepEvent
	out, entries, err := computeChecks(abs, pairs, fakeHasher(&calls), recordingHook(&ev))
	if err != nil {
		t.Fatal(err)
	}
	want := []prepEvent{
		{kind: "begin", done: 3, bytes: 22},
		{kind: "file", rel: "v1/a.bin"}, {kind: "done", done: 1, bytes: 4},
		{kind: "file", rel: "v1/b.bin"}, {kind: "done", done: 2, bytes: 12},
		{kind: "file", rel: "v2/c.bin"}, {kind: "done", done: 3, bytes: 22},
	}
	if !reflect.DeepEqual(ev, want) {
		t.Fatalf("events = %+v\nwant     %+v", ev, want)
	}
	if len(out) != 3 || out["v1/b.bin"] != (fileCheck{SHA1: "sha1:v1/b.bin", MD5: "md5:v1/b.bin", Size: 8}) {
		t.Fatalf("checks = %+v", out)
	}
	if len(entries) != 3 || entries[0].Rel != "v1/a.bin" || entries[2].Size != 10 {
		t.Fatalf("entries = %+v (manifest order expected)", entries)
	}
	// A nil hook is fine (the localChecks wrapper path).
	calls = nil
	if _, _, err := computeChecks(abs, pairs, fakeHasher(&calls), prepHook{}); err != nil || len(calls) != 3 {
		t.Fatalf("nil hook: err=%v calls=%v", err, calls)
	}
}

// A file whose content no longer matches the manifest is a seal
// abnormality: no values for it, and the loop stops there.
func TestComputeChecksDriftIsSealAbnormal(t *testing.T) {
	abs, pairs := makeLayer(t, map[string]string{"v1/a.bin": "aaaa", "v1/b.bin": "bbbb", "v1/c.bin": "cccc"})
	if err := os.WriteFile(filepath.Join(abs, "v1", "b.bin"), []byte("changed!"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls []string
	var ev []prepEvent
	out, _, err := computeChecks(abs, pairs, fakeHasher(&calls), recordingHook(&ev))
	if !errors.Is(err, seal.ErrSealAbnormal) {
		t.Fatalf("err = %v, want a seal-abnormality error", err)
	}
	if out != nil {
		t.Fatalf("no values may be returned on drift: %+v", out)
	}
	if !reflect.DeepEqual(calls, []string{"v1/a.bin", "v1/b.bin"}) {
		t.Fatalf("hashed %v, want to stop at the drifted file", calls)
	}
	for _, e := range ev {
		if e.kind == "done" && e.done > 1 {
			t.Fatalf("progress counted past the drift: %+v", ev)
		}
	}
}

// Abort is polled before every file (stop / shutdown).
func TestComputeChecksAbortBetweenFiles(t *testing.T) {
	abs, pairs := makeLayer(t, map[string]string{"v1/a.bin": "aaaa", "v1/b.bin": "bbbb", "v1/c.bin": "cccc"})
	var calls []string
	n := 0
	hook := prepHook{Abort: func() error {
		n++
		if n > 1 {
			return errPrepStopped
		}
		return nil
	}}
	_, _, err := computeChecks(abs, pairs, fakeHasher(&calls), hook)
	if !errors.Is(err, errPrepStopped) {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(calls, []string{"v1/a.bin"}) {
		t.Fatalf("hashed %v, want only the first file before the abort", calls)
	}
}

func TestMergeHooks(t *testing.T) {
	var order []string
	a := prepHook{
		OnBegin: func(int, int64) { order = append(order, "a.begin") },
		OnDone:  func(int, int64) { order = append(order, "a.done") },
	}
	b := prepHook{
		OnBegin: func(int, int64) { order = append(order, "b.begin") },
		OnFile:  func(string) { order = append(order, "b.file") },
		Abort:   func() error { return errPrepStopped },
	}
	h := mergeHooks(a, b)
	h.begin(1, 1)
	h.file("x")
	h.done(1, 1)
	want := []string{"a.begin", "b.begin", "b.file", "a.done"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if !errors.Is(h.check(), errPrepStopped) {
		t.Fatal("the first Abort error must win")
	}
	if err := (prepHook{}).check(); err != nil {
		t.Fatalf("zero hook aborts: %v", err)
	}
}

// One backfill per layer: the second caller joins, the registry is
// cleaned when the job ends, and its outcome reaches the waiters.
func TestPrepJobRegistryJoinsAndFinishes(t *testing.T) {
	m := &Manager{}
	job, owner := m.acquirePrepJob("p/b/正式版本", 5, false)
	if !owner {
		t.Fatal("first caller must own the job")
	}
	if st := job.snapshot(); !st.Active || !st.Backfill || st.Total != 5 {
		t.Fatalf("initial state = %+v", st)
	}
	again, owner2 := m.acquirePrepJob("p/b/正式版本", 5, true)
	if owner2 || again != job {
		t.Fatal("a second caller must join the running job")
	}
	other, ownerOther := m.acquirePrepJob("p/b/功能版本", 1, false)
	if !ownerOther || other == job {
		t.Fatal("another layer gets its own job")
	}

	done := make(chan error, 1)
	var ticks []PrepState
	go func() {
		done <- m.waitPrepJob(job, func(st PrepState) { ticks = append(ticks, st) }, nil)
	}()
	jobHook(job).begin(5, 50)
	jobHook(job).done(2, 20)
	checks := map[string]fileCheck{"v1/a": {SHA1: "s", MD5: "m", Size: 1}}
	m.finishPrepJob(job, checks, nil)
	if err := <-done; err != nil {
		t.Fatalf("waiter err = %v", err)
	}
	if len(ticks) == 0 {
		t.Fatal("the waiter must see at least the final state")
	}
	last := ticks[len(ticks)-1]
	if last.Active || last.Done != 5 || last.BytesDone != 50 {
		t.Fatalf("final state = %+v, want done=5 bytes=50 inactive", last)
	}
	if job.checks["v1/a"].Size != 1 {
		t.Fatal("waiters must see the values")
	}
	// Finished: the layer can start a new job.
	if _, owner := m.acquirePrepJob("p/b/正式版本", 5, false); !owner {
		t.Fatal("the registry must release the finished job")
	}
}

// A background (plan) failure is kept for the next plan answer; a
// task-owned failure is not (the task itself reports it).
func TestPrepJobFailureKeptOnlyForAsync(t *testing.T) {
	m := &Manager{}
	boom := errors.New("boom")

	async, _ := m.acquirePrepJob("l1", 1, true)
	m.finishPrepJob(async, nil, boom)
	if !errors.Is(m.prepFail["l1"], boom) {
		t.Fatalf("async failure not kept: %v", m.prepFail)
	}

	sync1, _ := m.acquirePrepJob("l2", 1, false)
	m.finishPrepJob(sync1, nil, boom)
	if _, ok := m.prepFail["l2"]; ok {
		t.Fatal("a task-owned failure must not be kept for plan")
	}
}

func TestWaitPrepJobAbort(t *testing.T) {
	prevPoll := prepPollInterval
	prepPollInterval = 5 * time.Millisecond
	defer func() { prepPollInterval = prevPoll }()

	m := &Manager{}
	job, _ := m.acquirePrepJob("l", 1, false)
	err := m.waitPrepJob(job, nil, func() error { return errPrepStopped })
	if !errors.Is(err, errPrepStopped) {
		t.Fatalf("err = %v, want the abort error", err)
	}
	m.finishPrepJob(job, nil, errors.New("late"))
}

// The in-memory fallback matches only the same manifest and size.
func TestRememberedChecks(t *testing.T) {
	m := &Manager{}
	checks := map[string]fileCheck{"v1/a": {Size: 1}, "v1/b": {Size: 2}}
	if m.recalledChecks("l", "h1", 2) != nil {
		t.Fatal("nothing remembered yet")
	}
	m.rememberChecks("l", "h1", checks)
	if got := m.recalledChecks("l", "h1", 2); len(got) != 2 {
		t.Fatalf("recalled = %v", got)
	}
	if m.recalledChecks("l", "h2", 2) != nil {
		t.Fatal("a re-sealed layer (new manifest hash) must not reuse old values")
	}
	if m.recalledChecks("l", "h1", 3) != nil {
		t.Fatal("a different file count must not reuse old values")
	}
	if m.recalledChecks("other", "h1", 2) != nil {
		t.Fatal("values are per layer")
	}
}

func TestPrepNote(t *testing.T) {
	if got := prepNote(PrepState{}); got != "正在准备：首次补算校验值，完成后自动继续预检" {
		t.Errorf("no total: %q", got)
	}
	if got := prepNote(PrepState{Done: 3, Total: 12}); got != "正在准备：首次补算校验值（3/12 个文件），完成后自动继续预检" {
		t.Errorf("with counts: %q", got)
	}
}
