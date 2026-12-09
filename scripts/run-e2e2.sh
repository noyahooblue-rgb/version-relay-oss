#!/usr/bin/env bash
# VersionRelay 现场整链验证脚本（run-e2e2.sh，现场版）
#
# 用途：《现场快速确认单》第 1 项。在操作机上对已运行的现场服务跑一遍
# 完整链路：登录 → 新建测试批次 → 上传困难文件 → 封版 → 上传到 JFrog →
# 两个版本文件夹逐个「重新检查」。全部通过即整链关闭。
#
# 与沙箱版的区别：本脚本只连接现场服务，不启停任何服务、不建账号、
# 不写服务端的磁盘；它创建的只是一个带时间戳的新测试批次，跑完保留
# 在列表里备查（不删、不解封）。重跑会自动换新批次名。
#
# 用法（Git Bash / Linux / macOS 均可，需要 curl 与 sha256sum）：
#   VR=http://<服务地址>:18099 BIND_IP=<操作机IP> bash run-e2e2.sh
#   或：bash run-e2e2.sh http://<服务地址>:18099 <操作机IP>
# 账号：VR_USER / VR_PASS 环境变量，或按提示输入（密码不回显、不落盘）。
# 可选：VR_PROJECT（默认「现场验证」）、VR_BATCH（默认 E2E+时间戳）。

set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY

VR=${1:-${VR:-}}
BIND_IP=${2:-${BIND_IP:-}}
if [ -z "$VR" ] || [ -z "$BIND_IP" ]; then
  echo "用法: VR=http://<服务地址>:<端口> BIND_IP=<操作机IP> bash run-e2e2.sh" >&2
  echo "  或: bash run-e2e2.sh http://<服务地址>:<端口> <操作机IP>" >&2
  exit 2
fi
VR=${VR%/}
PROJECT=${VR_PROJECT:-现场验证}
BATCH=${VR_BATCH:-E2E$(date +%Y%m%d-%H%M%S)}
LAYER="$PROJECT/$BATCH/功能版本"
F1="V1.0.0-现场版"
F2="V1.0.1-现场版"

PASS=0; FAIL=0
say() { echo "[$(date +%H:%M:%S)] $*"; }
ok()  { echo "  ✔ $*"; PASS=$((PASS+1)); }
bad() { echo "  ✘ $*"; FAIL=$((FAIL+1)); }
step(){ echo; echo "=== $* ==="; }

WORK=$(mktemp -d)
CJ="$WORK/cookies.txt"
trap 'rm -rf "$WORK"' EXIT

# 从紧凑 JSON 里取一个字符串/数字/布尔字段的第一处出现（够本脚本用）。
jget() { # $1=文件 $2=键
  grep -o "\"$2\"[[:space:]]*:[[:space:]]*\"[^\"]*\"" "$1" 2>/dev/null | head -1 | sed 's/.*:[[:space:]]*"//; s/"$//' 
}
jnum() { grep -o "\"$2\"[[:space:]]*:[[:space:]]*[0-9]*" "$1" 2>/dev/null | head -1 | grep -o '[0-9]*$'; }

step "0. 前置检查"
code=$(curl -s -o /dev/null -w "%{http_code}" --max-time 5 "$VR/login" 2>/dev/null)
[ "$code" = "200" ] && ok "服务可达：$VR/login 返回 200" || { bad "服务不可达（code=${code:-无响应}）：$VR"; echo; say "结论：通过 $PASS 项，失败 $FAIL 项"; exit 1; }
# 本机 IP 核对：登录账号绑了 IP，来源不对会在登录步被拒，这里先自查。
LOCAL_IPS=""
if command -v ipconfig >/dev/null 2>&1; then LOCAL_IPS=$(ipconfig 2>/dev/null | grep -oE "([0-9]{1,3}\.){3}[0-9]{1,3}" | tr '\n' ' ');
elif command -v ip >/dev/null 2>&1; then LOCAL_IPS=$(ip -4 -o addr show 2>/dev/null | grep -oE "([0-9]{1,3}\.){3}[0-9]{1,3}" | tr '\n' ' ');
elif command -v ifconfig >/dev/null 2>&1; then LOCAL_IPS=$(ifconfig 2>/dev/null | grep -oE "([0-9]{1,3}\.){3}[0-9]{1,3}" | tr '\n' ' '); fi
if [ -n "$LOCAL_IPS" ]; then
  case " $LOCAL_IPS " in *" $BIND_IP "*) ok "本机地址包含 BIND_IP=$BIND_IP";; *) bad "本机地址（$LOCAL_IPS）不含 BIND_IP=$BIND_IP，登录大概率被来源 IP 闸门拒绝";; esac
else
  say "  （未能枚举本机地址，跳过 BIND_IP 自查；以登录结果为准）"
fi

step "1. 登录（绑定账号）+ 取 CSRF"
USER_NAME=${VR_USER:-}
if [ -z "$USER_NAME" ]; then printf "用户名: "; read -r USER_NAME; fi
PASS_WORD=${VR_PASS:-}
if [ -z "$PASS_WORD" ]; then printf "密码（不回显）: "; read -s PASS_WORD; echo; fi
curl -s -c "$CJ" -X POST -H "Origin: $VR" --data-urlencode "username=$USER_NAME" --data-urlencode "password=$PASS_WORD" "$VR/login" -o "$WORK/login.html" -w "  login POST http:%{http_code}\n"
curl -s -b "$CJ" "$VR/browse/" -o "$WORK/browse.html"
CSRF=$(grep -oE "csrf[^A-Za-z0-9_-]{1,4}[A-Za-z0-9_-]{8,}" "$WORK/browse.html" 2>/dev/null | head -1 | grep -oE "[A-Za-z0-9_-]{8,}$")
# 会话 cookie 是 HttpOnly 的，cookie 文件里以 #HttpOnly_ 开头，不能按注释行判读；
# 以「能从已登录页取到 CSRF」为登录成功判据。
[ -n "$CSRF" ] && ok "登录成功，CSRF 已取" || bad "登录未成功（账号/密码/来源 IP 任一不符都会这样）"
AUTH=(-b "$CJ" -H "X-CSRF-Token: $CSRF" -H "Origin: $VR" -H "Content-Type: application/json")
[ "$FAIL" -gt 0 ] && { echo; say "结论：通过 $PASS 项，失败 $FAIL 项（登录未成，后续步骤跳过）"; exit 1; }

api() { # $1=路径 $2=JSON体 $3=输出文件；回显 http 码
  curl -s "${AUTH[@]}" -X POST -d "$2" "$VR$1" -o "$3" -w "%{http_code}"
}

step "2. 新建测试批次目录树：$LAYER"
mkdir_one() { # $1=相对路径；已存在视为成功（项目层重跑时必然如此）
  local c; c=$(api /api/mkdir "{\"path\":\"$1\"}" "$WORK/mkdir.json")
  if [ "$c" = "200" ]; then ok "建目录 $1";
  elif [ "$c" = "409" ] && grep -q "目录已存在" "$WORK/mkdir.json" 2>/dev/null; then ok "目录已存在，跳过 $1";
  else bad "建目录 $1 失败（http $c）：$(cat "$WORK/mkdir.json" 2>/dev/null | head -c 200)"; fi
}
mkdir_one "$PROJECT"
mkdir_one "$PROJECT/$BATCH"
mkdir_one "$LAYER"
mkdir_one "$LAYER/$F1"
mkdir_one "$LAYER/$F1/indoc"
mkdir_one "$LAYER/$F1/docs"
mkdir_one "$LAYER/$F2"

step "3. 生成并上传困难文件集"
GEN="$WORK/files"; mkdir -p "$GEN"
: > "$GEN/empty.txt"                                                        # 0 字节
dd if=/dev/zero of="$GEN/big.bin" bs=1M count=12 status=none                # 12MB
printf 'fictional content\n' > "$GEN/space.txt"
printf 'fictional content\n' > "$GEN/paren.txt"
printf 'fictional content\n' > "$GEN/cn.txt"
printf 'fictional content\n' > "$GEN/plain.txt"
printf 'fictional subdir file\n' > "$GEN/sub.txt"
for i in 1 2 3 4 5; do printf 'bulk file %s\n' "$i" > "$GEN/bulk-$i.txt"; done

upload_one() { # $1=本地文件 $2=目标目录 $3=远端文件名
  local f=$1 dir=$2 name=$3 size sha resp cs uid idx off
  size=$(stat -c%s "$f" 2>/dev/null || stat -f%z "$f")
  sha=$(sha256sum "$f" | cut -d' ' -f1)
  resp="$WORK/init.json"
  local c; c=$(api /api/upload/init "{\"target\":\"$dir/$name\",\"size\":$size,\"sha256\":\"$sha\"}" "$resp")
  uid=$(jget "$resp" upload_id); cs=$(jnum "$resp" chunk_size)
  if [ "$c" != "200" ] || [ -z "$uid" ]; then bad "上传初始化失败：$name（http $c）：$(head -c 200 "$resp" 2>/dev/null)"; return; fi
  if [ "$size" -gt 0 ]; then
    [ -z "$cs" ] && cs=8388608
    idx=0; off=0
    while [ "$off" -lt "$size" ]; do
      dd if="$f" of="$WORK/chunk.bin" bs="$cs" skip="$idx" count=1 status=none
      local cc; cc=$(curl -s "${AUTH[@]}" -X POST --data-binary @"$WORK/chunk.bin" "$VR/api/upload/chunk?id=$uid&index=$idx" -o "$WORK/chunk.json" -w "%{http_code}")
      if [ "$cc" != "200" ]; then bad "上传分块失败：$name 第 $idx 块（http $cc）"; api /api/upload/abort "{\"upload_id\":\"$uid\"}" "$WORK/abort.json" >/dev/null; return; fi
      idx=$((idx+1)); off=$((off+cs))
    done
  fi
  local fc; fc=$(api /api/upload/complete "{\"upload_id\":\"$uid\"}" "$WORK/complete.json")
  [ "$fc" = "200" ] && ok "已上传 $dir/$name（$size 字节）" || bad "上传收尾失败：$name（http $fc）"
}
D1="$LAYER/$F1"; D2="$LAYER/$F2"
upload_one "$GEN/empty.txt" "$D1/indoc" "总体设计说明书不涉及.txt"
upload_one "$GEN/big.bin"   "$D1" "大文件-12MB.bin"
upload_one "$GEN/space.txt" "$D1" "文件名 带空格.txt"
upload_one "$GEN/paren.txt" "$D1" "文件名(带括号).txt"
upload_one "$GEN/cn.txt"    "$D1" "中文文件名-说明.txt"
upload_one "$GEN/plain.txt" "$D1" "普通文件.txt"
upload_one "$GEN/sub.txt"   "$D1/docs" "子目录 文件(1).txt"
for i in 1 2 3 4 5; do upload_one "$GEN/bulk-$i.txt" "$D2" "bulk-$i.txt"; done

step "4. 封版（类型层 $LAYER）"
c=$(api /api/seal "{\"path\":\"$LAYER\"}" "$WORK/seal.json")
if [ "$c" = "200" ]; then
  ok "封版完成"
elif [ "$c" = "202" ]; then
  # 封版是异步任务：轮询 /api/seal/status 到终态。
  SID=$(jget "$WORK/seal.json" task_id); SST=""
  for i in $(seq 1 40); do
    api /api/seal/status "{\"task_id\":\"$SID\"}" "$WORK/seal-status.json" >/dev/null
    SST=$(jget "$WORK/seal-status.json" state)
    say "  封版轮询 $i: state=${SST:-?}"
    case "$SST" in done|failed|error) break;; esac
    sleep 3
  done
  [ "$SST" = "done" ] && ok "封版完成（异步任务）" || bad "封版任务未成功：state=${SST:-无} —— $(head -c 300 "$WORK/seal-status.json" 2>/dev/null)"
else
  bad "封版失败（http $c）：$(head -c 300 "$WORK/seal.json" 2>/dev/null)"
fi

step "5. 上传到 JFrog（先取计划→传输→校验）"
c=$(api /api/jfrog/plan "{\"path\":\"$LAYER\",\"light\":true}" "$WORK/plan.json")
DIGEST=$(jget "$WORK/plan.json" plan_digest)
if [ "$c" = "200" ] && [ -n "$DIGEST" ]; then ok "已取上传计划 plan_digest"; else bad "取上传计划失败（http $c）：$(head -c 300 "$WORK/plan.json" 2>/dev/null)"; fi
c=$(api /api/jfrog/upload "{\"path\":\"$LAYER\",\"plan_digest\":\"$DIGEST\"}" "$WORK/upload-start.json")
TID=$(jget "$WORK/upload-start.json" task_id)
if { [ "$c" = "200" ] || [ "$c" = "202" ]; } && [ -n "$TID" ]; then ok "上传任务已启动 task_id=$TID"; else bad "上传任务启动失败（http $c）：$(head -c 300 "$WORK/upload-start.json" 2>/dev/null)"; fi
STATE=""
if [ -n "$TID" ]; then
  for i in $(seq 1 120); do
    api /api/jfrog/status "{\"task_id\":\"$TID\"}" "$WORK/upload-status.json" >/dev/null
    STATE=$(jget "$WORK/upload-status.json" state)
    say "  轮询 $i: state=${STATE:-?}"
    case "$STATE" in done|partial|failed) break;; esac
    sleep 10
  done
fi
[ "$STATE" = "done" ] && ok "上传任务 state=done" || bad "上传任务 state=${STATE:-无}（期望 done）"

step "6. 重新检查（逐文件夹；0 字节按口径判一致）"
for FOLDER in "$F1" "$F2"; do
  api /api/jfrog/recheck "{\"path\":\"$LAYER\",\"folder\":\"$FOLDER\"}" "$WORK/recheck.json" >/dev/null
  if grep -q '"passed"[[:space:]]*:[[:space:]]*true' "$WORK/recheck.json"; then
    ST=$(jget "$WORK/recheck.json" status_text); [ -z "$ST" ] && ST=$(jget "$WORK/recheck.json" status_key); [ -z "$ST" ] && ST=$(jget "$WORK/recheck.json" status)
    ok "重新检查通过：$FOLDER（状态：$ST）"
  else
    bad "重新检查未通过：$FOLDER —— $(head -c 400 "$WORK/recheck.json" 2>/dev/null)"
  fi
done

echo
say "结论：通过 $PASS 项，失败 $FAIL 项。测试批次保留在 $LAYER（备查，不自动删除）。"
[ "$FAIL" -eq 0 ]
