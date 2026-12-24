package main

import (
	"archive/zip"
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
)

func demoZip(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: n, NonUTF8: true})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(n))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPkgCheckCountsAndKeepsNamesPrivate(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Storage.Root, cfg.Storage.DataDir = filepath.Join(dir, "root"), filepath.Join(dir, "data")
	for _, d := range []string{cfg.Storage.Root, cfg.Storage.DataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(cfg.Storage.Root, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("DEMO-secret-good.zip", demoZip(t, "DEMO-inner-a", "lib/DEMO-inner-b.jar", "\xbc\xd7.txt"))
	put("DEMO-secret-odd.zip", demoZip(t, "DEMO-inner-a", "../DEMO-inner-c"))
	put("DEMO-secret-bad-name.zip", demoZip(t, "甲/DEMO-inner-a", "\xff\xff.txt"))
	put("DEMO-not-a-package.zip", []byte("text"))
	pkgs, broken, err := newestPackages(cfg.Storage.Root)
	if err != nil || len(pkgs) != 3 || broken != 1 {
		t.Fatalf("%v %v", pkgs, err)
	}
	var out bytes.Buffer
	bad, err := checkPackages(context.Background(), &out, cfg, pkgs)
	if err != nil || bad != 2 {
		t.Fatalf("bad %d err %v\n%s", bad, err, out.String())
	}
	for _, want := range []string{"列出 3 个文件，包里有 3 个；其中 lib 里的 jar 1 个", "列出 1 个文件，包里有 2 个", "读出的名字 1 个", "认不出的字符的名字 1 个", "路径不合法"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("缺 %q", want)
		}
	}
	if strings.Contains(out.String(), "DEMO") || strings.Contains(out.String(), "甲") {
		t.Error("输出里有名字")
	}
	if t.Failed() {
		t.Log(out.String())
	}
	n := 0
	_ = filepath.WalkDir(cfg.Storage.DataDir, func(string, fs.DirEntry, error) error { n++; return nil })
	if n != 1 {
		t.Error("数据目录里留下了东西")
	}
}
