#!/usr/bin/env bash
# G-H (): verify a release zip: required manifest +
# actually execute the binary's `version` subcommand and compare with tag.
# Usage: package-check.sh <zip> <tag> [--bin <host-runnable-binary>]
set -u
ZIP="${1:?zip}"; TAG="${2:?tag}"; shift 2
HOST_BIN=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --bin) HOST_BIN="${2:-}"; shift 2 ;;
    *) shift ;;
  esac
done

fail=0
list=$(python3 -c "import zipfile,sys; print('\n'.join(zipfile.ZipFile(sys.argv[1]).namelist()))" "$ZIP") || { echo "G-H FAIL: unreadable zip $ZIP"; exit 1; }
for req in "example.yaml" "docs/" "ops/" "scripts/" "升级.bat" "SHA256SUMS" "version-relay.exe"; do
  if ! grep -qF "$req" <<<"$list"; then echo "G-H FAIL: missing $req"; fail=1; fi
done

ver="${TAG#v}"
tmp=$(mktemp -d)
python3 -c "import zipfile,sys; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])" "$ZIP" "$tmp" 2>/dev/null
exe=$(find "$tmp" -name 'version-relay.exe' | head -1)

# Every .bat must be pure CRLF: cmd.exe misparses LF-only batch files
# (rc5 field report: 升级.bat printed garbage on a code page 936 console).
while IFS= read -r -d '' bat; do
  if python3 -c "import sys; b=open(sys.argv[1],'rb').read(); sys.exit(0 if b.count(b'\n')==b.count(b'\r\n') else 1)" "$bat"; then :; else
    echo "G-H FAIL: ${bat#$tmp/} has LF-only line endings (must be CRLF)"; fail=1
  fi
done < <(find "$tmp" -iname '*.bat' -print0)

# Run `version` subcommand against the runnable binary (Windows runs exe directly;
# Linux CI passes --bin built with the exact same ldflags) and require exact match.
run_bin=""
if [ -n "$HOST_BIN" ] && [ -x "$HOST_BIN" ]; then
  run_bin="$HOST_BIN"
elif [ -n "$exe" ] && [ -x "$exe" ] && [[ "$(uname -s)" == MINGW* || "$(uname -s)" == MSYS* || "$(uname -s)" == CYGWIN* ]]; then
  run_bin="$exe"
fi

if [ -n "$run_bin" ]; then
  actual=$("$run_bin" version 2>&1 | tr -d '\r\n')
  echo "G-H version output: $actual (expected contains: $ver)"
  if ! grep -qF "$ver" <<<"$actual"; then
    echo "G-H FAIL: binary version '$actual' != tag '$TAG'"
    fail=1
  fi
elif [ -n "$exe" ]; then
  echo "G-H FAIL: cannot execute $exe on $(uname -s) without --bin; refusing strings-only fallback"
  fail=1
fi

rm -rf "$tmp"
[ "$fail" = 0 ] && echo "G-H PASS $ZIP $TAG" || echo "G-H FAIL $ZIP $TAG"
exit $fail
