#!/usr/bin/env bash
# 打正式包：放入帮助页图片 → 核对 → 编译 Windows exe → 从 exe 里再核对一次。
# 用法：bash scripts/build-release.sh <版本号，如 0.9.1> <help-assets.zip> <输出目录>
# 在当前提交的一份干净副本里编译，不动工作区；同一提交在任何机器上编出来都相同。
set -euo pipefail
ver="${1:?版本号}"; zip="$(realpath "${2:?help-assets.zip}")"; mkdir -p "${3:?输出目录}"; out="$(realpath "$3")"
cd "$(dirname "$0")/.."
if [ -n "$(git status --porcelain)" ]; then echo "工作区有没提交的改动，先提交再打包"; exit 1; fi
PY=python3; python3 -c "" >/dev/null 2>&1 || PY=python
src="$(mktemp -d)"
trap 'rm -rf "$src"' EXIT
git -c core.autocrlf=false archive HEAD | tar -x -C "$src"
"$PY" -I - "$zip" "$src/internal/helpdoc/assets" <<'PYEOF'
import sys, zipfile
z = zipfile.ZipFile(sys.argv[1])
z.extractall(sys.argv[2])
PYEOF
cd "$src"
VR_HELP_REQUIRED=1 go test -count=1 ./internal/helpdoc/
exe="$out/version-relay-v$ver.exe"
# -buildvcs=false：不把提交时间、标签写进 exe，否则有没有拉标签会让校验值不同。
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-X main.Version=$ver" -o "$exe" .
"$PY" -I - "$exe" internal/helpdoc <<'PYEOF'
import hashlib, pathlib, sys
exe = pathlib.Path(sys.argv[1]).read_bytes()
root = pathlib.Path(sys.argv[2])
lines = (root / "assets.sha256").read_text(encoding="utf-8").splitlines()
for line in lines:
    want, name = line.split("  ", 1)
    data = (root / "assets" / name).read_bytes()
    if hashlib.sha256(data).hexdigest() != want or data not in exe:
        sys.exit(f"exe 里缺帮助页文件 {name}")
print(f"帮助页文件：{len(lines)} 个都在 exe 里")
PYEOF
echo "提交   $(git -C "$OLDPWD" rev-parse HEAD)"
echo "大小   $(wc -c < "$exe" | tr -d ' ')"
echo "SHA256 $("$PY" -c 'import hashlib,sys;print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$exe")"
