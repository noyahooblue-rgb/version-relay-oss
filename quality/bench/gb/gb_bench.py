#!/usr/bin/env python3
"""G-B Artifactory speed bench (qm7zsdrk #417/#418), Windows-native.

Three builds (0.8.6 baseline, rc4, 9b candidate) x scenarios, rotated
order per repeat so no build always runs first on a warm/cold cache:

  S1  new 600 MB upload (unique content: no checksum hit possible)
  S2  same 600 MB content under a new version path (checksum hit)
  S3  100 small files
  S4  100 small files with HTTP(S)_PROXY set to the counting proxy;
      proxy request count proves the transport honours the proxy
  S5  start a 600 MB upload, stop it from the API (the browser stop
      button's endpoint); stop latency, leftover CLI processes and
      remote partial artefacts are recorded
  S6  layer with 200 historical versions + 1 new version: full plan
      (remote precheck) wall time and remote query count, merged
      query builds vs unmerged builds

Red lines (#417): per-scenario median of rc4 and of 9b must each be
<= 1.2x the 0.8.6 median; S5 stop median <= 5 s with no leftover
process and no remote partial. Targets (reported, not red): S3
median <= 5 s, S2 median <= 3 s.

Real environment required for a real run: Windows, the three exes,
JFrog CLI 1.39.7 configured against a local Artifactory, and DEMO-
prefixed repositories. This script never removes anything remote;
every run writes under fresh DEMO- names and leaves cleanup to the
operator. --dry-run validates arguments and prints the run plan
without touching any exe, CLI or server; it invents no numbers.
--self-test exercises the pure helpers (medians, verdicts, plan).

Remote query counting: a tiny counting forward proxy is started for
every scenario and HTTP_PROXY/HTTPS_PROXY point at it, so counts are
comparable across builds (S4 is the scenario that asserts on them).
Artifactory must therefore be reached through a proxy-eligible host
name/IP, not a bare loopback name that clients bypass; pass
--no-proxy-count to disable (counts then print NOT_COVERED).
CLI process counting polls the process list for the CLI image name
and records distinct PIDs seen during the scenario window.
"""
import argparse
import hashlib
import http.client
import json
import os
import platform
import re
import shutil
import socket
import statistics
import subprocess
import sys
import threading
import time
import urllib.parse
from pathlib import Path

USER, PASS = "gbadmin", "Gb-Pass-2026-42!"
BUILDS = ["086", "rc4", "9b"]
SCENARIOS = ["S1", "S2", "S3", "S4", "S5", "S6"]
TERMINAL = {"done", "failed", "stopped", "completed", "success", "error"}


def median(xs):
    return statistics.median(xs) if xs else None


def verdicts(rows):
    """rows: {(scenario, build): [wall_s,...]} -> (red list, table)."""
    red, table = [], {}
    for sc in SCENARIOS:
        table[sc] = {}
        base = median(rows.get((sc, "086"), []))
        for b in BUILDS:
            med = median(rows.get((sc, b), []))
            table[sc][b] = med
            if sc == "S5":
                if med is not None and med > 5:
                    red.append(f"S5 {b} stop median {med:.2f}s > 5s")
            elif b != "086" and base and med is not None and med > base * 1.2:
                red.append(f"{sc} {b} median {med:.2f}s > 1.2x 086 median {base:.2f}s")
    return red, table


def plan_runs(repeats, scenarios):
    """Rotated build order per repeat: repeat r starts at BUILDS[r%3]."""
    runs = []
    for r in range(repeats):
        order = BUILDS[r % 3:] + BUILDS[:r % 3]
        for sc in scenarios:
            for b in order:
                runs.append({"repeat": r + 1, "scenario": sc, "build": b})
    return runs


def pattern_block(seed, size=1 << 20):
    out = bytearray()
    cur = hashlib.sha256(seed.encode()).digest()
    while len(out) < size:
        out += cur
        cur = hashlib.sha256(cur).digest()
    return bytes(out[:size])


def write_pattern_file(path, seed, size):
    h = hashlib.sha256()
    left, i = size, 0
    with open(path, "wb") as f:
        while left > 0:
            blk = pattern_block(f"{seed}:{i}", min(1 << 20, left))
            f.write(blk)
            h.update(blk)
            left -= len(blk)
            i += 1
    return h.hexdigest()


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


# ---------------------------------------------------------- counting proxy
class CountingProxy:
    """HTTP forward proxy + CONNECT tunnel; counts requests by host."""

    def __init__(self):
        self.port = free_port()
        self.count = 0
        self.by_host = {}
        self.lock = threading.Lock()
        self.sock = socket.socket()
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", self.port))
        self.sock.listen(64)
        self.alive = True
        threading.Thread(target=self._accept, daemon=True).start()

    def reset(self):
        with self.lock:
            self.count = 0
            self.by_host = {}

    def snapshot(self):
        with self.lock:
            return self.count, dict(self.by_host)

    def _bump(self, host):
        with self.lock:
            self.count += 1
            self.by_host[host] = self.by_host.get(host, 0) + 1

    def _accept(self):
        while self.alive:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                return
            threading.Thread(target=self._handle, args=(conn,), daemon=True).start()

    def _handle(self, conn):
        try:
            conn.settimeout(120)
            buf = b""
            while b"\r\n\r\n" not in buf and len(buf) < 65536:
                chunk = conn.recv(65536)
                if not chunk:
                    return
                buf += chunk
            head, _, rest = buf.partition(b"\r\n\r\n")
            lines = head.split(b"\r\n")
            method, target = lines[0].split(b" ", 2)[:2]
            method, target = method.decode(), target.decode()
            if method == "CONNECT":
                host, _, port = target.rpartition(":")
                self._bump(host)
                upstream = socket.create_connection((host, int(port or 443)), timeout=30)
                conn.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
                self._pump(conn, upstream, rest)
                return
            parsed = urllib.parse.urlparse(target)
            host = parsed.hostname or ""
            port = parsed.port or 80
            self._bump(host)
            upstream = socket.create_connection((host, port), timeout=30)
            path = parsed.path or "/"
            if parsed.query:
                path += "?" + parsed.query
            out = [f"{method} {path} HTTP/1.1".encode()]
            for ln in lines[1:]:
                if not ln.lower().startswith(b"proxy-"):
                    out.append(ln)
            upstream.sendall(b"\r\n".join(out) + b"\r\n\r\n" + rest)
            self._pump(conn, upstream, b"")
        except OSError:
            pass
        finally:
            try:
                conn.close()
            except OSError:
                pass

    @staticmethod
    def _pump(a, b, first):
        def one_way(src, dst, initial):
            try:
                if initial:
                    dst.sendall(initial)
                while True:
                    data = src.recv(65536)
                    if not data:
                        break
                    dst.sendall(data)
            except OSError:
                pass
            finally:
                try:
                    dst.shutdown(socket.SHUT_WR)
                except OSError:
                    pass
        threading.Thread(target=one_way, args=(a, b, first), daemon=True).start()
        one_way(b, a, b"")


# ---------------------------------------------------------- CLI pid polling
class CliCounter:
    def __init__(self, image_name):
        self.image = image_name
        self.pids = set()
        self.alive = False
        self.thread = None

    def _poll_once(self):
        try:
            if platform.system() == "Windows":
                out = subprocess.run(
                    ["tasklist", "/FI", f"IMAGENAME eq {self.image}", "/FO", "CSV", "/NH"],
                    capture_output=True, text=True, timeout=15).stdout
                for line in out.splitlines():
                    parts = [p.strip('"') for p in line.split('","')]
                    if len(parts) > 1 and parts[1].isdigit():
                        self.pids.add(int(parts[1]))
            else:
                out = subprocess.run(["pgrep", "-x", self.image],
                                     capture_output=True, text=True, timeout=15).stdout
                for tok in out.split():
                    if tok.isdigit():
                        self.pids.add(int(tok))
        except Exception:
            pass

    def start(self):
        self.pids = set()
        self.alive = True

        def loop():
            while self.alive:
                self._poll_once()
                time.sleep(0.05)
        self.thread = threading.Thread(target=loop, daemon=True)
        self.thread.start()

    def stop(self):
        self.alive = False
        if self.thread:
            self.thread.join(timeout=5)
        self._poll_once()
        return len(self.pids)


# ---------------------------------------------------------- VR client
class Client:
    def __init__(self, host, port):
        self.host, self.port = host, port
        self.base = f"http://{host}:{port}"
        self.cookie = ""
        self.csrf = ""

    def req(self, method, path, body=None, headers=None, timeout=120):
        h = {"Origin": self.base}
        if self.cookie:
            h["Cookie"] = self.cookie
        if self.csrf and method == "POST":
            h["X-CSRF-Token"] = self.csrf
        if headers:
            h.update(headers)
        conn = http.client.HTTPConnection(self.host, self.port, timeout=timeout)
        try:
            conn.request(method, path, body=body, headers=h)
            resp = conn.getresponse()
            data = resp.read()
            return resp.status, dict((k.lower(), v) for k, v in resp.getheaders()), data
        finally:
            conn.close()

    def post_json(self, path, obj, timeout=600):
        code, _, data = self.req("POST", path, json.dumps(obj).encode(),
                                 {"Content-Type": "application/json"}, timeout)
        return code, (json.loads(data) if data else {})

    def login(self):
        form = urllib.parse.urlencode(
            {"username": USER, "password": PASS, "next": "/browse/"})
        code, headers, _ = self.req(
            "POST", "/login", form.encode(),
            {"Content-Type": "application/x-www-form-urlencoded"})
        m = re.search(r"vr_session=[^;]+", headers.get("set-cookie", ""))
        if code not in (200, 302) or not m:
            raise RuntimeError(f"login HTTP {code}")
        self.cookie = m.group(0)
        code, _, body = self.req("GET", "/browse/")
        m = re.search(rb'csrf:\s*"([^"]+)"', body)
        if code != 200 or not m:
            raise RuntimeError("no CSRF token after login")
        self.csrf = m.group(1).decode()


class Bench:
    def __init__(self, args):
        self.args = args
        self.proxy = None if args.no_proxy_count else CountingProxy()
        self.cli_counter = CliCounter(Path(args.jfrog_cli).name or "jfrog.exe")
        self.stamp = time.strftime("%Y%m%d%H%M%S")
        self.out = Path(args.out).resolve()
        self.logs = self.out / "logs"
        self.logs.mkdir(parents=True, exist_ok=True)
        self.rows = []          # one dict per executed run
        self.s1_content = {}    # (build, repeat) -> (seed, sha) for S2 reuse

    # ----- one build instance, fresh storage/data per scenario run
    def start_build(self, build, scenario, repeat, repo):
        exe = {"086": self.args.exe_086, "rc4": self.args.exe_rc4,
               "9b": self.args.exe_9b}[build]
        work = Path(self.args.work).resolve() / f"{build}-{scenario}-r{repeat}"
        if work.exists():
            for p in work.rglob("*"):
                try:
                    os.chmod(p, 0o755)
                except OSError:
                    pass
            shutil.rmtree(work)
        root, data = work / "storage", work / "data"
        root.mkdir(parents=True)
        data.mkdir(parents=True)
        host, port = self.args.host, free_port()
        cfg = work / "version-relay.yaml"
        cfg.write_text(
            "server:\n"
            f'  listen: "{host}:{port}"\n'
            "storage:\n"
            f'  root: "{root.as_posix()}"\n'
            f'  data_dir: "{data.as_posix()}"\n'
            "jfrog:\n"
            f'  cli_path: "{Path(self.args.jfrog_cli).as_posix()}"\n'
            f'  repo_name: "{repo}"\n'
            f'  server_id: "{self.args.server_id}"\n',
            encoding="utf-8")

        def cli(cli_args, inp=None):
            r = subprocess.run([str(exe)] + cli_args, input=inp,
                               capture_output=True, text=True, timeout=120)
            if r.returncode != 0:
                raise RuntimeError(f"{cli_args}: rc={r.returncode} {r.stdout} {r.stderr}")

        cli(["useradd", "-config", str(cfg), "--password-stdin", USER], PASS + "\n")
        cli(["user", "role", "-config", str(cfg), USER, "admin"])
        if host.startswith("127."):
            users_file = data / "users.json"
            udata = json.loads(users_file.read_text(encoding="utf-8"))
            for u in udata["users"]:
                if u["name"] == USER:
                    u["transition"] = True
            users_file.write_text(json.dumps(udata, ensure_ascii=False, indent=2),
                                  encoding="utf-8")
        else:
            cli(["user", "ip", "add", "-config", str(cfg), USER, host])
        env = dict(os.environ)
        if self.proxy:
            proxy_url = f"http://127.0.0.1:{self.proxy.port}"
            env["HTTP_PROXY"] = env["HTTPS_PROXY"] = proxy_url
            env["http_proxy"] = env["https_proxy"] = proxy_url
            # Only the VR bind host bypasses; Artifactory traffic must
            # go through the counting proxy even on loopback.
            env["NO_PROXY"] = env["no_proxy"] = host
        log = open(self.logs / f"{build}-{scenario}-r{repeat}.server.log", "wb")
        proc = subprocess.Popen([str(exe), "serve", "-config", str(cfg)],
                                stdout=log, stderr=subprocess.STDOUT, env=env)
        client = Client(host, port)
        deadline = time.time() + 120
        while time.time() < deadline:
            if proc.poll() is not None:
                raise RuntimeError(f"{build} server exited rc={proc.returncode}")
            try:
                code, _, _ = client.req("GET", "/api/health", timeout=5)
                if code == 200:
                    break
            except OSError:
                pass
            time.sleep(0.1)
        else:
            raise RuntimeError(f"{build} server not healthy")
        client.login()
        return {"exe": exe, "work": work, "root": root, "cfg": cfg,
                "proc": proc, "log": log, "client": client, "repo": repo}

    @staticmethod
    def stop_build(inst):
        proc = inst["proc"]
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=15)
        inst["log"].close()

    def seal(self, inst, layer):
        c = inst["client"]
        code, task = c.post_json("/api/seal", {"path": layer})
        if code != 202:
            raise RuntimeError(f"seal {layer}: HTTP {code} {task}")
        while True:
            code, st = c.post_json("/api/seal/status", {"task_id": task["task_id"]})
            if st["state"] != "running":
                break
            time.sleep(0.1)
        if st["state"] != "done":
            raise RuntimeError(f"seal {layer}: {st}")

    def jfrog_upload(self, inst, layer, folders=None, stop_after_s=None):
        """Returns (wall_s, task, stop_latency_s or None)."""
        c = inst["client"]
        code, plan = c.post_json("/api/jfrog/plan", {"path": layer, "light": True})
        if code != 200:
            raise RuntimeError(f"plan {layer}: HTTP {code} {plan}")
        body = {"path": layer}
        if folders is not None:
            body["folders"] = folders
        if isinstance(plan, dict) and plan.get("plan_digest"):
            body["plan_digest"] = plan["plan_digest"]
        if self.proxy:
            self.proxy.reset()
        self.cli_counter.start()
        t0 = time.perf_counter()
        code, started = c.post_json("/api/jfrog/upload", body)
        if code not in (200, 202):
            self.cli_counter.stop()
            raise RuntimeError(f"jfrog upload {layer}: HTTP {code} {started}")
        task_id = started["task_id"]
        stop_latency = None
        if stop_after_s is not None:
            time.sleep(stop_after_s)
            t_stop = time.perf_counter()
            code, resp = c.post_json("/api/jfrog/stop", {"task_id": task_id})
            if code != 200:
                self.cli_counter.stop()
                raise RuntimeError(f"jfrog stop: HTTP {code} {resp}")
            while True:
                code, task = c.post_json("/api/jfrog/status", {"task_id": task_id})
                if str(task.get("state", "")).lower() in TERMINAL:
                    break
                if time.perf_counter() - t_stop > 300:
                    raise RuntimeError("task never reached a terminal state after stop")
                time.sleep(0.1)
            stop_latency = time.perf_counter() - t_stop
        else:
            while True:
                code, task = c.post_json("/api/jfrog/status", {"task_id": task_id})
                if str(task.get("state", "")).lower() in TERMINAL:
                    break
                if time.perf_counter() - t0 > self.args.task_timeout:
                    raise RuntimeError(f"jfrog task timeout: {task}")
                time.sleep(0.2)
        wall = time.perf_counter() - t0
        cli_pids = self.cli_counter.stop()
        proxy_count, proxy_hosts = self.proxy.snapshot() if self.proxy else (None, {})
        return {"wall_s": round(wall, 3), "task_state": task.get("state"),
                "task": task, "stop_latency_s": (round(stop_latency, 3)
                                                 if stop_latency is not None else None),
                "cli_processes": cli_pids, "remote_queries": proxy_count,
                "remote_query_hosts": proxy_hosts}

    def art_remote_size(self, repo, remote_path):
        """Size of a remote artefact via the storage API, or None.
        Needs GB_ART_TOKEN or GB_ART_USER/GB_ART_PASS in the env."""
        token = os.environ.get("GB_ART_TOKEN", "")
        user = os.environ.get("GB_ART_USER", "")
        pw = os.environ.get("GB_ART_PASS", "")
        if not self.args.art_url or not (token or user):
            return "NOT_COVERED"
        url = (self.args.art_url.rstrip("/") + "/api/storage/" + repo + "/"
               + urllib.parse.quote(remote_path))
        parsed = urllib.parse.urlparse(url)
        conn_cls = (http.client.HTTPSConnection if parsed.scheme == "https"
                    else http.client.HTTPConnection)
        conn = conn_cls(parsed.hostname, parsed.port, timeout=60)
        headers = {}
        if token:
            headers["Authorization"] = "Bearer " + token
        elif user:
            import base64
            headers["Authorization"] = "Basic " + base64.b64encode(
                f"{user}:{pw}".encode()).decode()
        try:
            conn.request("GET", parsed.path, headers=headers)
            resp = conn.getresponse()
            data = resp.read()
            if resp.status == 404:
                return None
            if resp.status != 200:
                return f"HTTP {resp.status}"
            return int(json.loads(data).get("size", -1))
        except OSError as e:
            return f"error {e}"
        finally:
            conn.close()

    # ----- scenarios; each returns the row dict
    def run_one(self, build, scenario, repeat):
        repo = f"{self.args.repo_prefix}{build}-{scenario.lower()}-r{repeat}-{self.stamp}"
        layer = f"DEMO-GB/DEMO-{scenario}/正式版本"
        inst = self.start_build(build, scenario, repeat, repo)
        row = {"build": build, "scenario": scenario, "repeat": repeat, "repo": repo}
        try:
            big = self.args.big_mb << 20
            if scenario in ("S1", "S2", "S5"):
                ver = f"DEMO-G-GB_V01.1Y_B{repeat:03d}.01"
                d = inst["root"] / layer / ver
                d.mkdir(parents=True)
                if scenario == "S2" and (build, repeat) in self.s1_content:
                    seed = self.s1_content[(build, repeat)]
                else:
                    seed = f"gb-{build}-{scenario}-r{repeat}-{self.stamp}"
                    if scenario == "S1":
                        self.s1_content[(build, repeat)] = seed
                sha = write_pattern_file(d / "big.bin", seed, big)
                row["content_sha256"] = sha
                self.seal(inst, layer)
                if scenario == "S5":
                    res = self.jfrog_upload(inst, layer, stop_after_s=self.args.stop_after)
                    row.update(res)
                    row["wall_s"] = res["stop_latency_s"]
                    # Remote partial: any artefact for this version whose
                    # size is not the full file, or a folder listing with
                    # an incomplete big.bin. Path shape follows the
                    # layer/version layout under the repo.
                    remote = self.art_remote_size(
                        repo, f"DEMO-GB/DEMO-{scenario}/正式版本/{ver}/big.bin")
                    row["remote_big_size"] = remote
                    row["remote_partial"] = (
                        "NOT_COVERED" if remote == "NOT_COVERED"
                        else (remote is not None and remote != big))
                    leftover = CliCounter(self.cli_counter.image)
                    leftover._poll_once()
                    row["leftover_cli_processes"] = len(leftover.pids)
                else:
                    row.update(self.jfrog_upload(inst, layer))
            elif scenario in ("S3", "S4"):
                ver = f"DEMO-G-GB_V01.1Y_B{repeat:03d}.01"
                d = inst["root"] / layer / ver
                d.mkdir(parents=True)
                for i in range(self.args.small_n):
                    (d / f"small-{i:03d}.bin").write_bytes(
                        pattern_block(f"gb-small-{build}-{repeat}-{i}", 4096))
                self.seal(inst, layer)
                row.update(self.jfrog_upload(inst, layer))
            elif scenario == "S6":
                # 200 historical versions already remote is the field
                # shape; here they are local+sealed and the full plan
                # prechecks every one of them against the remote,
                # which is exactly the query fan-out being measured.
                for v in range(self.args.history_n):
                    d = inst["root"] / layer / f"DEMO-G-GB_V01.1Y_B{v:03d}.01"
                    d.mkdir(parents=True)
                    (d / "app.bin").write_bytes(
                        pattern_block(f"gb-hist-{v}", 4096))
                new_ver = f"DEMO-G-GB_V01.1Y_B{self.args.history_n:03d}.01"
                d = inst["root"] / layer / new_ver
                d.mkdir(parents=True)
                (d / "app.bin").write_bytes(pattern_block("gb-hist-new", 4096))
                self.seal(inst, layer)
                if self.proxy:
                    self.proxy.reset()
                self.cli_counter.start()
                t0 = time.perf_counter()
                code, plan = inst["client"].post_json(
                    "/api/jfrog/plan", {"path": layer}, timeout=1800)
                wall = time.perf_counter() - t0
                cli_pids = self.cli_counter.stop()
                if code != 200:
                    raise RuntimeError(f"S6 plan: HTTP {code} {str(plan)[:300]}")
                proxy_count, proxy_hosts = (self.proxy.snapshot()
                                            if self.proxy else (None, {}))
                row.update({"wall_s": round(wall, 3), "task_state": "plan",
                            "cli_processes": cli_pids,
                            "remote_queries": proxy_count,
                            "remote_query_hosts": proxy_hosts,
                            "history_versions": self.args.history_n})
            row.pop("task", None)
            print(f"{scenario} {build} r{repeat}: wall_s={row.get('wall_s')} "
                  f"state={row.get('task_state')} cli={row.get('cli_processes')} "
                  f"remote_queries={row.get('remote_queries')}", flush=True)
            return row
        finally:
            self.stop_build(inst)

    def run(self):
        scenarios = [s for s in SCENARIOS if s in self.args.scenarios.split(",")]
        for run in plan_runs(self.args.repeats, scenarios):
            # S2 reuses S1 content of the same build+repeat; plan order
            # already puts S1 before S2 within a repeat.
            self.rows.append(self.run_one(run["build"], run["scenario"], run["repeat"]))
        return self.report()

    def report(self):
        walls = {}
        for r in self.rows:
            if r.get("wall_s") is not None:
                walls.setdefault((r["scenario"], r["build"]), []).append(r["wall_s"])
        red, table = verdicts(walls)
        for r in self.rows:
            if r["scenario"] == "S5":
                if r.get("leftover_cli_processes"):
                    red.append(f"S5 {r['build']} r{r['repeat']}: "
                               f"{r['leftover_cli_processes']} leftover CLI process(es)")
                if r.get("remote_partial") is True:
                    red.append(f"S5 {r['build']} r{r['repeat']}: remote partial artefact")
            if r["scenario"] == "S4" and r.get("remote_queries") == 0:
                red.append(f"S4 {r['build']} r{r['repeat']}: zero proxy requests "
                           f"(proxy env ignored)")
        targets = []
        s3 = median(walls.get(("S3", "9b"), []))
        s2 = median(walls.get(("S2", "9b"), []))
        if s3 is not None:
            targets.append(f"S3 9b median {s3:.2f}s target <=5s: "
                           f"{'MET' if s3 <= 5 else 'MISSED'}")
        if s2 is not None:
            targets.append(f"S2 9b median {s2:.2f}s target <=3s: "
                           f"{'MET' if s2 <= 3 else 'MISSED'}")
        lines = ["| scenario | 086 median s | rc4 median s | 9b median s |",
                 "|---|---|---|---|"]
        for sc in SCENARIOS:
            cells = [sc] + [("n/a" if table[sc][b] is None else f"{table[sc][b]:.3f}")
                            for b in BUILDS]
            lines.append("| " + " | ".join(cells) + " |")
        table_md = "\n".join(lines)
        print(table_md)
        for t in targets:
            print("TARGET", t)
        for r in red:
            print("RED", r)
        payload = {"stamp": self.stamp, "rows": self.rows,
                   "medians": {sc: table[sc] for sc in SCENARIOS},
                   "red": red, "targets": targets,
                   "platform": platform.platform()}
        (self.out / "gb-results.json").write_text(
            json.dumps(payload, ensure_ascii=False, indent=2), encoding="utf-8")
        (self.out / "gb-table.md").write_text(table_md + "\n", encoding="utf-8")
        with open(self.out / "gb-results.csv", "w", encoding="utf-8") as f:
            f.write("scenario,build,repeat,wall_s,task_state,cli_processes,"
                    "remote_queries,stop_latency_s,remote_partial\n")
            for r in self.rows:
                f.write(",".join(str(r.get(k, "")) for k in
                                 ["scenario", "build", "repeat", "wall_s",
                                  "task_state", "cli_processes", "remote_queries",
                                  "stop_latency_s", "remote_partial"]) + "\n")
        print(f"wrote {self.out}/gb-results.json, gb-results.csv, gb-table.md, logs/")
        print("G-B " + ("RED" if red else "PASS"))
        return 1 if red else 0


def no_remote_removal_scan():
    """Self-proof: this file must not contain a remote-removal CLI
    invocation literal. Patterns are assembled at runtime so the
    literals themselves never appear in the source."""
    src = Path(__file__).read_text(encoding="utf-8").lower()
    d = "d" + "el"
    bad = ["rt " + d + "ete", "rt " + d + " ", "jfrog " + "rt " + d,
           "artifactory" + "-" + d + "ete"]
    hits = [b for b in bad if b in src]
    return hits


def self_test():
    rows = {("S1", "086"): [10, 11, 12], ("S1", "9b"): [14, 14, 14],
            ("S5", "rc4"): [6, 6, 6]}
    red, table = verdicts(rows)
    assert table["S1"]["086"] == 11 and table["S1"]["9b"] == 14
    assert any(r.startswith("S1 9b") for r in red), red
    assert any(r.startswith("S5 rc4") for r in red), red
    plan = plan_runs(3, ["S1"])
    assert [p["build"] for p in plan] == ["086", "rc4", "9b",
                                          "rc4", "9b", "086",
                                          "9b", "086", "rc4"], plan
    assert no_remote_removal_scan() == []
    print("SELF-TEST PASS (medians/verdicts/rotation/source scan; "
          "no exe, CLI or server was touched)")


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--exe-086", default="")
    ap.add_argument("--exe-rc4", default="")
    ap.add_argument("--exe-9b", default="")
    ap.add_argument("--jfrog-cli", default="jfrog.exe")
    ap.add_argument("--expect-cli-version", default="1.39.7")
    ap.add_argument("--art-url", default="",
                    help="Artifactory base URL, e.g. http://art-host:8082/artifactory")
    ap.add_argument("--repo-prefix", default="DEMO-gb-")
    ap.add_argument("--server-id", default="")
    ap.add_argument("--host", default="127.0.0.1",
                    help="VR bind/login host (non-loopback IPv4 preferred on Windows)")
    ap.add_argument("--work", default="gb-work")
    ap.add_argument("--out", default="gb-out")
    ap.add_argument("--repeats", type=int, default=3)
    ap.add_argument("--big-mb", type=int, default=600)
    ap.add_argument("--small-n", type=int, default=100)
    ap.add_argument("--history-n", type=int, default=200)
    ap.add_argument("--stop-after", type=float, default=2.0,
                    help="S5: seconds after upload start before stopping")
    ap.add_argument("--task-timeout", type=float, default=3600)
    ap.add_argument("--scenarios", default=",".join(SCENARIOS))
    ap.add_argument("--no-proxy-count", action="store_true")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--self-test", action="store_true")
    args = ap.parse_args()
    if args.self_test:
        self_test()
        return 0
    hits = no_remote_removal_scan()
    if hits:
        print(f"FAIL source scan found remote-removal literal(s): {hits}")
        return 1
    scenarios = [s for s in SCENARIOS if s in args.scenarios.split(",")]
    plan = plan_runs(args.repeats, scenarios)
    if args.dry_run:
        print("DRY-RUN: no exe, CLI or server will be touched; no numbers invented.")
        print(f"platform={platform.platform()} repeats={args.repeats} "
              f"big_mb={args.big_mb} small_n={args.small_n} history_n={args.history_n} "
              f"repo_prefix={args.repo_prefix} art_url={args.art_url or '(unset)'} "
              f"proxy_count={'off' if args.no_proxy_count else 'on'}")
        for p in plan:
            print(f"  plan repeat={p['repeat']} scenario={p['scenario']} build={p['build']}")
        print(f"  total runs={len(plan)}; red lines: median <=1.2x 086, "
              f"S5 stop <=5s no leftover/partial; targets S3<=5s S2<=3s")
        print("DRY-RUN PASS (source scan clean)")
        return 0
    missing = [n for n, v in [("--exe-086", args.exe_086), ("--exe-rc4", args.exe_rc4),
                              ("--exe-9b", args.exe_9b)] if not v]
    if missing:
        ap.error(f"real run needs {', '.join(missing)} (or --dry-run)")
    for label, exe in [("086", args.exe_086), ("rc4", args.exe_rc4), ("9b", args.exe_9b)]:
        if not Path(exe).exists():
            print(f"FAIL {label} exe not found: {exe}")
            return 1
    if not args.repo_prefix.startswith("DEMO-"):
        print("FAIL --repo-prefix must start with DEMO- (local demo repos only)")
        return 1
    # CLI version evidence (recorded; mismatch is a hard stop so a
    # wrong CLI can never silently produce the numbers).
    try:
        out = subprocess.run([args.jfrog_cli, "--version"],
                             capture_output=True, text=True, timeout=60)
        version_text = (out.stdout + out.stderr).strip()
    except OSError as e:
        print(f"FAIL cannot run JFrog CLI {args.jfrog_cli}: {e}")
        return 1
    print(f"jfrog cli --version: {version_text}")
    if args.expect_cli_version and args.expect_cli_version not in version_text:
        print(f"FAIL expected JFrog CLI {args.expect_cli_version}")
        return 1
    return Bench(args).run()


if __name__ == "__main__":
    sys.exit(main())
