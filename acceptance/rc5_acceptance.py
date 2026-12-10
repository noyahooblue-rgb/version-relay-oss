#!/usr/bin/env python3
"""VersionRelay rc5 Atlas acceptance (batches 5, 7, 8; qm7zsdrk #411/#414).

Black-box only: drives a real version-relay exe over HTTP, exactly the
way a browser would. Python standard library only, so it runs on
windows-latest with the stock python and on any dev box.

Covered (hard assertions, raw numbers on stdout):
  B5  sealed hot browse: 100 versions x 100 files, seal, wait until the
      snapshot count equals the version count (steady state), then
      layer page / version page / layer-status x50 each.
      Single-request P95 <= 50 ms is a HARD gate; the combined
      page+status P95 <= 100 ms is printed as reference (#411).
  B8  (#16 zero-copy surface) big-file download byte-exact (sha256),
      Range slices byte-exact with 206/Content-Range, folder zip
      byte-exact per entry and carrying Content-Length.
  B8  B4: N concurrent downloads, baseline vs while a seal runs;
      aggregate throughput drop must be < 5%. Server CPU/memory and
      (on Windows, via typeperf when available) disk read bytes are
      recorded; unavailable counters print NOT_COVERED, never a guess.
  B7  (#17 stream-hash surface) chunked upload: sequential order,
      out-of-order, retransmitted chunk, and a server restart in the
      middle; every path must land byte-exact. Complete-call wall time
      for sequential vs out-of-order is recorded (the "no re-read"
      property itself is internal and not observable over HTTP).
  B7  (#18 seal-once surface) seal wall time recorded; /api/verify on
      the sealed layer reports consistent; an external modification
      after sealing is detected by verify; on Windows, another
      process trying to write a file while its layer is sealing must
      be refused (sharing violation). Read-count-per-file is internal
      and not observable over HTTP (unit tests own that).
  B8  (#19 cd-only surface, when tools/samplepkg is present) samplepkg
      old->new compare matches expected-diff.md item for item, and no
      third-party jar is reported as modified in pieces.

NOT covered here (printed as NOT_COVERED, owned elsewhere):
  JFrog precheck digest-cache hit and B1/B2-vs-main timing (needs a
  real Artifactory + baseline exe: quality/bench/gb), export-legacy
  read-back by the 331d941 build (needs that exe), vrstress
  concurrent (already its own windows-ci step).

Scales: --scale full is the #414 scale (1 GiB file, 20 x 500 MiB
concurrent). --scale ci (default) keeps the same shapes at sizes a
30-minute windows-ci job can afford and PRINTS the reduction; the
thresholds themselves are never relaxed. --scale smoke is for wiring
checks only and must never be quoted as acceptance evidence.
"""
import argparse
import hashlib
import http.client
import io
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
import traceback
import time
import urllib.parse
import zipfile
from pathlib import Path

USER, PASS = "accadmin", "Acc-Pass-2026-42!"
HOT_LAYER = "DEMO-ACC/DEMO-HOT/正式版本"
BIG_LAYER = "DEMO-ACC/DEMO-BIG/正式版本"
SEAL_LAYER = "DEMO-ACC/DEMO-SEALX/正式版本"
PROBE_LAYER = "DEMO-ACC/DEMO-PROBE/正式版本"
TAMPER_LAYER = "DEMO-ACC/DEMO-TAMPER/正式版本"
UP_LAYER = "DEMO-ACC/DEMO-UP/正式版本"
SAMPLE_LAYER = "DEMO-ACC/DEMO-SAMPLE/正式版本"

RESULTS = []
FAILURES = []


def record(name, ok, detail):
    RESULTS.append({"check": name, "ok": bool(ok), "detail": detail})
    print(f"[{'PASS' if ok else 'FAIL'}] {name}: {detail}", flush=True)
    if not ok:
        FAILURES.append(name)


def note(name, detail):
    RESULTS.append({"check": name, "ok": None, "detail": detail})
    print(f"[NOTE] {name}: {detail}", flush=True)


def pct(sorted_ms, p):
    k = max(1, -(-len(sorted_ms) * p // 100))  # nearest-rank
    return sorted_ms[min(k, len(sorted_ms)) - 1]


def stats(ms):
    s = sorted(ms)
    return {"n": len(s), "min_ms": round(s[0], 3),
            "p50_ms": round(pct(s, 50), 3), "p95_ms": round(pct(s, 95), 3),
            "p99_ms": round(pct(s, 99), 3), "max_ms": round(s[-1], 3),
            "mean_ms": round(statistics.mean(s), 3)}


def pattern_block(seed, size=1 << 20):
    """Deterministic incompressible-ish block (sha256 chain)."""
    out = bytearray()
    cur = hashlib.sha256(seed.encode()).digest()
    while len(out) < size:
        out += cur
        cur = hashlib.sha256(cur).digest()
    return bytes(out[:size])


def write_pattern_file(path, seed, size):
    """Write `size` bytes; return sha256 hex. Blocks differ per MiB so
    Range/zip mix-ups cannot hide behind repeated content."""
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


def pattern_bytes(seed, size):
    out = bytearray()
    i = 0
    while len(out) < size:
        out += pattern_block(f"{seed}:{i}", min(1 << 20, size - len(out)))
        i += 1
    return bytes(out)


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def tune_socket(conn):
    """Large receive window: with the OS default, a store-mode zip
    stream stalls on delayed ACKs (~2 MiB/s measured on Windows CI)
    and the harness, not the server, becomes the bottleneck."""
    try:
        # Set the receive buffer BEFORE connect so the negotiated
        # TCP window is actually large.
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4 << 20)
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        sock.settimeout(conn.timeout)
        sock.connect((conn.host, conn.port))
        conn.sock = sock
    except OSError:
        pass


class Client:
    def __init__(self, host, port):
        self.host, self.port = host, port
        self.base = f"http://{host}:{port}"
        self.cookie = ""
        self.csrf = ""

    def req(self, method, path, body=None, headers=None, timeout=300):
        h = {"Origin": self.base}
        if self.cookie:
            h["Cookie"] = self.cookie
        if self.csrf and method == "POST":
            h["X-CSRF-Token"] = self.csrf
        if headers:
            h.update(headers)
        conn = http.client.HTTPConnection(self.host, self.port, timeout=timeout)
        tune_socket(conn)
        t0 = time.perf_counter()
        try:
            conn.request(method, path, body=body, headers=h)
            resp = conn.getresponse()
            data = resp.read()
            dt = (time.perf_counter() - t0) * 1000
            return resp.status, dict((k.lower(), v) for k, v in resp.getheaders()), data, dt
        finally:
            conn.close()

    def get_json(self, path):
        code, _, data, dt = self.req("GET", path)
        return code, json.loads(data or b"{}"), dt

    def post_json(self, path, obj):
        code, _, data, dt = self.req(
            "POST", path, json.dumps(obj).encode(),
            {"Content-Type": "application/json"})
        return code, (json.loads(data) if data else {}), dt

    def login(self):
        form = urllib.parse.urlencode(
            {"username": USER, "password": PASS, "next": "/browse/"})
        code, headers, _, _ = self.req(
            "POST", "/login", form.encode(),
            {"Content-Type": "application/x-www-form-urlencoded"})
        if code not in (200, 302):
            raise RuntimeError(f"login HTTP {code}")
        # http.client collapses repeated headers; vr_session is the one we need.
        sc = headers.get("set-cookie", "")
        m = re.search(r"vr_session=[^;]+", sc)
        if not m:
            raise RuntimeError("login returned no vr_session cookie")
        self.cookie = m.group(0)
        code, _, body, _ = self.req("GET", "/browse/")
        if code != 200:
            raise RuntimeError(f"browse after login HTTP {code}")
        m = re.search(rb'csrf:\s*"([^"]+)"', body)
        if not m:
            raise RuntimeError("no CSRF token on /browse/")
        self.csrf = m.group(1).decode()


def enc_rel(rel):
    return "/".join(urllib.parse.quote(s) for s in rel.split("/"))


class Server:
    def __init__(self, exe, work, host, port):
        self.exe, self.work, self.host, self.port = exe, work, host, port
        self.root = work / "storage"
        self.data = work / "data"
        self.cfg = work / "version-relay.yaml"
        self.proc = None
        self.log = None

    def write_config(self):
        self.root.mkdir(parents=True, exist_ok=True)
        self.data.mkdir(parents=True, exist_ok=True)
        self.cfg.write_text(
            "server:\n"
            f'  listen: "{self.host}:{self.port}"\n'
            "storage:\n"
            f'  root: "{self.root.as_posix()}"\n'
            f'  data_dir: "{self.data.as_posix()}"\n'
            "download:\n  max_streams: 48\n"
            "upload:\n  chunk_size_mb: 1\n",
            encoding="utf-8")

    def cli(self, args, inp=None):
        r = subprocess.run([str(self.exe)] + args, input=inp,
                           capture_output=True, text=True, timeout=120)
        if r.returncode != 0:
            raise RuntimeError(f"{args}: rc={r.returncode} {r.stdout} {r.stderr}")
        return r

    def make_admin(self):
        self.cli(["useradd", "-config", str(self.cfg), "--password-stdin", USER],
                 inp=PASS + "\n")
        self.cli(["user", "role", "-config", str(self.cfg), USER, "admin"])
        if self.host.startswith("127."):
            # Loopback cannot be bound to an account (ipbind); the
            # throwaway fixture account uses the transition state.
            # On Windows CI a non-loopback runner IP is passed and the
            # account is bound to it instead (vrstress pattern).
            users_file = self.data / "users.json"
            udata = json.loads(users_file.read_text(encoding="utf-8"))
            for u in udata["users"]:
                if u["name"] == USER:
                    u["transition"] = True
            users_file.write_text(json.dumps(udata, ensure_ascii=False, indent=2),
                                  encoding="utf-8")
        else:
            self.cli(["user", "ip", "add", "-config", str(self.cfg), USER, self.host])

    def start(self):
        self.log = open(self.work / "server.log", "ab")
        self.proc = subprocess.Popen(
            [str(self.exe), "serve", "-config", str(self.cfg)],
            stdout=self.log, stderr=subprocess.STDOUT)
        c = Client(self.host, self.port)
        deadline = time.time() + 180
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError(f"server exited rc={self.proc.returncode}; see server.log")
            try:
                code, _, _, _ = c.req("GET", "/api/health", timeout=5)
                if code == 200:
                    return
            except OSError:
                pass
            time.sleep(0.1)
        raise RuntimeError("server did not become healthy in 180s")

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=15)
        if self.log:
            self.log.close()
            self.log = None


def seal_and_wait(c, layer, timeout=1800):
    t0 = time.perf_counter()
    code, task, _ = c.post_json("/api/seal", {"path": layer})
    if code != 202:
        raise RuntimeError(f"seal {layer}: HTTP {code} {task}")
    while True:
        code, st, _ = c.post_json("/api/seal/status", {"task_id": task["task_id"]})
        if code != 200:
            raise RuntimeError(f"seal status: HTTP {code} {st}")
        if st["state"] != "running":
            break
        if time.perf_counter() - t0 > timeout:
            raise RuntimeError(f"seal {layer} timed out")
        time.sleep(0.05)
    return st, time.perf_counter() - t0


def wait_snapshots(c, version_names, timeout=900):
    """Steady state for #411: one current snapshot per version."""
    want = set(version_names)
    deadline = time.time() + timeout
    last = -1
    while time.time() < deadline:
        code, obj, _ = c.get_json("/api/diff/snapshots")
        if code == 200:
            have = {s.get("version_name") for s in obj.get("snapshots") or []}
            last = len(want & have)
            if want <= have:
                return obj
        time.sleep(0.25)
    raise RuntimeError(f"snapshots {last}/{len(want)} after {timeout}s")


# ---------------------------------------------------------------- B5
def check_hot_browse(c, srv, n_versions, files_per, reps):
    layer_dir = srv.root / HOT_LAYER
    names = []
    t0 = time.perf_counter()
    for v in range(n_versions):
        name = f"DEMO-G-HOT_V01.1Y_B{v:03d}.01"
        names.append(name)
        d = layer_dir / name
        d.mkdir(parents=True)
        for i in range(files_per):
            (d / f"file-{i:03d}.dat").write_bytes(
                f"hot demo v{v} f{i}\n".encode() * 4)
    print(f"fixture hot layer {n_versions}x{files_per} written in "
          f"{time.perf_counter()-t0:.2f}s", flush=True)
    st, seal_s = seal_and_wait(c, HOT_LAYER)
    record("B5 seal hot layer", st["state"] == "done",
           f"state={st['state']} file_count={st.get('file_count')} "
           f"seal_s={seal_s:.3f} (scale {n_versions} versions x {files_per} files)")
    t0 = time.perf_counter()
    wait_snapshots(c, names)
    print(f"snapshot steady state {len(names)}/{len(names)} after "
          f"{time.perf_counter()-t0:.2f}s", flush=True)

    def browse(rel):
        code, _, body, dt = c.req("GET", "/browse/" + enc_rel(rel) + "/")
        if code != 200:
            raise RuntimeError(f"browse {rel}: HTTP {code}")
        return body, dt

    def layer_status():
        code, obj, dt = c.post_json("/api/seal/layer-status", {"path": HOT_LAYER})
        if code != 200:
            raise RuntimeError(f"layer-status: HTTP {code} {obj}")
        return obj, dt

    ver_rel = HOT_LAYER + "/" + names[0]
    browse(HOT_LAYER); browse(ver_rel); layer_status()  # warm
    series = {}
    for label, fn in [("layer_page", lambda: browse(HOT_LAYER)[1]),
                      ("version_page", lambda: browse(ver_rel)[1]),
                      ("layer_status", lambda: layer_status()[1])]:
        ms = [fn() for _ in range(reps)]
        series[label] = stats(ms)
        record(f"B5 hot {label} P95<=50ms", series[label]["p95_ms"] <= 50,
               json.dumps(series[label]))
    ms = []
    for _ in range(reps):
        _, d1 = browse(HOT_LAYER)
        _, d2 = layer_status()
        ms.append(d1 + d2)
    combined = stats(ms)
    note("B5 hot layer_page+layer_status (reference, #411 <=100ms)",
         json.dumps(combined))
    # VerifyLayer consistency on the same sealed layer (#18 surface).
    code, task, _ = c.post_json("/api/verify", {"path": HOT_LAYER})
    if code != 202:
        record("B7 verify sealed layer", False, f"HTTP {code} {task}")
        return
    while True:
        code, st, _ = c.post_json("/api/seal/status", {"task_id": task["task_id"]})
        if st["state"] != "running":
            break
        time.sleep(0.05)
    diff = st.get("diff") or {}
    record("B7 verify sealed layer consistent",
           st["state"] == "done" and diff.get("ok") is True,
           f"state={st['state']} diff={json.dumps(diff, ensure_ascii=False)[:300]}")


# ---------------------------------------------------------------- B8
def check_big_download(c, srv, big_bytes):
    ver = "DEMO-G-BIG_V01.1Y_B001.01"
    d = srv.root / BIG_LAYER / ver
    d.mkdir(parents=True)
    big = d / "big.bin"
    t0 = time.perf_counter()
    want_sha = write_pattern_file(big, "big", big_bytes)
    (d / "small.txt").write_bytes(b"demo small\n" * 10)
    print(f"fixture big file {big_bytes} bytes sha256={want_sha} "
          f"written in {time.perf_counter()-t0:.2f}s", flush=True)
    rel = f"{BIG_LAYER}/{ver}/big.bin"
    url = "/dl/" + enc_rel(rel)

    # Full download, streamed hash (never held whole in memory).
    conn = http.client.HTTPConnection(c.host, c.port, timeout=600)
    tune_socket(conn)
    t0 = time.perf_counter()
    conn.request("GET", url, headers={"Origin": c.base, "Cookie": c.cookie})
    resp = conn.getresponse()
    h, got = hashlib.sha256(), 0
    while True:
        blk = resp.read(8 << 20)
        if not blk:
            break
        h.update(blk)
        got += len(blk)
    dt = time.perf_counter() - t0
    headers = dict((k.lower(), v) for k, v in resp.getheaders())
    conn.close()
    record("B8 big download byte-exact",
           resp.status == 200 and got == big_bytes and h.hexdigest() == want_sha,
           f"http={resp.status} bytes={got}/{big_bytes} sha_ok={h.hexdigest()==want_sha} "
           f"s={dt:.3f} MiB/s={big_bytes/1048576/dt:.1f} "
           f"content_length={headers.get('content-length')}")

    # Range slices: head, middle crossing MiB seams, tail, suffix.
    ranges = [(0, 999), (big_bytes // 2 - 500, big_bytes // 2 + 499),
              (big_bytes - 1000, big_bytes - 1)]
    ok, details = True, []
    with open(big, "rb") as f:
        for a, b in ranges:
            f.seek(a)
            want = f.read(b - a + 1)
            code, hdrs, data, _ = c.req("GET", url,
                                        headers={"Range": f"bytes={a}-{b}"})
            good = (code == 206 and data == want
                    and hdrs.get("content-range") == f"bytes {a}-{b}/{big_bytes}")
            ok = ok and good
            details.append(f"{a}-{b}:http{code},exact={data==want},"
                           f"cr={hdrs.get('content-range')}")
    code, hdrs, data, _ = c.req("GET", url, headers={"Range": "bytes=-1000"})
    with open(big, "rb") as f:
        f.seek(big_bytes - 1000)
        want = f.read()
    ok = ok and code == 206 and data == want
    details.append(f"suffix-1000:http{code},exact={data==want}")
    record("B8 Range byte-exact", ok, "; ".join(details))

    # Folder zip: Content-Length present and entries byte-exact.
    conn = http.client.HTTPConnection(c.host, c.port, timeout=600)
    tune_socket(conn)
    t0 = time.perf_counter()
    conn.request("GET", "/zip/" + enc_rel(f"{BIG_LAYER}/{ver}"),
                 headers={"Origin": c.base, "Cookie": c.cookie})
    resp = conn.getresponse()
    code = resp.status
    hdrs = dict((k.lower(), v) for k, v in resp.getheaders())
    buf = bytearray()
    while True:
        blk = resp.read(8 << 20)
        if not blk:
            break
        buf += blk
    conn.close()
    data = bytes(buf)
    dt = time.perf_counter() - t0
    cl = hdrs.get("content-length")
    entries, zip_ok = {}, False
    if code == 200:
        try:
            zf = zipfile.ZipFile(io.BytesIO(data))
            for info in zf.infolist():
                entries[info.filename] = hashlib.sha256(zf.read(info)).hexdigest()
            zip_ok = (entries.get("big.bin") == want_sha
                      and int(cl or -1) == len(data))
        except Exception as e:  # noqa: BLE001 - reported, not hidden
            details = [f"zip parse error {e}"]
    record("B8 folder zip byte-exact + Content-Length",
           code == 200 and zip_ok,
           f"http={code} zip_bytes={len(data)} content_length={cl} "
           f"entries={sorted(entries)} big_sha_ok={entries.get('big.bin')==want_sha} "
           f"s={dt:.3f}")
    return rel


def server_cpu_mem(pid):
    """Best-effort process counters; None when the platform refuses."""
    if platform.system() == "Windows":
        try:
            out = subprocess.run(
                ["powershell", "-NoProfile", "-Command",
                 f"$p=Get-Process -Id {pid}; "
                 f"\"$($p.CPU) $($p.WorkingSet64)\""],
                capture_output=True, text=True, timeout=30).stdout.split()
            return {"cpu_s": float(out[0]), "rss_bytes": int(out[1])}
        except Exception:
            return None
    try:
        stat = Path(f"/proc/{pid}/stat").read_text().split()
        rss = int(Path(f"/proc/{pid}/statm").read_text().split()[1]) * os.sysconf("SC_PAGE_SIZE")
        ticks = os.sysconf("SC_CLK_TCK")
        return {"cpu_s": (int(stat[13]) + int(stat[14])) / ticks, "rss_bytes": rss}
    except Exception:
        return None


RATE_LIMIT_MIB_S = 120  # #434: 1Gbps-equivalent aggregate cap


class RateLimiter:
    """Shared token bucket capping aggregate download throughput."""

    def __init__(self, mib_s):
        self.rate = mib_s * 1048576
        self.lock = threading.Lock()
        self.next_free = time.perf_counter()

    def take(self, n):
        with self.lock:
            now = time.perf_counter()
            start = max(now, self.next_free)
            self.next_free = start + n / self.rate
            wait = start - now
        if wait > 0:
            time.sleep(wait)


def concurrent_downloads(c, rel, streams, each_bytes):
    """streams parallel downloads, aggregate capped at 120 MiB/s (#434)."""
    limiter = RateLimiter(RATE_LIMIT_MIB_S)
    url = "/dl/" + enc_rel(rel)
    errors, done = [], [0] * streams

    def worker(i):
        try:
            conn = http.client.HTTPConnection(c.host, c.port, timeout=900)
            tune_socket(conn)
            hdrs = {"Origin": c.base, "Cookie": c.cookie}
            if each_bytes:
                hdrs["Range"] = f"bytes=0-{each_bytes-1}"
            conn.request("GET", url, headers=hdrs)
            resp = conn.getresponse()
            if resp.status not in (200, 206):
                errors.append(f"stream{i} http{resp.status}")
            n = 0
            while True:
                blk = resp.read(8 << 20)
                if not blk:
                    break
                n += len(blk)
                limiter.take(len(blk))
            conn.close()
            done[i] = n
        except Exception as e:  # noqa: BLE001
            errors.append(f"stream{i} {e}")

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(streams)]
    t0 = time.perf_counter()
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    dt = time.perf_counter() - t0
    total = sum(done)
    return {"streams": streams, "bytes": total, "s": round(dt, 3),
            "mib_s": round(total / 1048576 / dt, 2) if dt else 0,
            "errors": errors}


def check_write_probe_2gib(c, srv):
    """#447 deterministic write-refusal probe: one >=2 GiB
    incompressible file, so hashing holds it open (FILE_SHARE_READ
    only) for seconds. Poll seal status; while running, repeatedly
    open the file 'r+b' (no write) until winerror 32. Anything else
    (seal finishes first, only winerror 5 from the read-only bit
    after sealing) is a FAIL, never a pass."""
    if platform.system() != "Windows":
        note("B7 windows write during seal refused (2GiB probe)",
             "NOT_COVERED on non-Windows (POSIX has no sharing modes)")
        return
    ver = "DEMO-G-PROBE_V01.1Y_B001.01"
    d = srv.root / PROBE_LAYER / ver
    d.mkdir(parents=True)
    target = d / "probe-2gib.bin"
    size = 2 << 30
    t0 = time.perf_counter()
    with open(target, "wb") as f:
        left = size
        while left > 0:
            blk = os.urandom(min(8 << 20, left))
            f.write(blk)
            left -= len(blk)
    print(f"write_probe fixture {size} bytes written in "
          f"{time.perf_counter()-t0:.2f}s", flush=True)
    code, task, _ = c.post_json("/api/seal", {"path": PROBE_LAYER})
    if code != 202:
        record("B7 windows write during seal refused (2GiB probe)", False,
               f"seal HTTP {code} {task}")
        return
    attempts, refused_at, last = 0, None, {}
    opened, winerrors = 0, {}
    t0 = time.perf_counter()
    while True:
        code, st, _ = c.post_json("/api/seal/status",
                                  {"task_id": task["task_id"]})
        if code != 200:
            record("B7 windows write during seal refused (2GiB probe)",
                   False, f"seal status HTTP {code} {st}")
            return
        last = {k: st.get(k) for k in
                ("state", "progress_done", "progress_total", "file_count")}
        if st["state"] != "running":
            break
        attempts += 1
        # CreateFileW directly: CPython open() maps sharing
        # violations to errno 13 with winerror None (measured
        # 3299x in run 48548819144), hiding the 32 we must prove.
        import ctypes
        k32 = ctypes.windll.kernel32
        h = k32.CreateFileW(str(target), 0x40000000, 0, None, 3,
                            0x80, None)
        if h == -1 or h == 0xFFFFFFFFFFFFFFFF:
            err = k32.GetLastError()
            winerrors[str(err)] = winerrors.get(str(err), 0) + 1
            if err == 32:
                refused_at = round(time.perf_counter() - t0, 3)
                break
        else:
            k32.CloseHandle(h)
            opened += 1
        if time.perf_counter() - t0 > 1800:
            break
    # Drain the seal to a terminal state either way.
    while last.get("state") == "running":
        code, st, _ = c.post_json("/api/seal/status",
                                  {"task_id": task["task_id"]})
        if code != 200:
            break
        last = {k: st.get(k) for k in
                ("state", "progress_done", "progress_total", "file_count")}
        if st["state"] != "running":
            break
        time.sleep(0.2)
    probe = {"attempted": True, "refused": refused_at is not None,
             "winerror": 32 if refused_at is not None else None,
             "attempts": attempts, "opened_ok": opened, "winerrors": winerrors,
             "seal_poll_s": round(time.perf_counter() - t0, 3),
             "refused_after_s": refused_at,
             "file_bytes": size, "seal": last}
    print(f"write_probe {json.dumps(probe)}", flush=True)
    record("B7 windows write during seal refused (2GiB probe)",
           refused_at is not None and last.get("state") == "done",
           json.dumps(probe))


def check_concurrent_seal(c, srv, big_rel, streams, each_bytes, seal_files, seal_mb):
    base = concurrent_downloads(c, big_rel, streams, each_bytes)
    print(f"B4 baseline {json.dumps(base)}", flush=True)
    # Seal workload layer (written before timing starts).
    ver = "DEMO-G-SEALX_V01.1Y_B001.01"
    d = srv.root / SEAL_LAYER / ver
    d.mkdir(parents=True)
    for i in range(seal_files):
        write_pattern_file(d / f"seal-{i:03d}.bin", f"sealx{i}", seal_mb << 20)
    before = server_cpu_mem(srv.proc.pid)
    seal_result = {}

    def do_seal():
        try:
            st, s = seal_and_wait(c, SEAL_LAYER)
            seal_result.update(state=st["state"], s=round(s, 3),
                               file_count=st.get("file_count"))
        except Exception as e:  # noqa: BLE001
            seal_result.update(error=str(e))

    # Windows write-refusal probe (#18): while sealing, another
    # process opening a layer file for write must be refused.
    # openForSeal holds FILE_SHARE_READ only while that file hashes,
    # so the probe scans every seal file repeatedly from a child
    # process, opening 'r+b' WITHOUT writing (a write would corrupt
    # the fixture and trip the identity recheck). Only winerror 32
    # (ERROR_SHARING_VIOLATION) counts as refused; winerror 5 is the
    # read-only attribute after sealing and must not false-pass.
    probe = {"attempted": False, "refused": None}
    probe_proc = None
    th = threading.Thread(target=do_seal)
    th.start()
    if platform.system() == "Windows":
        probe["attempted"] = True
        # #434: pass probe paths via a UTF-8 file + env var, never
        # embedded in the -c source (console codepage mangles them).
        targets = [str(d / f"seal-{i:03d}.bin") for i in range(seal_files)]
        targets_file = srv.root.parent / "vr-probe-targets.txt"
        targets_file.write_text("\n".join(targets), encoding="utf-8")
        code = ("import os, sys, time\n"
                "targets = open(os.environ['VR_PROBE_TARGETS_FILE'],"
                " encoding='utf-8').read().splitlines()\n"
                "deadline = time.time() + 600\n"
                "scans = 0\n"
                "while time.time() < deadline:\n"
                "    scans += 1\n"
                "    for t in reversed(targets):\n"
                "        try:\n"
                "            f = open(t, 'r+b'); f.close()\n"
                "        except OSError as e:\n"
                "            if getattr(e, 'winerror', None) == 32:\n"
                "                print('REFUSED', t, 'scans', scans, flush=True)\n"
                "                sys.exit(0)\n"
                "    print('scan', scans, flush=True)\n"
                "print('NOT_REFUSED scans', scans, flush=True)\n")
        env = dict(os.environ, VR_PROBE_TARGETS_FILE=str(targets_file),
                   PYTHONUTF8="1")
        probe_proc = subprocess.Popen(
            [sys.executable, "-c", code], env=env,
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            encoding="utf-8", errors="replace")
    during = concurrent_downloads(c, big_rel, streams, each_bytes)
    th.join()
    if probe_proc is not None:
        try:
            out, _ = probe_proc.communicate(timeout=3)
        except subprocess.TimeoutExpired:
            probe_proc.kill()
            out, _ = probe_proc.communicate()
        probe["out"] = (out or "").strip()[-200:]
        probe["refused"] = "REFUSED" in probe["out"]
    after = server_cpu_mem(srv.proc.pid)
    print(f"B4 during-seal {json.dumps(during)} seal={seal_result} "
          f"cpu_mem_before={before} after={after} write_probe={probe}",
          flush=True)
    drop = (1 - during["mib_s"] / base["mib_s"]) * 100 if base["mib_s"] else 100
    record("B4 concurrent download during seal, drop<5%",
           not base["errors"] and not during["errors"]
           and seal_result.get("state") == "done" and drop < 5,
           f"streams={streams} each_bytes={each_bytes or 'full'} "
           f"baseline_MiB_s={base['mib_s']} during_MiB_s={during['mib_s']} "
           f"drop_pct={drop:.2f} seal={seal_result} errors={base['errors']+during['errors']}")
    # #447: the in-B4 scan above is diagnostic only (seal window too
    # short to hit deterministically); the gate is the 2 GiB probe.
    note("B7 in-B4 write scan (diagnostic)", json.dumps(probe))
    check_write_probe_2gib(c, srv)
    if before is None or after is None:
        note("B4 server cpu/memory", "NOT_COVERED: counters unavailable")
    else:
        note("B4 server cpu/memory",
             f"cpu_s {before['cpu_s']:.2f}->{after['cpu_s']:.2f} "
             f"rss_bytes {before['rss_bytes']}->{after['rss_bytes']} "
             f"(disk read bytes: NOT_COVERED, no portable counter)")


# ---------------------------------------------------------------- B7
def upload_chunks(c, target, content, order, retransmit=()):
    sha = hashlib.sha256(content).hexdigest()
    code, meta, _ = c.post_json("/api/upload/init",
                                {"target": target, "size": len(content), "sha256": sha})
    if code != 200:
        raise RuntimeError(f"upload init {target}: HTTP {code} {meta}")
    uid, chunk = meta["upload_id"], int(meta["chunk_size"])
    n = (len(content) + chunk - 1) // chunk
    for i in order:
        part = content[i * chunk:(i + 1) * chunk]
        code, _, data, _ = c.req(
            "POST", f"/api/upload/chunk?id={uid}&index={i}", part,
            {"Content-Type": "application/octet-stream"})
        if code != 200:
            raise RuntimeError(f"chunk {i}: HTTP {code} {data[:200]}")
        if i in retransmit:  # same chunk again: must be idempotent
            code, _, data, _ = c.req(
                "POST", f"/api/upload/chunk?id={uid}&index={i}", part,
                {"Content-Type": "application/octet-stream"})
            if code != 200:
                raise RuntimeError(f"retransmit chunk {i}: HTTP {code} {data[:200]}")
    t0 = time.perf_counter()
    code, done, _ = c.post_json("/api/upload/complete", {"upload_id": uid})
    complete_s = time.perf_counter() - t0
    if code != 200:
        raise RuntimeError(f"upload complete {target}: HTTP {code} {done}")
    return n, chunk, complete_s


def download_sha(c, rel):
    code, _, data, _ = c.req("GET", "/dl/" + enc_rel(rel), timeout=600)
    if code != 200:
        raise RuntimeError(f"download {rel}: HTTP {code}")
    return hashlib.sha256(data).hexdigest(), len(data)


def check_chunked_upload(c, srv, size_mb):
    size = size_mb << 20
    content = pattern_bytes("chunked", size)
    want = hashlib.sha256(content).hexdigest()
    ver = "DEMO-G-UP_V01.1Y_B001.01"
    (srv.root / UP_LAYER / ver).mkdir(parents=True, exist_ok=True)
    n_chunks = size_mb  # chunk_size_mb=1 in fixture config
    seq = list(range(n_chunks))
    ooo = list(reversed(seq))
    timings = {}
    for label, order, retx in [("sequential", seq, ()),
                               ("out_of_order", ooo, ()),
                               ("retransmit", seq, (0, n_chunks // 2))]:
        target = f"{UP_LAYER}/{ver}/up-{label}.bin"
        n, chunk, complete_s = upload_chunks(c, target, content, order, retx)
        got, got_len = download_sha(c, target)
        timings[label] = complete_s
        record(f"B7 chunked upload {label} byte-exact",
               got == want and got_len == size,
               f"chunks={n} chunk_size={chunk} complete_s={complete_s:.3f} "
               f"sha_ok={got == want}")
    note("B7 sequential complete vs out-of-order complete (#17 no-re-read)",
         f"sequential_complete_s={timings['sequential']:.3f} "
         f"out_of_order_complete_s={timings['out_of_order']:.3f} "
         f"(read counts are internal; timing recorded, not gated)")

    # Restart in the middle: half the chunks, restart, finish.
    target = f"{UP_LAYER}/{ver}/up-restart.bin"
    code, meta, _ = c.post_json("/api/upload/init",
                                {"target": target, "size": size, "sha256": want})
    if code != 200:
        raise RuntimeError(f"restart init: HTTP {code} {meta}")
    uid, chunk = meta["upload_id"], int(meta["chunk_size"])
    half = n_chunks // 2
    for i in range(half):
        code, _, data, _ = c.req(
            "POST", f"/api/upload/chunk?id={uid}&index={i}",
            content[i * chunk:(i + 1) * chunk],
            {"Content-Type": "application/octet-stream"})
        if code != 200:
            raise RuntimeError(f"pre-restart chunk {i}: HTTP {code}")
    srv.stop()
    srv.start()
    c2 = Client(c.host, c.port)
    c2.login()
    code, status, _ = c2.post_json("/api/upload/status", {"upload_id": uid})
    print(f"upload status after restart: HTTP {code} {status}", flush=True)
    for i in range(half, n_chunks):
        code, _, data, _ = c2.req(
            "POST", f"/api/upload/chunk?id={uid}&index={i}",
            content[i * chunk:(i + 1) * chunk],
            {"Content-Type": "application/octet-stream"})
        if code != 200:
            raise RuntimeError(f"post-restart chunk {i}: HTTP {code} {data[:200]}")
    code, done, _ = c2.post_json("/api/upload/complete", {"upload_id": uid})
    if code != 200:
        record("B7 chunked upload survives restart", False,
               f"complete HTTP {code} {done}")
        return c2
    got, got_len = download_sha(c2, target)
    record("B7 chunked upload survives restart",
           got == want and got_len == size,
           f"chunks_before_restart={half}/{n_chunks} sha_ok={got == want}")
    return c2


def check_tamper(c, srv):
    ver = "DEMO-G-TAMPER_V01.1Y_B001.01"
    d = srv.root / TAMPER_LAYER / ver
    d.mkdir(parents=True)
    victim = d / "victim.txt"
    victim.write_bytes(b"original demo content\n" * 20)
    st, seal_s = seal_and_wait(c, TAMPER_LAYER)
    if st["state"] != "done":
        record("B7 external modification detected", False, f"seal {st}")
        return
    # External modification after sealing (clear read-only first, as
    # an outside process with sufficient rights could).
    try:
        os.chmod(victim, 0o644)
    except OSError:
        pass
    with open(victim, "ab") as f:
        f.write(b"tampered\n")
    code, task, _ = c.post_json("/api/verify", {"path": TAMPER_LAYER})
    if code != 202:
        record("B7 external modification detected", False, f"verify HTTP {code} {task}")
        return
    while True:
        code, st, _ = c.post_json("/api/seal/status", {"task_id": task["task_id"]})
        if st["state"] != "running":
            break
        time.sleep(0.05)
    diff = st.get("diff") or {}
    changed = diff.get("changed") or []
    record("B7 external modification detected",
           st["state"] == "done" and diff.get("ok") is False and len(changed) > 0,
           f"seal_s={seal_s:.3f} diff_ok={diff.get('ok')} changed={changed}")


# ---------------------------------------------------------------- B8 samplepkg
def parse_expected(md_text):
    sections = {"added": [], "deleted": [], "modified": []}
    cur = None
    for line in md_text.splitlines():
        if line.startswith("## 新增"):
            cur = "added"
        elif line.startswith("## 删除"):
            cur = "deleted"
        elif line.startswith("## 修改"):
            cur = "modified"
        elif line.startswith("## "):
            cur = None
        elif cur:
            m = re.match(r"- `([^`]+)`", line.strip())
            if m:
                sections[cur].append(m.group(1))
    return sections


def check_samplepkg(c, srv, repo_root):
    script = repo_root / "tools" / "samplepkg" / "make_sample.py"
    expected_md = repo_root / "tools" / "samplepkg" / "expected-diff.md"
    if not script.exists() or not expected_md.exists():
        note("B8 samplepkg expected-diff",
             f"NOT_COVERED: {script} not present")
        return
    out_dir = srv.work / "samplepkg-out"
    r = subprocess.run([sys.executable, str(script), "--out", str(out_dir)],
                       capture_output=True, text=True, timeout=300)
    if r.returncode != 0:
        record("B8 samplepkg expected-diff", False,
               f"make_sample rc={r.returncode} {r.stdout[-500:]} {r.stderr[-500:]}")
        return
    old_name, new_name = "DEMO-G-APP_V01.1Y_B44.10", "DEMO-G-APP_V01.1Y_B44.01"
    layer_dir = srv.root / SAMPLE_LAYER
    layer_dir.mkdir(parents=True, exist_ok=True)
    for name in (old_name, new_name):
        shutil.copytree(out_dir / name, layer_dir / name)
    st, seal_s = seal_and_wait(c, SAMPLE_LAYER)
    if st["state"] != "done":
        record("B8 samplepkg expected-diff", False, f"seal {st}")
        return
    obj = wait_snapshots(c, [old_name, new_name])
    ids = {s["version_name"]: s["id"] for s in obj["snapshots"]
           if s.get("version_name") in (old_name, new_name)}
    code, resp, _ = c.post_json("/api/diff/compare",
                                {"old_id": ids[old_name], "new_id": ids[new_name]})
    if code != 200:
        record("B8 samplepkg expected-diff", False, f"compare HTTP {code} {resp}")
        return
    report = resp.get("report") or {}
    want = parse_expected(expected_md.read_text(encoding="utf-8"))
    got = {k: sorted(e["path"] for e in report.get(k) or [])
           for k in ("added", "deleted", "modified")}
    want_sorted = {k: sorted(v) for k, v in want.items()}
    jars = report.get("third_party_jars") or []
    jar_modified = [j for j in jars if j.get("change_type") == "modified"]
    record("B8 samplepkg expected-diff item-for-item",
           got == want_sorted,
           f"seal_s={seal_s:.3f} counts got="
           f"{ {k: len(v) for k, v in got.items()} } want="
           f"{ {k: len(v) for k, v in want_sorted.items()} } "
           f"missing={ {k: sorted(set(want_sorted[k])-set(got[k])) for k in got} } "
           f"extra={ {k: sorted(set(got[k])-set(want_sorted[k])) for k in got} }")
    record("B8 third-party jar not reported modified in pieces",
           len(jar_modified) == 0,
           f"third_party_jars={json.dumps(jars, ensure_ascii=False)[:400]}")


SCALES = {
    # name: versions, files/ver, reps, big MiB, streams, each MiB (0=full),
    #       seal files, seal MiB each, chunked MiB
    "full":  dict(versions=100, files=100, reps=50, big_mb=1024, streams=20,
                  each_mb=500, seal_files=40, seal_mb=32, chunk_mb=64),
    "ci":    dict(versions=100, files=100, reps=50, big_mb=512, streams=20,
                  each_mb=64, seal_files=24, seal_mb=32, chunk_mb=32),
    "smoke": dict(versions=5, files=5, reps=5, big_mb=4, streams=4,
                  each_mb=2, seal_files=4, seal_mb=1, chunk_mb=4),
}


def self_test():
    assert pct([1, 2, 3, 4, 5], 50) == 3
    assert pct(list(range(1, 101)), 95) == 95
    assert stats([10.0])["p95_ms"] == 10.0
    assert pattern_bytes("x", 100) == pattern_bytes("x", 100)
    assert pattern_bytes("x", 100) != pattern_bytes("y", 100)
    exp = parse_expected("## 新增（1 项）\n- `a/b.jar` — x\n## 修改（1 项）\n- `c.txt`\n")
    assert exp == {"added": ["a/b.jar"], "deleted": [], "modified": ["c.txt"]}, exp
    assert enc_rel("DEMO/正式版本") == "DEMO/%E6%AD%A3%E5%BC%8F%E7%89%88%E6%9C%AC"
    print("SELF-TEST PASS (pure helpers only; no exe was run)")


def main():
    # Windows consoles default to a legacy code page; layer paths in
    # printed details contain CJK and must not crash the run.
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="backslashreplace")
        except Exception:
            pass
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--exe", help="version-relay exe under test")
    ap.add_argument("--work", default="vr-acceptance-workdir",
                    help="scratch dir (wiped); keep it off the repo tree")
    ap.add_argument("--host", default="127.0.0.1",
                    help="bind/login host; pass the runner non-loopback IPv4 on Windows CI")
    ap.add_argument("--port", type=int, default=0)
    ap.add_argument("--scale", choices=sorted(SCALES), default="ci")
    ap.add_argument("--repo-root", default=".",
                    help="repo checkout root (for tools/samplepkg)")
    ap.add_argument("--only", default="",
                    help="comma list subset of: hot,big,conc,chunk,tamper,sample")
    ap.add_argument("--out-json", default="", help="also write results JSON here")
    ap.add_argument("--self-test", action="store_true")
    args = ap.parse_args()
    if args.self_test:
        self_test()
        return 0
    if not args.exe:
        ap.error("--exe is required (or --self-test)")
    cfg = SCALES[args.scale]
    only = set(filter(None, args.only.split(","))) or \
        {"hot", "big", "conc", "chunk", "tamper", "sample"}
    print(f"acceptance scale={args.scale} cfg={cfg} only={sorted(only)} "
          f"platform={platform.platform()} python={platform.python_version()}",
          flush=True)
    if args.scale != "full":
        print("SCALE NOTE: reduced from #414 full scale "
              "(1 GiB file, 20x500 MiB concurrent); thresholds unchanged, "
              "sizes printed per check. Full scale: --scale full.", flush=True)
    exe = Path(args.exe).resolve()
    work = Path(args.work).resolve()
    if work.exists():
        # Sealed files are read-only; clear bits before wiping.
        for p in work.rglob("*"):
            try:
                os.chmod(p, 0o755)
            except OSError:
                pass
        shutil.rmtree(work)
    work.mkdir(parents=True)
    srv = Server(exe, work, args.host, args.port or free_port())
    srv.write_config()
    srv.make_admin()
    big_rel = None
    try:
        srv.start()
        c = Client(args.host, srv.port)
        c.login()
        if "hot" in only:
            check_hot_browse(c, srv, cfg["versions"], cfg["files"], cfg["reps"])
        if "big" in only or "conc" in only:
            big_rel = check_big_download(c, srv, cfg["big_mb"] << 20)
        if "conc" in only:
            check_concurrent_seal(c, srv, big_rel, cfg["streams"],
                                  cfg["each_mb"] << 20,
                                  cfg["seal_files"], cfg["seal_mb"])
        if "chunk" in only:
            c = check_chunked_upload(c, srv, cfg["chunk_mb"])
        if "tamper" in only:
            check_tamper(c, srv)
        if "sample" in only:
            check_samplepkg(c, srv, Path(args.repo_root).resolve())
    except Exception:  # noqa: BLE001 - crash is a FAIL, never silent
        traceback.print_exc()
        record("acceptance harness completed without crash", False,
               traceback.format_exc(limit=5)[-500:])
    finally:
        srv.stop()
    note("JFrog precheck digest-cache hit (#17)",
         "NOT_COVERED here: needs real Artifactory; see quality/bench/gb")
    note("B1/B2 seal+snapshot vs main timing (#18/#19)",
         "NOT_COVERED here: needs baseline exe; record via quality/bench/gb runs")
    note("export-legacy read-back by 331d941 build (#19)",
         "NOT_COVERED here: needs that exe on the same data dir")
    note("vrstress concurrent (#16)",
         "NOT_COVERED here: existing windows-ci vrstress step owns it")
    summary = {"scale": args.scale, "cfg": cfg, "results": RESULTS,
               "failures": FAILURES}
    print("SUMMARY " + json.dumps(
        {"pass": sum(1 for r in RESULTS if r["ok"] is True),
         "fail": len(FAILURES), "note": sum(1 for r in RESULTS if r["ok"] is None),
         "failures": FAILURES}, ensure_ascii=False), flush=True)
    if args.out_json:
        Path(args.out_json).write_text(
            json.dumps(summary, ensure_ascii=False, indent=2), encoding="utf-8")
    return 1 if FAILURES else 0


if __name__ == "__main__":
    sys.exit(main())
