package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstanceNames(t *testing.T) {
	root := t.TempDir()
	load := func(instance string) (*Config, Instance, error, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		body := "storage:\n  root: '" + root + "'\n  data_dir: '" + filepath.Join(t.TempDir(), "data") + "'\n  tmp_dir: '" + filepath.Join(t.TempDir(), "tmp") + "'\n" + instance
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p, true)
		in, ierr := LoadInstance(p)
		return c, in, err, ierr
	}
	for _, tc := range []struct{ yaml, service, site string }{
		{"", "VersionRelay", "版本中转站"},
		{"instance:\n  service_name: versionrelay\n", "VersionRelay", "版本中转站"},
		{"instance:\n  service_name: \"DemoRelay-2\"\n  site_name: \"示例产品中转站\"\n", "DemoRelay-2", "示例产品中转站"},
	} {
		c, in, err, ierr := load(tc.yaml)
		if err != nil || ierr != nil {
			t.Fatalf("%q: %v / %v", tc.yaml, err, ierr)
		}
		if c.Instance != in || in.ServiceName != tc.service || in.SiteName != tc.site {
			t.Errorf("%q: Load %+v, LoadInstance %+v", tc.yaml, c.Instance, in)
		}
	}
	for _, bad := range []string{`"has space"`, `"a&b"`, `"中文"`, `"9x"`, `"a%b"`} {
		if _, _, err, ierr := load("instance:\n  service_name: " + bad + "\n"); err == nil || ierr == nil {
			t.Errorf("service_name %s accepted", bad)
		}
	}
	if _, _, err, _ := load("instance:\n  site_name: \"" + strings.Repeat("长", 21) + "\"\n"); err == nil {
		t.Error("over-long site_name accepted")
	}
	if _, err := LoadInstance(filepath.Join(root, "none.yaml")); err == nil {
		t.Error("missing file accepted")
	}
}
