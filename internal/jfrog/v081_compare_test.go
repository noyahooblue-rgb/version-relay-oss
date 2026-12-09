package jfrog

// 0.8.1 (P2/P3/P5 evidence):
// the remote-comparison triple rule, the golden replays of the
// REAL 1.39.7 outputs, the stub field-set contract, folder-entry
// filtering, the legacy-layer backfill, and the failure-Detail
// scrubbing tests.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
	"version-relay/internal/seal"
)

// ---------- the triple rule ----------

func TestTripleCompareAllEqualConsistent(t *testing.T) {
	local := map[string]fileCheck{"a.bin": {SHA1: "s1", MD5: "m1", Size: 10}}
	remote := map[string]remoteEntry{"a.bin": {SHA1: "s1", MD5: "m1", Size: 10}}
	cls := classifyFolder(local, remote)
	if cls.State != ClassConsistent {
		t.Fatalf("class = %+v, want consistent", cls)
	}
}

func TestTripleCompareOnlyMD5Differs(t *testing.T) {
	local := map[string]fileCheck{"a.bin": {SHA1: "s1", MD5: "m1", Size: 10}}
	remote := map[string]remoteEntry{"a.bin": {SHA1: "s1", MD5: "mX", Size: 10}}
	cls := classifyFolder(local, remote)
	if cls.State != ClassBlocked || len(cls.Different) != 1 {
		t.Fatalf("class = %+v, want blocked with the file different", cls)
	}
}

func TestTripleCompareOnlySizeDiffers(t *testing.T) {
	local := map[string]fileCheck{"a.bin": {SHA1: "s1", MD5: "m1", Size: 10}}
	remote := map[string]remoteEntry{"a.bin": {SHA1: "s1", MD5: "m1", Size: 11}}
	cls := classifyFolder(local, remote)
	if cls.State != ClassBlocked || len(cls.Different) != 1 {
		t.Fatalf("class = %+v, want blocked with the file different", cls)
	}
}

func TestTripleCompareEmptyValueInconsistent(t *testing.T) {
	// Remote SHA-1 empty → inconsistent (the decision's named case).
	local := map[string]fileCheck{"a.bin": {SHA1: "s1", MD5: "m1", Size: 10}}
	remote := map[string]remoteEntry{"a.bin": {SHA1: "", MD5: "m1", Size: 10}}
	if cls := classifyFolder(local, remote); len(cls.Different) != 1 {
		t.Fatalf("empty remote sha1: class = %+v", cls)
	}
	// Remote MD5 empty → inconsistent.
	remote = map[string]remoteEntry{"a.bin": {SHA1: "s1", MD5: "", Size: 10}}
	if cls := classifyFolder(local, remote); len(cls.Different) != 1 {
		t.Fatalf("empty remote md5: class = %+v", cls)
	}
	// Remote size not reported (-1) → inconsistent, never a match.
	remote = map[string]remoteEntry{"a.bin": {SHA1: "s1", MD5: "m1", Size: -1}}
	if cls := classifyFolder(local, remote); len(cls.Different) != 1 {
		t.Fatalf("unreported remote size: class = %+v", cls)
	}
	// Local value missing (no sidecar, no backfill) → inconsistent.
	bare := map[string]fileCheck{"a.bin": {Size: 10}}
	remote = map[string]remoteEntry{"a.bin": {SHA1: "s1", MD5: "m1", Size: 10}}
	if cls := classifyFolder(bare, remote); len(cls.Different) != 1 {
		t.Fatalf("empty local values: class = %+v", cls)
	}
}

// ---------- golden replays (P3) ----------
//
// Provenance: recorded 2026-11-26 in the sandbox by running the
// genuine JFrog CLI 1.39.7 binary (jfrog version 1.39.7) against a
// local fake Artifactory endpoint; repo/paths/dates in the
// recordings are the fake's fixtures (repo "vrtest", files
// V1.0/fNNNN.txt, timestamps 2026-01-01) — no real server data.
// The files under testdata/rt-*.golden.* are verbatim excerpts of
// those recordings.

func readGolden(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParseGoldenRealSearchOutput(t *testing.T) {
	files, n, err := ParseSearchOutput(readGolden(t, "rt-search-files.golden.json"), "vrtest")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || n != 3 {
		t.Fatalf("files=%d items=%d, want 3/3", len(files), n)
	}
	f0 := files[0]
	if f0.Path != "vrtest/V1.0/f0001.txt" || f0.SHA1 != "5f1d74fbe35efb95b3950066fb8cc3577dbc075a" ||
		f0.MD5 != "366d7dbc82007f04197dc85d929b5183" || f0.Size != 1234 {
		t.Fatalf("first golden file parsed wrong: %+v", f0)
	}
	if f0.SHA256 != "" {
		t.Fatalf("the real output has no sha256, parser invented %q", f0.SHA256)
	}
	// Folder golden: 4 files + the folder entry counted as an item.
	files, n, err = ParseSearchOutput(readGolden(t, "rt-search-folder.golden.json"), "vrtest")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 || n != 5 {
		t.Fatalf("folder golden: files=%d items=%d, want 4/5", len(files), n)
	}
	for _, f := range files {
		if f.Path == "vrtest/V1.0/sub" {
			t.Fatalf("folder entry leaked into the file set: %+v", f)
		}
	}
}

func TestGoldenUploadAndPingShapes(t *testing.T) {
	// The recorded upload answer is the JSON summary the client's
	// upload path tolerates; the ping answer is exactly "OK".
	var up struct {
		Status string `json:"status"`
		Totals struct {
			Success int `json:"success"`
			Failure int `json:"failure"`
		} `json:"totals"`
	}
	if err := json.Unmarshal([]byte(readGolden(t, "rt-upload.golden.json")), &up); err != nil {
		t.Fatal(err)
	}
	if up.Status != "success" || up.Totals.Success != 1 || up.Totals.Failure != 0 {
		t.Fatalf("upload golden = %+v", up)
	}
	if got := strings.TrimSpace(readGolden(t, "rt-ping.golden.txt")); got != "OK" {
		t.Fatalf("ping golden = %q", got)
	}
}

// ---------- stub field-set contract (P4 closure) ----------

func goldenFileKeys(t *testing.T) []string {
	t.Helper()
	var items []map[string]any
	if err := json.Unmarshal([]byte(readGolden(t, "rt-search-files.golden.json")), &items); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for k := range items[0] {
		keys[k] = true
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestStubSearchFieldSetMatchesGolden(t *testing.T) {
	stateFile := stubEnv(t)
	stubSeedMeta(t, stateFile, map[string]stubMeta{
		"vr-test-repo/V1.2.0A/app.bin": {SHA256: strings.Repeat("a", 64), SHA1: strings.Repeat("1", 40), MD5: strings.Repeat("2", 32), Size: 42},
	})
	cmd := exec.Command(buildStub(t), "rt", "search", "vr-test-repo/V1.2.0A/*")
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("stub search: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(out, &items); err != nil {
		t.Fatalf("stub search stdout is not the JSON array: %v (%s)", err, out)
	}
	var fileItem map[string]any
	for _, it := range items {
		if it["type"] == "file" {
			fileItem = it
		}
		if _, bad := it["sha256"]; bad {
			t.Fatalf("stub emitted a sha256 key (P4): %v", it)
		}
	}
	if fileItem == nil {
		t.Fatalf("no file item in stub output: %s", out)
	}
	got := make([]string, 0, len(fileItem))
	for k := range fileItem {
		got = append(got, k)
	}
	sort.Strings(got)
	want := goldenFileKeys(t)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("stub file-item fields = %v, golden (real 1.39.7) = %v", got, want)
	}
}

// ---------- folder-entry filtering (P5) ----------

func TestFolderEntriesOnlyRemoteIsEmpty(t *testing.T) {
	// A snapshot whose page holds ONLY a folder entry: the file
	// set is empty, so a folder whose manifest expects files
	// classifies as remote-empty (all missing), never blocked.
	only := `[{"path":"vrtest/V1.0/sub","type":"folder","created":"2026-01-01T00:00:00.000Z","modified":"2026-01-01T00:00:00.000Z"}]`
	files, n, err := ParseSearchOutput(only, "vrtest")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 || n != 1 {
		t.Fatalf("files=%d items=%d, want 0/1", len(files), n)
	}
	manifest := map[string]fileCheck{"sub/h1.bin": {SHA1: "s", MD5: "m", Size: 1}}
	cls := classifyFolder(manifest, map[string]remoteEntry{})
	if cls.State != ClassEmpty || len(cls.Missing) != 1 || len(cls.Extras) != 0 {
		t.Fatalf("class = %+v, want empty with the file missing", cls)
	}
}

func TestFolderEntryNotCountedAsExtra(t *testing.T) {
	// Build the remote map exactly the way snapshotFolder does,
	// from the folder golden (which contains the folder entry of
	// vrtest/V1.0/sub): the entry must produce neither a file nor
	// an "extra" in the classification.
	files, _, err := ParseSearchOutput(readGolden(t, "rt-search-folder.golden.json"), "vrtest")
	if err != nil {
		t.Fatal(err)
	}
	prefix := "vrtest/V1.0/"
	remote := map[string]remoteEntry{}
	manifest := map[string]fileCheck{}
	for _, f := range files {
		rel := strings.TrimPrefix(f.Path, prefix)
		remote[rel] = remoteEntry{SHA1: f.SHA1, MD5: f.MD5, Size: f.Size}
		manifest[rel] = fileCheck{SHA1: f.SHA1, MD5: f.MD5, Size: f.Size}
	}
	cls := classifyFolder(manifest, remote)
	if cls.State != ClassConsistent || len(cls.Extras) != 0 {
		t.Fatalf("class = %+v, want consistent with no extras", cls)
	}
}

func TestPrefixBoundarySiblingFolderUnaffected(t *testing.T) {
	// Remote holds content only under the SIBLING folder
	// V1.2.0AB/: a snapshot of V1.2.0A/ must come back empty
	// (segment-bounded prefix), so A classifies remote-empty.
	stateFile := stubEnv(t)
	stubSeedMeta(t, stateFile, map[string]stubMeta{
		"vr-test-repo/V1.2.0AB/y.txt": {SHA256: strings.Repeat("f", 64), SHA1: strings.Repeat("f", 40), MD5: strings.Repeat("f", 32), Size: 3},
	})
	fx := newFixture(t)
	_ = stateFile
	remote, err := fx.mgr.snapshotFolder(context.Background(), "vr-test-repo/V1.2.0A/")
	if err != nil {
		t.Fatal(err)
	}
	if len(remote) != 0 {
		t.Fatalf("sibling content leaked into A's snapshot: %v", remote)
	}
	// And the queried folder's own entry is filtered: seeding a
	// file under a subfolder makes the stub emit folder items for
	// V1.2.0A/sub; none of them may appear as a file.
	stubSeedMeta(t, fx.stateEnv, map[string]stubMeta{
		"vr-test-repo/V1.2.0A/sub/deep.bin": {SHA256: strings.Repeat("a", 64), SHA1: strings.Repeat("a", 40), MD5: strings.Repeat("a", 32), Size: 1},
	})
	remote, err = fx.mgr.snapshotFolder(context.Background(), "vr-test-repo/V1.2.0A/")
	if err != nil {
		t.Fatal(err)
	}
	if len(remote) != 1 {
		t.Fatalf("snapshot = %v, want exactly the one file", remote)
	}
	if _, ok := remote["sub/deep.bin"]; !ok {
		t.Fatalf("snapshot keys = %v", remote)
	}
}

// ---------- seal sidecar + legacy backfill (decision §3) ----------

func TestSealWritesSidecarChecks(t *testing.T) {
	fx := newFixture(t)
	doc, err := fx.seals.LayerChecks(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if doc == nil {
		t.Fatal("sealing produced no sidecar checks document")
	}
	pairs, err := fx.mgr.layerManifestPairs(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != len(pairs) {
		t.Fatalf("sidecar entries = %d, manifest pairs = %d", len(doc.Entries), len(pairs))
	}
	byRel := map[string]seal.CheckEntry{}
	for _, e := range doc.Entries {
		byRel[e.Rel] = e
	}
	for _, p := range pairs {
		e, ok := byRel[p.Rel]
		if !ok {
			t.Fatalf("sidecar missing %s", p.Rel)
		}
		_, s1, md, err := hashman.HashFileMulti(filepath.Join(fx.layerAbs, filepath.FromSlash(p.Rel)))
		if err != nil {
			t.Fatal(err)
		}
		if e.SHA1 != s1 || e.MD5 != md {
			t.Fatalf("sidecar values for %s = %q/%q, recomputed %q/%q", p.Rel, e.SHA1, e.MD5, s1, md)
		}
	}
	// The manifest itself stays SHA-256 only: no sha1/md5 material
	// may appear in the manifest body (byte-frozen format).
	body, err := fx.seals.LayerManifestBody(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "sha1") || strings.Contains(body, "md5") {
		t.Fatal("comparison values leaked into the manifest body")
	}
}

// planUntilPrepared polls PlanLayer until the layer's preparation
// phase completes (0.8.6 item 1,: the plan path no
// longer backfills synchronously — a missing sidecar starts a
// visible background backfill and the folders answer "preparing"
// until it lands). It reports whether a preparing response was seen
// and how many folder cards carried the backfill note during that
// phase.
func planUntilPrepared(t *testing.T, fx *fixture) (plan *LayerPlanResult, sawPreparing bool, notes int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		p, err := fx.mgr.PlanLayer(testLayerRel)
		if err != nil {
			t.Fatal(err)
		}
		if p.Prep == nil {
			return p, sawPreparing, notes
		}
		sawPreparing = true
		for _, f := range p.Folders {
			if strings.Contains(f.PrecheckNote, "首次补算校验值") {
				notes++
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("preparation phase never completed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBackfillLegacyLayerFirstPrecheck(t *testing.T) {
	fx := newFixture(t)
	// Wire a real hash cache so the backfill path exercises it.
	cache, err := hashcache.Open(filepath.Join(t.TempDir(), "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	fx.mgr.SetHashCache(cache)
	// Simulate a layer sealed before sidecar data existed.
	fx.seals.DropLayerChecks(testLayerRel)
	if doc, _ := fx.seals.LayerChecks(testLayerRel); doc != nil {
		t.Fatal("precondition: sidecar should be gone")
	}
	// 0.8.6 revision (integration, disclosed in the delivery):
	// the backfill is still layer-wide and happens ONCE, but it now
	// runs as the visible preparation phase instead of inside the
	// first folder's synchronous precheck. The original assertions
	// are preserved against the new contract: the phase must be
	// observable (a preparing response whose folder cards carry the
	// backfill note), and once it completes every folder classifies
	// from the computed values.
	plan, sawPreparing, notes := planUntilPrepared(t, fx)
	if !sawPreparing {
		t.Fatal("first precheck never showed the preparation phase")
	}
	if notes == 0 {
		t.Fatal("no folder card carried the first-backfill note during preparation")
	}
	for _, f := range plan.Folders {
		if f.Precheck != "empty" {
			t.Fatalf("folder %s precheck = %q, want empty (remote clean)", f.Name, f.Precheck)
		}
	}
	// The backfill persisted a sidecar bound to the manifest.
	doc, err := fx.seals.LayerChecks(testLayerRel)
	if err != nil || doc == nil {
		t.Fatalf("sidecar after backfill: doc=%v err=%v", doc, err)
	}
	// Second precheck: sidecar hit — no preparation, no backfill
	// note any more.
	plan, err = fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Prep != nil {
		t.Fatal("second precheck entered the preparation phase despite the sidecar")
	}
	for _, f := range plan.Folders {
		if strings.Contains(f.PrecheckNote, "首次补算") {
			t.Fatalf("second precheck still backfilling: %q", f.PrecheckNote)
		}
	}
	// Drop the sidecar again: the next precheck backfills THROUGH
	// the hash cache and still classifies correctly.
	fx.seals.DropLayerChecks(testLayerRel)
	plan, sawPreparing, notes = planUntilPrepared(t, fx)
	if !sawPreparing {
		t.Fatal("cache-backed backfill never showed the preparation phase")
	}
	if notes == 0 {
		t.Fatal("cache-backed backfill produced no note during preparation")
	}
	for _, f := range plan.Folders {
		if f.Precheck != "empty" {
			t.Fatalf("cache-backed backfill: folder %s precheck = %q", f.Name, f.Precheck)
		}
	}
}

func TestBackfillDetectsChangedFileSealAbnormal(t *testing.T) {
	fx := newFixture(t)
	fx.seals.DropLayerChecks(testLayerRel)
	// Change a sealed file's content (same length, different
	// bytes): the backfill's manifest verification must refuse
	// with the seal-abnormality error instead of comparing the
	// freshly computed values against the remote.
	target := filepath.Join(fx.layerAbs, "V1.2.0A", "app.bin")
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	// Sealing marked every file read-only (§6.3 anti-fumble line,
	// probed: 0440 after the fixture seal). On Windows that
	// attribute makes WriteFile fail with "Access is denied";
	// Linux root ignores the bits, which is why this only broke
	// on Windows CI. Clear it to stage the tamper — the
	// assertion below (backfill must refuse with ErrSealAbnormal)
	// is unchanged.
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	data[0] ^= 0xFF
	if err := os.WriteFile(target, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = fx.mgr.localChecks(testLayerRel)
	if err == nil {
		t.Fatal("backfill accepted a changed file")
	}
	if !errors.Is(err, seal.ErrSealAbnormal) {
		t.Fatalf("error = %v, want the seal-abnormality path", err)
	}
}

// ---------- failure Detail scrubbing (P2) ----------

func TestArgvSummaryDropsArguments(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"rt", "search", "repo/V1.2.0A/*", "--limit=200", "--offset=0"}, "rt search"},
		{[]string{"rt", "upload", `C:\data\file.bin`, "repo/x/file.bin"}, "rt upload"},
		{[]string{"rt", "ping"}, "rt ping"},
		{[]string{"rt", "config", "show"}, "rt config show"},
		{[]string{"rt", "search", "repo/x/*", "--server-id=prod"}, "rt search"},
		{[]string{"--version"}, ""},
	}
	for _, c := range cases {
		if got := argvSummary(c.args); got != c.want {
			t.Fatalf("argvSummary(%v) = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestScrubPathPrefixForms(t *testing.T) {
	// The same base in native, slash and extended-length forms
	// must all collapse; relative bases are never touched.
	base := filepath.Join(string(filepath.Separator), "srv", "vr-root")
	in := "a " + base + " b " + filepath.ToSlash(base) + " c"
	out := scrubPathPrefix(in, base, "<path>")
	if strings.Contains(out, "vr-root") {
		t.Fatalf("path survived scrubbing: %q", out)
	}
	if got := scrubPathPrefix("jfrog rt search", "jfrog", "<path>"); got != "jfrog rt search" {
		t.Fatalf("relative base mangled text: %q", got)
	}
	if got := scrubPathPrefix("x", ".", "<path>"); got != "x" {
		t.Fatalf("dot base mangled text: %q", got)
	}
}

func TestPathFormsWrittenForms(t *testing.T) {
	// Every written form of a registered root must collapse, on
	// every host platform: the cases below are literal strings,
	// never filepath-built, so they exercise the Windows forms
	// while running on Linux and vice versa (CI: the previous
	// helper decided absoluteness with filepath.IsAbs, which on
	// Windows rejects the volume-less rooted form outright).
	scrubAll := func(root string, texts ...string) {
		t.Helper()
		for _, in := range texts {
			out := scrubPathPrefix("x "+in+" y", root, "<path>")
			if strings.Contains(out, "vr-root") {
				t.Fatalf("root %q: form %q survived scrubbing: %q", root, in, out)
			}
		}
	}
	// Drive-letter root: native, slashes, extended-length, and
	// the volume-stripped rooted forms.
	scrubAll(`C:\srv\vr-root`,
		`C:\srv\vr-root\data`,
		`C:/srv/vr-root/data`,
		`\\?\C:\srv\vr-root\data`,
		`\srv\vr-root\data`,
		`/srv/vr-root/data`)
	// A root registered with forward slashes expands the same way.
	scrubAll("C:/srv/vr-root", `C:\srv\vr-root\data`, `/srv/vr-root/data`)
	// UNC root: native, slashes, extended-length.
	scrubAll(`\\srv\vr-root`,
		`\\srv\vr-root\data`,
		`//srv/vr-root/data`,
		`\\?\UNC\srv\vr-root\data`)
	// Slash-rooted root (the POSIX spelling): the backslash
	// rooted form must collapse too.
	scrubAll("/srv/vr-root", `\srv\vr-root\data`, `/srv/vr-root/data`)
	// Relative or degenerate bases produce no forms at all.
	for _, base := range []string{"", "jfrog", ".", "C:foo", "a/b", "/", `C:\`, `\`} {
		if forms := pathForms(base); len(forms) != 0 {
			t.Fatalf("pathForms(%q) = %v, want none", base, forms)
		}
	}
	// No over-generalisation: with a drive root registered, text
	// that merely contains "//" (a URL) or relative fragments is
	// untouched — no expansion yields a bare separator pair.
	in := "see https://example.invalid/a/b and rel x/y"
	if got := scrubPathPrefix(in, `C:\srv\vr-root`, "<path>"); got != in {
		t.Fatalf("ordinary text mangled: %q", got)
	}
}

func TestScrubTextRedactsCredentialShapes(t *testing.T) {
	home := t.TempDir()
	conf := `{"artifactory":[{"url":"https://jfrog.example.invalid/artifactory","user":"uploader","password":"P@ss-leak-1","apiKey":"AKCp8-leak-2"}]}`
	if err := os.WriteFile(filepath.Join(home, "jfrog-cli.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := &Client{Path: "jfrog", HomeDir: home}
	in := "dial https://uploader" + ":P@ss-leak-1@jfrog.example.invalid/x " +
		"Authorization: Bearer tok-leak-3 " +
		"password=P@ss-leak-1 apiKey: AKCp8-leak-2 " +
		"plain mention AKCp8-leak-2 and P@ss-leak-1"
	out := cli.scrubText(in)
	for _, leak := range []string{"P@ss-leak-1", "AKCp8-leak-2", "tok-leak-3", "uploader:"} {
		if strings.Contains(out, leak) {
			t.Fatalf("scrubbed text still contains %q: %s", leak, out)
		}
	}
}

func TestFailureDetailCarriesNoSecrets(t *testing.T) {
	fx := newFixture(t)
	// The CLI config in the client's home carries the secrets the
	// scrubber must know by value.
	conf := `{"artifactory":[{"url":"https://jfrog.example.invalid/artifactory","user":"uploader","password":"P@ss-leak-1","apiKey":"AKCp8-leak-2"}]}`
	if err := os.WriteFile(filepath.Join(fx.mgr.cli.HomeDir, "jfrog-cli.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	// The failing search's stderr tail carries every leak shape:
	// the config API key + password, an Authorization header, a
	// userinfo URL, and the storage-root absolute path.
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "V1.2.0A")
	t.Setenv("JFROG_STUB_FAIL_SEARCH_TEXT",
		"dial https://uploader"+":P@ss-leak-1@jfrog.example.invalid/x Authorization: Bearer tok-leak-3 "+
			"password=P@ss-leak-1 key=AKCp8-leak-2 root="+fx.root)
	one := []string{"V1.2.0A"}
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{Folders: &one})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateFailed, StatePartial, StateDone)
	fr := folderResult(t, done, "V1.2.0A")
	if fr.Outcome != OutcomeUndetermined {
		t.Fatalf("A outcome = %+v, want undetermined", fr)
	}
	// fx.root is the storage root AS CONFIGURED (on Windows CI a
	// short-name %TEMP% form that differs from the resolved root —
	// the scrub only knew the resolved form, CI). The
	// CLI home and the full argv echo (subcommand + search
	// pattern) are layout too and must never persist either; the
	// argv entry makes this test catch the leak on Linux as well,
	// not only on Windows.
	leaks := []string{"P@ss-leak-1", "AKCp8-leak-2", "tok-leak-3", "uploader:P@ss", fx.root,
		fx.mgr.cli.HomeDir, "rt search vr-test-repo"}
	assertClean := func(where, s string) {
		t.Helper()
		for _, leak := range leaks {
			if strings.Contains(s, leak) {
				t.Fatalf("%s contains leak %q: %s", where, leak, s)
			}
		}
	}
	assertClean("folder Detail", fr.Detail)
	// The persisted task record (what survives a restart).
	raw, err := os.ReadFile(filepath.Join(fx.mgr.dir, task.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	assertClean("persisted task JSON", string(raw))
	// The exact value /api/jfrog/latest serializes for this layer.
	latest, found := fx.mgr.LatestForLayer(testLayerRel)
	if !found {
		t.Fatal("no latest task for the layer")
	}
	for _, lf := range latest.Folders {
		assertClean("latest-task Detail", lf.Detail)
		assertClean("latest-task Message", lf.Message)
	}
}
