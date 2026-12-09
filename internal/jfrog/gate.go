package jfrog

// Deletion-gate wrapper (plan-0.8.0 §1.5/§9, B7 — the FIRST of
// the three structural guarantees that this platform never deletes
// anything on JFrog):
//
//  1. THIS wrapper: every JFrog CLI invocation in the process is
//     built by Client.cmd/run and passes ValidateRTArgs first. The
//     subcommand whitelist (upload / search / ping / config show)
//     plus the argument blacklist make a deletion-class call
//     structurally impossible — including forms spliced together
//     from variables, because validation sees the final argv.
//  2. The CI grep gate (gate_scan_test.go) over the rest of the
//     repository: no other package may invoke the CLI or carry the
//     deletion tokens.
//  3. The dedicated Artifactory account is granted deploy + read
//     only, never delete/overwrite (operations side).
//
// The platform's own local file deletion (trash) never goes through
// this package and its HTTP endpoints use POST, so nothing here
// needs an exception list.

import (
	"fmt"
	"strings"
)

// rtSubcommandWhitelist is the complete set of `jfrog rt`
// subcommands this service may ever run.
var rtSubcommandWhitelist = map[string]bool{
	"upload": true,
	"search": true,
	"ping":   true,
	"config": true, // only the "config show" form, checked below
}

// ValidateRTArgs enforces the wrapper whitelist over one final argv
// (without the executable name). It is called by Client.run before
// every exec, and is exported so tests (and any future caller) can
// assert the same contract.
func ValidateRTArgs(args []string) error {
	if len(args) == 1 && args[0] == "--version" {
		return nil
	}
	if len(args) < 2 || args[0] != "rt" {
		return fmt.Errorf("JFrog 调用被封装层拒绝：只允许 jfrog rt <子命令> 形态，收到 %q", strings.Join(args, " "))
	}
	sub := args[1]
	if !rtSubcommandWhitelist[sub] {
		return fmt.Errorf("JFrog 调用被封装层拒绝：子命令 %q 不在白名单（upload/search/ping/config）内", sub)
	}
	if sub == "config" {
		// The only config form the service uses is the read-only
		// summary for jfrog-ping (§7.4); config create/update would
		// rewrite credentials and is not whitelisted.
		if len(args) < 3 || args[2] != "show" {
			return fmt.Errorf("JFrog 调用被封装层拒绝：rt config 只允许 show 形式")
		}
	}
	for i, a := range args {
		if err := checkOneArg(args, i, a); err != nil {
			return err
		}
	}
	return nil
}

// checkOneArg applies the argument blacklist: the sync-deletes flag
// (uploading with it would delete remote files the source lacks —
// a deletion in everything but name), and any HTTP-method override
// naming DELETE, in split ("-X", "DELETE"), joined ("-XDELETE",
// "--request=DELETE") or standalone form.
func checkOneArg(args []string, i int, a string) error {
	if a == "--sync-deletes" || strings.HasPrefix(a, "--sync-deletes=") {
		return fmt.Errorf("JFrog 调用被封装层拒绝：参数 %q 会删除远端文件，平台红线禁止", a)
	}
	if strings.EqualFold(a, "DELETE") {
		return fmt.Errorf("JFrog 调用被封装层拒绝：参数 DELETE 属于删除类调用，平台红线禁止")
	}
	for _, flag := range []string{"-X", "--request"} {
		if a == flag {
			if i+1 < len(args) && strings.EqualFold(args[i+1], "DELETE") {
				return fmt.Errorf("JFrog 调用被封装层拒绝：%s DELETE 属于删除类调用，平台红线禁止", flag)
			}
		}
		if strings.HasPrefix(a, flag) && strings.EqualFold(strings.TrimPrefix(strings.TrimPrefix(a, flag), "="), "DELETE") && len(a) > len(flag) {
			return fmt.Errorf("JFrog 调用被封装层拒绝：参数 %q 属于删除类调用，平台红线禁止", a)
		}
	}
	return nil
}

// CheckArtifactoryMethod is the HTTP half of the wrapper contract:
// any direct Artifactory HTTP request this service ever makes must
// pass through here, and only GET / HEAD / PUT are allowed. (Today
// all Artifactory traffic goes through the CLI above; the check is
// the standing gate for any future direct call, asserted by tests.)
func CheckArtifactoryMethod(method string) error {
	switch strings.ToUpper(method) {
	case "GET", "HEAD", "PUT":
		return nil
	}
	return fmt.Errorf("Artifactory HTTP 调用被封装层拒绝：方法 %q 不在白名单（GET/HEAD/PUT）内", method)
}
