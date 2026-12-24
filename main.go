// VersionRelay（版本中转站）— single-executable file relay service.
//
// Subcommand framework (plan §2): serve / version live since M1; the
// account subcommands (useradd/passwd/userdel/userlist/userdisable/
// userenable/userunlock) are implemented in M2 (usercmd.go); jfrog-ping
// in M4; install-service / uninstall-service / cleanup in M5
// (servicecmd.go, service_windows.go, cleanupcmd.go).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/helpdoc"
	"version-relay/internal/jfrog"
	"version-relay/internal/web"
)

// Version is the build version string reported by /api/health, `version` subcommand, and the UI.
// Injected at build time via -ldflags "-X main.Version=<tag>" (defaults to "dev").
var Version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// D30: switch the console to UTF-8 (input AND output) before
	// anything prints or prompts — on a default CP936 console the
	// Chinese output garbles and, worse, typed Chinese answers
	// (cleanup's 「包括封版」 confirmation) can never match their
	// UTF-8 literals. No-op without a console / off Windows. The
	// restore runs at exit: the code pages belong to the host
	// console window and Windows does not reset them when the
	// process ends, so leaving UTF-8 behind would garble the
	// operator's other (GBK) tools in the same window.
	restoreConsole := initConsoleCodePage()
	defer restoreConsole()
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
		args = args[1:]
	}
	switch cmd {
	case "serve":
		return cmdServe(args)
	case "version":
		fmt.Printf("version-relay %s\n", Version)
		if helpdoc.CheckAssets() != nil {
			fmt.Fprintln(os.Stderr, "注意：帮助页的图片和 PDF 不齐，这不是正式包（用 scripts/build-release.sh 打包）")
		}
		return 0
	case "useradd":
		return cmdUserAdd(args)
	case "passwd":
		return cmdPasswd(args)
	case "userdel", "userdisable", "userenable", "userunlock":
		return cmdUserSimple(cmd, args)
	case "userlist":
		return cmdUserList(args)
	case "user":
		return cmdUser(args)
	case "jfrog-ping":
		return cmdJFrogPing(args)
	case "jfrog-target":
		return cmdJFrogTarget(args)
	case "install-service":
		return cmdInstallService(args)
	case "uninstall-service":
		return cmdUninstallService(args)
	case "cleanup":
		return cmdCleanup(args)
	case "export-legacy":
		return cmdExportLegacy(args)
	case "diff-fsck":
		return cmdDiffFsck(args)
	case "pkgcheck":
		return cmdPkgCheck(args)
	case "help", "-h", "--help":
		usage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n\n", cmd)
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `VersionRelay 版本中转站 %s

用法: version-relay [子命令] [参数]

子命令:
  serve [-config <路径>]   启动服务（默认子命令；默认读 exe 同目录的 version-relay.yaml）
  version                  打印版本号
  useradd [--password-stdin] <用户名>   新建上传人账号（交互式输入密码两次）
  passwd [--password-stdin] <用户名>    重置密码（该用户全部会话随之失效）
  userdel <用户名>         删除账号
  userdisable <用户名>     禁用账号（其全部会话随之失效）
  userenable <用户名>      解除禁用
  userunlock <用户名>      解除登录失败锁定
  userlist                 列出账号（不含任何密码信息）
  user list                列出账号（姓名/角色/状态/最近登录，§13.7）
  user role <用户名> <admin|manager>   改角色（admin=系统管理员）
  user name <用户名> <姓名>            改姓名
  user unlock|enable|disable <用户名>  解锁 / 启用 / 禁用账号
  jfrog-ping [-config <路径>]  JFrog 连通性/认证/版本自检（用 JFrog CLI 自身配置，§7.5）
  jfrog-target show [-config <路径>]   查看 JFrog 目标路径模板（默认/正式覆盖/功能覆盖）与上次修改人/时间/来源
  jfrog-target set [-config <路径>] [-default <模板>] [-formal <模板>] [-func <模板>]
                           修改 JFrog 目标路径模板（只改给出的项，与网页设置页共用同一设置文件与校验）
  jfrog-target clear formal|func       清除正式/功能版本覆盖模板（改回用默认）
  install-service [-config <路径>] [-account <账户>] [--password-stdin] [-no-autostart] [-no-start]
                           注册为 Windows 服务（服务名取配置 instance.service_name，默认 VersionRelay；专用普通账户运行，需管理员；仅 Windows）
  uninstall-service [-config <路径>] [-name <服务名>]
                           删除 Windows 服务注册（不动数据与存储根；仅 Windows）
  cleanup [-config <路径>] [-days N] [-keep N] [-confirm]
                           旧版本清理：默认只预演清单；-confirm 且人工确认后移入回收区（§8.6）
  export-legacy [-config <路径>]   把比对数据库 vr.db 导出为旧版 diff/state.json（回退前用，需先停服务）
  diff-fsck [-config <路径>]       只读检查比对数据库与快照/报告文件是否一致
  pkgcheck [-config <路径>] [-last N] [-all]
                           包内浏览体检：只读检查最近 N 个包（默认 20）列得全不全、取不取得出，
                           只输出数量和原因，不输出包名和文件名
`, Version)
}

// defaultConfigPath is <exe dir>/version-relay.yaml.
func defaultConfigPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("定位可执行文件失败: %w", err)
	}
	return filepath.Join(filepath.Dir(exe), "version-relay.yaml"), nil
}

// cmdJFrogPing is the operations self-check of §7.5: it proves that
// THIS machine's JFrog CLI (v1) is present, that the configuration
// operations wrote with `jfrog rt config` is readable, and that the
// server answers `rt ping` with those credentials. It prints a
// Chinese conclusion per step and never prints any credential.
func cmdJFrogPing(args []string) int {
	fset := flag.NewFlagSet("jfrog-ping", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	path := *cfgPath
	explicit := path != ""
	if path == "" {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		path = p
	}
	cfg, err := config.Load(path, explicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cliPath, err := jfrog.ResolvePath(cfg.JFrog.CLIPath)
	if err != nil {
		fmt.Printf("✗ %v\n结论: JFrog 自检未通过\n", err)
		return 1
	}
	home, err := jfrog.HomeDirFor(cfg.Storage.DataDir)
	if err != nil {
		fmt.Printf("✗ %v\n结论: JFrog 自检未通过\n", err)
		return 1
	}
	cli := &jfrog.Client{Path: cliPath, HomeDir: home, ServerID: cfg.JFrog.ServerID}

	ver, err := cli.Version(ctx)
	if err != nil {
		fmt.Printf("✗ 读取 JFrog CLI 版本失败: %v\n结论: JFrog 自检未通过\n", err)
		return 1
	}
	if err := jfrog.CheckV1(ver); err != nil {
		fmt.Printf("✗ %v\n结论: JFrog 自检未通过\n", err)
		return 1
	}
	fmt.Printf("✓ JFrog CLI: %s（版本 %s，v1）\n", cliPath, ver)

	info, err := cli.ConfigShow(ctx)
	if err != nil {
		fmt.Printf("✗ 读取 JFrog CLI 配置失败: %v\n  请先按运维说明执行一次 jfrog rt config（凭据保存在 JFrog CLI 自身配置中，本服务不保存凭据）\n结论: JFrog 自检未通过\n", err)
		return 1
	}
	fmt.Printf("✓ JFrog CLI 配置可读: 服务器 %s，账号 %s\n", info.ArtifactoryURL, info.User)

	out, err := cli.Ping(ctx)
	if err != nil {
		fmt.Printf("✗ jfrog rt ping 失败: %v\n结论: JFrog 自检未通过（请检查 JFrog 地址、网络与专用账号凭据）\n", err)
		return 1
	}
	fmt.Printf("✓ jfrog rt ping: %s\n", out)
	if cfg.JFrog.RepoName != "" {
		fmt.Printf("✓ 一键上传目标仓库: %s（目标路径形如 %s/<版本号>/）\n", cfg.JFrog.RepoName, cfg.JFrog.RepoName)
	} else {
		fmt.Printf("⚠ 配置未填写 jfrog.repo_name：一键上传未启用（连通性本身正常）\n")
	}
	fmt.Println("结论: JFrog 连通、认证通过，自检完成")
	return 0
}

func cmdServe(args []string) int {
	fset := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	explicit := *cfgPath != ""
	path := *cfgPath
	if path == "" {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		path = p
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	// §8.4: lock the working directory to the install (exe) directory.
	// A Windows service starts in System32, so without this any
	// relative path inside the config would resolve against the
	// wrong base; foreground runs get the same deterministic base.
	if exe, err := os.Executable(); err == nil {
		_ = os.Chdir(filepath.Dir(exe))
	}
	// §8.4: when the SCM launched this process (install-service
	// registered the bare exe), serve under the service control
	// protocol instead of as a console app — a bare ListenAndServe
	// never answers the SCM and the start dies with error 1053.
	// No-op for console runs and on non-Windows platforms.
	if handled, code := runAsServiceIfNeeded(path, explicit); handled {
		return code
	}
	cfg, err := config.Load(path, explicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		return 1
	}
	srv, err := web.New(cfg, Version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "服务初始化失败: %v\n", err)
		return 1
	}
	defer srv.Close()
	proto := "http"
	if cfg.Server.TLSCertFile != "" {
		proto = "https"
	}
	fmt.Printf("VersionRelay %s 启动: %s://%s 存储根=%s 数据目录=%s\n",
		Version, proto, cfg.Server.Listen, cfg.Storage.Root, cfg.Storage.DataDir)
	if err := srv.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "服务退出: %v\n", err)
		return 1
	}
	return 0
}
