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
	syncFn      = syncFile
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

// Replace flushes tmp to the disk and renames it over dst, retrying
// briefly while a step fails with what looks like a transient
// sharing/access lock (see isTransientRenameError). Non-transient
// errors, and a transient error that outlives the schedule, are
// returned as-is; dst is then untouched.
//
// The flush matters (audit A1, 2026-12): without it a power cut can
// leave the new name in place while its contents were never written, a
// state file full of zeros.
func Replace(tmp, dst string) error {
	if err := retry(func() error { return syncFn(tmp) }); err != nil {
		return err
	}
	return ReplaceNoSync(tmp, dst)
}

// ReplaceNoSync is Replace without the flush, for files that are
// rebuilt or merely restart some work when they are lost (caches,
// upload progress), where a flush per write would cost more than it
// protects.
func ReplaceNoSync(tmp, dst string) error {
	return retry(func() error { return renameFn(tmp, dst) })
}

// RenameDurable renames a file or folder within a volume, retrying like
// Replace, and returns once the new name is on the disk: whoever removes
// another copy afterwards knows that this one survives a power cut. The
// contents must have been flushed before.
func RenameDurable(from, to string) error {
	return retry(func() error { return renameDurable(from, to) })
}

// SyncFile flushes a file's contents, retrying like Replace.
func SyncFile(path string) error {
	return retry(func() error { return syncFile(path) })
}

// ReadFile is os.ReadFile for a file that another goroutine may be
// replacing: at the moment of the rename Windows refuses to open it
// (sharing violation), which says nothing about the file.
func ReadFile(path string) (data []byte, err error) {
	err = retry(func() (rerr error) {
		data, rerr = os.ReadFile(path)
		return rerr
	})
	return data, err
}

// IsBusy: another program holds the file, so the same call may work later.
func IsBusy(err error) bool { return err != nil && transientFn(err) }

func retry(f func() error) error {
	err := f()
	for i := 0; err != nil && transientFn(err) && i < len(retryDelays); i++ {
		sleepFn(retryDelays[i])
		err = f()
	}
	return err
}

// syncFile flushes a file's contents. Windows needs a writable handle.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	serr := f.Sync()
	if err := f.Close(); serr == nil {
		serr = err
	}
	return serr
}
