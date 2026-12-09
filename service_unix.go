//go:build !windows

package main

// Non-Windows stub: the Windows service exists only on the Windows
// target machine (§8.4). Say so plainly instead of failing obscurely.

import (
	"fmt"
	"os"
)

func runInstallService(svcOptions) int {
	fmt.Fprintln(os.Stderr, "install-service 仅支持 Windows：本服务按方案只在 Windows 目标机上注册为服务；当前系统请直接用 serve 前台运行。")
	return 2
}

func runUninstallService(svcOptions) int {
	fmt.Fprintln(os.Stderr, "uninstall-service 仅支持 Windows：当前系统没有可卸载的 Windows 服务。")
	return 2
}

// runAsServiceIfNeeded never engages off Windows: there is no SCM,
// serve always runs in the foreground.
func runAsServiceIfNeeded(string, bool) (bool, int) { return false, 0 }
