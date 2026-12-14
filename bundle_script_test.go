package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuildRC6BundleScriptLayout verifies the three rc6 pre-packaging fixes
// required for scripts/build-rc6-bundle.ps1 (b8w7qjwc #508 items A1-A3):
//   - A1: ldflags sets main.Version (capital V, matching main.go:25), not main.version
//   - A2: jfrog.exe is placed under tools\jfrog\jfrog.exe (matching client.go & package-check.sh)
//   - A3: 升级.bat and 回退.bat are placed at the bundle root ($stage\), matching %~dp0 deployment root
func TestBuildRC6BundleScriptLayout(t *testing.T) {
	scriptPath := filepath.Join("scripts", "build-rc6-bundle.ps1")
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read %s: %v", scriptPath, err)
	}
	// P1: Windows PowerShell 5.1 decodes BOM-less UTF-8 .ps1 files using the
	// system ANSI code page (CP936 on Chinese Windows), garbling 升级.bat/回退.bat.
	if len(raw) < 3 || raw[0] != 0xEF || raw[1] != 0xBB || raw[2] != 0xBF {
		prefix := raw
		if len(prefix) > 3 {
			prefix = prefix[:3]
		}
		t.Errorf("P1: scripts/build-rc6-bundle.ps1 must start with UTF-8 BOM (EF BB BF), got % X", prefix)
	}
	content := string(raw)

	// A1: main.Version (not main.version)
	if strings.Contains(content, "main.version=") {
		t.Errorf("A1: build-rc6-bundle.ps1 still uses lowercase main.version=; must use main.Version=")
	}
	if !strings.Contains(content, "-X main.Version=$Version") {
		t.Errorf("A1: build-rc6-bundle.ps1 missing -X main.Version=$Version")
	}

	// A2: tools\jfrog\jfrog.exe (not tools\jfrog.exe)
	if strings.Contains(content, `$stage\tools\jfrog.exe`) {
		t.Errorf("A2: build-rc6-bundle.ps1 still copies jfrog.exe to $stage\\tools\\jfrog.exe; must be $stage\\tools\\jfrog\\jfrog.exe")
	}
	if !strings.Contains(content, `$stage\tools\jfrog\jfrog.exe`) {
		t.Errorf("A2: build-rc6-bundle.ps1 missing $stage\\tools\\jfrog\\jfrog.exe destination")
	}

	// A3: 升级.bat / 回退.bat at bundle root ($stage\), not $stage\scripts\
	if strings.Contains(content, `Copy-Item "$repoRoot\scripts\升级.bat" "$stage\scripts\"`) {
		t.Errorf("A3: 升级.bat is still copied into $stage\\scripts\\; must be at bundle root $stage\\")
	}
	if strings.Contains(content, `Copy-Item "$repoRoot\scripts\回退.bat" "$stage\scripts\"`) {
		t.Errorf("A3: 回退.bat is still copied into $stage\\scripts\\; must be at bundle root $stage\\")
	}
	if !strings.Contains(content, `Copy-Item "$repoRoot\scripts\升级.bat" "$stage\升级.bat"`) {
		t.Errorf("A3: build-rc6-bundle.ps1 missing root copy for 升级.bat")
	}
	if !strings.Contains(content, `Copy-Item "$repoRoot\scripts\回退.bat" "$stage\回退.bat"`) {
		t.Errorf("A3: build-rc6-bundle.ps1 missing root copy for 回退.bat")
	}
}
