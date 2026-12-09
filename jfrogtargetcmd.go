// jfrog-target subcommand (plan-0.7.0 §3.3/§3.4, stage 1d): view
// and change the JFrog target-path templates from the command line.
//
// CLI and web read/write the SAME settings file through the SAME
// TargetStore (cross-process lock + revision check) and the SAME
// ValidateTemplate, so the two surfaces can never drift (T10/T29).
//
// CLI audit (§3.4, primary plan): the CLI appends one line to the
// same daily operation log the service writes,
// <data_dir>/logs/audit-YYYY-MM-DD.log, through audit.DailyWriter —
// the exact writer the service uses — so the line format (RFC3339
// timestamp prefix + "<user> <ip> <action> <path> <result>") is
// byte-identical by construction. The username is recorded as
// cli:<OS username> and the IP as "-".
package main

import (
	"flag"
	"fmt"
	"os"
	osuser "os/user"
	"path/filepath"
	"strings"

	"version-relay/internal/audit"
	"version-relay/internal/config"
	"version-relay/internal/jfrog"
)

func cmdJFrogTarget(args []string) int {
	if len(args) == 0 {
		jfrogTargetUsage()
		return 2
	}
	switch args[0] {
	case "show":
		return jfrogTargetShow(args[1:])
	case "set":
		return jfrogTargetSet(args[1:])
	case "clear":
		return jfrogTargetClear(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "未知 jfrog-target 子命令 %q\n\n", args[0])
		jfrogTargetUsage()
		return 2
	}
}

func jfrogTargetUsage() {
	fmt.Fprintf(os.Stderr, `用法: version-relay jfrog-target <show|set|clear> [参数]

  show  [-config <路径>]
        打印三条模板现值（含出厂默认合成值）与上次修改人/时间/来源
  set   [-config <路径>] [-default <模板>] [-formal <模板>] [-func <模板>]
        只改给出的项；模板经与网页相同的校验后写入同一设置文件
  clear [-config <路径>] default|formal|func
        清除一项设置：default = 默认模板回到出厂默认（由配置
        jfrog.repo_name 派生）；formal/func = 清除该类型覆盖，
        改回用默认模板。本来就处于目标状态时提示且不写文件、
        不记审计。
`)
}

// loadTargetStore resolves the config exactly like jfrog-ping and
// opens the target-settings store over its data_dir.
func loadTargetStore(cfgPath string) (*jfrog.TargetStore, *config.Config, error) {
	path := cfgPath
	explicit := path != ""
	if !explicit {
		p, err := defaultConfigPath()
		if err != nil {
			return nil, nil, err
		}
		path = p
	}
	cfg, err := config.Load(path, explicit)
	if err != nil {
		return nil, nil, fmt.Errorf("配置加载失败: %w", err)
	}
	return jfrog.NewTargetStore(cfg.Storage.DataDir, cfg.JFrog.RepoName), cfg, nil
}

// cliOSUsername is the operating-system account running the CLI,
// with any Windows domain prefix stripped.
func cliOSUsername() string {
	name := ""
	if u, err := osuser.Current(); err == nil {
		name = u.Username
	}
	if name == "" {
		name = os.Getenv("USERNAME")
	}
	if name == "" {
		name = os.Getenv("USER")
	}
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		name = "unknown"
	}
	return name
}

// cliUserTag is the audit/settings identity of a CLI writer (§3.4).
func cliUserTag() string { return "cli:" + cliOSUsername() }

func dispTargetValCLI(v string) string {
	if v == "" {
		return "（空）"
	}
	return v
}

// targetChangeListCLI mirrors the web layer's §3.4 audit fragments.
func targetChangeListCLI(old, next jfrog.Targets) []string {
	var parts []string
	if old.Default != next.Default {
		parts = append(parts, fmt.Sprintf("默认路径: %s → %s", dispTargetValCLI(old.Default), dispTargetValCLI(next.Default)))
	}
	if old.FormalOverride != next.FormalOverride {
		parts = append(parts, fmt.Sprintf("正式版本单独设置: %s → %s", dispTargetValCLI(old.FormalOverride), dispTargetValCLI(next.FormalOverride)))
	}
	if old.FuncOverride != next.FuncOverride {
		parts = append(parts, fmt.Sprintf("功能版本单独设置: %s → %s", dispTargetValCLI(old.FuncOverride), dispTargetValCLI(next.FuncOverride)))
	}
	return parts
}

// appendTargetsAuditCLI appends the §3.4 audit line for a CLI change
// to the service's daily operation log, via the same DailyWriter.
func appendTargetsAuditCLI(cfg *config.Config, changes []string) error {
	aw, err := audit.NewDailyWriter(filepath.Join(cfg.Storage.DataDir, "logs"), "audit-")
	if err != nil {
		return err
	}
	defer aw.Close()
	// S8-1 (0.8.2): new audit lines are JSON records, CLI writers
	// included — no more hand-composed text lines.
	aw.WriteRecord(audit.Record{
		Login: cliUserTag(), Name: "-", IP: "-",
		Action: "JFrog 目标路径设置", Object: "-",
		Result: strings.Join(changes, "; "),
	})
	return nil
}

// saveTargetsCLI is the shared CLI write path: TargetStore.Save
// (validation + cross-process lock + revision), then the audit line.
// It returns the process exit code.
func saveTargetsCLI(store *jfrog.TargetStore, cfg *config.Config, cur, next jfrog.Targets) int {
	saved, previous, err := store.Save(next, cur.Revision, cliUserTag(), "cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "保存失败: %v\n", err)
		return 1
	}
	// Audit old values come from `previous` (re-read by Save inside
	// the settings lock), not from the caller's pre-read `cur`.
	if changes := targetChangeListCLI(previous, saved); len(changes) > 0 {
		if err := appendTargetsAuditCLI(cfg, changes); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 设置已保存，但写审计日志失败: %v\n", err)
		}
	}
	fmt.Printf("已保存（revision %d，修改人 %s）:\n", saved.Revision, saved.UpdatedBy)
	printTargets(saved)
	return 0
}

func printTargets(t jfrog.Targets) {
	fmt.Printf("默认模板: %s\n", t.Default)
	formal := t.FormalOverride
	if formal == "" {
		formal = "（未设置，使用默认模板）"
	}
	fmt.Printf("正式版本覆盖: %s\n", formal)
	fn := t.FuncOverride
	if fn == "" {
		fn = "（未设置，使用默认模板）"
	}
	fmt.Printf("功能版本覆盖: %s\n", fn)
	fmt.Printf("上次修改人: %s\n", t.UpdatedBy)
	if t.UpdatedAt.IsZero() {
		fmt.Printf("上次修改时间: -\n")
	} else {
		fmt.Printf("上次修改时间: %s\n", t.UpdatedAt.Format("2006-01-02 15:04:05 -07:00"))
	}
	via := t.UpdatedVia
	if via == "" {
		via = "-"
	}
	fmt.Printf("修改来源: %s\n", via)
	fmt.Printf("修订号: %d\n", t.Revision)
}

func jfrogTargetShow(args []string) int {
	fset := flag.NewFlagSet("jfrog-target show", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	store, _, err := loadTargetStore(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	cur, err := store.Get()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	printTargets(cur)
	return 0
}

func jfrogTargetSet(args []string) int {
	fset := flag.NewFlagSet("jfrog-target set", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	def := fset.String("default", "", "默认模板")
	formal := fset.String("formal", "", "正式版本覆盖模板（给空字符串 = 清除覆盖）")
	fn := fset.String("func", "", "功能版本覆盖模板（给空字符串 = 清除覆盖）")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	given := map[string]bool{}
	fset.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if !given["default"] && !given["formal"] && !given["func"] {
		fmt.Fprintln(os.Stderr, "set 至少要给出 -default / -formal / -func 之一")
		return 2
	}
	// Same validation as the web surface, before touching the store.
	if given["default"] {
		if err := jfrog.ValidateTemplate(*def); err != nil {
			fmt.Fprintf(os.Stderr, "默认模板不合法：%v\n", err)
			return 1
		}
	}
	if given["formal"] && *formal != "" {
		if err := jfrog.ValidateTemplate(*formal); err != nil {
			fmt.Fprintf(os.Stderr, "正式版本覆盖模板不合法：%v\n", err)
			return 1
		}
	}
	if given["func"] && *fn != "" {
		if err := jfrog.ValidateTemplate(*fn); err != nil {
			fmt.Fprintf(os.Stderr, "功能版本覆盖模板不合法：%v\n", err)
			return 1
		}
	}
	store, cfg, err := loadTargetStore(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	cur, err := store.Get()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	next := cur
	if given["default"] {
		next.Default = *def
	}
	if given["formal"] {
		next.FormalOverride = *formal
	}
	if given["func"] {
		next.FuncOverride = *fn
	}
	return saveTargetsCLI(store, cfg, cur, next)
}

func jfrogTargetClear(args []string) int {
	// Accept the target name and -config in either order
	// ("clear formal|func" per §3.3, flags may follow).
	cfgPath := ""
	var positional []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-config" || args[i] == "--config" {
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "-config 缺少路径参数")
				return 2
			}
			cfgPath = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-config=") {
			cfgPath = strings.TrimPrefix(args[i], "-config=")
			continue
		}
		positional = append(positional, args[i])
	}
	if len(positional) != 1 || (positional[0] != "default" && positional[0] != "formal" && positional[0] != "func") {
		fmt.Fprintln(os.Stderr, "clear 需要且只需要一个参数: default、formal 或 func")
		return 2
	}
	store, cfg, err := loadTargetStore(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	cur, err := store.Get()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	next := cur
	if positional[0] == "default" {
		// Clear default = back to the factory default (repo_name
		// derived), per §3.3 / non-blocking semantics.
		factory := store.FactoryDefaultTemplate()
		if factory == "" {
			fmt.Fprintln(os.Stderr, "配置未设置 jfrog.repo_name，无法确定出厂默认模板，clear default 无法执行")
			return 1
		}
		if cur.Default == factory {
			fmt.Println("默认模板本来就是出厂默认（" + factory + "），未做修改")
			return 0
		}
		next.Default = factory
		code := saveTargetsCLI(store, cfg, cur, next)
		if code == 0 {
			fmt.Println("已清除默认模板，回到出厂默认: " + factory)
		}
		return code
	}
	kindName := "正式版本覆盖"
	if positional[0] == "formal" {
		if cur.FormalOverride == "" {
			fmt.Println("正式版本覆盖本来就是空的（已在用默认模板），未做修改")
			return 0
		}
		next.FormalOverride = ""
	} else {
		kindName = "功能版本覆盖"
		if cur.FuncOverride == "" {
			fmt.Println("功能版本覆盖本来就是空的（已在用默认模板），未做修改")
			return 0
		}
		next.FuncOverride = ""
	}
	code := saveTargetsCLI(store, cfg, cur, next)
	if code == 0 {
		fmt.Printf("已清除%s，改回使用默认模板\n", kindName)
	}
	return code
}
