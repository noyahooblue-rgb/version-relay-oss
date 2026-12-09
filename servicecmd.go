package main

// Shared flag surface for install-service / uninstall-service
// (plan §8.4). The platform implementations live in
// service_windows.go (real, sc.exe-based) and service_unix.go
// (a clear "Windows only" refusal — the service target is Windows).

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ServiceName is the fixed Windows service name (§8.4).
const ServiceName = "VersionRelay"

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
}

func parseSvcFlags(cmd string, args []string, install bool) (svcOptions, int, bool) {
	fset := flag.NewFlagSet(cmd, flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	account := fset.String("account", DefaultServiceAccount, "服务运行账户（专用普通本地账户）")
	pwStdin := fset.Bool("password-stdin", false, "从标准输入读取服务账户密码（供脚本调用）")
	noAutostart := fset.Bool("no-autostart", false, "不设开机自启（改为手动启动）")
	noStart := fset.Bool("no-start", false, "安装后不立即启动自检")
	if err := fset.Parse(args); err != nil {
		return svcOptions{}, 2, false
	}
	o := svcOptions{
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

// bareAccount strips a leading ".\" (local machine) or "DOMAIN\"
// prefix, leaving the plain account name used by NetUserAdd / icacls.
func bareAccount(account string) string {
	if i := strings.LastIndex(account, `\`); i >= 0 {
		return account[i+1:]
	}
	return account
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

// localForm returns the account in the ".\name" form sc.exe expects
// for a local account (a DOMAIN\name input is passed through).
func localForm(account string) string {
	if strings.Contains(account, `\`) {
		return account
	}
	return `.\` + account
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
