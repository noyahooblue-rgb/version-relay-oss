package web

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
)

// startWith starts the service on a data directory that holds one damaged file.
func startWith(t *testing.T, name string) error {
	t.Helper()
	root, dataDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, name), make([]byte, 256), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	body := fmt.Sprintf("server:\n  listen: \":0\"\nstorage:\n  root: %q\n  data_dir: %q\n", root, dataDir)
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-damaged")
	if err == nil {
		srv.Close()
	}
	return err
}

func TestServiceStartsWithADamagedSessionFile(t *testing.T) {
	if err := startWith(t, "sessions.json"); err != nil {
		t.Fatalf("a lost sign-in must not keep the service down: %v", err)
	}
}

func TestDamagedStateFileSaysWhatToDo(t *testing.T) {
	for _, name := range []string{"users.json", "api_tokens.json", "space.json", "filemeta.json", "access-policy.json"} {
		t.Run(name, func(t *testing.T) {
			err := startWith(t, name)
			if err == nil {
				t.Fatal("the service must not run without this file's content")
			}
			for _, want := range []string{name, "已损坏", "备份", "不要直接删除"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("no %q in: %v", want, err)
				}
			}
		})
	}
}

func TestFullDiskIsSaidInChinese(t *testing.T) {
	for _, words := range []string{
		"no space left on device",
		"There is not enough space on the disk.",
		"database or disk is full",
	} {
		got := defaultPathSanitizer.Sanitize("写入失败: " + words)
		if !strings.Contains(got, "服务器磁盘已满") || strings.Contains(got, words) {
			t.Errorf("%q became %q", words, got)
		}
	}
}
