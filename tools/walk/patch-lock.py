#!/usr/bin/env python3
"""Scratch-only fixture tool: set or clear a persisted login lock
for walk-user in the scratch data dir (users.json login_by_ip).
Usage: patch-lock.py lock|clear"""
import json
import sys
from datetime import datetime, timedelta, timezone

import os
PATH = os.environ.get("VR_USERS_JSON", "")
if not PATH:
    sys.exit("VR_USERS_JSON (fixture users.json path) is required")
IP = "198.19.0.55"

with open(PATH, encoding="utf-8") as f:
    data = json.load(f)
for u in data["users"]:
    if u["name"] == "walk-user":
        if sys.argv[1] == "lock":
            until = datetime.now(timezone.utc) + timedelta(minutes=15)
            u["login_by_ip"] = {IP: {"failures": 5, "locked_until": until.strftime("%Y-%m-%dT%H:%M:%S.%fZ")}}
        else:
            u.pop("login_by_ip", None)
        break
else:
    sys.exit("walk-user not found")
with open(PATH, "w", encoding="utf-8") as f:
    json.dump(data, f, ensure_ascii=False, indent=1)
print("patched:", sys.argv[1])
