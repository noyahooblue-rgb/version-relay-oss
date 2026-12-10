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
	"encoding/json"
	"fmt"
	pathpkg "path"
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

// CheckArtifactoryRequest is the rc5 §16.2 form of the HTTP gate:
// method AND path. GET / HEAD / PUT are allowed on any repository
// path; POST only to the AQL search endpoint (a read). Every other
// method — and any path that names a delete-, move-, copy- or
// trash-style API — is refused before a request is built.
func CheckArtifactoryRequest(method, path string) error {
	if err := CheckArtifactoryMethod(method); err != nil {
		if strings.ToUpper(method) == "POST" && cleanAPIPath(path) == "/api/search/aql" {
			return nil
		}
		if strings.ToUpper(method) == "POST" {
			return fmt.Errorf("Artifactory HTTP 调用被封装层拒绝：POST 只允许 /api/search/aql，收到 %q", path)
		}
		return err
	}
	// Trailing "/" so "/api/move" matches "/api/move/" as well.
	p := strings.ToLower(cleanAPIPath(path)) + "/"
	for _, bad := range artifactoryForbiddenPathParts {
		if strings.Contains(p, bad) {
			return fmt.Errorf("Artifactory HTTP 调用被封装层拒绝：路径 %q 属于删除/移动类接口", path)
		}
	}
	if strings.Contains(path, "?") || strings.Contains(path, "#") {
		return fmt.Errorf("Artifactory HTTP 调用被封装层拒绝：路径 %q 不得带查询参数", path)
	}
	return nil
}

// artifactoryForbiddenPathParts are API families that change or remove
// what is already on the server. None is ever needed by an upload.
var artifactoryForbiddenPathParts = []string{
	"/api/move/", "/api/copy/", "/api/trash", "/api/delete", "/api/storage/",
	"/api/versions/", "/api/system/", "/api/security/", "/api/repositories/",
}

// cleanAPIPath is the lexical path the server would route: rooted, no
// empty segments, "." and ".." resolved (so "repo/../api/trash" is judged
// as "/api/trash", not passed as a repository path).
func cleanAPIPath(p string) string {
	return pathpkg.Clean("/" + strings.TrimLeft(p, "/"))
}

// rc5 §16.1 (Path A): a folder's missing files go up in ONE
// `rt upload --spec=<file>` call. The spec is generated by this
// package, but it is still data handed to the CLI, so it passes the
// same wrapper contract: ValidateUploadSpec runs on the bytes the CLI
// will read, right before the exec.

// specUnsafeChars are the characters the CLI's pattern handling treats
// specially (wildcards, placeholder groups). A file whose source or
// target holds one never goes into a spec: it is uploaded on its own,
// the way it always was (no escaping guesses).
const specUnsafeChars = "*?()[]{}"

// SpecSafePath reports whether p may appear in a generated file spec.
func SpecSafePath(p string) bool {
	return p != "" && !strings.ContainsAny(p, specUnsafeChars)
}

// uploadSpecArgs are the only flags a spec upload may carry besides
// --server-id (added by withServer).
var uploadSpecFlags = map[string]bool{"--spec": true, "--threads": true, "--retries": true, "--server-id": true}

// ValidateUploadSpec checks a generated upload file spec: one top-level
// key "files"; every entry has exactly pattern, target and flat; flat
// is "true"; pattern and target are concrete paths (no wildcard,
// placeholder or regexp material). Anything else — regexp, recursive,
// explode, exclusions, props, sync or delete-ish fields — is refused.
func ValidateUploadSpec(data []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return fmt.Errorf("JFrog 上传清单被封装层拒绝：不是合法 JSON：%v", err)
	}
	if len(top) != 1 || top["files"] == nil {
		return fmt.Errorf("JFrog 上传清单被封装层拒绝：顶层只允许 files 一个字段")
	}
	var files []map[string]json.RawMessage
	if err := json.Unmarshal(top["files"], &files); err != nil {
		return fmt.Errorf("JFrog 上传清单被封装层拒绝：files 不是数组：%v", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("JFrog 上传清单被封装层拒绝：files 为空")
	}
	for i, f := range files {
		if len(f) != 3 {
			return fmt.Errorf("JFrog 上传清单被封装层拒绝：第 %d 条只允许 pattern、target、flat 三个字段", i+1)
		}
		vals := map[string]string{}
		for _, k := range []string{"pattern", "target", "flat"} {
			raw, ok := f[k]
			if !ok {
				return fmt.Errorf("JFrog 上传清单被封装层拒绝：第 %d 条缺少 %s，且只允许 pattern、target、flat 三个字段", i+1, k)
			}
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return fmt.Errorf("JFrog 上传清单被封装层拒绝：第 %d 条 %s 必须是字符串", i+1, k)
			}
			vals[k] = s
		}
		if vals["flat"] != "true" {
			return fmt.Errorf("JFrog 上传清单被封装层拒绝：第 %d 条 flat 必须为 \"true\"", i+1)
		}
		for _, k := range []string{"pattern", "target"} {
			if !SpecSafePath(vals[k]) {
				return fmt.Errorf("JFrog 上传清单被封装层拒绝：第 %d 条 %s 为空或含通配/占位符字符", i+1, k)
			}
		}
		if strings.HasSuffix(vals["target"], "/") {
			return fmt.Errorf("JFrog 上传清单被封装层拒绝：第 %d 条 target 必须是完整文件路径", i+1)
		}
	}
	return nil
}

// validateSpecUploadArgs is the argv half for spec uploads: rt upload
// with no positional arguments and only the whitelisted flags.
func validateSpecUploadArgs(args []string) error {
	if err := ValidateRTArgs(args); err != nil {
		return err
	}
	if len(args) < 3 || args[1] != "upload" {
		return fmt.Errorf("JFrog 调用被封装层拒绝：批量上传只允许 rt upload --spec 形态")
	}
	hasSpec := false
	for _, a := range args[2:] {
		name, _, _ := strings.Cut(a, "=")
		if !strings.HasPrefix(a, "--") || !uploadSpecFlags[name] || !strings.Contains(a, "=") {
			return fmt.Errorf("JFrog 调用被封装层拒绝：批量上传不允许参数 %q", a)
		}
		if name == "--spec" {
			hasSpec = true
		}
	}
	if !hasSpec {
		return fmt.Errorf("JFrog 调用被封装层拒绝：批量上传缺少 --spec")
	}
	return nil
}
