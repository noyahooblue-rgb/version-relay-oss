//go:build !windows

package seal

import "os"

// openForSeal: no mandatory share modes outside Windows; the change
// time comparison of the second pass covers writes during hashing.
func openForSeal(path string) (*os.File, error) { return os.Open(path) }
