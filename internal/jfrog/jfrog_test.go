package jfrog

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/hashman"
	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/users"
)

// ---------- stub CLI (testdata/jfrogstub, plan §10.4) ----------

var (
	stubOnce sync.Once
	stubPath string
	stubErr  error
)

// buildStub compiles the fault-injection CLI double once per test run.
func buildStub(t *testing.T) string {
	t.Helper()
	stubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "jfrogstub")
		if err != nil {
			stubErr = err
			return
		}
		// Windows executables need the .exe suffix: a file named
		// plain "jfrog" builds fine but CreateProcess refuses it
		// ("executable file not found in %PATH%", Windows CI run
		// 45382354960).
		name := "jfrog"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		stubPath = filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", stubPath, "./testdata/jfrogstub")
		cmd.Dir = "."
		if out, err := cmd.CombinedOutput(); err != nil {
			stubErr = err
			stubPath = ""
			t.Logf("stub build output: %s", out)
		}
	})
	if stubErr != nil {
		t.Fatalf("build stub: %v", stubErr)
	}
	return stubPath
}

// stubEnv points the stub at a fresh state file and returns it.
func stubEnv(t *testing.T) string {
	t.Helper()
	stateFile := filepath.Join(t.TempDir(), "stub-state.json")
	t.Setenv("JFROG_STUB_STATE", stateFile)
	return stateFile
}

func stubSeed(t *testing.T, stateFile string, files map[string]string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"files": files, "uploads": 0})
	if err := os.WriteFile(stateFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func stubLoad(t *testing.T, stateFile string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if os.IsNotExist(err) {
		return map[string]string{} // nothing was ever uploaded
	}
	if err != nil {
		t.Fatal(err)
	}
	// Values are either legacy bare sha256 strings or meta objects
	// (0.8.1 stub); both read back as their sha256 bookkeeping
	// value, which is what the assertions compare against.
	var st struct {
		Files   map[string]json.RawMessage `json:"files"`
		Uploads int                        `json:"uploads"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range st.Files {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			out[k] = s
			continue
		}
		var meta struct {
			SHA256 string `json:"sha256"`
		}
		if err := json.Unmarshal(v, &meta); err != nil {
			t.Fatalf("stub state value for %s: %v", k, err)
		}
		out[k] = meta.SHA256
	}
	return out
}

// stubMeta is the object-form stub seed: the REAL comparison
// values of a file. Only object seeds can model
// remote content EQUAL to a local file — a legacy string seed's
// sha1/md5 are synthesized by the stub and never match.
type stubMeta struct {
	SHA256 string `json:"sha256"`
	SHA1   string `json:"sha1"`
	MD5    string `json:"md5"`
	Size   int64  `json:"size"`
}

// stubSeedMeta writes object-form seeds (merging over any existing
// state file's counters is unnecessary for tests: it writes a
// fresh state document like stubSeed).
func stubSeedMeta(t *testing.T, stateFile string, files map[string]stubMeta) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"files": files, "uploads": 0})
	if err := os.WriteFile(stateFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// stubSeedMixed writes object-form metas and legacy string seeds
// into one fresh state document.
func stubSeedMixed(t *testing.T, stateFile string, metas map[string]stubMeta, legacy map[string]string) {
	t.Helper()
	files := map[string]any{}
	for k, v := range legacy {
		files[k] = v
	}
	for k, v := range metas {
		files[k] = v
	}
	data, _ := json.Marshal(map[string]any{"files": files, "uploads": 0})
	if err := os.WriteFile(stateFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// metaOf computes the real comparison meta of one fixture file by
// its manifest-relative path.
func (fx *fixture) metaOf(t *testing.T, rel string) stubMeta {
	t.Helper()
	s256, s1, md, err := hashman.HashFileMulti(filepath.Join(fx.layerAbs, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(fx.layerAbs, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return stubMeta{SHA256: s256, SHA1: s1, MD5: md, Size: st.Size()}
}

// stubFilesRaw returns the state file's files map with every value
// preserved verbatim (object seeds keep their triples) — for
// load-modify-restore flows that must not degrade object seeds
// into legacy strings.
func stubFilesRaw(t *testing.T, stateFile string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Files map[string]json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st.Files
}

// stubWriteFilesRaw replaces the state file's files map with the
// given raw values, preserving the uploads/searches counters.
func stubWriteFilesRaw(t *testing.T, stateFile string, files map[string]json.RawMessage) {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	st["files"] = files
	out, _ := json.Marshal(st)
	if err := os.WriteFile(stateFile, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// stubSearches returns how many rt search calls the stub has
// served (its state file counts every call). One snapshotFolder
// over a small fixture costs exactly one call (single page).
func stubSearches(t *testing.T, stateFile string) int {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Searches int `json:"searches"`
	}
	_ = json.Unmarshal(data, &st)
	return st.Searches
}

func stubUploads(t *testing.T, stateFile string) int {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Uploads int `json:"uploads"`
	}
	_ = json.Unmarshal(data, &st)
	return st.Uploads
}

// stubUploadStarts counts how many uploads the stub has BEGUN
// (one line per upload in the JFROG_STUB_UPLOAD_START_FILE marker,
// appended before the stub's delay sleep). Unlike stubUploads —
// a completion count — this is the synchronization point for
// tests that must act while a specific transfer is in flight.
func stubUploadStarts(t *testing.T, startFile string) int {
	t.Helper()
	data, err := os.ReadFile(startFile)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// ---------- fixture: a sealed TYPE LAYER in a real store ----------

const testLayerRel = "DEMO-演示项目/DEMO-BATCH-001/正式版本"

// Layer fixture (0.8.0): three version folders (the upload units),
// one of them with a root-level scattered file (uploaded as part of
// the folder, §2), plus one file directly under the layer root that
// belongs to no folder and must never be uploaded.
var testFiles = map[string]string{
	"V1.2.0A/app.bin": "fake-app-binary\n",
	"V1.2.0A/散装.txt":  "folder-root-scattered\n",
	"V1.2.0B/说明.txt":  "虚构说明文件\n",
	"V1.2.0C/core.so": "fake-core-lib\n",
	"层根文件.txt":        "layer-root-scattered\n",
}

const folderFileCount = 4 // files inside version folders

type fixture struct {
	mgr      *Manager
	seals    *seal.Store
	root     string
	layerAbs string
	stateEnv string
}

// startLayer / startLayerBy are the test-side Start wrappers
// satisfying the H3 digest rule (0.8.2):
// since a start without plan_digest is refused, a test that does
// not set a digest gets the layer's current LIGHT-plan digest
// injected — the same fetch the folder-card buttons perform.
// Tests that set a digest explicitly (fresh or deliberately
// stale) pass through untouched; when the light plan itself
// fails (unsealed layer, …) the digest stays empty and Start
// surfaces the plan error, as the error-path tests expect.
func startLayer(t *testing.T, mgr *Manager, user, ip, rel string, opts LayerStartOptions) (*Task, bool, error) {
	t.Helper()
	if opts.PlanDigest == "" {
		if plan, err := mgr.PlanLayerLight(rel); err == nil {
			opts.PlanDigest = plan.PlanDigest
		}
	}
	return mgr.StartLayer(user, ip, rel, opts)
}

func startLayerBy(t *testing.T, mgr *Manager, op users.Operator, rel string, opts LayerStartOptions) (*Task, bool, error) {
	t.Helper()
	if opts.PlanDigest == "" {
		if plan, err := mgr.PlanLayerLight(rel); err == nil {
			opts.PlanDigest = plan.PlanDigest
		}
	}
	return mgr.StartLayerBy(op, rel, opts)
}

func buildLayerTree(t *testing.T, root string) string {
	t.Helper()
	layerAbs := filepath.Join(root, filepath.FromSlash(testLayerRel))
	for rel, content := range testFiles {
		p := filepath.Join(layerAbs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return layerAbs
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	stateFile := stubEnv(t)
	root := t.TempDir()
	layerAbs := buildLayerTree(t, root)
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatalf("seal layer fixture: %v", err)
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), cli, seals, st, "vr-test-repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.UploadBackoff = time.Millisecond
	if chk := mgr.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("stub self-check not available: %+v", chk)
	}
	return &fixture{mgr: mgr, seals: seals, root: root, layerAbs: layerAbs, stateEnv: stateFile}
}

// newFixtureBare builds the fixture pieces without sealing and
// without the availability assertion (for negative tests).
func newFixtureBare(t *testing.T) *fixture {
	t.Helper()
	stubEnv(t)
	root := t.TempDir()
	layerAbs := buildLayerTree(t, root)
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), cli, seals, st, "vr-test-repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.UploadBackoff = time.Millisecond
	return &fixture{mgr: mgr, seals: seals, root: root, layerAbs: layerAbs}
}

func waitTask(t *testing.T, mgr *Manager, id string, want ...string) *Task {
	t.Helper()
	// Avoid hardcoded wall-clock deadlines that flake under heavy parallel CPU load:
	// honor the test runner's deadline (minus a small safety margin) if set.
	deadline, hasDeadline := t.Deadline()
	if hasDeadline {
		deadline = deadline.Add(-2 * time.Second)
	}
	for !hasDeadline || time.Now().Before(deadline) {
		task, ok := mgr.Get(id)
		if !ok {
			t.Fatalf("task %s vanished", id)
		}
		for _, w := range want {
			if task.State == w {
				return task
			}
		}
		if terminal(task.State) {
			t.Fatalf("task reached terminal state %s (%s), waiting for %v", task.State, task.Message, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task %s did not reach %v in time", id, want)
	return nil
}

// layerManifestHashes parses the sealed layer manifest into
// "<folder>/<rel>" → sha256.
func layerManifestHashes(t *testing.T, fx *fixture) map[string]string {
	t.Helper()
	body, err := fx.seals.LayerManifestBody(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		parts := strings.SplitN(line, "  ", 2)
		out[parts[1]] = parts[0]
	}
	return out
}

func folderResult(t *testing.T, task *Task, name string) FolderResult {
	t.Helper()
	for _, fr := range task.Folders {
		if fr.Name == name {
			return fr
		}
	}
	t.Fatalf("task has no folder result %q: %+v", name, task.Folders)
	return FolderResult{}
}

// ---------- client-level tests ----------

func TestParseSearchOutputVariants(t *testing.T) {
	// v1 split form (repo/path/name + actual_sha256) and full form.
	out := `[
	  {"repo":"r1","path":"V1","name":"a.txt","actual_sha256":"AA"},
	  {"path":"r1/V1/sub/b.txt","sha256":"bb","type":"file"},
	  {"path":"r1/V1/sub","type":"folder"}
	]`
	files, nItems, err := ParseSearchOutput(out, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}
	// The item count includes the folder entry: pagination
	// advances by it (0.8.1).
	if nItems != 3 {
		t.Fatalf("items = %d, want 3 (2 files + 1 folder)", nItems)
	}
	if files[0].Path != "r1/V1/a.txt" || files[0].SHA256 != "aa" {
		t.Fatalf("split form parsed wrong: %+v", files[0])
	}
	if files[1].Path != "r1/V1/sub/b.txt" || files[1].SHA256 != "bb" {
		t.Fatalf("full form parsed wrong: %+v", files[1])
	}
	// Empty stdout is NOT an empty remote (0.8.1
	// addendum): the real CLI prints "[]" for an empty
	// result, so no output at all must fail as 无法判定. (This
	// expectation replaces the pre-decision one, which accepted
	// empty output as an empty set.)
	if _, _, err := ParseSearchOutput("", "r1"); err == nil {
		t.Fatal("empty output accepted as an empty remote set")
	}
	if files, _, err := ParseSearchOutput("[]", "r1"); err != nil || len(files) != 0 {
		t.Fatalf("empty array: %v %+v", err, files)
	}
}

func TestCheckV1Gate(t *testing.T) {
	if err := CheckV1("1.39.7"); err != nil {
		t.Fatalf("1.39.7 rejected: %v", err)
	}
	if err := CheckV1("2.52.0"); err == nil {
		t.Fatal("v2 CLI was accepted")
	}
}

func TestSelfCheckRejectsNonV1(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_VERSION", "2.52.0")
	fx := newFixtureBare(t)
	if chk := fx.mgr.CheckNow(context.Background()); chk.Available {
		t.Fatalf("non-v1 stub reported available: %+v", chk)
	}
	if _, _, err := startLayer(t, fx.mgr, "u", "127.0.0.1", testLayerRel, LayerStartOptions{}); err == nil {
		t.Fatal("task started despite non-v1 CLI")
	}
}
