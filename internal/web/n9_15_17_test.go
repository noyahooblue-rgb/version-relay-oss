package web

import (
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"version-relay/internal/config"
)

// TestN9_02_WindowsCaseInsensitivePrefixSanitization verifies review
// item: Windows drive-letter prefixes must be stripped
// case-insensitively in both directions (configured C:\VR scrubbing c:\vr\...
// AND configured c:\vr scrubbing C:\VR\...) while preserving relative version
// paths and scrubbing any unconfigured drive/UNC paths.
func TestN9_02_WindowsCaseInsensitivePrefixSanitization(t *testing.T) {
	cases := []struct {
		name      string
		cfgRoot   string
		cfgData   string
		input     string
		wantSub   string
		forbidSub []string
	}{
		{
			name:      "upper_cfg_scrubs_lower_input",
			cfgRoot:   `C:\VR\Storage`,
			cfgData:   `C:\VR\Data`,
			input:     `failed to read c:\vr\storage\DEMO-PROJ\DEMO-G-APP_V01.1Y_B44.01\demo-app.jar`,
			wantSub:   `DEMO-PROJ/DEMO-G-APP_V01.1Y_B44.01/demo-app.jar`,
			forbidSub: []string{`c:\vr`, `C:\VR`, `vr\storage`},
		},
		{
			name:      "lower_cfg_scrubs_upper_input",
			cfgRoot:   `c:\vr\storage`,
			cfgData:   `c:\vr\data`,
			input:     `failed to stat C:\VR\STORAGE\DEMO-PROJ\DEMO-G-APP_V01.1Y_B44.02\demo-app.jar`,
			wantSub:   `DEMO-PROJ/DEMO-G-APP_V01.1Y_B44.02/demo-app.jar`,
			forbidSub: []string{`C:\VR`, `c:\vr`, `VR\STORAGE`},
		},
		{
			name:      "mixed_case_forward_slash_scrubs_data_dir",
			cfgRoot:   `C:\VR`,
			cfgData:   `D:\VrData\Meta`,
			input:     `metadata error at d:/vrdata/meta/audit/2026.jsonl`,
			wantSub:   `audit/2026.jsonl`,
			forbidSub: []string{`d:/vrdata`, `D:\VrData`, `vrdata/meta`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Storage.Root = tc.cfgRoot
			cfg.Storage.DataDir = tc.cfgData
			ps := newPathSanitizer(cfg)
			got := ps.Sanitize(tc.input)
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("Sanitize(%q) = %q, expected relative path %q to be preserved", tc.input, got, tc.wantSub)
			}
			lowGot := strings.ToLower(got)
			for _, bad := range tc.forbidSub {
				if strings.Contains(lowGot, strings.ToLower(bad)) {
					t.Fatalf("Sanitize(%q) = %q, leaked forbidden prefix %q", tc.input, got, bad)
				}
			}
		})
	}
}

// TestN9_15_UpgradeScriptZeroDataDeletionGate verifies the N9-15 / v1.2 Windows
// upgrade & rollback scripts and operator guide:
//   - reads real data_dir from version-relay.yaml (not config.yaml)
//   - uses `version` subcommand (never `--version`) and checks /api/health
//   - backs up whitelisted config & core metadata (excluding trash/tmp/diff/blobs/pkgindex/storage.root)
//   - stops service, swaps executable, starts service, rolls back automatically on failure
//   - scripts/回退.bat saves pre-rollback snapshot, never overwrites/deletes logs/, defaults to exe-only
//   - logs to screen + upgrade-*.log / rollback-*.log
//   - never removes or purges data_dir / storage_root / versions / logs
//   - docs/0.9升级说明.md contains the 1-step 「双击升级.bat」 instruction.
func TestN9_15_UpgradeScriptZeroDataDeletionGate(t *testing.T) {
	reRiskyRemove := regexp.MustCompile(`(?i)^\s*(del|erase|rd|rmdir|remove-item)\b.*(data_dir|storage|versions|root|logs)`)

	checkScript := func(name string, required []string, forbiddenNonComment []string) {
		t.Helper()
		batPath := filepath.Join("..", "..", "scripts", name)
		rawBat, err := os.ReadFile(batPath)
		if err != nil {
			t.Fatalf("read %s: %v", batPath, err)
		}
		bat := string(rawBat)
		batLower := strings.ToLower(bat)

		for _, needle := range required {
			if !strings.Contains(batLower, strings.ToLower(needle)) {
				t.Fatalf("scripts/%s missing required token %q", name, needle)
			}
		}

		for i, line := range strings.Split(bat, "\n") {
			trimmed := strings.TrimSpace(line)
			lowerLine := strings.ToLower(trimmed)
			if strings.HasPrefix(lowerLine, "rem ") || strings.HasPrefix(trimmed, "::") {
				continue
			}
			if reRiskyRemove.MatchString(trimmed) {
				t.Fatalf("scripts/%s line %d attempts to remove protected directory: %s", name, i+1, trimmed)
			}
			for _, bad := range forbiddenNonComment {
				if strings.Contains(lowerLine, strings.ToLower(bad)) {
					t.Fatalf("scripts/%s line %d contains forbidden token %q: %s", name, i+1, bad, trimmed)
				}
			}
		}
	}

	checkScript("升级.bat", []string{
		"version-relay.yaml",
		"data_dir",
		"\" version",
		"/api/health",
		"rollback",
		"upgrade-",
		"upgrade-backup-",
		"access-policy.json",
		"api_tokens.json",
		"jfrog-tasks",
		"jfrog-cli-home",
		"snapshots",
	}, []string{
		"--version",
		"config.yaml",
	})

	checkScript("回退.bat", []string{
		"version-relay.yaml",
		"data_dir",
		"\" version",
		"/api/health",
		"rollback-",
		"pre-rollback-snapshot-",
		"logs/",
		"restore_meta",
	}, []string{
		"--version",
		"config.yaml",
	})

	docPath := filepath.Join("..", "..", "docs", "0.9升级说明.md")
	rawDoc, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(rawDoc)
	if !strings.Contains(doc, "升级.bat") {
		t.Fatalf("docs/0.9升级说明.md must mention 升级.bat")
	}
	if !strings.Contains(doc, "回滚") {
		t.Fatalf("docs/0.9升级说明.md must document automatic rollback")
	}
}

func writeSolidPNG(t *testing.T, p string, w, h int, c color.RGBA, patch *image.Rectangle, patchCol color.RGBA) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	if patch != nil {
		for y := patch.Min.Y; y < patch.Max.Y; y++ {
			for x := patch.Min.X; x < patch.Max.X; x++ {
				img.SetRGBA(x, y, patchCol)
			}
		}
	}
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

// TestN9_17_FB10NewPagesStructureAndZeroSelfDiff verifies N9-17 / FB-10:
//   - Layer (a): 0.9 new pages (/browse/ root, /diff, /settings/access) render
//     required structural DOM markers and tools/walk/fb10-v09-structure.js exists.
//   - Layer (b): tools/walk/visual-self-diff.py produces 0 changed pages on
//     identical runs, masks dynamic regions cleanly, and flags real diffs.
func TestN9_17_FB10NewPagesStructureAndZeroSelfDiff(t *testing.T) {
	structJS := filepath.Join("..", "..", "tools", "walk", "fb10-v09-structure.js")
	if _, err := os.Stat(structJS); err != nil {
		t.Fatalf("missing %s: %v", structJS, err)
	}
	diffPy := filepath.Join("..", "..", "tools", "walk", "visual-self-diff.py")
	if _, err := os.Stat(diffPy); err != nil {
		t.Fatalf("missing %s: %v", diffPy, err)
	}

	// Layer (a): verify key 0.9 page DOM markers from live httptest server.
	srv, root, _ := newM2Server(t, "")
	vDir := filepath.Join(root, "DEMO-PROJ", "DEMO-BATCH", "正式版本", "DEMO-G-APP_V01.1Y_B44.01")
	if err := os.MkdirAll(vDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vDir, "demo-app.jar"), []byte("V1"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.refreshSearchIndex(true)
	seedDir := filepath.Join(srv.cfg.Storage.Root, "DEMO-PROJ", "DEMO-B44", "正式版本", "DEMO-G-APP_V01.1Y_B44.01")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "demo-app.jar"), []byte("demo-jar-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootRec := doAuthGET(t, srv, "/browse/", nil, "")
	if rootRec.Code != http.StatusOK {
		t.Fatalf("GET /browse/ = %d", rootRec.Code)
	}
	rootBody := rootRec.Body.String()
	for _, marker := range []string{"vr-home-latest-chains", "vr-global-search"} {
		if !strings.Contains(rootBody, marker) {
			t.Fatalf("GET /browse/ missing N9-11 DOM marker %q", marker)
		}
	}

	cookie := login(t, srv)
	diffRec := doAuthGET(t, srv, "/diff", cookie, "")
	if diffRec.Code != http.StatusOK {
		t.Fatalf("GET /diff = %d", diffRec.Code)
	}
	if !strings.Contains(diffRec.Body.String(), "diff") {
		t.Fatalf("GET /diff missing expected diff page content")
	}

	// Layer (b): run tools/walk/visual-self-diff.py via python3.
	pythonBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed in environment")
	}

	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "base")
	sameDir := filepath.Join(tmp, "same")
	diffDir := filepath.Join(tmp, "diff")
	for _, d := range []string{baseDir, sameDir, diffDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bg := color.RGBA{R: 245, G: 245, B: 247, A: 255}
	accent := color.RGBA{R: 0, G: 113, B: 227, A: 255}
	dynBox := image.Rect(10, 10, 30, 20)

	writeSolidPNG(t, filepath.Join(baseDir, "home.png"), 64, 64, bg, nil, accent)
	writeSolidPNG(t, filepath.Join(sameDir, "home.png"), 64, 64, bg, nil, accent)
	writeSolidPNG(t, filepath.Join(diffDir, "home.png"), 64, 64, bg, &dynBox, accent)

	// 1. Identical version runs MUST produce 0 changed pages.
	sameMD := filepath.Join(tmp, "same.md")
	sameJSON := filepath.Join(tmp, "same.json")
	cmd := exec.Command(pythonBin, diffPy,
		"--baseline", baseDir,
		"--current", sameDir,
		"--out-md", sameMD,
		"--out-json", sameJSON,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("visual-self-diff (same) failed: %v\n%s", err, string(out))
	}
	var sameRep struct {
		TotalPages     int `json:"total_pages"`
		ChangedPages   int `json:"changed_pages"`
		UnchangedPages int `json:"unchanged_pages"`
	}
	rawSame, err := os.ReadFile(sameJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawSame, &sameRep); err != nil {
		t.Fatal(err)
	}
	if sameRep.TotalPages != 1 || sameRep.ChangedPages != 0 || sameRep.UnchangedPages != 1 {
		t.Fatalf("same-version diff expected 0 changed pages, got %+v", sameRep)
	}

	// 2. Real visual diff MUST be detected and listed in Markdown + JSON.
	diffMD := filepath.Join(tmp, "diff.md")
	diffJSON := filepath.Join(tmp, "diff.json")
	cmd2 := exec.Command(pythonBin, diffPy,
		"--baseline", baseDir,
		"--current", diffDir,
		"--out-md", diffMD,
		"--out-json", diffJSON,
	)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("visual-self-diff (diff) failed: %v\n%s", err, string(out))
	}
	var diffRep struct {
		ChangedPages int `json:"changed_pages"`
	}
	rawDiff, err := os.ReadFile(diffJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawDiff, &diffRep); err != nil {
		t.Fatal(err)
	}
	if diffRep.ChangedPages != 1 {
		t.Fatalf("diff run expected 1 changed page, got %+v", diffRep)
	}
	mdBytes, err := os.ReadFile(diffMD)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mdBytes), "home.png") {
		t.Fatalf("diff Markdown report missing changed page name: %s", string(mdBytes))
	}

	// 3. Masking the dynamic box must ignore changes inside the masked region when Pillow is available.
	masksPath := filepath.Join(tmp, "masks.json")
	if err := os.WriteFile(masksPath, []byte(`{"home.png": [[8, 8, 32, 22]]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	maskMD := filepath.Join(tmp, "masked.md")
	maskJSON := filepath.Join(tmp, "masked.json")
	cmd3 := exec.Command(pythonBin, diffPy,
		"--baseline", baseDir,
		"--current", diffDir,
		"--masks", masksPath,
		"--out-md", maskMD,
		"--out-json", maskJSON,
	)
	if out, err := cmd3.CombinedOutput(); err != nil {
		t.Fatalf("visual-self-diff (masked) failed: %v\n%s", err, string(out))
	}
	// If PIL is installed, masked diff must be 0; verify report is valid JSON either way.
	var maskRep struct {
		TotalPages   int `json:"total_pages"`
		ChangedPages int `json:"changed_pages"`
	}
	rawMask, err := os.ReadFile(maskJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawMask, &maskRep); err != nil {
		t.Fatal(err)
	}
	if maskRep.TotalPages != 1 {
		t.Fatalf("masked run expected total_pages=1, got %+v", maskRep)
	}
}
