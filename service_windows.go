//go:build windows

package main

// Windows implementation of install-service / uninstall-service
// (plan §8.4), built on sc.exe as the plan prescribes:
//
//   - the service runs as a DEDICATED ordinary local account (Q2 定版,
//     never LocalSystem); a missing account is created on the spot;
//   - SeServiceLogonRight ("作为服务登录") is granted explicitly via
//     the LSA API — without it an ordinary account's service dies
//     with error 1069, the classic pitfall;
//   - directory ACLs follow the §8.4 separation: program dir is
//     read+execute for the service account, data/tmp/storage get
//     Modify;
//   - crash-restart is configured with sc.exe failure;
//   - install ends with a real start + health-endpoint self-check.
//   - uninstall removes ONLY the service registration; data, storage
//     root and configuration are never touched (and it says so).

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"

	"version-relay/internal/config"
)

// --- small helpers -------------------------------------------------

func requireAdmin() error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return fmt.Errorf("检查管理员权限失败: %w", err)
	}
	defer tok.Close()
	if !tok.IsElevated() {
		return fmt.Errorf("需要管理员权限：请以管理员身份打开终端后重试（服务注册、建账户、授权都只能由管理员完成）")
	}
	return nil
}

// runTool runs a system tool and returns its combined output.
func runTool(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// scQueryState returns the numeric service state (1=stopped,
// 4=running) and the raw sc.exe query output. The output parsing
// lives in parseScQueryState (servicectrl.go) — see its comment for
// the TYPE-line trap that must not be reintroduced here.
func scQueryState(service string) (int, string, error) {
	out, err := runTool("sc.exe", "query", service)
	if err != nil {
		return 0, out, err
	}
	state, perr := parseScQueryState(out)
	if perr != nil {
		return 0, out, perr
	}
	return state, out, nil
}

// --- LSA: grant SeServiceLogonRight --------------------------------

type lsaUnicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

type lsaObjectAttributes struct {
	Length                   uint32
	RootDirectory            uintptr
	ObjectName               *lsaUnicodeString
	Attributes               uint32
	SecurityDescriptor       uintptr
	SecurityQualityOfService uintptr
}

var (
	advapi32                = syscall.NewLazyDLL("advapi32.dll")
	procLsaOpenPolicy       = advapi32.NewProc("LsaOpenPolicy")
	procLsaAddAccountRights = advapi32.NewProc("LsaAddAccountRights")
	procLsaClose            = advapi32.NewProc("LsaClose")
	procLsaNtStatusToWinErr = advapi32.NewProc("LsaNtStatusToWinError")
)

func lsaWinError(status uintptr) error {
	if status == 0 {
		return nil
	}
	code, _, _ := procLsaNtStatusToWinErr.Call(status)
	return syscall.Errno(code)
}

// grantServiceLogonRight adds SeServiceLogonRight to the account with
// the given SID via the local security policy (LSA).
func grantServiceLogonRight(sid *windows.SID) error {
	attrs := lsaObjectAttributes{Length: uint32(unsafe.Sizeof(lsaObjectAttributes{}))}
	var handle uintptr
	// POLICY_CREATE_ACCOUNT (0x10) | POLICY_LOOKUP_NAMES (0x800)
	status, _, _ := procLsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&attrs)), 0x810,
		uintptr(unsafe.Pointer(&handle)))
	if err := lsaWinError(status); err != nil {
		return fmt.Errorf("打开本地安全策略失败: %w", err)
	}
	defer procLsaClose.Call(handle)

	right, err := syscall.UTF16FromString("SeServiceLogonRight")
	if err != nil {
		return err
	}
	// UTF16FromString includes a trailing NUL; Length counts content
	// bytes only.
	us := lsaUnicodeString{
		Length:        uint16(2 * (len(right) - 1)),
		MaximumLength: uint16(2 * len(right)),
		Buffer:        &right[0],
	}
	status, _, _ = procLsaAddAccountRights.Call(handle,
		uintptr(unsafe.Pointer(sid)),
		uintptr(unsafe.Pointer(&us)), 1)
	if err := lsaWinError(status); err != nil {
		return fmt.Errorf("授予「作为服务登录」权利失败: %w", err)
	}
	return nil
}

// --- local account creation: NetUserAdd -----------------------------
//
// net.exe is NOT used to create the service account: for passwords
// longer than 14 characters it stops at an interactive
// "…Do you want to continue this operation? (Y/N)" prompt, which
// hangs an attended install and fails an unattended one outright
// (caught by the Windows CI service smoke, 2026-11-24 — and just as
// real on a target machine, where service-account passwords are
// routinely longer than 14 characters). NetUserAdd is a pure API
// call: any password length up to the Windows maximum (256) is
// accepted silently, and policy rejections come back as status
// codes that map to plain-language messages below.

var (
	netapi32       = syscall.NewLazyDLL("netapi32.dll")
	procNetUserAdd = netapi32.NewProc("NetUserAdd")
)

// USER_INFO_1 (level 1) for NetUserAdd.
type userInfo1 struct {
	Name        *uint16
	Password    *uint16
	PasswordAge uint32
	Priv        uint32
	HomeDir     *uint16
	Comment     *uint16
	Flags       uint32
	ScriptPath  *uint16
}

const (
	userPrivUser         = 1
	ufScript             = 0x0001
	ufNormalAccount      = 0x0200
	ufDontExpirePassword = 0x10000

	nerrUserExists       = 2224
	nerrPasswordTooShort = 2245 // also covers complexity/history policy rejections
	errorAccessDenied    = 5
	errorInvalidParam    = 87

	maxWindowsPasswordLen = 256
)

// netUserAddError turns a NET_API_STATUS into a plain-language
// Chinese message. Kept separate from the API call so it is unit
// testable without a Windows account database.
func netUserAddError(status, parmErr uint32) error {
	switch status {
	case errorAccessDenied:
		return fmt.Errorf("权限不足：创建本地账户需要管理员权限")
	case nerrUserExists:
		return fmt.Errorf("账户已存在（可能在安装开始后被他人创建），请重新执行安装")
	case nerrPasswordTooShort:
		return fmt.Errorf("密码不满足本机密码策略（太短、复杂度不够，或与近期用过的密码重复）：" +
			"请换一个更长、同时含大小写字母/数字/符号的密码后重试")
	case errorInvalidParam:
		return fmt.Errorf("提交给系统的账户参数无效（出错字段序号 %d）", parmErr)
	}
	return fmt.Errorf("系统返回错误码 %d", status)
}

// --- existing-account password verification: LogonUserW -------------
//
// When the service account already exists, install-service must not
// blindly hand the operator's password to sc.exe create: SCM
// registration does not check it, and a wrong password only fails
// at service start with error 1069 (disposition D1). LogonUserW
// proves the password against the account up front. The decision of
// what to do with the outcome lives in existingAccountGate
// (servicecmd.go); this is only the platform proof.

var procLogonUser = advapi32.NewProc("LogonUserW")

const (
	logon32LogonInteractive  = 2
	logon32LogonBatch        = 4
	logon32LogonService      = 5
	logon32ProviderDefault   = 0
	errorLogonFailure        = 1326 // ERROR_LOGON_FAILURE: credential rejected
	errorLogonTypeNotGranted = 1385 // ERROR_LOGON_TYPE_NOT_GRANTED
)

var errLogonUnverifiable = errors.New("该账户未被授予任何可用的登录类型")

// logonVerifier is the seam unit tests use to stand in for
// LogonUserW (which needs a real account database).
var logonVerifier = logonUserVerify

// logonUserVerify reports whether password is the EXISTING local
// account's current password. It tries the logon types in order of
// relevance (service, batch, interactive): a type the account has
// not been granted (1385) is not evidence about the password, so
// the next type is tried; a credential rejection (1326) is
// definitive. Success closes the token immediately — the logon is
// a proof, not a session. install-service grants
// SeServiceLogonRight before calling this (see runInstallService),
// so the SERVICE type is live in that flow; the 1385 fallthrough
// remains for races and later-revoked rights.
func logonUserVerify(account, password string) (bool, error) {
	userPtr, err := syscall.UTF16PtrFromString(account)
	if err != nil {
		return false, fmt.Errorf("账户名无效: %w", err)
	}
	domainPtr, err := syscall.UTF16PtrFromString(".")
	if err != nil {
		return false, err
	}
	pwPtr, err := syscall.UTF16PtrFromString(password)
	if err != nil {
		return false, fmt.Errorf("密码含系统不支持的字符: %w", err)
	}
	for _, logonType := range []uint32{logon32LogonService, logon32LogonBatch, logon32LogonInteractive} {
		var token windows.Token
		ret, _, callErr := procLogonUser.Call(
			uintptr(unsafe.Pointer(userPtr)),
			uintptr(unsafe.Pointer(domainPtr)),
			uintptr(unsafe.Pointer(pwPtr)),
			uintptr(logonType),
			uintptr(logon32ProviderDefault),
			uintptr(unsafe.Pointer(&token)))
		if ret != 0 {
			token.Close()
			return true, nil
		}
		errno, ok := callErr.(syscall.Errno)
		if !ok {
			return false, callErr
		}
		switch uint32(errno) {
		case errorLogonFailure:
			return false, nil
		case errorLogonTypeNotGranted:
			continue
		default:
			return false, fmt.Errorf("LogonUser 返回错误码 %d", uint32(errno))
		}
	}
	return false, errLogonUnverifiable
}

// createLocalUser creates the dedicated service account via
// NetUserAdd, flagged as a normal account whose password never
// expires (a service account expiring mid-run would take the
// service down with 1069 at the next start).
func createLocalUser(name, password string) error {
	if len([]rune(password)) > maxWindowsPasswordLen {
		return fmt.Errorf("密码过长：Windows 本地账户密码最多 %d 个字符", maxWindowsPasswordLen)
	}
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return fmt.Errorf("账户名无效: %w", err)
	}
	pwPtr, err := syscall.UTF16PtrFromString(password)
	if err != nil {
		return fmt.Errorf("密码含系统不支持的字符: %w", err)
	}
	commentPtr, err := syscall.UTF16PtrFromString("VersionRelay 服务运行账户")
	if err != nil {
		return err
	}
	info := userInfo1{
		Name:     namePtr,
		Password: pwPtr,
		Priv:     userPrivUser,
		Flags:    ufScript | ufNormalAccount | ufDontExpirePassword,
		Comment:  commentPtr,
	}
	var parmErr uint32
	status, _, _ := procNetUserAdd.Call(0, 1,
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Pointer(&parmErr)))
	if status != 0 {
		return netUserAddError(uint32(status), parmErr)
	}
	return nil
}

// --- install ---------------------------------------------------------

func runInstallService(o svcOptions) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "✗ "+format+"\n", a...)
		return 1
	}
	if err := requireAdmin(); err != nil {
		return fail("%v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail("定位可执行文件失败: %v", err)
	}
	exeAbs, err := filepath.Abs(exe)
	if err != nil {
		return fail("解析可执行文件路径失败: %v", err)
	}
	exeDir := filepath.Dir(exeAbs)

	// Layout validation first (§8.4): config must load, which checks
	// the storage root, data dir (outside root) and same-volume tmp.
	cfg, err := config.Load(o.cfgPath, o.explicit)
	if err != nil {
		return fail("配置校验未通过，未做任何安装动作: %v", err)
	}
	fmt.Printf("✓ 配置校验通过: %s（存储根 %s，数据目录 %s）\n", o.cfgPath, cfg.Storage.Root, cfg.Storage.DataDir)

	service := cfg.Instance.ServiceName
	if _, _, err := scQueryState(service); err == nil {
		return fail("服务 %s 已存在，未做任何改动。\n  要再装一套：在这一套的配置里把 instance.service_name 改成别的名字，再重试。\n  要重装原来那一套：到它的目录先执行 uninstall-service，再重试", service)
	}

	// Account: look it up, create it when missing.
	bare := bareAccount(o.account)
	sid, _, _, err := windows.LookupSID("", bare)
	creating := err != nil
	var password string
	if creating {
		fmt.Printf("服务账户 %s 不存在，将新建该本地账户。\n", o.account)
	}
	password, err = readNewPassword(o.pwStdin)
	if err != nil {
		return fail("读取服务账户密码失败: %v", err)
	}
	if password == "" {
		return fail("服务账户密码不能为空")
	}
	if creating {
		if err := createLocalUser(bare, password); err != nil {
			return fail("创建服务账户失败: %v", err)
		}
		fmt.Printf("✓ 已创建本地服务账户 %s（密码已设为永不过期）\n", o.account)
		sid, _, _, err = windows.LookupSID("", bare)
		if err != nil {
			return fail("新建账户后仍查不到该账户: %v", err)
		}
	}

	// SeServiceLogonRight — the make-or-break step for ordinary
	// accounts (missing right = service start error 1069). It runs
	// BEFORE the existing-account password proof below on purpose
	// (M5 recheck): logonUserVerify tries the SERVICE logon
	// type first, and that type only answers once this right has
	// been granted. Verifying first made a pre-existing account
	// that lacked the right answer 1385 on SERVICE and BATCH
	// alike, leaving only INTERACTIVE to prove the password — on
	// a hardened machine that proves nothing, the proof fell
	// through to 无法验明, and a wrong password stayed hidden
	// until the 1069 start failure D1 exists to prevent.
	if err := grantServiceLogonRight(sid); err != nil {
		fmt.Fprintf(os.Stderr, "✗ %v\n", err)
		fmt.Fprintln(os.Stderr, "  手工补救：以管理员打开 secpol.msc → 本地策略 → 用户权限分配 →「作为服务登录」，")
		fmt.Fprintf(os.Stderr, "  把 %s 加入后重新执行 install-service。未授予此权利前服务必然以 1069 登录失败。\n", o.account)
		return 1
	}
	fmt.Printf("✓ 已授予 %s「作为服务登录」权利（SeServiceLogonRight）\n", o.account)

	if !creating {
		// Existing account: prove the password NOW (disposition
		// D1) — sc.exe create below would accept a wrong one
		// silently and the service would only fail at start with
		// 1069. A verified mismatch aborts the install; an
		// impossible verification warns and lets the start
		// self-check remain the backstop. Running this after the
		// grant above changes nothing on an abort: the right stays
		// granted, which the account needs to run the service at
		// all, and a retry needs it again anyway.
		block, warning := existingAccountGate(o.account, func() (bool, error) {
			return logonVerifier(bare, password)
		})
		if block != "" {
			return fail("%s", block)
		}
		if warning != "" {
			fmt.Printf("⚠ %s\n", warning)
		} else {
			fmt.Printf("✓ 服务账户 %s 已存在，本次密码已当场验明与该账户现有密码一致\n", o.account)
		}
	}

	// Directory ACLs (§8.4 separation). A grant on a directory alone
	// only covers files created later, so the exe and the config file
	// get their own grants, and the data/tmp/storage trees are granted
	// recursively (/T) to cover everything already inside.
	type aclStep struct {
		path    string
		spec    string
		what    string
		recurse bool
	}
	aclSteps := []aclStep{
		{exeDir, ":(OI)(CI)RX", "程序目录（只读+执行）", false},
		{exeAbs, ":RX", "程序文件（只读+执行）", false},
		{o.cfgPath, ":RX", "配置文件（只读）", false},
		{cfg.Storage.DataDir, ":(OI)(CI)M", "服务数据目录（Modify）", true},
		{cfg.Storage.TmpDir, ":(OI)(CI)M", "上传临时目录（Modify）", true},
		{cfg.Storage.Root, ":(OI)(CI)M", "存储根（Modify）", true},
	}
	for _, s := range aclSteps {
		args := []string{s.path, "/grant", bare + s.spec}
		if s.recurse {
			args = append(args, "/T")
		}
		out, err := runTool("icacls", args...)
		if err != nil {
			return fail("设置 %s 的 ACL 失败: %v（%s）", s.what, err, out)
		}
	}
	fmt.Println("✓ 目录权限已按分离口径授予服务账户（程序只读、数据/存储可写）")

	// Register the service.
	startMode := "auto"
	if o.noAutostart {
		startMode = "demand"
	}
	binPath := fmt.Sprintf("%q serve -config %q", exeAbs, o.cfgPath)
	out, err := runTool("sc.exe", "create", service,
		"binPath=", binPath, "start=", startMode,
		"obj=", localForm(o.account), "password=", password,
		"DisplayName=", service)
	if err != nil {
		return fail("注册服务失败: %v（%s）", err, out)
	}
	fmt.Printf("✓ 服务 %s 已注册（启动方式: %s，运行账户: %s）\n", service, startMode, localForm(o.account))
	_, _ = runTool("sc.exe", "description", service, "VersionRelay "+cfg.Instance.SiteName+"（内网版本文件服务）")
	out, err = runTool("sc.exe", "failure", service,
		"reset=", "86400", "actions=", "restart/60000/restart/60000/restart/120000")
	if err != nil {
		fmt.Printf("⚠ 配置崩溃自动重启失败（服务本身已注册，可稍后手工执行 sc.exe failure）: %v（%s）\n", err, out)
	} else {
		fmt.Println("✓ 已配置崩溃自动重启（1 分钟后重启，连续失败递增至 2 分钟，24 小时重置计数）")
	}

	// Register the Windows event-log source so service-mode startup
	// failures are diagnosable in Event Viewer (the service has no
	// console). Best effort: the data-dir service log still works
	// without it. Skip when the source already exists (re-install).
	if elog, err := eventlog.Open(service); err == nil {
		elog.Close()
	} else if err := eventlog.InstallAsEventCreate(service,
		eventlog.Error|eventlog.Warning|eventlog.Info); err != nil {
		fmt.Printf("⚠ 注册事件日志源失败（不影响服务运行）: %v\n", err)
	} else {
		fmt.Println("✓ 已注册 Windows 事件日志源（服务启动失败时可在事件查看器中看到原因）")
	}

	if o.noStart {
		fmt.Println("安装完成（按 -no-start 跳过启动自检）。手工启动: sc.exe start " + service)
		return 0
	}
	return startAndVerify(cfg)
}

// startAndVerify starts the service and verifies the start in TWO
// separate stages, each with its own polling window, verdict and
// message — stage (a) judges the SCM state only, stage (b) judges
// the health endpoint only, so a failure names the stage that
// actually failed:
//
//	(a) SCM state reaches RUNNING. The window is 45s, aligned with
//	    the service's own start budget: the handler asks the SCM for
//	    a 30s WaitHint (serve_windows.go) because web.New includes a
//	    bounded JFrog self-check (≤15s) before the listener opens.
//	(b) Health endpoint answers 200, polled for a further 20s after
//	    RUNNING is confirmed (listener readiness, not a one-shot).
func startAndVerify(cfg *config.Config) int {
	service := cfg.Instance.ServiceName
	out, err := runTool("sc.exe", "start", service)
	if err != nil {
		// Not fatal by itself: "already starting/running" also lands
		// here. The state poll below is the judge.
		fmt.Printf("⚠ sc.exe start 返回错误（%v: %s），继续以服务状态轮询为准。\n", err, out)
	}

	// Stage (a): SCM state.
	stateDeadline := time.Now().Add(45 * time.Second)
	lastState := -1
	var lastQuery string
	for {
		state, q, qerr := scQueryState(service)
		lastQuery = q
		if qerr == nil {
			lastState = state
			if state == scStateRunning {
				break
			}
			if state == scStateStopped {
				fmt.Fprintf(os.Stderr, "✗ 服务启动后又停下了（状态回到 STOPPED）。sc query 输出:\n%s\n", lastQuery)
				printStartFailureHints()
				return 1
			}
		}
		if time.Now().After(stateDeadline) {
			fmt.Fprintf(os.Stderr, "✗ 服务在 45 秒内未进入运行状态（最后解析到的状态码: %d）。sc query 输出:\n%s\n", lastState, lastQuery)
			printStartFailureHints()
			return 1
		}
		time.Sleep(500 * time.Millisecond)
	}
	fmt.Println("✓ 服务状态已确认 RUNNING")

	// Stage (b): health endpoint self-check, own polling window.
	// The probe targets our own service on loopback, so the
	// transport's proxy is disabled explicitly (disposition D19):
	// the cloned default would otherwise honor HTTP(S)_PROXY env
	// vars — loopback targets are exempt in practice, but a false
	// negative here reports a healthy service as broken, so the
	// exemption is not left to chance. A bare 200 is not enough
	// either (disposition D21): the body must carry the endpoint's
	// exact shape, or whatever squats on the port would pass.
	host, port, err := net.SplitHostPort(cfg.Server.Listen)
	if err != nil {
		host, port = "", cfg.Server.Listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "http"
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if cfg.Server.TLSCertFile != "" {
		scheme = "https"
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // localhost self-check only
	}
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}
	url := fmt.Sprintf("%s://%s/api/health", scheme, net.JoinHostPort(host, port))
	healthDeadline := time.Now().Add(20 * time.Second)
	lastHealth := "尚未尝试"
	for {
		resp, gerr := client.Get(url)
		if gerr == nil {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && rerr == nil && healthBodyOK(string(body)) {
				fmt.Printf("✓ 健康检查通过: %s（响应体已验明为本服务）\n", url)
				break
			}
			if resp.StatusCode != http.StatusOK {
				lastHealth = "HTTP " + resp.Status
			} else {
				lastHealth = "HTTP 200 但响应体不是本服务的健康响应（监听端口可能被其他程序占用）"
			}
		} else {
			lastHealth = gerr.Error()
		}
		if time.Now().After(healthDeadline) {
			fmt.Fprintf(os.Stderr, "✗ 服务已 RUNNING，但健康端点 %s 在 20 秒内未通过健康检查（最后一次结果: %s），请查看数据目录 logs 下的服务日志。\n", url, lastHealth)
			return 1
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Stage (c): anti-flash-crash re-check (disposition D23). The
	// service answered health — give any delayed crash a beat, then
	// confirm via SCM that it is STILL running before the install
	// is declared a success.
	time.Sleep(time.Second)
	state, q, qerr := scQueryState(service)
	if qerr != nil || state != scStateRunning {
		fmt.Fprintf(os.Stderr, "✗ 健康检查通过，但复查时服务已不在 RUNNING 状态（疑似启动后闪退）。sc query 输出:\n%s\n", q)
		printStartFailureHints()
		return 1
	}
	fmt.Printf("安装完成，服务 %s 正在运行。\n", service)
	return 0
}

func printStartFailureHints() {
	fmt.Fprintln(os.Stderr, "  常见原因: SERVICE_EXIT_CODE 1069 = 服务账户密码错误或未授予「作为服务登录」；")
	fmt.Fprintln(os.Stderr, "  端口被占用时服务会记录到数据目录 logs 下的日志；也可先以前台方式 version-relay.exe serve 复现报错。")
}

// --- uninstall -------------------------------------------------------

// serviceCommandLine returns the command line the service is registered with.
func serviceCommandLine(service string) (string, error) {
	m, err := mgr.Connect()
	if err != nil {
		return "", err
	}
	defer m.Disconnect()
	h, err := m.OpenService(service)
	if err != nil {
		return "", err
	}
	defer h.Close()
	c, err := h.Config()
	if err != nil {
		return "", err
	}
	return c.BinaryPathName, nil
}

func runUninstallService(o svcOptions) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "✗ "+format+"\n", a...)
		return 1
	}
	if err := requireAdmin(); err != nil {
		return fail("%v", err)
	}
	service, err := serviceToRemove(o)
	if err != nil {
		return fail("%v", err)
	}
	if _, _, err := scQueryState(service); err != nil {
		fmt.Printf("服务 %s 未安装，无需卸载。\n", service)
		printUninstallScope()
		return 0
	}
	cmdline, err := serviceCommandLine(service)
	if err != nil {
		return fail("查不到服务 %s 属于哪一套安装，未做任何改动: %v", service, err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail("定位可执行文件失败: %v", err)
	}
	if err := uninstallGate(service, cmdline, exe, o.name != ""); err != nil {
		return fail("%v", err)
	}
	_, _ = runTool("sc.exe", "stop", service)
	// 30s covers the handler's 20s StopPending WaitHint (HTTP drain
	// is capped at 10s) with margin, so the delete below does not
	// race a still-draining process.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		state, _, err := scQueryState(service)
		if err != nil || state == scStateStopped {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	out, err := runTool("sc.exe", "delete", service)
	if err != nil {
		return fail("删除服务注册失败: %v（%s）", err, out)
	}
	fmt.Printf("✓ 服务 %s 的注册已删除。\n", service)
	// Remove the event-log source registered at install time; the
	// log files in the data directory are data and stay untouched.
	_ = eventlog.Remove(service)
	printUninstallScope()
	return 0
}

func printUninstallScope() {
	fmt.Println("说明: 卸载只删除 Windows 服务注册，未触碰以下任何内容——")
	fmt.Println("  配置文件 version-relay.yaml、服务数据目录（账号/会话/封版状态/日志/回收区）、")
	fmt.Println("  存储根内的全部版本文件、JFrog CLI 自身配置。如需清理数据，请看运维手册")
	fmt.Println("  「卸载与迁移」一节，或先用 cleanup 子命令预演待清理的旧版本。")
}

// bareAccount strips a leading ".\" (local machine) or "DOMAIN\"
// prefix, leaving the plain account name used by NetUserAdd / icacls.
func bareAccount(account string) string {
	if i := strings.LastIndex(account, `\`); i >= 0 {
		return account[i+1:]
	}
	return account
}

// localForm returns the account in the ".\name" form sc.exe expects
// for a local account (a DOMAIN\name input is passed through).
func localForm(account string) string {
	if strings.Contains(account, `\`) {
		return account
	}
	return `.\` + account
}
