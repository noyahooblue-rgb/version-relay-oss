//go:build windows

package jfrog

import (
	"os"
	"path/filepath"
)

// statExecutable stats a configured executable path. Windows carries
// the executable type in the file name and CreateProcess will not
// guess it, so an ops-provided cli_path that omits the extension
// ("C:\tools\jfrog") resolves to the sibling jfrog.exe when the bare
// path itself does not exist.
func statExecutable(path string) (string, os.FileInfo, error) {
	fi, err := os.Stat(path)
	if err == nil {
		return path, fi, nil
	}
	if filepath.Ext(path) == "" {
		if fi2, err2 := os.Stat(path + ".exe"); err2 == nil {
			return path + ".exe", fi2, nil
		}
	}
	return path, nil, err
}
