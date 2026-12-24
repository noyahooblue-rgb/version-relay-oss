package main

// Shared flag surface for install-service / uninstall-service
// (plan §8.4). The platform implementations live in
// service_windows.go (real, sc.exe-based) and service_unix.go
// (a clear "Windows only" refusal — the service target is Windows).

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"version-relay/internal/config"
)

// DefaultServiceAccount is the dedicated ordinary local account the
// service runs as (Q2 定版: never LocalSystem).
const DefaultServiceAccount = `.\VersionRelaySvc`

type svcOptions struct {
	cfgPath     string
	explicit    bool
	account     string // as given, e.g. ".\VersionRelaySvc"
	pwStdin     bool
	noAutostart bool
	noStart     bool
	name        string // uninstall only: the service to remove, instead of asking the config
}

// serviceToRemove names the service uninstall-service deletes. It never
// guesses: with several installations on one machine the default name may
// belong to another product.
func serviceToRemove(o svcOptions) (string, error) {
	if o.name != "" {
		return o.name, nil
	}
	in, err := config.LoadInstance(o.cfgPath)
	if err != nil {
		return "", fmt.Errorf("不知道要卸载哪个服务，未做任何改动: %w\n  配置文件已经不在时，请用 -name <服务名> 指定（只装过一套时是 %s）", err, config.DefaultServiceName)
	}
	return in.ServiceName, nil
}

// serviceBinPath is the command line a service is registered with. Windows
// takes backslashes in it literally: Go's %q would double them.
func serviceBinPath(exe, cfg string) string {
	return `"` + exe + `" serve -config "` + cfg + `"`
}

// registeredExe takes the program out of a service's registered command line.
func registeredExe(cmdline string) string {
	cmdline = strings.TrimSpace(cmdline)
	if rest, ok := strings.CutPrefix(cmdline, `"`); ok {
		exe, _, _ := strings.Cut(rest, `"`)
		return exe
	}
	if i := strings.Index(strings.ToLower(cmdline), ".exe"); i >= 0 {
		return cmdline[:i+len(".exe")]
	}
	return cmdline
}

// uninstallGate refuses to stop or delete a service that another
// installation registered: a second configuration that still carries the
// first one's service name must not take the first one down. A service
// whose program is gone may be removed by naming it with -name.
func uninstallGate(service, cmdline, selfExe string, named bool) error {
	exe := registeredExe(cmdline)
	reg, err := os.Stat(filepath.Dir(exe))
	if err == nil {
		if self, serr := os.Stat(filepath.Dir(selfExe)); serr == nil && os.SameFile(reg, self) {
			return nil
		}
	}
	if _, xerr := os.Stat(exe); named && errors.Is(xerr, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("服务 %s 属于另一套安装，未做任何改动\n  它登记的程序: %s\n  当前程序: %s\n"+
		"  要卸载那一套，请到它的目录执行；要卸载本目录这一套，请检查配置里的 instance.service_name。\n"+
		"  那一套的程序确实已经不在时，用 -name %s 指定后再执行", service, exe, selfExe, service)
}

func parseSvcFlags(cmd string, args []string, install bool) (svcOptions, int, bool) {
	fset := flag.NewFlagSet(cmd, flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	account := fset.String("account", DefaultServiceAccount, "服务运行账户（专用普通本地账户）")
	pwStdin := fset.Bool("password-stdin", false, "从标准输入读取服务账户密码（供脚本调用）")
	noAutostart := fset.Bool("no-autostart", false, "不设开机自启（改为手动启动）")
	noStart := fset.Bool("no-start", false, "安装后不立即启动自检")
	var name string
	if !install {
		fset.StringVar(&name, "name", "", "要卸载的服务名（默认按配置文件 instance.service_name）")
	}
	if err := fset.Parse(args); err != nil {
		return svcOptions{}, 2, false
	}
	o := svcOptions{
		name:        name,
		cfgPath:     *cfgPath,
		explicit:    *cfgPath != "",
		account:     *account,
		pwStdin:     *pwStdin,
		noAutostart: *noAutostart,
		noStart:     *noStart,
	}
	if !install {
		o.noAutostart, o.noStart = false, true
	}
	if o.explicit {
		abs, err := filepath.Abs(o.cfgPath)
		if err == nil {
			o.cfgPath = abs
		}
	} else {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return svcOptions{}, 1, false
		}
		o.cfgPath = p
	}
	return o, 0, true
}

// existingAccountGate decides whether install-service may proceed
// when the service account ALREADY exists (M5 review,
// disposition D1). sc.exe create does not verify the password it is
// handed — a wrong one only surfaces at service start as error
// 1069 — so the operator's password is first verified against the
// existing account (on Windows via LogonUserW, see
// service_windows.go; verify is injected for tests). Outcomes:
//   - verified match          → proceed, both strings empty;
//   - verified mismatch       → block is the refusal message;
//   - verification impossible → proceed, warning explains why and
//     names the 1069 backstop at start verification.
func existingAccountGate(account string, verify func() (bool, error)) (block string, warning string) {
	ok, err := verify()
	switch {
	case err != nil:
		return "", fmt.Sprintf("无法当场校验服务账户 %s 的现有密码（%v），将继续安装；若密码不对，启动自检会以 1069 报错拦截", account, err)
	case !ok:
		return fmt.Sprintf("服务账户 %s 已存在，但本次输入的密码与该账户的现有密码不一致。"+
			"服务注册不会校验密码、错密码要到启动时才以 1069 暴露，故已中止安装："+
			"请改用该账户的原密码，或先删除该账户/重置其密码后重试", account), ""
	default:
		return "", ""
	}
}

func cmdInstallService(args []string) int {
	o, code, ok := parseSvcFlags("install-service", args, true)
	if !ok {
		return code
	}
	return runInstallService(o)
}

func cmdUninstallService(args []string) int {
	o, code, ok := parseSvcFlags("uninstall-service", args, false)
	if !ok {
		return code
	}
	return runUninstallService(o)
}
