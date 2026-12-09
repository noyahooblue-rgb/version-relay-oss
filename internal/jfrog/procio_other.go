//go:build !linux && !windows

package jfrog

func readProcessWriteBytes(pid int) (int64, bool) {
	return 0, false
}
