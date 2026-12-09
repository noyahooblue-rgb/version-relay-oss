//go:build linux

package jfrog

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// readProcessWriteBytes returns the cumulative bytes written by pid via
// write/send syscalls (including TCP sockets and pipes) from /proc/<pid>/io.
func readProcessWriteBytes(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "wchar:"); ok {
			v, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err == nil && v >= 0 {
				return v, true
			}
		}
	}
	return 0, false
}
