package seal

import (
	"errors"
	"testing"
	"time"
)

// shrinkRetryDelay keeps the retry tests instant.
func shrinkRetryDelay(t *testing.T) {
	t.Helper()
	old := sidecarRetryDelay
	sidecarRetryDelay = time.Millisecond
	t.Cleanup(func() { sidecarRetryDelay = old })
}

// A write that succeeds first time is never retried.
func TestSaveWithRetryFirstTrySucceeds(t *testing.T) {
	shrinkRetryDelay(t)
	calls := 0
	attempts, err := saveWithRetry(func() error { calls++; return nil })
	if err != nil || attempts != 1 || calls != 1 {
		t.Fatalf("attempts=%d calls=%d err=%v, want 1/1/nil", attempts, calls, err)
	}
}

// 0.8.6 item 2: a first failure is retried exactly once, and the
// retry's success makes the whole write succeed.
func TestSaveWithRetryRetriesOnceThenSucceeds(t *testing.T) {
	shrinkRetryDelay(t)
	calls := 0
	attempts, err := saveWithRetry(func() error {
		calls++
		if calls == 1 {
			return errors.New("sharing violation")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retry should have succeeded, got %v", err)
	}
	if attempts != 2 || calls != 2 {
		t.Fatalf("attempts=%d calls=%d, want exactly 2/2", attempts, calls)
	}
}

// Two failures: no third attempt, the second error is returned.
func TestSaveWithRetryTwoFailuresGiveUp(t *testing.T) {
	shrinkRetryDelay(t)
	calls := 0
	errSecond := errors.New("still locked")
	attempts, err := saveWithRetry(func() error {
		calls++
		if calls == 1 {
			return errors.New("first")
		}
		return errSecond
	})
	if !errors.Is(err, errSecond) {
		t.Fatalf("err = %v, want the second attempt's error", err)
	}
	if attempts != 2 || calls != 2 {
		t.Fatalf("attempts=%d calls=%d, want exactly 2/2 (never a third try)", attempts, calls)
	}
}

// The fixed text is the contract; the dedicated field is derived
// from the warnings list only when that exact entry is present.
func TestSidecarWarningFrom(t *testing.T) {
	if SidecarWarningText != "首次上传前需补算，会较慢" {
		t.Fatalf("fixed text changed: %q", SidecarWarningText)
	}
	other := "远端比对附属数据写入失败（首次预检将自动补算）: boom"
	if got := SidecarWarningFrom(nil); got != "" {
		t.Errorf("nil warnings: got %q", got)
	}
	if got := SidecarWarningFrom([]string{"a.txt 设置只读失败: x"}); got != "" {
		t.Errorf("unrelated warning must not trigger it: got %q", got)
	}
	// The original warning alone (e.g. from an older writer) is not
	// the fixed text: only the explicit entry raises the field.
	if got := SidecarWarningFrom([]string{other}); got != "" {
		t.Errorf("original warning alone: got %q", got)
	}
	if got := SidecarWarningFrom([]string{other, SidecarWarningText}); got != SidecarWarningText {
		t.Errorf("both entries: got %q, want the fixed text", got)
	}
}
