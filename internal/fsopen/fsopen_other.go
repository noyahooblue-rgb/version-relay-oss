//go:build !windows

package fsopen

import "os"

func openFile(path string) (*os.File, error) { return os.Open(path) }
