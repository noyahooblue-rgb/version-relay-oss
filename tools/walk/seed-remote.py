#!/usr/bin/env python3
"""Seed the scratch stub's remote state with extra files.
Usage:
  seed-remote.py bogus <folder> <count>   add <count> mismatched
      remote files under example-repo/<folder>/ (blocked folder)
  seed-remote.py clear-bogus              remove all bogus files
Bogus files are named bogus-<i>.bin with a fixed wrong sha."""
import json
import sys

import os
PATH = os.environ.get("VR_STUB_STATE", "")
if not PATH:
    sys.exit("VR_STUB_STATE (jfrog stub state file) is required")
with open(PATH, encoding="utf-8") as f:
    st = json.load(f)
files = st["files"]
mode = sys.argv[1]
if mode == "bogus":
    folder, count = sys.argv[2], int(sys.argv[3])
    for i in range(count):
        files[f"example-repo/{folder}/bogus-{i:04d}.bin"] = "f" * 64
    print(f"seeded {count} bogus files under {folder}")
elif mode == "clear-bogus":
    keys = [k for k in files if "/bogus-" in k]
    for k in keys:
        del files[k]
    print(f"removed {len(keys)} bogus files")
else:
    sys.exit("unknown mode")
with open(PATH, "w", encoding="utf-8") as f:
    json.dump(st, f, ensure_ascii=False)
