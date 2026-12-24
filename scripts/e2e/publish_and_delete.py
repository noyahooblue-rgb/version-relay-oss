#!/usr/bin/env python3
"""0.9.1 checks against a running VersionRelay and a real Artifactory.

Called by run_e2e_ci.sh after its main chain. Proves that

  1. three versions (one above 200 MB) published together arrive with the
     size and SHA-1 sent, and no more files are counted done than there are;
  2. while a layer is publishing, a request for other versions is refused
     with 409 "publishing" and the same request returns the running job;
  3. a version cannot be deleted while its layer is publishing, neither at
     the start nor while its files are being sent;
  4. deleting a published version on the relay, and restoring it, leaves
     every file on Artifactory exactly as it was (path, size, SHA-1,
     modification time) — in a sealed layer and in an open unseal window.

Reads Artifactory with AQL searches only. Fictional data only. Standard
library only. The password comes from the environment, never argv.
"""

import argparse
import hashlib
import json
import os
import sys
import time
import urllib.error
import urllib.request

LAYER = "演示项目/DEMO-B45/正式版本"
NAMES = [f"DEMO-G-APP_V02.1Y_B45.0{i}" for i in range(1, 5)]
CHUNK = 8 << 20


class Relay:
    def __init__(self, url, cookies, csrf):
        self.url = url
        self.headers = {"Cookie": cookies, "X-CSRF-Token": csrf, "Origin": url}

    def post(self, path, body, raw=False):
        data = body if raw else json.dumps(body).encode()
        headers = dict(self.headers)
        headers["Content-Type"] = "application/octet-stream" if raw else "application/json"
        req = urllib.request.Request(self.url + path, data=data, headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=300) as r:
                return r.status, json.loads(r.read() or b"{}")
        except urllib.error.HTTPError as e:
            return e.code, json.loads(e.read() or b"{}")

    def ok(self, path, body, raw=False, want=(200,)):
        code, resp = self.post(path, body, raw)
        check(code in want, f"{path} -> {code} {resp}")
        return resp


def check(cond, what):
    if not cond:
        sys.exit("FAIL: " + what)


def say(msg):
    print(time.strftime("[%H:%M:%S] ", time.gmtime()) + msg, flush=True)


def remote_files(args, password):
    """Every file under the four versions, as {path: (size, sha1, modified)}."""
    names = ",".join(json.dumps({"path": {"$match": f"*{n}*"}}) for n in NAMES)
    aql = f'items.find({{"repo":"{args.repo}","type":"file","$or":[{names}]}}).include("repo","path","name","size","actual_sha1","modified")'
    mgr = urllib.request.HTTPPasswordMgrWithPriorAuth()
    mgr.add_password(None, args.artifactory, args.user, password, is_authenticated=True)
    opener = urllib.request.build_opener(urllib.request.HTTPBasicAuthHandler(mgr))
    req = urllib.request.Request(args.artifactory + "/artifactory/api/search/aql", data=aql.encode(),
                                 headers={"Content-Type": "text/plain"}, method="POST")
    with opener.open(req, timeout=60) as r:
        items = json.load(r)["results"]
    return {i["path"] + "/" + i["name"]: (i["size"], i["actual_sha1"], i["modified"]) for i in items}


def put(relay, rel, data):
    parts = rel.split("/")
    for n in range(1, len(parts)):
        relay.ok("/api/mkdir", {"path": "/".join(parts[:n])}, want=(200, 409))
    up = relay.ok("/api/upload/init", {"target": rel, "size": len(data), "sha256": hashlib.sha256(data).hexdigest()})
    size = up.get("chunk_size", CHUNK)
    for i in range(0, len(data), size):
        relay.ok(f"/api/upload/chunk?id={up['upload_id']}&index={i // size}", data[i:i + size], raw=True)
    relay.ok("/api/upload/complete", {"upload_id": up["upload_id"]})


def make_version(relay, name, big_mb=0):
    files = {"demo.jar": os.urandom(300_000), "docs/说明.txt": name.encode()}
    if big_mb:
        files["demo-big.bin"] = os.urandom(big_mb << 20)
    for rel, data in files.items():
        put(relay, f"{LAYER}/{name}/{rel}", data)
    return {f"{name}/{rel}": (len(data), hashlib.sha1(data).hexdigest()) for rel, data in files.items()}


def check_arrived(remote, sent):
    """Artifactory holds exactly the files sent, with their size and SHA-1."""
    got = {p[p.index("DEMO-G-APP_"):]: v[:2] for p, v in remote.items()}
    wrong = {p for p in got.keys() | sent.keys() if got.get(p) != sent.get(p)}
    check(not wrong, f"Artifactory differs from what was sent: {sorted(wrong)}")


def wait_sending(relay, job):
    """Returns a version whose files are being sent right now."""
    for _ in range(6000):
        st = relay.ok("/api/publish/status", {"id": job})
        for f in (st.get("jfrog_task") or {}).get("folders") or []:
            if f.get("phase") == "上传中":
                return f["name"]
        check(st["pipeline"]["state"] == "publishing", "the publish ended before any version was seen being sent")
        time.sleep(0.02)
    check(False, "no version was sent within the time limit")


def wait_published(relay, job):
    """Polls to the end; the task's counters must stay within its totals."""
    seen = 0
    for _ in range(900):
        st = relay.ok("/api/publish/status", {"id": job})
        task, pipe = st.get("jfrog_task") or {}, st["pipeline"]
        for f in task.get("folders") or []:
            seen += 1
            done = f["uploaded_count"] + f["skipped_count"] + f["failed_count"] + f.get("batch_done", 0)
            check(done <= f["file_count"], f"{f['name']}: {done} files done of {f['file_count']}")
            check(f["done_bytes"] <= f["total_bytes"], f"{f['name']}: {f['done_bytes']} bytes of {f['total_bytes']}")
        if pipe["state"] != "publishing":
            check(pipe["state"] == "published", f"publish ended as {pipe['state']}: {pipe.get('reason')}")
            check(task.get("state") == "done", f"task ended as {task.get('state')}")
            check(seen > 0, "the task never listed its versions")
            say(f"PASS counters stayed within the totals ({seen} readings); sent {task['uploaded_count']}, found already there {task['skipped_count']}")
            return
        time.sleep(0.3)
    check(False, "publish did not end within its time limit")


def layer_state(relay):
    return relay.ok("/api/seal/layer-status", {"path": LAYER}).get("state")


def delete_token(relay, name):
    resp = relay.ok("/api/delete/prepare", {"path": f"{LAYER}/{name}"})
    check(resp.get("token"), f"{name} cannot be deleted: {resp['preview'].get('blockers')}")
    return resp["token"]


def delete(relay, name, token):
    return relay.post("/api/delete", {"path": f"{LAYER}/{name}", "token": token, "confirm_name": name, "reason": "DEMO 实测"})


def trashed(relay, name):
    for it in relay.ok("/api/trash/list", {})["items"]:
        if it["rel"] == f"{LAYER}/{name}":
            return it["session"]
    return ""


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--relay", required=True)
    ap.add_argument("--artifactory", required=True)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--user", required=True)
    ap.add_argument("--big-mb", type=int, default=230)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()
    password = os.environ["E2E_UPLOADER_PASS"]
    relay = Relay(args.relay, os.environ["E2E_COOKIE"], os.environ["E2E_CSRF"])
    record = {}

    def same(what):
        now = remote_files(args, password)
        record[what] = now
        changed = {p for p in before.keys() | now.keys() if before.get(p) != now.get(p)}
        check(not changed, f"{what}: Artifactory changed: {sorted(changed)}")
        say(f"PASS {what}: {len(now)} files on Artifactory, all unchanged")

    v1, v2, v3, v4 = NAMES
    sent = {}
    for n in (v1, v2, v3):
        sent.update(make_version(relay, n, args.big_mb if n == v3 else 0))
    say(f"three versions uploaded to the relay, {len(sent)} files, one of {args.big_mb} MB")

    # 1-3: publish together, and what is refused meanwhile.
    token = delete_token(relay, v1)
    start = {"path": LAYER, "folders": [v1, v2, v3]}
    job = relay.ok("/api/publish/start", start)["pipeline"]["id"]
    code, resp = relay.post("/api/publish/start", {"path": LAYER, "folders": [v1]})
    check(code == 409 and resp.get("code") == "publishing", f"other versions while publishing: {code} {resp}")
    say(f"PASS other versions while publishing: 409 {resp['error']}")
    again = relay.ok("/api/publish/start", start)
    check(again["existing"] and again["pipeline"]["id"] == job, f"the same request: {again}")
    say("PASS the same request returns the running job")
    code, resp = delete(relay, v1, token)
    check(code == 409 or (code == 403 and resp.get("code") == "sealed"), f"delete right after the start: {code} {resp}")
    say(f"PASS delete right after the start: {code} {resp['error']}")
    name = wait_sending(relay, job)
    code, resp = delete(relay, name, "never looked at: the running task refuses first")
    check(code == 409 and "JFrog 上传任务" in resp.get("error", ""), f"delete while sending: {code} {resp}")
    still = relay.ok("/api/publish/status", {"id": job})["pipeline"]["state"]
    check(still == "publishing", f"the publish had already ended ({still}); this run proves nothing")
    say(f"PASS delete while sending: 409 {resp['error']}")
    wait_published(relay, job)
    before = remote_files(args, password)
    check_arrived(before, sent)
    say(f"PASS published, {len(sent)} files on Artifactory with the size and SHA-1 sent")

    # 4a: delete from the sealed layer (background task, then sealed again).
    code, resp = delete(relay, v1, delete_token(relay, v1))
    check(code == 202, f"delete from a sealed layer: {code} {resp}")
    for _ in range(120):
        if trashed(relay, v1) and layer_state(relay) == "sealed":
            break
        time.sleep(0.5)
    check(trashed(relay, v1) and layer_state(relay) == "sealed", "the layer was not sealed again after the delete")
    same("delete from a sealed layer")

    # 4b: in an open unseal window: restore, delete a locked version, restore it.
    relay.ok("/api/unseal", {"path": LAYER, "confirm_name": LAYER.rsplit("/", 1)[1], "mode": "append"})
    relay.ok("/api/trash/restore", {"session": trashed(relay, v1)})
    same("restore of that version")
    code, resp = delete(relay, v2, delete_token(relay, v2))
    check(code == 200, f"delete in the window: {code} {resp}")
    same("delete of a locked version in the unseal window")
    back = relay.ok("/api/trash/restore", {"session": trashed(relay, v2)})
    check(back.get("relocked") is True, f"not locked again: {back}")
    same("restore of the locked version")

    # Once the first publish is over, another version goes through.
    sent.update(make_version(relay, v4))
    job = relay.ok("/api/publish/start", {"path": LAYER, "folders": [v4]})["pipeline"]["id"]
    wait_published(relay, job)
    now = remote_files(args, password)
    record["after the fourth version"] = now
    check_arrived(now, sent)
    check(all(now.get(p) == v for p, v in before.items()), "the fourth version changed the others")
    say("PASS a later request publishes the other version, the first three unchanged")

    with open(args.out, "w", encoding="utf-8") as f:
        json.dump({"published": before, **record}, f, ensure_ascii=False, indent=1)
    say("PUBLISH AND DELETE PASSED")


if __name__ == "__main__":
    main()
