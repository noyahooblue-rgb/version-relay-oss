#!/usr/bin/env bash
# 一条命令判断"做完了没"：把 CI 里能在本机（Linux）跑的检查串起来。
# 全绿退出 0；任一项红退出 1，并在最后列出红的项。
# CHECK_QUICK=1：跳过全量 go test（只用于中途自查，开 PR 前必须跑全量）。
# CHECK_SKIP_IDENTITY=1：跳过提交身份检查（只给 CI 用，gate.yml 已查）。
# Windows 专有行为、真 Artifactory 测速、浏览器冒烟由 CI 覆盖，这里不跑。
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

step "门禁自测" python3 -m unittest discover -s tools/tests -q
step "公开内容门禁（IP/凭据/邮箱/工作流）" python3 tools/gate.py .
# CI 里由 gate.yml 按 PR 合并提交的规则查身份，这里跳过（CHECK_SKIP_IDENTITY=1）。
if [ "${CHECK_SKIP_IDENTITY:-0}" != "1" ]; then
  step "提交身份为 noreply" python3 tools/check_identity.py .
fi
step "受保护验收测试未被改动" bash -c 'cd acceptance && sha256sum -c --quiet SHA256SUMS'
step "go vet（linux）" go vet ./...
step "go vet（windows）" env GOOS=windows go vet ./...
step "零删除门禁（B7）" go test -count=1 -run 'TestB7|TestGate' ./internal/jfrog/
if [ "${CHECK_QUICK:-0}" != "1" ]; then
  step "全量 go test" go test -count=1 ./...
fi
step "前端静态检查（eslint）" npx --yes eslint@9 "web/static/**/*.js"

echo
if [ "${#failed[@]}" -eq 0 ]; then
  echo "全部通过"
  exit 0
fi
echo "未通过 ${#failed[@]} 项："
printf '  - %s\n' "${failed[@]}"
exit 1
