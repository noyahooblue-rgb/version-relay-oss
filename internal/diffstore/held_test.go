package diffstore

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"version-relay/internal/filehold"
)

func reopen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func hold(t *testing.T, p string) func() {
	t.Helper()
	release, err := filehold.Hold(p)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// Another program holds config.json at the start. The defaults must not
// pass for the settings of the site, and never be saved over them.
func TestHeldConfigIsNotLost(t *testing.T) {
	s := newStore(t)
	m := release(t, s, "20261205", "SP32", order("0"), nil)
	want := s.Config()
	_ = s.Close()

	release := hold(t, s.configPath())
	s = reopen(t, s.dir)
	if paused, why := s.Degraded(); !paused || !strings.Contains(why, "config.json") {
		t.Errorf("nobody is told: %v %q", paused, why)
	}
	c := s.Config()
	c.OwnModules = []string{"demo-util"}
	if s.SaveConfig(c) == nil {
		t.Error("the defaults were saved")
	}
	if got, ok := s.FindSnapshotByVersionRel(m.VersionRel); !ok || got.Unrecognized || s.anyWrite(m.ID) == nil {
		t.Errorf("filed anew or written to under the default rule: %+v", got)
	}
	if s.RetryMigration() == nil {
		t.Error("resumed without the settings")
	}
	release()
	if err := s.RetryMigration(); err != nil {
		t.Fatal(err)
	}
	if got := s.Config(); got.VersionPattern != want.VersionPattern || !slices.Equal(got.OwnModules, want.OwnModules) {
		t.Errorf("%+v", got)
	}
	c = s.Config()
	c.OwnModules = []string{"demo-util"}
	if paused, _ := s.Degraded(); paused || s.SaveConfig(c) != nil || s.anyWrite(m.ID) != nil {
		t.Error("still paused")
	}
	_ = s.Close()
	if got := reopen(t, s.dir).Config(); got.VersionPattern != want.VersionPattern || got.OwnModules[0] != "demo-util" {
		t.Errorf("%+v", got)
	}
}

// anyWrite is any write.
func (s *Store) anyWrite(id string) error {
	_, err := s.SetProduction(id, true, "demo-user")
	return err
}

func TestDamagedConfigIsKept(t *testing.T) {
	s := newStore(t)
	_ = s.Close()
	for _, body := range []string{"", "{\"version_pattern\": \"^(", `{"version_pattern":"("}`} {
		if err := os.WriteFile(s.configPath(), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		n := reopen(t, s.dir)
		if n.ConfigUnread() == nil || n.SaveConfig(DefaultConfig()) == nil {
			t.Errorf("%q passes for settings", body)
		}
		_ = n.Close()
		if raw, _ := os.ReadFile(s.configPath()); string(raw) != body {
			t.Errorf("%q became %q", body, raw)
		}
	}
	_ = os.Remove(s.configPath())
	if n := reopen(t, s.dir); n.ConfigUnread() != nil {
		t.Error("a missing file is a fresh start")
	}
}

// A virus scanner lets go after a moment.
func TestCaptureWaitsForHeldFile(t *testing.T) {
	s := newStore(t)
	dir := b3Dir(t, map[string]string{"a.txt": "1"})
	if runtime.GOOS != "windows" { // where the held file is no sharing violation
		old := isBusyFile
		isBusyFile = func(err error) bool { return errors.Is(err, syscall.ELOOP) }
		defer func() { isBusyFile = old }()
	}
	release := hold(t, filepath.Join(dir, "a.txt"))
	time.AfterFunc(500*time.Millisecond, release)
	snap, err := s.CaptureFolder(relA, dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Files) != 1 {
		t.Errorf("%+v", snap.Files)
	}
}

// No room to unpack a large module: a snapshot without it would never be
// made good, so there is none until there is room.
func TestNoSnapshotWithoutLargeModule(t *testing.T) {
	s := newStore(t)
	oldMem := maxSnapInMemZipBytes
	maxSnapInMemZipBytes = 100
	defer func() { maxSnapInMemZipBytes, createTemp = oldMem, os.CreateTemp }()
	createTemp = func(string, string) (*os.File, error) { return nil, errors.New("no space left on device") }
	pack := files{"demo-order/demo-order-1.0.jar": order("0")["demo-order"].build(t, "SP32")}.zip(t)
	dir := b3Dir(t, map[string]string{"exe/tsf_DEMO-G-APP_V01.1Y_SP32.zip": pack})
	if _, err := s.CaptureFolder(relA, dir, "seal"); err == nil || s.HasLiveSnapshot(relA) {
		t.Fatalf("%v: a snapshot without the module", err)
	}
	createTemp = os.CreateTemp
	snap, err := s.CaptureFolder(relA, dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(snap.Files, func(f FileRecord) bool { return strings.Contains(f.Path, "1.0.jar!/") }) {
		t.Error("the module is still shut")
	}
}

// A large module that is damaged will not get better: the rest of the
// version is compared, and the module as a whole. A write that fails is
// not taken for damage.
func TestDamagedLargeModuleIsNoFailure(t *testing.T) {
	s := newStore(t)
	oldMem := maxSnapInMemZipBytes
	maxSnapInMemZipBytes = 100
	defer func() { maxSnapInMemZipBytes, createTemp = oldMem, os.CreateTemp }()
	const jar = "demo-order/demo-order-1.0.jar"
	noise := make([]byte, 200<<10)
	for i, x := 0, uint32(1); i < len(noise); i++ {
		x = x*1664525 + 1013904223
		noise[i] = "0123456789abcdef"[x>>28]
	}
	pack := []byte(files{jar: string(noise), "readme.txt": "1"}.zip(t))
	zr, err := zip.NewReader(bytes.NewReader(pack), int64(len(pack)))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(zr.File, func(f *zip.File) bool { return f.Name == jar })
	at, _ := zr.File[i].DataOffset()
	size := int64(zr.File[i].CompressedSize64)
	spoilt := func(from, n int64) map[string]string {
		out := slices.Clone(pack)
		for j := range n {
			out[at+from+j] = 0xff
		}
		return map[string]string{"exe/tsf_x.zip": string(out)}
	}
	for _, from := range []int64{0, size / 2, size - 200} {
		snap, err := s.CaptureFolder(relA, b3Dir(t, spoilt(from, 200)), "seal")
		if err != nil {
			t.Errorf("at %d: %v", from, err)
			continue
		}
		if r := record(snap, "exe/tsf_x.zip!/"+jar); r == nil || !r.CDOnly || record(snap, "exe/tsf_x.zip!/readme.txt") == nil || len(snap.SQLUnscanned) != 1 {
			t.Errorf("at %d: %+v %+v", from, snap.Files, snap.SQLUnscanned)
		}
	}
	createTemp = func(dir, pat string) (*os.File, error) {
		f, err := os.CreateTemp(dir, pat)
		if err != nil {
			return nil, err
		}
		_ = f.Close()
		return os.Open(f.Name()) // every write fails
	}
	if _, err := s.CaptureFolder(relB, b3Dir(t, map[string]string{"exe/tsf_x.zip": string(pack)}), "seal"); err == nil {
		t.Error("a failed write passes for a damaged package")
	}
}
