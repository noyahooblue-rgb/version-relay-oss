//go:build windows

package config

import (
	"path/filepath"
	"strings"
)

// sameVolume compares volume names (drive letter or UNC share).
func sameVolume(a, b string) bool {
	return strings.EqualFold(filepath.VolumeName(a), filepath.VolumeName(b))
}
