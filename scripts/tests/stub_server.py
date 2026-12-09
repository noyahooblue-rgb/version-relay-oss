#!/usr/bin/env python3
"""Test doubles for scripts/tests/run_tests.sh (M4 harness).

Two modes, one process each:

  relay       — stands in for VersionRelay's read endpoints:
                GET /api/jfrog/targets/expand -> $STUB_STATE_DIR/relay_targets.json
                GET /api/manifest             -> $STUB_STATE_DIR/manifest.txt
                                                 + X-Sealed from $STUB_STATE_DIR/sealed
                Optional status overrides: relay_targets_status /
                manifest_status files holding one HTTP status code.

  artifactory — stands in for the Artifactory REST surface the
                backup script uses, rooted at /artifactory:
                PUT  /artifactory/<path>                  -> store under remote/
                GET  /artifactory/api/storage/<p>?list&deep=1 -> recursive list
                GET  /artifactory/api/storage/<p>          -> file info
                Control files: fail_list (list -> 500),
                drop_put (PUT answers 201 but stores nothing),
                empty_sha (newline-separated remote paths whose
                sha256 reads back empty),
                bad_sha1 (newline-separated remote paths whose
                sha1 reads back wrong — list and info),
                bad_md5 / bad_size (same per-path style: md5 reads
                back wrong / reported size is actual+13 — list and
                info), omit_sha1 / omit_md5 / omit_size (same
                per-path style: the field is left out of list and
                info entirely — the script must judge the file
                inconsistent, never skip it as consistent),
                sha2_list (list entries carry the sha256 value
                under the field name "sha2" instead of "sha256"),
                no_sha256_list (list entries omit sha256/sha2 but
                keep sha1/md5/size — the script must classify by
                the triple WITHOUT per-file info queries),
                sparse_list (list entries carry only uri/size —
                the script must fall back to per-file info queries),
                escape_json (both stubs emit Go-style escaped JSON:
                non-ASCII and & < > in unicode-escape form),
                escape_slash (both stubs escape every / inside JSON
                string values as \\/ — legal JSON the script's decoder
                must map back to /), bad_escape_list (list gains a
                synthetic entry whose uri carries the control file's
                raw bytes as an escape sequence, e.g. \\n or \\q —
                the script must reject it as a parse error),
                bad_escape_targets (the BADESC token in the targets
                fixture is replaced by the control file's raw bytes,
                e.g. \\t — same expectation on the expand side),
                truncate_list (list answers 200 with a JSON body cut
                mid-stream), put_forbidden (newline-separated repo
                paths whose PUT is refused 403; a file planted under
                plant/<repo path> is stored at that path first,
                simulating a third party writing after precheck),
                hang_targets (relay only: targets answer delayed 20s).

Every request is appended to requests-<mode>.log in the state dir
as "METHOD raw-path" so tests can assert zero-PUT / no-DELETE.
State lives entirely in files under STUB_STATE_DIR; the harness
resets it between cases without restarting the servers.
"""

import hashlib
import json
import os
import shutil
import sys
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STATE = os.environ["STUB_STATE_DIR"]
MODE = sys.argv[1]
PORT = int(sys.argv[2])


def log_request(method, raw_path):
    with open(os.path.join(STATE, "requests-%s.log" % MODE), "a", encoding="utf-8") as fh:
        fh.write("%s %s\n" % (method, raw_path))


def read_control(name):
    path = os.path.join(STATE, name)
    if os.path.exists(path):
        with open(path, encoding="utf-8") as fh:
            return fh.read().strip()
    return None


def read_control_bytes(name):
    path = os.path.join(STATE, name)
    if os.path.exists(path):
        with open(path, "rb") as fh:
            return fh.read().strip()
    return None


def empty_sha_set():
    raw = read_control("empty_sha")
    if not raw:
        return set()
    return {ln.strip() for ln in raw.splitlines() if ln.strip()}


def forbidden_put_set():
    raw = read_control("put_forbidden")
    if not raw:
        return set()
    return {ln.strip() for ln in raw.splitlines() if ln.strip()}


def dump_json(payload):
    """Serialize like the real servers do. With the escape_json
    control present, mimic Go's encoding/json defaults: non-ASCII
    escaped as \\uXXXX and & < > as \\u0026/\\u003c/\\u003e. With the
    escape_slash control present, every / (which only ever occurs
    inside string values in these payloads) is written as \\/."""
    if read_control("escape_json") is None:
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    else:
        raw = json.dumps(payload, ensure_ascii=True).encode("utf-8")
        raw = raw.replace(b"&", b"\\u0026").replace(b"<", b"\\u003c").replace(b">", b"\\u003e")
    if read_control("escape_slash") is not None:
        raw = raw.replace(b"/", b"\\/")
    return raw


def sha256_of(path):
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def sha1_of(path):
    h = hashlib.sha1()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def md5_of(path):
    h = hashlib.md5()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def bad_sha1_set():
    raw = read_control("bad_sha1")
    if not raw:
        return set()
    return {ln.strip() for ln in raw.splitlines() if ln.strip()}


def path_set(name):
    raw = read_control(name)
    if not raw:
        return set()
    return {ln.strip() for ln in raw.splitlines() if ln.strip()}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):  # keep the harness output clean
        pass

    def _send(self, code, body=b"", ctype="application/json", extra=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        if body:
            self.wfile.write(body)

    def _path_query(self):
        parts = urllib.parse.urlparse(self.path)
        return (urllib.parse.unquote(parts.path),
                urllib.parse.parse_qs(parts.query, keep_blank_values=True))

    # ---------- relay mode ----------
    def relay_get(self, path, query):
        if path == "/api/jfrog/targets/expand":
            if read_control("hang_targets") is not None:
                time.sleep(20)
            status = read_control("relay_targets_status")
            if status:
                return self._send(int(status), b"stub forced status")
            fixture = os.path.join(STATE, "relay_targets.json")
            if not os.path.exists(fixture):
                return self._send(404, b"no fixture")
            with open(fixture, "rb") as fh:
                raw = fh.read()
            if read_control("escape_json") is not None:
                raw = dump_json(json.loads(raw.decode("utf-8")))
            elif read_control("escape_slash") is not None:
                # dump_json applies the slash escaping when the
                # fixture is re-serialized; on the raw path do it
                # here (fixture JSON has / only inside strings).
                raw = raw.replace(b"/", b"\\/")
            bad_esc = read_control_bytes("bad_escape_targets")
            if bad_esc is not None:
                raw = raw.replace(b"BADESC", bad_esc)
            return self._send(200, raw)
        if path == "/api/manifest":
            status = read_control("manifest_status")
            if status:
                return self._send(int(status), b"stub forced status")
            fixture = os.path.join(STATE, "manifest.txt")
            if not os.path.exists(fixture):
                return self._send(404, b"no fixture")
            sealed = read_control("sealed") or "true"
            with open(fixture, "rb") as fh:
                body = fh.read()
            return self._send(200, body, "text/plain; charset=utf-8",
                              {"X-Sealed": sealed})
        return self._send(404, b"not found")

    # ---------- artifactory mode ----------
    def remote_fs(self, repo_path):
        return os.path.join(STATE, "remote", *repo_path.split("/"))

    def art_get(self, path, query):
        prefix = "/artifactory/api/storage/"
        if not path.startswith(prefix):
            return self._send(404, b"not found")
        repo_path = path[len(prefix):]
        if "list" in query:
            if read_control("fail_list") is not None:
                return self._send(500, b"stub forced list failure")
            base = self.remote_fs(repo_path)
            if not os.path.isdir(base):
                return self._send(404, b"folder not found")
            empties = empty_sha_set()
            bad1 = bad_sha1_set()
            badm = path_set("bad_md5")
            badsz = path_set("bad_size")
            om1 = path_set("omit_sha1")
            omm = path_set("omit_md5")
            oms = path_set("omit_size")
            sha2_list = read_control("sha2_list") is not None
            no_sha256 = read_control("no_sha256_list") is not None
            sparse = read_control("sparse_list") is not None
            files = []
            for dirpath, _dirnames, filenames in os.walk(base):
                for name in sorted(filenames):
                    full = os.path.join(dirpath, name)
                    rel_fs = os.path.relpath(full, os.path.join(STATE, "remote"))
                    rel_repo = rel_fs.replace(os.sep, "/")
                    rel_inner = os.path.relpath(full, base).replace(os.sep, "/")
                    entry = {
                        "uri": "/" + rel_inner,
                        "size": os.path.getsize(full),
                        "lastModified": "2026-01-01T00:00:00.000Z",
                        "folder": False,
                    }
                    if rel_repo in badsz:
                        entry["size"] = os.path.getsize(full) + 13
                    if rel_repo in oms:
                        del entry["size"]
                    if rel_repo in path_set("omit_size_list"):
                        entry.pop("size", None)
                    if not sparse:
                        if rel_repo not in om1:
                            entry["sha1"] = "0" * 40 if rel_repo in bad1 else sha1_of(full)
                        if rel_repo not in omm:
                            entry["md5"] = "0" * 32 if rel_repo in badm else md5_of(full)
                        digest = "" if rel_repo in empties else sha256_of(full)
                        if sha2_list:
                            entry["sha2"] = digest
                        elif not no_sha256:
                            entry["sha256"] = digest
                    files.append(entry)
            files.sort(key=lambda f: f["uri"])
            bad_esc = read_control_bytes("bad_escape_list")
            if bad_esc is not None:
                # Synthetic entry whose uri placeholder is swapped
                # for the raw escape bytes after serialization, so
                # the JSON text carries e.g. a literal \n or \q
                # escape inside the string.
                files.append({
                    "uri": "/badBADESCname.txt",
                    "size": 1,
                    "lastModified": "2026-01-01T00:00:00.000Z",
                    "folder": False,
                    "sha1": "0" * 40,
                    "sha256": "0" * 64,
                })
            payload = {
                "uri": "http://stub/artifactory/api/storage/" + repo_path,
                "created": "2026-01-01T00:00:00.000Z",
                "files": files,
            }
            body = dump_json(payload)
            if bad_esc is not None:
                body = body.replace(b"BADESC", bad_esc)
            if read_control("truncate_list") is not None:
                body = body[: len(body) * 3 // 5]
            return self._send(200, body)
        # file info
        fs_path = self.remote_fs(repo_path)
        if os.path.isdir(fs_path):
            return self._send(200, dump_json(
                {"uri": "http://stub/artifactory/api/storage/" + repo_path}))
        if not os.path.isfile(fs_path):
            return self._send(404, b"file not found")
        empties = empty_sha_set()
        checksums = {}
        if repo_path not in path_set("omit_sha1"):
            checksums["sha1"] = "0" * 40 if repo_path in bad_sha1_set() else sha1_of(fs_path)
        if repo_path not in path_set("omit_md5"):
            checksums["md5"] = "0" * 32 if repo_path in path_set("bad_md5") else md5_of(fs_path)
        checksums["sha256"] = "" if repo_path in empties else sha256_of(fs_path)
        payload = {
            "uri": "http://stub/artifactory/api/storage/" + repo_path,
            "checksums": checksums,
        }
        if repo_path not in path_set("omit_size"):
            payload["size"] = os.path.getsize(fs_path) + (13 if repo_path in path_set("bad_size") else 0)
        return self._send(200, dump_json(payload))

    def art_put(self, path):
        if not path.startswith("/artifactory/") or path.startswith("/artifactory/api/"):
            return self._send(404, b"not found")
        repo_path = path[len("/artifactory/"):]
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        if repo_path in forbidden_put_set():
            # Simulate the dedicated account's missing overwrite
            # permission: a third party wrote this path after the
            # script's precheck (the planted content, if any, is
            # what now sits there) and the PUT itself is refused.
            plant = os.path.join(STATE, "plant", *repo_path.split("/"))
            if os.path.isfile(plant):
                dest = self.remote_fs(repo_path)
                os.makedirs(os.path.dirname(dest), exist_ok=True)
                shutil.copyfile(plant, dest)
                os.remove(plant)
            return self._send(403, b"stub: overwrite forbidden")
        if read_control("drop_put") is None:
            fs_path = self.remote_fs(repo_path)
            os.makedirs(os.path.dirname(fs_path), exist_ok=True)
            with open(fs_path, "wb") as fh:
                fh.write(body)
        return self._send(201, b'{"uri":"http://stub/stored"}')

    # ---------- dispatch ----------
    def _dispatch(self, method):
        log_request(method, self.path)
        path, query = self._path_query()
        if MODE == "relay":
            if method == "GET":
                return self.relay_get(path, query)
        else:
            if method == "GET":
                return self.art_get(path, query)
            if method == "PUT":
                return self.art_put(path)
        return self._send(405, b"method not allowed by stub")

    def do_GET(self):
        self._dispatch("GET")

    def do_PUT(self):
        self._dispatch("PUT")

    def do_DELETE(self):
        self._dispatch("DELETE")

    def do_POST(self):
        self._dispatch("POST")

    def do_HEAD(self):
        self._dispatch("HEAD")


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
