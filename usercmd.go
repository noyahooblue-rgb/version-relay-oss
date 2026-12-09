// Account-management subcommands (plan §5.1): useradd / passwd /
// userdel / userlist / userdisable / userenable / userunlock.
//
// These are the only way accounts come into existence (no web admin, no
// self-registration). They operate on the same users.json the service
// reads, coordinated by the account store's cross-process file lock, so
// changes take effect without restarting the service. Every operation
// is recorded in the operation audit log (§8.3, action 账号管理).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"version-relay/internal/audit"
	"version-relay/internal/config"
	"version-relay/internal/users"
)

// cliContext bundles what every account subcommand needs.
type cliContext struct {
	cfg   *config.Config
	users *users.Store
	audit *audit.DailyWriter
}

func openCLI(cfgPath string) (*cliContext, error) {
	path := cfgPath
	explicit := path != ""
	if !explicit {
		p, err := defaultConfigPath()
		if err != nil {
			return nil, err
		}
		path = p
	}
	cfg, err := config.Load(path, explicit)
	if err != nil {
		return nil, err
	}
	us, err := users.Open(filepath.Join(cfg.Storage.DataDir, "users.json"))
	if err != nil {
		return nil, err
	}
	aw, err := audit.NewDailyWriter(filepath.Join(cfg.Storage.DataDir, "logs"), "audit-")
	if err != nil {
		return nil, err
	}
	return &cliContext{cfg: cfg, users: us, audit: aw}, nil
}

func (c *cliContext) log(action, target string, err error) {
	result := "成功"
	if err != nil {
		result = "失败: " + err.Error()
	}
	// S8-1 (0.8.2): JSON audit record, like every other writer.
	c.audit.WriteRecord(audit.Record{
		Login: "-", Name: "console", IP: "-",
		Action: "账号管理 " + action, Object: target, Result: result,
	})
}

func (c *cliContext) close() { c.audit.Close() }

// parseUserCmd parses the shared flag set: [-config path] and, for
// password-taking commands, [--password-stdin].
func parseUserCmd(cmd string, args []string, withPassword bool) (cfgPath string, pwStdin bool, positional []string, code int, ok bool) {
	fset := flag.NewFlagSet(cmd, flag.ContinueOnError)
	cp := fset.String("config", "", "配置文件路径")
	var ps *bool
	if withPassword {
		ps = fset.Bool("password-stdin", false, "从标准输入读取密码（供脚本调用）")
	}
	if err := fset.Parse(args); err != nil {
		return "", false, nil, 2, false
	}
	if ps != nil {
		pwStdin = *ps
	}
	return *cp, pwStdin, fset.Args(), 0, true
}

// readNewPassword obtains a new password per §5.1: interactively with
// no echo and a confirmation prompt on a terminal, or from stdin when
// --password-stdin is given (or stdin is piped).
func readNewPassword(fromStdin bool) (string, error) {
	if fromStdin {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("从标准输入读取密码失败: %w", err)
		}
		return strings.TrimRight(string(data), "\r\n"), nil
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "请输入密码（不回显）: ")
		pw1, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("读取密码失败: %w", err)
		}
		fmt.Fprint(os.Stderr, "请再次输入密码: ")
		pw2, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("读取密码失败: %w", err)
		}
		if string(pw1) != string(pw2) {
			return "", fmt.Errorf("两次输入的密码不一致")
		}
		return string(pw1), nil
	}
	// Piped stdin without the flag: take the first line.
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("从标准输入读取密码失败: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func cmdUserAdd(args []string) int {
	cfgPath, pwStdin, pos, _, ok := parseUserCmd("useradd", args, true)
	if !ok {
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "用法: version-relay useradd [-config <路径>] [--password-stdin] <用户名>")
		return 2
	}
	ctx, err := openCLI(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化失败: %v\n", err)
		return 1
	}
	defer ctx.close()
	pw, err := readNewPassword(pwStdin)
	if err == nil {
		err = ctx.users.Add(pos[0], pw, ctx.cfg.Login.PasswordMinLength)
	}
	ctx.log("useradd", pos[0], err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建用户失败: %v\n", err)
		return 1
	}
	fmt.Printf("用户 %s 已创建（版本管理员，姓名暂同登录名）\n", pos[0])
	fmt.Printf("提示: 该账号尚未绑定允许 IP，暂时不能登录；请用 user ip add %s <IP> 绑定，并按需用 user name / user role 设置姓名与角色\n", pos[0])
	return 0
}

func cmdPasswd(args []string) int {
	cfgPath, pwStdin, pos, _, ok := parseUserCmd("passwd", args, true)
	if !ok {
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "用法: version-relay passwd [-config <路径>] [--password-stdin] <用户名>")
		return 2
	}
	ctx, err := openCLI(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化失败: %v\n", err)
		return 1
	}
	defer ctx.close()
	pw, err := readNewPassword(pwStdin)
	if err == nil {
		err = ctx.users.SetPassword(pos[0], pw, ctx.cfg.Login.PasswordMinLength)
	}
	ctx.log("passwd", pos[0], err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "修改密码失败: %v\n", err)
		return 1
	}
	fmt.Printf("用户 %s 的密码已更新，其全部现有会话已失效\n", pos[0])
	return 0
}

// cmdUserSimple backs userdel/userdisable/userenable/userunlock.
func cmdUserSimple(cmd string, args []string) int {
	cfgPath, _, pos, _, ok := parseUserCmd(cmd, args, false)
	if !ok {
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintf(os.Stderr, "用法: version-relay %s [-config <路径>] <用户名>\n", cmd)
		return 2
	}
	ctx, err := openCLI(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化失败: %v\n", err)
		return 1
	}
	defer ctx.close()
	name := pos[0]
	switch cmd {
	case "userdel":
		err = ctx.users.Delete(name)
	case "userdisable":
		err = ctx.users.SetDisabled(name, true)
	case "userenable":
		err = ctx.users.SetDisabled(name, false)
	case "userunlock":
		err = ctx.users.Unlock(name)
	}
	ctx.log(cmd, name, err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s 失败: %v\n", cmd, err)
		return 1
	}
	fmt.Printf("%s %s 已完成\n", cmd, name)
	return 0
}

// ---------- `user` subcommand family (plan-0.8.0 §13.7) ----------
//
// The local command line is the ONLY emergency surface (§13.7: the
// web offers no bypass, not even from 127.0.0.1). These commands
// manage what the web admin page cannot fix when nobody can log in:
// IP bindings, roles, names, locks, disables.

func userUsage() {
	fmt.Fprintln(os.Stderr, `用法: version-relay user <子命令> [参数]
  user list                                   列出账号（姓名/角色/状态/允许 IP/最近登录）
  user ip list <登录名>                       查看某账号的允许 IP
  user ip add [-note <备注>] <登录名> <IP或网段>   给账号绑定一个允许 IP
  user ip remove <登录名> <IP或网段>           解绑一个允许 IP（删到空账号将不能登录，不会回到过渡态）
  user role <登录名> <admin|manager>          改角色（admin=系统管理员，manager=版本管理员）
  user name <登录名> <姓名>                    改姓名（其会话随之失效）
  user unlock <登录名>                         解除登录失败锁定
  user enable <登录名>                         启用账号
  user disable <登录名>                        禁用账号（其会话随之失效）`)
}

// cmdUser dispatches the `user` family.
func cmdUser(args []string) int {
	if len(args) < 1 {
		userUsage()
		return 2
	}
	switch args[0] {
	case "list":
		return cmdUserListRich(args[1:])
	case "ip":
		return cmdUserIP(args[1:])
	case "role":
		return cmdUserRole(args[1:])
	case "name":
		return cmdUserName(args[1:])
	case "unlock", "enable", "disable":
		return cmdUserToggle(args[0], args[1:])
	default:
		fmt.Fprintf(os.Stderr, "未知 user 子命令 %q\n", args[0])
		userUsage()
		return 2
	}
}

// openUserCLI opens the shared CLI context or reports the failure.
func openUserCLI(cfgPath string) (*cliContext, int) {
	ctx, err := openCLI(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化失败: %v\n", err)
		return nil, 1
	}
	return ctx, 0
}

func cmdUserIP(args []string) int {
	if len(args) < 1 {
		userUsage()
		return 2
	}
	sub := args[0]
	rest := args[1:]
	// [-config path] and (for add) [-note text] precede positionals.
	cfgPath, note := "", ""
	var pos []string
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "-config", "--config":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "-config 需要一个路径参数")
				return 2
			}
			cfgPath = rest[i+1]
			i++
		case "-note", "--note":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "-note 需要一个备注参数")
				return 2
			}
			note = rest[i+1]
			i++
		default:
			pos = append(pos, rest[i])
		}
	}
	need := map[string]int{"list": 1, "add": 2, "remove": 2}[sub]
	if need == 0 || len(pos) != need {
		fmt.Fprintf(os.Stderr, "用法: version-relay user ip %s [-config <路径>] <登录名> [<IP或网段>]\n", sub)
		return 2
	}
	ctx, code := openUserCLI(cfgPath)
	if ctx == nil {
		return code
	}
	defer ctx.close()
	login := pos[0]
	switch sub {
	case "list":
		u, ok := ctx.users.Get(login)
		if !ok {
			fmt.Fprintf(os.Stderr, "账号不存在: %s\n", login)
			return 1
		}
		if u.Transition {
			fmt.Printf("%s: 不限（过渡）— 尚未保存具体 IP\n", login)
		}
		if len(u.AllowedIPs) == 0 && !u.Transition {
			fmt.Printf("%s: 未配置 IP（不能登录）\n", login)
			return 0
		}
		for _, b := range u.AllowedIPs {
			if b.Note != "" {
				fmt.Printf("%s\t%s\n", b.Value, b.Note)
			} else {
				fmt.Println(b.Value)
			}
		}
		return 0
	case "add":
		warnings, err := ctx.users.AddIP(login, users.IPBinding{Value: pos[1], Note: note})
		ctx.log("user ip add", login+" "+pos[1], err)
		if err != nil {
			fmt.Fprintf(os.Stderr, "绑定失败: %v\n", err)
			return 1
		}
		for _, w := range warnings {
			fmt.Println("⚠ " + w)
		}
		fmt.Printf("已给 %s 绑定 %s\n", login, pos[1])
		return 0
	case "remove":
		last, err := ctx.users.RemoveIP(login, pos[1])
		ctx.log("user ip remove", login+" "+pos[1], err)
		if err != nil {
			fmt.Fprintf(os.Stderr, "解绑失败: %v\n", err)
			return 1
		}
		fmt.Printf("已解绑 %s 的 %s\n", login, pos[1])
		if last {
			fmt.Println("⚠ 警告: 这是该账号最后一个允许 IP，账号现为「未配置 IP」状态、不能登录（不会回到过渡态）")
		}
		return 0
	}
	return 2
}

func cmdUserRole(args []string) int {
	cfgPath, _, pos, _, ok := parseUserCmd("user role", args, false)
	if !ok {
		return 2
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "用法: version-relay user role [-config <路径>] <登录名> <admin|manager>")
		return 2
	}
	role := map[string]string{
		"admin": users.RoleAdmin, "系统管理员": users.RoleAdmin,
		"manager": users.RoleManager, "版本管理员": users.RoleManager,
	}[pos[1]]
	if role == "" {
		fmt.Fprintf(os.Stderr, "角色只能是 admin（系统管理员）或 manager（版本管理员），收到 %q\n", pos[1])
		return 2
	}
	ctx, code := openUserCLI(cfgPath)
	if ctx == nil {
		return code
	}
	defer ctx.close()
	err := ctx.users.SetRole(pos[0], role)
	ctx.log("user role", pos[0]+" "+role, err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "改角色失败: %v\n", err)
		return 1
	}
	fmt.Printf("%s 的角色已改为 %s，其全部现有会话已失效\n", pos[0], users.RoleLabel(role))
	return 0
}

func cmdUserName(args []string) int {
	cfgPath, _, pos, _, ok := parseUserCmd("user name", args, false)
	if !ok {
		return 2
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "用法: version-relay user name [-config <路径>] <登录名> <姓名>")
		return 2
	}
	ctx, code := openUserCLI(cfgPath)
	if ctx == nil {
		return code
	}
	defer ctx.close()
	err := ctx.users.SetDisplayName(pos[0], pos[1])
	ctx.log("user name", pos[0]+" "+pos[1], err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "改姓名失败: %v\n", err)
		return 1
	}
	fmt.Printf("%s 的姓名已改为 %s，其全部现有会话已失效\n", pos[0], pos[1])
	return 0
}

// cmdUserToggle backs `user unlock|enable|disable`.
func cmdUserToggle(sub string, args []string) int {
	cfgPath, _, pos, _, ok := parseUserCmd("user "+sub, args, false)
	if !ok {
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintf(os.Stderr, "用法: version-relay user %s [-config <路径>] <登录名>\n", sub)
		return 2
	}
	ctx, code := openUserCLI(cfgPath)
	if ctx == nil {
		return code
	}
	defer ctx.close()
	var err error
	switch sub {
	case "unlock":
		err = ctx.users.Unlock(pos[0])
	case "enable":
		err = ctx.users.SetDisabled(pos[0], false)
	case "disable":
		err = ctx.users.SetDisabled(pos[0], true)
	}
	ctx.log("user "+sub, pos[0], err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s 失败: %v\n", sub, err)
		return 1
	}
	fmt.Printf("user %s %s 已完成\n", sub, pos[0])
	return 0
}

// cmdUserListRich is `user list`: the §13.6 columns in text form.
func cmdUserListRich(args []string) int {
	cfgPath, _, pos, _, ok := parseUserCmd("user list", args, false)
	if !ok {
		return 2
	}
	if len(pos) != 0 {
		fmt.Fprintln(os.Stderr, "用法: version-relay user list [-config <路径>]")
		return 2
	}
	ctx, code := openUserCLI(cfgPath)
	if ctx == nil {
		return code
	}
	defer ctx.close()
	list := ctx.users.List()
	if len(list) == 0 {
		fmt.Println("（暂无账号，用 useradd 创建）")
		return 0
	}
	now := time.Now()
	for _, u := range list {
		ips := "未配置 IP"
		if u.Transition {
			ips = "不限（过渡）"
		} else if len(u.AllowedIPs) > 0 {
			parts := make([]string, 0, len(u.AllowedIPs))
			for _, b := range u.AllowedIPs {
				if b.Note != "" {
					parts = append(parts, b.Value+"("+b.Note+")")
				} else {
					parts = append(parts, b.Value)
				}
			}
			ips = strings.Join(parts, ", ")
		}
		last := "-"
		if !u.LastLoginAt.IsZero() {
			last = u.LastLoginAt.Format("2006-01-02 15:04") + " · " + u.LastLoginIP
		}
		fmt.Printf("%s（%s） 角色=%s 状态=%s IP=%s 最近登录=%s\n",
			u.Display(), u.Name, users.RoleLabel(u.RoleOrDefault()), u.Status(now), ips, last)
	}
	return 0
}

func cmdUserList(args []string) int {
	cfgPath, _, pos, _, ok := parseUserCmd("userlist", args, false)
	if !ok {
		return 2
	}
	if len(pos) != 0 {
		fmt.Fprintln(os.Stderr, "用法: version-relay userlist [-config <路径>]")
		return 2
	}
	ctx, err := openCLI(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化失败: %v\n", err)
		return 1
	}
	defer ctx.close()
	list := ctx.users.List()
	if len(list) == 0 {
		fmt.Println("（暂无账号，用 useradd 创建）")
		return 0
	}
	fmt.Printf("%-20s %-20s %-20s %s\n", "用户名", "创建时间", "最近登录", "状态")
	for _, u := range list {
		last := "-"
		if !u.LastLoginAt.IsZero() {
			last = u.LastLoginAt.Format("2006-01-02 15:04:05")
		}
		state := "正常"
		if u.Disabled {
			state = "已禁用"
		}
		fmt.Printf("%-20s %-20s %-20s %s\n", u.Name,
			u.CreatedAt.Format("2006-01-02 15:04:05"), last, state)
	}
	return 0
}
