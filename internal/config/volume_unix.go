//go:build !windows

package config

import "syscall"

// sameVolume compares the device ids of two existing paths.
func sameVolume(a, b string) bool {
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		return false
	}
	if err := syscall.Stat(b, &sb); err != nil {
		return false
	}
	return sa.Dev == sb.Dev
}
