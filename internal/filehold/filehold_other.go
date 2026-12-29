//go:build !windows

// Package filehold makes a file unreadable for a while, for tests: on
// Windows by opening it without sharing, as other programs do; elsewhere,
// where nothing of the kind exists, by a link that leads to itself.
package filehold

import (
	"os"
	"path/filepath"
)

// Hold keeps everyone else from opening p until release is called.
func Hold(p string) (release func(), err error) {
	aside := filepath.Join(filepath.Dir(filepath.Dir(p)), ".held-"+filepath.Base(p))
	if err := os.Rename(p, aside); err != nil {
		return nil, err
	}
	return func() { _ = os.Rename(aside, p) }, os.Symlink(p, p)
}
