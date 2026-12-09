//go:build windows

package jfrog

import "testing"

// TestEnsureKillOnCloseJobIdempotent: the job assignment runs once
// per process (from Open) and must be safe to call again — and must
// never take the process down when the platform refuses (nested
// job, restricted token): it is strictly best effort.
func TestEnsureKillOnCloseJobIdempotent(t *testing.T) {
	ensureKillOnCloseJob()
	ensureKillOnCloseJob()
}
