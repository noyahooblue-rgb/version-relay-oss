package jfrog

import (
	"errors"
	"strings"
	"testing"
)

// TestReportJobObjectOutcome: the D14 job-object degradation must
// be visible in the audit log exactly when the job object failed
// to be established, and silent otherwise (M5 recheck) —
// the failure itself never blocks task startup, it only drops
// the hard-death protection layer.
func TestReportJobObjectOutcome(t *testing.T) {
	var calls [][5]string
	rec := func(user, ip, action, path, result string) {
		calls = append(calls, [5]string{user, ip, action, path, result})
	}

	reportJobObjectOutcome(rec, nil)
	if len(calls) != 0 {
		t.Fatalf("success must stay silent, got %v", calls)
	}

	reportJobObjectOutcome(rec, errors.New("AssignProcessToJobObject: Access is denied"))
	if len(calls) != 1 {
		t.Fatalf("failure must produce exactly one audit line, got %v", calls)
	}
	got := calls[0]
	if got[2] != "JFrog 进程防护降级" {
		t.Fatalf("action = %q, want the degradation action", got[2])
	}
	if !strings.Contains(got[4], "AssignProcessToJobObject") || !strings.Contains(got[4], "降级") {
		t.Fatalf("result = %q, want the cause and the degradation note", got[4])
	}

	// No audit sink wired: must not panic.
	reportJobObjectOutcome(nil, errors.New("CreateJobObject: boom"))
}
