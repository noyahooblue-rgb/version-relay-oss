#!/usr/bin/env bash
# 起一套只含虚构数据的演示服务，供 shots.mjs 截图。只监听本机。
# 用法: docs/manual/tools/start.sh <工作目录>   （目录必须是空的或不存在）
set -euo pipefail
export TZ=Asia/Shanghai
work="${1:?用法: start.sh <工作目录>}"
repo="$(cd "$(dirname "$0")/../../.." && pwd)"
port="${PORT:-18199}"
if [ -e "$work" ] && [ -n "$(ls -A "$work")" ]; then echo "工作目录不是空的: $work" >&2; exit 1; fi
mkdir -p "$work"/{root,data,local}
work="$(cd "$work" && pwd)"
cd "$repo"
CGO_ENABLED=0 go build -trimpath -ldflags "-X main.Version=${VERSION:-dev}" -o "$work/version-relay" .
CGO_ENABLED=0 go build -o "$work/jfrog" ./internal/jfrog/testdata/jfrogstub
python3 docs/manual/tools/seed.py "$work/root" "$work/local" "$work/jfrog-state.json"
cat > "$work/vr.yaml" <<EOF
server:
  listen: "127.0.0.1:$port"
storage:
  root: "$work/root"
  data_dir: "$work/data"
jfrog:
  cli_path: "$work/jfrog"
  repo_name: "DEMO-REPO"
EOF
umask 077
od -An -N12 -tx1 /dev/urandom | tr -d ' \n' > "$work/pass"; printf 'Aa1!' >> "$work/pass"
vr="$work/version-relay"
for u in demoadmin demouser; do
  { cat "$work/pass"; echo; } | "$vr" useradd -config "$work/vr.yaml" --password-stdin "$u"
done
"$vr" user role -config "$work/vr.yaml" demoadmin admin
"$vr" user name -config "$work/vr.yaml" demoadmin 示例管理员
"$vr" user name -config "$work/vr.yaml" demouser 示例版本员
JFROG_STUB_STATE="$work/jfrog-state.json" JFROG_STUB_UPLOAD_DELAY_MS="${UPLOAD_DELAY_MS:-600}" \
  nohup "$vr" serve -config "$work/vr.yaml" > "$work/vr.log" 2>&1 &
echo $! > "$work/pid"
for _ in $(seq 1 40); do curl -sf "http://127.0.0.1:$port/api/health" >/dev/null && { echo "http://127.0.0.1:$port"; exit 0; }; sleep 0.25; done
echo "服务没有起来，见 $work/vr.log" >&2; exit 1
