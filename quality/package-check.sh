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
for req in "example.yaml" "docs/" "ops/" "scripts/" "升级.bat" "SHA256SUMS" "version-relay.exe" "tools/jfrog/jfrog.exe"; do
  if ! grep -qF "$req" <<<"$list"; then echo "G-H FAIL: missing $req"; fail=1; fi
done

ver="${TAG#v}"
tmp=$(mktemp -d)
python3 -c "import zipfile,sys; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])" "$ZIP" "$tmp" 2>/dev/null
exe=$(find "$tmp" -name 'version-relay.exe' | head -1)

# rc6 R6-4: the package ships its own tools (tools/jfrog/jfrog.exe, the
# v1 1.39.7 that passed G-B). SHA256SUMS must list every file under
# tools/ with the right hash, so a swapped or missing tool is caught.
if [ -d "$tmp" ]; then
  sums=$(find "$tmp" -name SHA256SUMS | head -1)
  if [ -n "$sums" ]; then
    pkgroot=$(dirname "$sums")
    if ! python3 - "$pkgroot" <<'PY'
import hashlib, os, sys
root = sys.argv[1]
want = {}
for line in open(os.path.join(root, "SHA256SUMS"), encoding="utf-8"):
    line = line.strip()
    if not line:
        continue
    h, _, name = line.partition(" ")
    want[name.lstrip(" *").replace("\\", "/")] = h.lower()
bad = 0
tools = os.path.join(root, "tools")
for dp, _, fns in os.walk(tools):
    for fn in fns:
        rel = os.path.relpath(os.path.join(dp, fn), root).replace(os.sep, "/")
        h = hashlib.sha256(open(os.path.join(dp, fn), "rb").read()).hexdigest()
        if rel not in want:
            print("G-H FAIL: " + rel + " not listed in SHA256SUMS"); bad = 1
        elif want[rel] != h:
            print("G-H FAIL: " + rel + " hash differs from SHA256SUMS"); bad = 1
sys.exit(bad)
PY
    then fail=1; fi
  fi
fi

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

# rc6 B5: verify SHA256SUMS covers version-relay.exe and every file under tools/ (if present)
# and that every listed checksum matches the extracted archive.
python3 - "$tmp" <<'PY' || fail=1
import hashlib, pathlib, sys
root = pathlib.Path(sys.argv[1])
sums_files = list(root.rglob("SHA256SUMS"))
if not sums_files:
    print("G-H FAIL: SHA256SUMS not found after extract")
    sys.exit(1)
sums_path = sums_files[0]
base = sums_path.parent
recorded = {}
for line in sums_path.read_text(encoding="utf-8").splitlines():
    line = line.strip()
    if not line or line.startswith("#"):
        continue
    parts = line.split(None, 1)
    if len(parts) != 2:
        print(f"G-H FAIL: malformed SHA256SUMS line: {line}")
        sys.exit(1)
    h, rel = parts[0].lower(), parts[1].lstrip("*").replace("\\", "/").lstrip("./")
    recorded[rel] = h
for rel, want in recorded.items():
    p = base / rel
    if not p.is_file():
        print(f"G-H FAIL: SHA256SUMS entry missing in zip: {rel}")
        sys.exit(1)
    got = hashlib.sha256(p.read_bytes()).hexdigest().lower()
    if got != want:
        print(f"G-H FAIL: SHA256 mismatch for {rel}: got {got} want {want}")
        sys.exit(1)
tools_dir = base / "tools"
if tools_dir.is_dir():
    for f in sorted(tools_dir.rglob("*")):
        if f.is_file():
            rel = f.relative_to(base).as_posix()
            if rel not in recorded:
                print(f"G-H FAIL: tools file not covered by SHA256SUMS: {rel}")
                sys.exit(1)
print(f"G-H SHA256SUMS verified ({len(recorded)} entries, tools covered)")
PY

rm -rf "$tmp"
[ "$fail" = 0 ] && echo "G-H PASS $ZIP $TAG" || echo "G-H FAIL $ZIP $TAG"
exit $fail
