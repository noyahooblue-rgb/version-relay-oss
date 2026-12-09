package instancelock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSecondAcquireFailsWithErrHeld(t *testing.T) {
	dir := t.TempDir()
	a, err := Acquire(dir)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	defer a.Release()

	b, err := Acquire(dir)
	if err == nil {
		b.Release()
		t.Fatal("second Acquire succeeded while first still held")
	}
	if !errors.Is(err, ErrHeld) {
		t.Fatalf("want ErrHeld, got %v", err)
	}
	if b != nil {
		t.Fatal("failed Acquire must return nil Lock")
	}
	if !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("error should name the holder pid %d: %v", os.Getpid(), err)
	}
}

func TestReleaseThenAcquire(t *testing.T) {
	dir := t.TempDir()
	a, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := a.Release(); err != nil {
		t.Fatalf("second Release must be a no-op: %v", err)
	}
	b, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	b.Release()
}

func TestNilLockReleaseIsSafe(t *testing.T) {
	var l *Lock
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if l.Path() != "" {
		t.Fatal("nil Path must be empty")
	}
}

func TestEmptyDirIsError(t *testing.T) {
	for _, d := range []string{"", "   "} {
		if l, err := Acquire(d); err == nil {
			l.Release()
			t.Fatalf("Acquire(%q) must fail", d)
		} else if errors.Is(err, ErrHeld) {
			t.Fatalf("Acquire(%q): empty dir is not 'held': %v", d, err)
		}
	}
}

func TestLoserDoesNotTouchHolderState(t *testing.T) {
	dir := t.TempDir()
	a, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	before, err := os.ReadFile(a.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(before)) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("holder pid text = %q", before)
	}
	for i := 0; i < 3; i++ {
		if _, err := Acquire(dir); !errors.Is(err, ErrHeld) {
			t.Fatalf("loser %d: %v", i, err)
		}
	}
	after, _ := os.ReadFile(a.Path())
	if string(before) != string(after) {
		t.Fatalf("loser changed lock file: %q -> %q", before, after)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != FileName {
		t.Fatalf("data dir should hold only %s, got %v", FileName, ents)
	}
}

func TestCreatesMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	l, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if _, err := os.Stat(filepath.Join(dir, FileName)); err != nil {
		t.Fatal(err)
	}
}

// Cross-process: a child holds the lock; killing it (no clean
// Release) must free the lock, because the OS drops it with the
// process. The child is this test binary re-executed.
func TestCrossProcessAndCrashRelease(t *testing.T) {
	if dir := os.Getenv("INSTANCELOCK_CHILD_DIR"); dir != "" {
		l, err := Acquire(dir)
		if err != nil {
			os.Stdout.WriteString("FAIL " + err.Error() + "\n")
			os.Exit(3)
		}
		_ = l
		os.Stdout.WriteString("HELD\n")
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrossProcessAndCrashRelease$")
	cmd.Env = append(os.Environ(), "INSTANCELOCK_CHILD_DIR="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	buf := make([]byte, 64)
	n, _ := out.Read(buf)
	if !strings.HasPrefix(string(buf[:n]), "HELD") {
		t.Fatalf("child did not take the lock: %q", buf[:n])
	}

	_, err = Acquire(dir)
	if !errors.Is(err, ErrHeld) {
		t.Fatalf("parent Acquire while child holds: %v", err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(cmd.Process.Pid)) {
		t.Errorf("error should name child pid %d: %v", cmd.Process.Pid, err)
	}

	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	var l *Lock
	for i := 0; i < 50; i++ {
		if l, err = Acquire(dir); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("lock not released after holder was killed: %v", err)
	}
	l.Release()
}
