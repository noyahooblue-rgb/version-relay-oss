package cleanup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeSeals map[string]bool

func (f fakeSeals) IsSealed(rel string) bool { return f[rel] }

// makeVersion creates <root>/<group>/<name> with one file whose mtime
// is set to mt.
func makeVersion(t *testing.T, root, group, name string, mt time.Time, size int) string {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(group), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "app.bin")
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
	// The directory's own mtime is "now" (entries were just created);
	// it must NOT mask the file mtime in Scan results.
	if err := os.Chtimes(dir, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestScanFourLevelsAndSealed(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	makeVersion(t, root, "DEMO-演示项目/B-001/正式版本", "V1.0.0", now.Add(-24*time.Hour), 10)
	makeVersion(t, root, "DEMO-演示项目/B-001/功能版本", "V1.1.0-beta", now.Add(-time.Hour), 20)
	// Noise that must not be treated as a version folder:
	if err := os.MkdirAll(filepath.Join(root, "DEMO-演示项目", "B-001"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "loose.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	seals := fakeSeals{"DEMO-演示项目/B-001/正式版本/V1.0.0": true}
	got, skipped, err := Scan(root, seals)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 0 {
		t.Fatalf("no links in fixture, want no skips, got %v", skipped)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 version folders, got %d: %+v", len(got), got)
	}
	if got[0].Rel != "DEMO-演示项目/B-001/功能版本/V1.1.0-beta" || got[0].Sealed {
		t.Errorf("unexpected first entry: %+v", got[0])
	}
	if got[1].Rel != "DEMO-演示项目/B-001/正式版本/V1.0.0" || !got[1].Sealed {
		t.Errorf("unexpected second entry: %+v", got[1])
	}
	if got[1].Size != 10 || got[1].Files != 1 {
		t.Errorf("stats wrong: %+v", got[1])
	}
	if got[1].Group != "DEMO-演示项目/B-001/正式版本" {
		t.Errorf("group wrong: %q", got[1].Group)
	}
	// Latest must be the file's mtime (~24h ago), not the dir's (now).
	if d := time.Since(got[1].Latest); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("Latest should track the newest file mtime, got %v ago", d)
	}
}

func TestSelectByAgeAndCount(t *testing.T) {
	now := time.Now()
	mk := func(rel string, ageDays int) VersionInfo {
		return VersionInfo{Rel: rel, Group: "L/B/T", Latest: now.Add(-time.Duration(ageDays) * 24 * time.Hour)}
	}
	versions := []VersionInfo{
		mk("L/B/T/V1", 400),
		mk("L/B/T/V2", 200),
		mk("L/B/T/V3", 10),
		mk("L/B/T/V4", 5),
	}
	// Age rule only: 180 days.
	got := Select(versions, 180, 0, now)
	if len(got) != 2 || got[0].Rel != "L/B/T/V1" || got[1].Rel != "L/B/T/V2" {
		t.Fatalf("age select wrong: %+v", got)
	}
	// Count rule only: keep newest 3 → oldest (V1) out.
	got = Select(versions, 0, 3, now)
	if len(got) != 1 || got[0].Rel != "L/B/T/V1" {
		t.Fatalf("count select wrong: %+v", got)
	}
	// Combined: keep 180 days AND newest 3 → V1 (both), V2 (age).
	got = Select(versions, 180, 3, now)
	if len(got) != 2 {
		t.Fatalf("combined select wrong: %+v", got)
	}
}

func TestEmptyParentsHint(t *testing.T) {
	all := []VersionInfo{
		{Rel: "L/B1/T/V1"},
		{Rel: "L/B1/T/V2"},
		{Rel: "L/B2/T/V3"},
	}
	hints := EmptyParentsHint(all, []VersionInfo{{Rel: "L/B2/T/V3"}})
	if len(hints) != 2 || hints[0] != "L/B2" || hints[1] != "L/B2/T" {
		t.Fatalf("hints wrong: %v", hints)
	}
	hints = EmptyParentsHint(all, []VersionInfo{{Rel: "L/B1/T/V1"}})
	if len(hints) != 0 {
		t.Fatalf("hints should be empty, got %v", hints)
	}
}

// --- D41: sealed versions age from their seal time ------------------

type fakeSealTimes struct {
	fakeSeals
	times map[string]time.Time
}

func (f fakeSealTimes) SealedAt(rel string) (time.Time, bool) {
	at, ok := f.times[rel]
	return at, ok
}

// TestSelectSealedAgesFromSealTime: a version sealed LONG ago whose
// files were re-touched recently (backup restore, AV scan side
// effects, out-of-band copy) must be judged by the seal time — the
// content froze at sealing, so file mtimes no longer describe its
// age. And the mirror image: a version sealed RECENTLY over old
// files must be protected by its young seal time.
func TestSelectSealedAgesFromSealTime(t *testing.T) {
	now := time.Now()
	versions := []VersionInfo{
		{ // sealed 400 days ago, files touched yesterday
			Rel: "L/B/T/V-old-seal", Group: "L/B/T",
			Latest: now.Add(-24 * time.Hour),
			Sealed: true, SealedAt: now.Add(-400 * 24 * time.Hour),
		},
		{ // sealed yesterday, files are 400 days old
			Rel: "L/B/T/V-new-seal", Group: "L/B/T",
			Latest:   now.Add(-400 * 24 * time.Hour),
			Sealed:   true,
			SealedAt: now.Add(-24 * time.Hour),
		},
	}
	got := Select(versions, 180, 0, now)
	if len(got) != 1 || got[0].Rel != "L/B/T/V-old-seal" {
		t.Fatalf("sealed ageing wrong: %+v (want only V-old-seal)", got)
	}
	if got[0].Reason == "" || !strings.HasPrefix(got[0].Reason, "封版时间已超过") {
		t.Fatalf("reason should name the seal-time rule, got %q", got[0].Reason)
	}
}

// TestSelectSealedKeepCountOrdering: the per-group keep-N ordering
// must use the same AgeTime, so a recently sealed version over old
// files counts as NEWER than an unsealed version with fresher files.
func TestSelectSealedKeepCountOrdering(t *testing.T) {
	now := time.Now()
	versions := []VersionInfo{
		{Rel: "L/B/T/V-sealed-recent", Group: "L/B/T",
			Latest: now.Add(-300 * 24 * time.Hour),
			Sealed: true, SealedAt: now.Add(-24 * time.Hour)},
		{Rel: "L/B/T/V-plain", Group: "L/B/T",
			Latest: now.Add(-100 * 24 * time.Hour)},
	}
	got := Select(versions, 0, 1, now)
	if len(got) != 1 || got[0].Rel != "L/B/T/V-plain" {
		t.Fatalf("keep-count ordering wrong: %+v (want V-plain beyond the keep-1)", got)
	}
}

// TestScanFillsSealedAt: when the SealChecker can report seal
// times, Scan carries them onto the VersionInfo.
func TestScanFillsSealedAt(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	rel := "DEMO-演示项目/B-001/正式版本/V1.0.0"
	makeVersion(t, root, "DEMO-演示项目/B-001/正式版本", "V1.0.0", now.Add(-time.Hour), 10)
	sealTime := now.Add(-72 * time.Hour)
	seals := fakeSealTimes{
		fakeSeals: fakeSeals{rel: true},
		times:     map[string]time.Time{rel: sealTime},
	}
	got, _, err := Scan(root, seals)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].SealedAt.Equal(sealTime) {
		t.Fatalf("SealedAt not carried through Scan: %+v", got)
	}
}

// --- D42: link-type directories are excluded -------------------------

// TestScanSkipsSymlinkDirs: a symlink at the version level (and one
// at an upper level) must be excluded from the scan and reported in
// skipped — never enumerated as a version, never followed into.
func TestScanSkipsSymlinkDirs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	now := time.Now()
	makeVersion(t, outside, "DEMO-演示项目/B-001/正式版本", "V-outside", now, 10)
	makeVersion(t, root, "DEMO-演示项目/B-001/正式版本", "V1.0.0", now, 10)
	// Symlink where a version folder would sit, pointing outside.
	link := filepath.Join(root, "DEMO-演示项目", "B-001", "正式版本", "V-linked")
	if err := os.Symlink(filepath.Join(outside, "DEMO-演示项目", "B-001", "正式版本", "V-outside"), link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	got, skipped, err := Scan(root, fakeSeals{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Rel != "DEMO-演示项目/B-001/正式版本/V1.0.0" {
		t.Fatalf("scan must contain only the real version, got %+v", got)
	}
	if len(skipped) != 1 || skipped[0] != "DEMO-演示项目/B-001/正式版本/V-linked" {
		t.Fatalf("skipped = %v, want the symlink's rel path", skipped)
	}
}
