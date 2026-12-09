// Package atomicfile holds the one filesystem primitive several
// packages share: replacing a small state file by renaming a fully
// written temp file over it, with a short retry backoff.
//
// Why the retry exists (M5 review, disposition D25): every
// state file in this service is persisted as tmp+rename with NO
// retry — users.json, sessions, upload metadata, seal records and
// manifests, JFrog task state, the hash cache. On the target
// machine, Windows Defender / enterprise AV real-time scanning
// briefly holds freshly written files open, and a rename landing in
// that window fails with ERROR_SHARING_VIOLATION /
// ERROR_ACCESS_DENIED even though nothing is actually wrong. The
// failure mode today is safe (the old file stays intact) but the
// operation — sealing a version, saving a task — fails for no real
// reason. A few short retries ride out the scan window; any other
// error is returned immediately.
package atomicfile

import (
	"os"
	"time"
)

// renameFn, sleepFn and transientFn are seams for tests.
var (
	renameFn    = os.Rename
	sleepFn     = time.Sleep
	transientFn = isTransientRenameError
)

// retryDelays is the backoff schedule between attempts: five
// retries after the first attempt, 20–100ms apart (total worst case
// ≈300ms — far inside any AV scan window worth riding out, far too
// short to mask a genuinely stuck file).
var retryDelays = []time.Duration{
	20 * time.Millisecond,
	40 * time.Millisecond,
	60 * time.Millisecond,
	80 * time.Millisecond,
	100 * time.Millisecond,
}

// Replace renames tmp over dst, retrying briefly while the failure
// looks like a transient sharing/access lock (see
// isTransientRenameError). Non-transient errors, and a transient
// error that outlives the schedule, are returned as-is.
func Replace(tmp, dst string) error {
	err := renameFn(tmp, dst)
	for i := 0; err != nil && transientFn(err) && i < len(retryDelays); i++ {
		sleepFn(retryDelays[i])
		err = renameFn(tmp, dst)
	}
	return err
}
