#!/usr/bin/env bash
# 一条命令判断"做完了没"：把 CI 里能在本机（Linux）跑的检查串起来。
# 全绿退出 0；任一项红退出 1，并在最后列出红的项。
# CHECK_QUICK=1：跳过全量 go test（只用于中途自查，开 PR 前必须跑全量）。
# CHECK_SKIP_IDENTITY=1：跳过提交身份检查（只给 CI 用，gate.yml 已查）。
# Windows 专有行为、真 Artifactory 测速、浏览器冒烟、govulncheck（要连 vuln.go.dev）由 CI 覆盖，这里不跑。
set -u
cd "$(dirname "$0")/.." || exit 1

failed=()
step() {
  local name="$1"; shift
  echo "== ${name}"
  if "$@"; then
    echo "   通过"
  else
    echo "   失败：${name}"
    failed+=("${name}")
  fi
}

# Windows Git Bash: "python3" may be the Microsoft Store stub that
# only opens the store; fall back to "python" when python3 cannot run.
PY=python3
if ! python3 -c "" >/dev/null 2>&1; then
  PY=python
fi

step "门禁自测" "$PY" -m unittest discover -s tools/tests -q
step "公开内容门禁（IP/凭据/邮箱/工作流）" "$PY" tools/gate.py .
# CI 里由 gate.yml 按 PR 合并提交的规则查身份，这里跳过（CHECK_SKIP_IDENTITY=1）。
if [ "${CHECK_SKIP_IDENTITY:-0}" != "1" ]; then
  step "提交身份为 noreply" "$PY" tools/check_identity.py .
fi
step "受保护验收测试未被改动" bash -c 'cd acceptance && sha256sum -c --quiet SHA256SUMS'
step "go vet（linux）" go vet ./...
step "go vet（windows）" env GOOS=windows go vet ./...
# 格式：gofmt 列出的文件必须为空。
gofmt_clean() {
  local out
  out=$(gofmt -l .) || return 1
  if [ -n "$out" ]; then
    echo "   以下文件未格式化（运行 gofmt -w 修复）："
    echo "$out" | sed 's/^/     /'
    return 1
  fi
}
step "gofmt" gofmt_clean
# staticcheck 用固定版本，配置见 staticcheck.conf；Windows 专有文件也要查。
# 先用本仓的 Go 工具链装到临时目录，再分别按 linux / windows 查
# （直接 go run 会用 staticcheck 自己要求的旧工具链，读不了 go 1.27 的代码）。
# 版本号放在变量里：tools/gate.py 会把"包名加内联版本号"误认成邮箱。
STATICCHECK_VERSION="v0.8.2" # staticcheck 2026.2.2
SC_BIN="$(mktemp -d)"
trap 'rm -rf "$SC_BIN"' EXIT
install_staticcheck() {
  GOBIN="$SC_BIN" GOTOOLCHAIN="$(go env GOVERSION)" go install "honnef.co/go/tools/cmd/staticcheck@${STATICCHECK_VERSION}"
}
step "安装 staticcheck" install_staticcheck
step "staticcheck（linux）" "$SC_BIN/staticcheck" ./...
step "staticcheck（windows）" env GOOS=windows "$SC_BIN/staticcheck" ./...
step "零删除门禁（B7）" go test -count=1 -run 'TestB7|TestGate' ./internal/jfrog/
if [ "${CHECK_QUICK:-0}" != "1" ]; then
  step "全量 go test" go test -count=1 ./...
fi
# 数据竞争检查：只跑有后台线程、会同时读写状态的包（全仓带 -race 太慢）。
step "数据竞争检查（go test -race）" env CGO_ENABLED=1 go test -race -count=1 ./internal/pkgview/ ./internal/upload/ ./internal/seal/ ./internal/hashcache/ ./internal/atomicfile/
step "数据竞争检查（同时推送）" env CGO_ENABLED=1 go test -race -count=1 -run 'TestAuditParallel' ./internal/jfrog/
# 前端工具链（重新设计 v2 第 6 批）：版本全部锁在 package.json + package-lock.json。
step "安装前端工具链（npm ci）" npm ci --no-audit --no-fund --loglevel=error
step "前端类型检查（tsc）" npx --no-install tsc -p web/src --noEmit
step "前端测试类型检查（tsc）" npx --no-install tsc -p web/src/tsconfig.test.json --noEmit
step "前端单元测试（node --test）" node --test "web/src/**/*.test.ts"
step "前端产物与源码一致" node scripts/build-web.mjs --check
step "前端静态检查（eslint）" npx --no-install eslint "web/static/**/*.js"

echo
if [ "${#failed[@]}" -eq 0 ]; then
  echo "全部通过"
  exit 0
fi
echo "未通过 ${#failed[@]} 项："
printf '  - %s\n' "${failed[@]}"
exit 1
