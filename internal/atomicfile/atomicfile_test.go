package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var errTransient = errors.New("simulated sharing violation")

// swapSeams replaces the rename/sleep/transient seams for one test
// and restores them afterwards.
func swapSeams(t *testing.T, rename func(string, string) error) {
	t.Helper()
	oldRename, oldSleep, oldTransient := renameFn, sleepFn, transientFn
	renameFn = rename
	oldSync := syncFn
	syncFn = func(string) error { return nil } // these tests use names without files
	t.Cleanup(func() { syncFn = oldSync })
	sleepFn = func(time.Duration) {}
	transientFn = func(err error) bool { return errors.Is(err, errTransient) }
	t.Cleanup(func() { renameFn, sleepFn, transientFn = oldRename, oldSleep, oldTransient })
}

// TestReplaceRealFile is the plain happy path against the real
// filesystem: temp content lands at the destination.
func TestReplaceRealFile(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "state.json.tmp")
	dst := filepath.Join(dir, "state.json")
	if err := os.WriteFile(tmp, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Replace(tmp, dst); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("dst content = %q, want %q", data, "new")
	}
}

// TestReplaceMissingSource: a non-transient error (source gone) is
// returned, not retried into a different one.
func TestReplaceMissingSource(t *testing.T) {
	dir := t.TempDir()
	err := Replace(filepath.Join(dir, "nope.tmp"), filepath.Join(dir, "dst"))
	if err == nil {
		t.Fatal("expected error for missing source, got nil")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want not-exist", err)
	}
}

// TestReplaceRetriesTransient: two transient failures then success
// must land the rename — this is the AV-scan window the helper
// exists to ride out.
func TestReplaceRetriesTransient(t *testing.T) {
	calls := 0
	swapSeams(t, func(string, string) error {
		calls++
		if calls <= 2 {
			return errTransient
		}
		return nil
	})
	if err := Replace("a.tmp", "a"); err != nil {
		t.Fatalf("Replace after transient failures = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("rename attempts = %d, want 3", calls)
	}
}

// TestReplaceGivesUpAfterSchedule: a lock that never clears must
// surface its error after the bounded schedule, not loop forever.
func TestReplaceGivesUpAfterSchedule(t *testing.T) {
	calls := 0
	swapSeams(t, func(string, string) error {
		calls++
		return errTransient
	})
	if err := Replace("a.tmp", "a"); !errors.Is(err, errTransient) {
		t.Fatalf("Replace = %v, want the transient error surfaced", err)
	}
	if want := 1 + len(retryDelays); calls != want {
		t.Fatalf("rename attempts = %d, want %d (1 + %d retries)", calls, want, len(retryDelays))
	}
}

// TestReplaceDoesNotRetryPermanent: a non-transient failure is a
// single attempt — retrying a real error would only delay it.
func TestReplaceDoesNotRetryPermanent(t *testing.T) {
	errPermanent := errors.New("simulated permanent failure")
	calls := 0
	swapSeams(t, func(string, string) error {
		calls++
		return errPermanent
	})
	if err := Replace("a.tmp", "a"); !errors.Is(err, errPermanent) {
		t.Fatalf("Replace = %v, want the permanent error", err)
	}
	if calls != 1 {
		t.Fatalf("rename attempts = %d, want 1", calls)
	}
}
