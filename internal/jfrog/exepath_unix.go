//go:build !windows

package jfrog

import "os"

// statExecutable stats a configured executable path (unix names
// carry no extension convention, so the path is used as given).
func statExecutable(path string) (string, os.FileInfo, error) {
	fi, err := os.Stat(path)
	return path, fi, err
}
