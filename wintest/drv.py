"""Hands-on checks of 0.9.4 on a real Windows runner (fictional data, JFrog stub).

python drv.py <scenario> <bin dir> <work dir>
bin dir: new.exe (0.9.4), old.exe (0.9.2), jfrog.exe (stub). Also runs on Linux,
where the Windows-only steps (exclusive locks, virtual disks) are left out.
"""
import ctypes
import glob
import http.cookiejar
import io
import json
import os
import random
import re
import secrets
import shutil
import subprocess
import sys
import threading
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
import zipfile

WIN = os.name == "nt"
SCEN, BIN, WORK = sys.argv[1], os.path.abspath(sys.argv[2]), os.path.abspath(sys.argv[3])
RULE = r"^(?P<region>DEMO)-(?P<app>.+)_V(?P<ver>[\d.]+)(?P<sub>[A-Z])_(?:B|SP|PTF)(?P<build>\d+(?:\.\d+)?)$"
FORMAL = "正式版本"
USER = "demo-admin"
fails = []


def say(kind, text):
    print("%-5s %s" % (kind, text), flush=True)


def check(cond, label, detail=""):
    say("PASS" if cond else "FAIL", label + ("  | " + str(detail) if detail != "" else ""))
    if not cond:
        fails.append(label)
    return cond


def info(text):
    say("INFO", text)


def pack(files, stored=()):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as z:
        for n, d in files.items():
            zi = zipfile.ZipInfo(n)
            zi.compress_type = zipfile.ZIP_STORED if n in stored else zipfile.ZIP_DEFLATED
            z.writestr(zi, d)
    return buf.getvalue()


def module(name, rev, extra=None, libs=None, core="limit=10\n"):
    f = {
        "META-INF/MANIFEST.MF": "Built-For: %s\n" % rev,
        "BOOT-INF/classes/application.yml": "demo:\n  name: %s\n" % name,
        "BOOT-INF/classes/mapper/M.xml": '<?xml version="1.0" encoding="UTF-8"?>\n<mapper namespace="demo.%s">\n<select id="find">SELECT id FROM demo_t WHERE id = #{id}</select>\n</mapper>\n' % name,
        "BOOT-INF/lib/demo-core-1.0.jar": pack({"core.properties": core}),
        "BOOT-INF/lib/thirdparty-json-2.1.jar": pack({"a.txt": "json"}),
    }
    f.update(extra or {})
    f.update(libs or {})
    return pack(f)


def rel(batch, tag, sub="Y"):
    return "DEMO-PROJ/%s/%s/DEMO-G-APP_V01.1%s_%s" % (batch, FORMAL, sub, tag)


def layer_of(r):
    return r.rsplit("/", 1)[0]


class Srv:
    def __init__(self, name, port, exe="new.exe", data=None, root=None, extra="", tmp=""):
        self.dir = os.path.join(WORK, name)
        self.root = root or os.path.join(self.dir, "root")
        self.data = data or os.path.join(self.dir, "data")
        for d in (self.dir, self.root, self.data):
            os.makedirs(d, exist_ok=True)
        self.port, self.base = port, "http://127.0.0.1:%d" % port
        self.cfg = os.path.join(self.dir, "c.yaml")
        with open(self.cfg, "w", encoding="utf-8") as f:
            f.write("server:\n  listen: '127.0.0.1:%d'\nstorage:\n  root: '%s'\n  data_dir: '%s'\n%sjfrog:\n  cli_path: '%s'\n  repo_name: 'example-repo'\n%s" % (
                port, self.root, self.data, tmp, os.path.join(BIN, "jfrog.exe"), extra))
        self.log = os.path.join(self.dir, "serve.log")
        self.pw = "Demo-%s-Aa1!" % secrets.token_hex(8)
        self.p = None
        self.exe = exe
        x = os.path.join(BIN, exe)
        o = subprocess.run([x, "useradd", "-config", self.cfg, "--password-stdin", USER], input=self.pw + "\n", text=True, capture_output=True, encoding="utf-8", errors="replace")
        if o.returncode:
            raise RuntimeError("useradd: " + o.stdout + o.stderr)
        subprocess.run([x, "user", "role", "-config", self.cfg, USER, "admin"], check=True, capture_output=True)

    def start(self, exe=None):
        self.exe = exe or self.exe
        env = dict(os.environ, JFROG_STUB_STATE=os.path.join(self.dir, "stub.json"))
        self.lf = open(self.log, "ab")
        kw = {"creationflags": subprocess.CREATE_NEW_PROCESS_GROUP} if WIN else {}
        self.p = subprocess.Popen([os.path.join(BIN, self.exe), "serve", "-config", self.cfg], stdout=self.lf, stderr=self.lf, env=env, **kw)
        t = time.time()
        while time.time() - t < 60:
            try:
                if urllib.request.urlopen(self.base + "/api/health", timeout=2).status == 200:
                    break
            except OSError:
                pass
            if self.p.poll() is not None:
                raise RuntimeError("service exited: " + open(self.log, encoding="utf-8", errors="replace").read()[-1500:])
            time.sleep(0.1)
        else:
            raise RuntimeError("service did not start")
        self.login()
        return self

    def login(self):
        self.op = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.raw("POST", "/login", urllib.parse.urlencode({"username": USER, "password": self.pw, "next": "/browse/"}).encode(), "application/x-www-form-urlencoded")
        page = self.raw("GET", "/browse/")[1].decode("utf-8", "replace")
        self.csrf = re.search(r'csrf:\s*"([^"]+)"', page).group(1)

    def raw(self, method, path, body=None, ctype="application/json", anon=False, timeout=300):
        rq = urllib.request.Request(self.base + path, data=body, method=method, headers={"Origin": self.base, "Content-Type": ctype})
        if not anon and hasattr(self, "csrf"):
            rq.add_header("X-CSRF-Token", self.csrf)
        try:
            r = (urllib.request.build_opener() if anon else self.op).open(rq, timeout=timeout)
        except urllib.error.HTTPError as e:
            r = e
        return r.status if hasattr(r, "status") else r.code, r.read()

    def api(self, path, body=None, **kw):
        st, b = self.raw("POST" if body is not None else "GET", path, None if body is None else json.dumps(body).encode(), **kw)
        try:
            return st, json.loads(b)
        except ValueError:
            return st, {"raw": b[:300].decode("utf-8", "replace")}

    def kill(self):
        self.p.kill()
        self.p.wait()
        self.lf.close()

    def stop(self):
        """Like sc stop: ask, and wait until the process is gone."""
        import signal
        t = time.time()
        self.p.send_signal(signal.CTRL_BREAK_EVENT if WIN else signal.SIGTERM)
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            self.p.kill()
            self.p.wait()
            info("did not stop within 120 s, killed")
        self.lf.close()
        return time.time() - t

    # ---- data
    def put(self, r, modules, tag, scripts=None, loose=None):
        d = os.path.join(self.root, *r.split("/"))
        os.makedirs(os.path.join(d, "exe", "config"), exist_ok=True)
        files = {"%s/%s-%s.jar" % (m, m, tag): b for m, b in modules.items()}
        files["说明.txt"] = "demo"
        with open(os.path.join(d, "exe", "tsf_%s.zip" % r.split("/")[-1]), "wb") as f:
            f.write(pack(files, stored=[n for n in files if len(files[n]) > 32 << 20]))
        with open(os.path.join(d, "exe", "config", "demo-app.yml"), "w", encoding="utf-8") as f:
            f.write("server:\n  timeout: 30\n")
        for n, b in (loose or {}).items():
            p = os.path.join(d, *n.split("/"))
            os.makedirs(os.path.dirname(p), exist_ok=True)
            with open(p, "wb") as f:
                f.write(b)
        return d

    def seal(self, layer, wait=True):
        st, j = self.api("/api/seal", {"path": layer})
        if st >= 300:
            return st, j
        while True:
            s2, t = self.api("/api/seal/status", {"task_id": j["task_id"]})
            if s2 != 200 or t.get("state") != "running":
                return s2, t
            time.sleep(0.02)

    def cards(self, layer, **kw):
        return self.api("/api/diff/cards?layer=" + urllib.parse.quote(layer), **kw)[1].get("cards") or {}

    def card(self, r):
        return self.cards(layer_of(r)).get(r.split("/")[-1]) or {}

    def settled(self, r, secs=240):
        t = time.time()
        while time.time() - t < secs:
            c = self.card(r)
            if c and c.get("state") != "pending" and c.get("job") != "running":
                return c
            time.sleep(0.05)
        return self.card(r)

    def snaps(self):
        return {m["version_rel"]: m for m in self.api("/api/diff/snapshots")[1]["snapshots"]}

    def rule(self):
        st, j = self.api("/api/admin/diff/config/set", {"version_pattern": RULE})
        assert st == 200, j

    def compare(self, r, pick="suggested", base=None):
        sid = self.snaps()[r]["id"]
        it = {"new_id": sid, "pick": pick}
        if base:
            it["base_id"] = self.snaps()[base]["id"]
        return self.api("/api/diff/compare", {"items": [it]})

    def report(self, r):
        c = self.settled(r)
        return self.api("/api/diff/report?id=" + c.get("report_id", "none"))[1].get("report") or {}

    def heals(self, r, secs=200):
        """seconds until the failed capture is made up for, by itself"""
        t = time.time()
        while time.time() - t < secs:
            if self.card(r).get("state") not in ("failed", "pending", None):
                return round(time.time() - t, 1)
            time.sleep(0.3)
        return None

    def config(self):
        st, j = self.api("/api/admin/diff/config/get", {})
        return j.get("config") or {"refused": st, "why": j.get("error")}

    def left(self):
        out = []
        for d, _, fs in os.walk(self.data):
            out += [os.path.relpath(os.path.join(d, f), self.data) for f in fs if f.endswith(".tmp") or f.startswith("baseline-") or f.startswith(".reg-")]
        return out

    def look(self, r, shot):
        """the layer's page in a real browser, signed in"""
        o = subprocess.run(["node", os.path.join(os.path.dirname(os.path.abspath(__file__)), "look.mjs"), self.base, "/browse/" + urllib.parse.quote(layer_of(r)) + "/", os.path.join(WORK, shot + ".png")],
                           capture_output=True, text=True, encoding="utf-8", errors="replace", env=dict(os.environ, LOOK_USER=USER, LOOK_PASS=self.pw))
        return o.stdout or o.stderr[-600:]

    def peak_mb(self):
        if not WIN:
            return int(re.search(r"VmHWM:\s+(\d+)", open("/proc/%d/status" % self.p.pid).read()).group(1)) // 1024
        o = subprocess.run(["powershell", "-NoProfile", "-Command", "(Get-Process -Id %d).PeakWorkingSet64" % self.p.pid], capture_output=True, text=True).stdout
        return int(o.strip()) >> 20


class Hold:
    """[IO.File]::Open(path,'Open','Read','None')"""

    def __init__(self, path):
        self.h = None
        if WIN:
            k = ctypes.WinDLL("kernel32", use_last_error=True)
            k.CreateFileW.restype = ctypes.c_void_p
            k.CreateFileW.argtypes = [ctypes.c_wchar_p, ctypes.c_uint32, ctypes.c_uint32, ctypes.c_void_p, ctypes.c_uint32, ctypes.c_uint32, ctypes.c_void_p]
            k.CloseHandle.argtypes = [ctypes.c_void_p]
            for _ in range(200):
                self.h = k.CreateFileW(path, 0x80000000, 0, None, 3, 0x80, None)
                if self.h != ctypes.c_void_p(-1).value:
                    break
                e = ctypes.get_last_error()
                self.h = None
                time.sleep(0.01)
            else:
                raise OSError("cannot hold %s: %d" % (os.path.basename(path), e))
            self.k = k
            try:
                open(path, "rb").close()
                print("WARN  the hold on %s does not keep others out" % path, flush=True)
            except PermissionError:
                pass

    def free(self):
        if self.h is not None:
            self.k.CloseHandle(self.h)
            self.h = None


def names(l):
    return [f.get("path") for f in l or []]


def blob(mb, seed):
    g = random.Random(seed)
    return b"".join(g.randbytes(1 << 20) for _ in range(mb))


def parts(rep):
    return {p["name"]: p for p in rep.get("parts") or []}


def no_paths(text, s):
    """no absolute server path in a message"""
    return not re.search(r"[A-Za-z]:[\\/]", text) and s.dir not in text


# ---------------------------------------------------------------- scenarios

def permissions():
    """Item 9 and the main flow over HTTP."""
    s = Srv("perm", 18211).start()
    s.rule()
    a, b, c = rel("P2612", "SP32"), rel("20261228", "PTF30"), rel("P2701", "SP33")
    fix = {"BOOT-INF/classes/pay.properties": "round=half-up\n"}
    old = {"BOOT-INF/classes/pay.properties": "round=down\n"}
    s.put(a, {"demo-order": module("demo-order", "1"), "demo-pay": module("demo-pay", "1", old)}, "SP32", loose={"exe/script/database-demo.zip": pack({"001.sql": "CREATE TABLE demo_t (id INT);"})})
    s.put(b, {"demo-pay": module("demo-pay", "2", fix)}, "PTF30", loose={"exe/script/database-demo.zip": pack({"002.sql": "UPDATE demo_t SET id=1;"})})
    m = module("demo-order", "3", {"BOOT-INF/classes/mapper/M.xml": '<?xml version="1.0"?>\n<mapper namespace="demo.demo-order">\n<select id="find">SELECT id, name FROM demo_t WHERE id = #{id}</select>\n</mapper>\n'})
    s.put(c, {"demo-order": m, "demo-pay": module("demo-pay", "3", old)}, "SP33", loose={"exe/script/database-demo.zip": pack({"002.sql": "UPDATE demo_t SET id=1;"})})
    for r in (a, b, c):
        st, t = s.seal(layer_of(r))
        k = s.settled(r)
        check(k.get("state") == "not_compared", "9.0 sealed, not compared by itself: " + r.split("/")[-1], k.get("state"))
        time.sleep(1.1)
    s.compare(c)
    rep = s.report(c)
    check(len(rep["sql_changes"] or []) == 1 and rep.get("scripts"), "9.1 the administrator sees the SQL change and the scripts", rep["summary_text"])
    check(names(rep.get("reverted")) != [] or rep.get("reverted"), "9.1 the lost fix is reported", json.dumps(rep.get("reverted"), ensure_ascii=False)[:300])
    rid = s.card(c)["report_id"]
    sid = s.snaps()[c]["id"]
    urls = ["/api/diff/cards?layer=" + urllib.parse.quote(layer_of(c)), "/api/diff/plan?id=" + sid, "/api/diff/report?id=" + rid, "/api/diff/sql?id=" + rid,
            "/browse/" + urllib.parse.quote(layer_of(c)) + "/", "/browse/", "/diff", "/diff/" + rid, "/api/diff/jobs?ids=" + sid, "/api/diff/snapshots"]
    st, pol = s.api("/api/admin/access/get", {})
    pol = pol.get("policy", pol)
    bad = re.compile(r"SQL 变化 [1-9]|002\.sql|SELECT id, name|\"sql_change_count\":[1-9]|\"sql_count\":[1-9]|data-sql-change=\"1\"")
    for label, scopes, feats, anon in (("visitor, default settings", {}, {}, True),
                                       ("visitor, comparison open to all", {"diff": "anonymous"}, {}, True),
                                       ("logged in, SQL list off", {"diff": "anonymous"}, {"sql_list": False}, False)):
        p = json.loads(json.dumps(pol))
        p["scopes"].update(scopes)
        p["features"].update(feats)
        st, j = s.api("/api/admin/access/set", {k: p[k] for k in ("features", "scopes", "dev_cidrs") if k in p})
        assert st == 200, j
        for u in urls:
            st, b = s.raw("GET", u, anon=anon)
            t = b.decode("utf-8", "replace")
            hit = bad.search(t)
            who = anon and USER in t.replace('<div id="stat-sealed"><dd>' + USER, "")  # who sealed is public, as before
            if "/report" in u and hit and hit.group(0) == "SELECT id, name":
                hit = None if not json.loads(t)["report"]["sql_changes"] else hit  # lines of a changed file go with the file list, as before (diff_handlers.go:182)
            check(not hit and not who, "9.2 %s: %s" % (label, u.split("?")[0].replace(rid, "<report>")), "HTTP %d%s%s" % (st, " leaks " + hit.group(0) if hit else "", " names the user" if who else ""))
    s.api("/api/admin/access/set", {k: pol[k] for k in ("features", "scopes", "dev_cidrs") if k in pol})
    st, j = s.api("/api/admin/tokens/create", {"name": "demo", "scopes": ["read"], "expires_days": 30})
    info("9.3 token: HTTP %d %s" % (st, [k for k in j]))
    rq = urllib.request.Request(s.base + "/api/v1/versions/" + urllib.parse.quote(c), headers={"Authorization": "Bearer " + j.get("plaintext", "")})
    try:
        t = urllib.request.urlopen(rq).read().decode()
        info("9.3 open API with a read token: names the user in the comparison=%s, SQL count shown=%s" % (USER in json.dumps(json.loads(t).get("diff") or json.loads(t).get("diff_summary"), ensure_ascii=False), "SQL 变化" in t or "sql_change" in t))
    except urllib.error.HTTPError as e:
        info("9.3 open API: HTTP %d" % e.code)
    # home page
    home = s.raw("GET", "/browse/")[1].decode()
    check("SP33" in re.sub(r"\s", "", home) or "SP" in home, "8.0 home page answers (the names are checked in the browser)")
    s.stop()


def upgrade():
    s = Srv("up", 18221, exe="old.exe").start()
    s.rule()
    rels = [rel("P2611", "SP31"), rel("20261205", "PTF29"), rel("P2612", "SP32"), rel("P2701", "SP33")]
    for i, r in enumerate(rels):
        mods = {"demo-order": module("demo-order", str(i), {"BOOT-INF/classes/o.properties": "v=%d\n" % i})}
        if i != 1:
            mods["demo-pay"] = module("demo-pay", str(i))
        s.put(r, mods, r.split("_")[-1])
        st, t = s.seal(layer_of(r))
        k = s.settled(r)
        info("2 0.9.2 sealed %s, card=%s %s" % (r.split("/")[-1], k.get("state"), k.get("summary_text")))
        time.sleep(1.1)
    before = {r: s.card(r) for r in rels}
    s.stop()
    s.start("new.exe")
    check(True, "2.1 0.9.4 starts on the data of 0.9.2", subprocess.run([os.path.join(BIN, "new.exe"), "version"], capture_output=True, text=True, encoding="utf-8").stdout.strip())
    for r in rels:
        k = s.settled(r)
        rid = before[r].get("report_id")
        if rid:
            st, j = s.api("/api/diff/report?id=" + rid)
            page = s.raw("GET", "/browse/" + urllib.parse.quote(layer_of(r)) + "/")[1].decode()
            check(st == 200 and k.get("report_id") == rid and not k.get("rules"), "2.2 old report opens: " + r.split("/")[-1], "HTTP %d, %s" % (st, j["report"]["summary_text"]))
    st, j = s.compare(rels[3])
    rep = s.report(rels[3])
    p = parts(rep)
    check(st == 202 and rep.get("rules") == 2 and names(rep["modified"]) and all("o.properties" in n for n in names(rep["modified"])), "2.3 compared again under the new rules", "%s | %s" % (rep.get("summary_text"), names(rep.get("modified"))))
    check(p["demo-order"]["base"]["version_name"].endswith("SP32") and p["demo-pay"]["base"]["version_name"].endswith("SP32"), "2.3 the baselines are right", {n: (v.get("base") or {}).get("version_name") for n, v in p.items()})
    card94 = s.card(rels[3])
    s.stop()
    s.start("old.exe")
    k = s.card(rels[3])
    st, j = s.api("/api/diff/report?id=" + before[rels[3]]["report_id"])
    ok = all(s.raw("GET", u)[0] == 200 for u in ("/browse/", "/diff", "/browse/" + urllib.parse.quote(layer_of(rels[3])) + "/"))
    check(st == 200 and ok, "2.4 0.9.2 starts on the data of 0.9.4, pages and the old report open", "card=%s" % k.get("state"))
    v = s.api("/api/seal/verify", {"path": layer_of(rels[3])})
    info("2.4 verify on 0.9.2: %s" % (v,))
    r5 = rel("P2702", "SP34")
    s.put(r5, {"demo-order": module("demo-order", "9", {"BOOT-INF/classes/o.properties": "v=9\n"})}, "SP34")
    s.seal(layer_of(r5))
    info("2.4 sealed on 0.9.2 after going back: card=%s" % s.settled(r5).get("state"))
    s.stop()
    s.start("new.exe")
    k = s.settled(rels[3])
    st, j = s.compare(r5)
    rep = s.report(r5)
    check(rep.get("rules") == 2 and parts(rep)["demo-order"]["base"]["version_name"].endswith("SP33"), "2.5 0.9.4 again: a version sealed by 0.9.2 in between compares right", rep.get("summary_text"))
    info("2.5 the 0.9.4 result after a trip to 0.9.2: report kept=%s state=%s" % (k.get("report_id") == card94.get("report_id"), k.get("state")))
    s.stop()


def big():
    s = Srv("big", 18231).start()
    s.rule()
    pay = {100: blob(100, 1), 300: blob(300, 2), 400: blob(400, 3)}
    prev = None
    for tag, batch, cls in (("SP32", "P2612", b"A"), ("SP33", "P2701", b"B")):
        r = rel(batch, tag)
        mods = {}
        for mb, d in pay.items():
            mods["demo-m%d" % mb] = pack({"META-INF/MANIFEST.MF": "b", "BOOT-INF/classes/big.bin": d, "BOOT-INF/classes/demo/Same.class": b"same", "BOOT-INF/classes/demo/Main%d.class" % mb: cls * 200}, stored=["BOOT-INF/classes/big.bin"])
        s.put(r, mods, tag)
        t = time.time()
        s.seal(layer_of(r))
        t1 = time.time()
        k = s.settled(r)
        info("3 %s: seal %.1f s, getting ready %.1f s, card=%s, peak memory %d MB, left in data_dir: %s" % (tag, t1 - t, time.time() - t1, k.get("state"), s.peak_mb(), s.left()))
        prev = r
    t = time.time()
    s.compare(prev)
    rep = s.report(prev)
    info("3 comparison %.1f s, peak memory %d MB, %s" % (time.time() - t, s.peak_mb(), rep["summary_text"]))
    mod = names(rep["modified"])
    for mb in (100, 300):
        got = [n for n in mod if "demo-m%d" % mb in n]
        check(len(got) == 1 and got[0].endswith("Main%d.class" % mb), "3.1 module of %d MB: the one class is listed" % mb, got)
    check([n for n in mod if "demo-m400" in n], "3.2 module over 384 MB: compared as a whole and said so", (rep.get("unopened"), parts(rep)["demo-m400"].get("note")))
    check(not s.left(), "3.3 no temporary files left", s.left())
    # killed while the temporary file is there
    r = rel("P2702", "SP34")
    s.put(r, {"demo-m300": pack({"BOOT-INF/classes/big.bin": pay[300], "BOOT-INF/classes/demo/Main300.class": b"C" * 200}, stored=["BOOT-INF/classes/big.bin"])}, "SP34")
    s.seal(layer_of(r))
    seen = []
    t = time.time()
    while time.time() - t < 60 and not seen:
        seen = glob.glob(os.path.join(s.data, "diff", "baseline-*.tmp"))
    s.kill()
    check(bool(seen) and bool(s.left()), "3.4 killed while the temporary file was there", s.left())
    s.start()
    check(not [x for x in s.left() if "baseline" in x] or s.card(r).get("state") == "pending", "3.4 start clears it", s.left())
    k = s.settled(r)
    check(k.get("state") == "not_compared" and not s.left(), "3.4 taken up again after the start", (k.get("state"), s.left()))
    s.compare(r)
    rep = s.report(r)
    check([n for n in names(rep["modified"]) if n.endswith("Main300.class")] != [], "3.4 and compares right", rep["summary_text"])
    # an orderly stop in the middle
    r = rel("P2703", "SP35")
    s.put(r, {"demo-m300": pack({"BOOT-INF/classes/big.bin": pay[300], "BOOT-INF/classes/demo/Main300.class": b"D" * 200}, stored=["BOOT-INF/classes/big.bin"])}, "SP35")
    s.seal(layer_of(r))
    info("3.5 orderly stop while getting ready took %.1f s, left: %s" % (s.stop(), s.left()))
    s.start()
    check(s.settled(r).get("state") == "not_compared", "3.5 ready after the next start")
    s.stop()


def listing():
    s = Srv("list", 18241).start()
    s.rule()
    rels = []
    for i in range(8):
        r = rel("P27%02d" % (i + 1), "SP%d" % (40 + i))
        rels.append(r)
        libs = {"BOOT-INF/lib/thirdparty-%03d-1.0.jar" % n: pack({"c%d.txt" % k: "%d-%d" % (n, k) for k in range(60)}) for n in range(150)}
        s.put(r, {"demo-m%d" % m: module("demo-m%d" % m, str(i), {"BOOT-INF/classes/big.bin": blob(6, i * 10 + m)}, libs, core="limit=%d\n" % i) for m in range(4)}, "SP%d" % (40 + i))
        s.seal(layer_of(r))
    for r in rels:
        s.settled(r)
    s.compare(rels[-1])
    s.report(rels[-1])
    hash0 = {r: m.get("sql_config_hash") for r, m in s.snaps().items()}

    def save(mods):
        t = time.time()
        st, j = s.api("/api/admin/diff/config/set", {"own_modules": mods})
        return st, time.time() - t

    def done(label, secs=300):
        t = time.time()
        want = None
        while time.time() - t < secs:
            hs = {m.get("sql_config_hash") for m in s.snaps().values()}
            if len(hs) == 1 and hs != set(hash0.values()):
                return check(True, label, "after %.1f s" % (time.time() - t))
            time.sleep(0.2)
        return check(False, label, {r.split("/")[-1]: m.get("sql_config_hash", "")[:6] for r, m in s.snaps().items()})
    st, took = save(["demo-core"])
    check(st == 200 and took < 3, "4.1 the list is saved at once (8 sealed releases)", "%.2f s" % took)
    st, took = save(["demo-core", "demo-other"])
    check(st == 200 and took < 3, "4.1 saved again while the first is still being worked on", "%.2f s" % took)
    k = s.card(rels[-1])
    check(k.get("rules_changed"), "4.2 the old result says that the list was changed")
    n = len([1 for m in s.snaps().values() if m.get("sql_config_hash") in hash0.values()])
    s.kill()
    info("4.3 killed right after saving, with %d of 8 still to do" % n)
    s.start()
    page = s.look(rels[-1], "list-changed")
    check("比对名单改过，可以重新比" in page, "4.2 and the page says it too")
    done("4.3 all releases done under the new list after the restart")
    hash0 = {r: m.get("sql_config_hash") for r, m in s.snaps().items()}
    save(["demo-core", "demo-third"])
    info("4.4 orderly stop right after saving took %.1f s" % s.stop())
    s.start()
    done("4.4 the same after an orderly stop")
    # delete and seal while files are being read again (Windows refuses to rename a folder with an open file)
    hash0 = {r: m.get("sql_config_hash") for r, m in s.snaps().items()}
    save(["demo-core", "demo-fourth"])
    res = []
    for r in rels[:7]:
        st, j = s.api("/api/delete/prepare", {"path": r})
        if not j.get("token"):
            res.append((st, json.dumps(j, ensure_ascii=False)[:300]))
            continue
        st, d = s.api("/api/delete", {"path": r, "token": j["token"], "confirm_name": r.split("/")[-1], "reason": "demo"})
        t = time.time()
        gone = False
        while time.time() - t < 30 and not gone:
            gone = not os.path.exists(os.path.join(s.root, *r.split("/")))
            time.sleep(0.1)
        ls = s.api("/api/seal/layer-status", {"path": layer_of(r)})[1]
        tid = d.get("task_id")
        ts = s.api("/api/seal/status", {"task_id": tid})[1] if tid else {}
        res.append((st, "gone" if gone else "STILL THERE", ls.get("state"), json.dumps(ts, ensure_ascii=False)[:400]))
    for x in res:
        info("4.5 deleting a version while the data is prepared again: %s" % (x,))
    check(all(len(x) == 4 and x[2] in ("sealed", "unsealed") for x in res), "4.5 no layer is left needing attention")
    r = rel("P2801", "SP60")
    s.put(r, {"demo-m0": module("demo-m0", "x")}, "SP60")
    st, t = s.seal(layer_of(r))
    check(t.get("state") == "done", "4.6 sealing works meanwhile", t.get("state"))
    s.stop()


def reseal():
    s = Srv("reseal", 18251).start()
    s.rule()
    a = rel("P2612", "SP32")
    s.put(a, {"demo-order": module("demo-order", "1", {"BOOT-INF/classes/o.properties": "v=1\n"})}, "SP32")
    s.seal(layer_of(a))
    s.settled(a)
    # In one layer: a large one first in the queue, then the one of interest.
    first, r = rel("P2701", "SP33", "A"), rel("P2701", "SP33", "Y")
    s.put(first, {"demo-big": pack({"BOOT-INF/classes/big.bin": blob(200, 5)})}, "SP33")
    s.put(r, {"demo-order": module("demo-order", "2", {"BOOT-INF/classes/o.properties": "v=2\n"})}, "SP33")
    s.seal(layer_of(r))
    s.settled(r)
    s.compare(r)
    rep1 = s.report(r)
    info("5 first result: %s" % names(rep1["modified"]))
    layer = layer_of(r)
    st, j = s.api("/api/unseal", {"path": layer, "confirm_name": FORMAL, "mode": "delete", "target": r.split("/")[-1]})
    check(st == 200, "5.0 unsealed for replacing the version", j)
    st, j = s.api("/api/delete/prepare", {"path": r})
    st, j = s.api("/api/delete", {"path": r, "token": j.get("token"), "confirm_name": r.split("/")[-1], "reason": "demo"})
    t = time.time()
    while os.path.exists(os.path.join(s.root, *r.split("/"))) and time.time() - t < 20:
        time.sleep(0.05)
    check(st in (200, 202), "5.0 the old one deleted (to the trash)", st)
    s.put(r, {"demo-order": module("demo-order", "3", {"BOOT-INF/classes/o.properties": "v=3\n", "BOOT-INF/classes/new.txt": "n"}), "demo-big": pack({"BOOT-INF/classes/big.bin": blob(200, 6)})}, "SP33")
    oldid = s.snaps()[r]["id"] if r in s.snaps() else ""
    st, t = s.seal(layer)
    st1, j1 = s.api("/api/diff/compare", {"items": [{"new_id": oldid, "pick": "suggested"}]})
    c = s.card(r)
    info("5.1 state right after sealing: %s" % c.get("state"))
    check(c.get("state") != "pending" or st1 == 409 and "正在准备比对数据，稍后再比" in j1.get("error", ""), "5.1 comparing before the data is ready is refused", "HTTP %d %s" % (st1, json.dumps(j1, ensure_ascii=False)))
    check(c.get("state") == "pending", "5.1 (the data really was not ready yet)")
    st2, j2 = s.api("/api/diff/compare", {"old_id": s.snaps()[a]["id"], "new_id": oldid})
    check(st2 == 409, "5.1 the same through the older form of the request", "HTTP %d %s" % (st2, json.dumps(j2, ensure_ascii=False)[:200]))
    s.kill()  # and the service dies meanwhile
    s.start()
    k = s.settled(r)
    check(k.get("state") == "not_compared", "5.2 killed meanwhile: prepared after the start", k.get("state"))
    st, j = s.compare(r)
    rep = s.report(r)
    check("v=3" in json.dumps(rep["modified"], ensure_ascii=False) or any("o.properties" in n for n in names(rep["modified"])) and any("new.txt" in n for n in names(rep["added"])), "5.3 the comparison is of the new content", (names(rep["added"]), names(rep["modified"])))
    check([h["report_id"] for h in s.card(r).get("history") or []] == [rep1["id"]], "5.3 the earlier result is kept")
    s.stop()


def occupied():
    if not WIN:
        info("6 needs Windows")
    s = Srv("occ", 18261).start()
    s.rule()
    a = rel("P2612", "SP32")
    s.put(a, {"demo-order": module("demo-order", "1", {"BOOT-INF/classes/o.properties": "v=1\n"})}, "SP32")
    s.seal(layer_of(a))
    s.settled(a)

    def two(batch, tag, seed):
        big_, r = rel(batch, tag, "A"), rel(batch, tag, "Y")
        s.put(big_, {"demo-big": pack({"BOOT-INF/classes/big.bin": blob(250, seed)})}, tag)
        d = s.put(r, {"demo-order": module("demo-order", tag, {"BOOT-INF/classes/o.properties": "v=%s\n" % tag})}, tag)
        return r, os.path.join(d, "exe", "tsf_%s.zip" % r.split("/")[-1])
    # held for long
    r, f = two("P2701", "SP33", 7)
    st, t = s.seal(layer_of(r))
    h = Hold(f)
    info("6 state when the file was taken: %s" % s.card(r).get("state"))
    k = s.settled(r)
    ls = s.api("/api/seal/layer-status", {"path": layer_of(r)})[1]
    check(t.get("state") == "done" and ls.get("state") == "sealed", "6.1 sealing is not affected", (t.get("state"), ls.get("state")))
    info("6.1 card while the file is held: state=%s error=%s" % (k.get("state"), k.get("error")))
    if WIN:
        check(k.get("state") == "failed" and no_paths(k.get("error", ""), s), "6.1 the card tells that the data is missing, without a server path")
        check("占用" in k.get("error", ""), "6.1 the message says in words that the file is in use and what to do")
        page = s.look(r, "held")
        i = page.find("比对数据没有")
        info("6.1 on the page: " + page[max(0, i - 20):i + 200])
        h.free()
        # ways back
        w = s.heals(r)
        check(w is not None, "6.2 recovers by itself once the file is free", "after %s s" % w)
        s.stop()
        s.start()
        time.sleep(4)
        k = s.settled(r)
        check(k.get("state") == "not_compared", "6.2 recovers with a restart of the service", k.get("state"))
        if k.get("state") == "failed":
            st, j = s.api("/api/unseal", {"path": layer_of(r), "confirm_name": FORMAL, "mode": "append"})
            st, t = s.seal(layer_of(r))
            k = s.settled(r)
            check(k.get("state") == "not_compared", "6.2 recovers by unsealing (append) and sealing again", (t.get("state"), k.get("state"), k.get("error")))
        st, j = s.compare(r)
        check(s.report(r).get("rules") == 2, "6.2 and then compares")
    # held for a moment only
    r, f = two("P2702", "SP34", 8)
    s.seal(layer_of(r))
    n = 0
    h = Hold(f)
    time.sleep(0.3)
    h.free()
    k = s.settled(r)
    check(k.get("state") == "not_compared", "6.3 a hold that ends before its turn does no harm", k.get("state"))
    # the snapshot file of the target / baseline held during a comparison
    sn = s.snaps()
    for label, who in (("target", r), ("baseline", rel("P2701", "SP33"))):
        h = Hold(os.path.join(s.data, "diff", "snapshots", sn[who]["id"] + ".json.gz"))
        s.compare(r)
        k = s.settled(r)
        h.free()
        info("6.4 %s snapshot held: job=%s job_error=%s" % (label, k.get("job"), k.get("job_error")))
        if WIN:
            check(k.get("job") == "failed" and no_paths(k.get("job_error") or "", s), "6.4 %s snapshot held: said so, no server path" % label)
        s.compare(r)
        check(s.settled(r).get("state") == "ready" and not s.card(r).get("job"), "6.4 comparing again works once it is free")
    # the report held while reading it
    rid = s.card(r)["report_id"]
    h = Hold(os.path.join(s.data, "diff", "reports", rid + ".json.gz"))
    st, j = s.api("/api/diff/report?id=" + rid)
    h.free()
    info("6.5 report held: HTTP %d %s" % (st, json.dumps(j, ensure_ascii=False)[:250]))
    if WIN:
        check(st != 404 and no_paths(json.dumps(j), s), "6.5 a held report is not called missing")
    # config.json held at start: rule and list must not be lost
    s.api("/api/admin/diff/config/set", {"own_modules": ["demo-core"]})
    time.sleep(2)
    for x in list(s.snaps()):
        s.settled(x)
    time.sleep(3)
    s.stop()
    cfgp = os.path.join(s.data, "diff", "config.json")
    before = open(cfgp, "rb").read()
    h = Hold(cfgp)
    try:
        s.start()
        c = s.config()
        info("6.6 what the settings page gets: %s" % c)
        unread = [m["version_name"] for m in s.snaps().values() if m.get("unrecognized")]
        info("6.6 config.json held at start: own_modules=%s, rule kept=%s, versions no longer read: %s" % (c.get("own_modules"), c.get("version_pattern") == RULE, unread))
        if WIN:
            check(c.get("refused") == 503 and not unread, "6.6 held config.json at start: settings refused, no version filed under another rule")
        h.free()
        s.stop()
    except RuntimeError as e:
        h.free()
        check(True, "6.6 the service refuses to start and says why", str(e)[-300:])
    check(open(cfgp, "rb").read() == before, "6.6 the file itself is unchanged")
    s.start()
    time.sleep(4)
    c = s.api("/api/admin/diff/config/get", {})[1]["config"]
    check(c.get("own_modules") == ["demo-core"] and not [1 for m in s.snaps().values() if m.get("unrecognized")], "6.6 right again after the next start")
    check(not s.left(), "6.7 no temporary files left", s.left())
    s.stop()


def killed():
    s = Srv("kill", 18271).start()
    s.rule()
    rels = []
    for i in range(3):
        r = rel("P27%02d" % (i + 1), "SP%d" % (40 + i))
        rels.append(r)
        s.put(r, {"demo-m%d" % m: module("demo-m%d" % m, str(i), {"BOOT-INF/classes/demo/C%05d.class" % n: b"%d-%d-%d" % (i if n % 3 == 0 else 0, m, n) * 20 for n in range(6000)}) for m in range(4)}, "SP%d" % (40 + i))
        s.seal(layer_of(r))
        s.settled(r)
    t = rels[2]
    s.compare(t)
    s.kill()
    s.start()
    k = s.card(t)
    check(k.get("job") == "interrupted" and "上次比对没有完成，请重新比" in s.look(t, "interrupted-first"), "7.0 killed during the first comparison ever: the page says so", k.get("job"))
    t0 = time.time()
    s.compare(t)
    rep = s.report(t)
    full = time.time() - t0
    info("7 a full comparison takes %.2f s: %s" % (full, rep["summary_text"]))
    first = s.card(t)["report_id"]
    cut = 0
    for n in range(8):
        st, j = s.compare(t, "release", rels[0])
        time.sleep(full * n / 9)
        s.kill()
        s.start()
        k = s.card(t)
        if k.get("job") == "interrupted":
            cut += 1
            word = cut > 2 or "最近一次比对没有完成，上面是以前的结果，请重新比" in s.look(t, "interrupted")
            check(k.get("report_id") == first and s.api("/api/diff/report?id=" + first)[0] == 200, "7.1 killed after %.2f s: the card says interrupted, the earlier result is still there" % (full * n / 9), "")
            check(word, "7.1 with an earlier result: the page says that the last comparison was not finished")
        else:
            info("7.1 killed after %.2f s: job=%s (it was through)" % (full * n / 9, k.get("job") or "-"))
            first = k["report_id"]
        s.compare(t)
        k = s.settled(t)
        check(k.get("state") == "ready" and not k.get("job"), "7.2 compares again after the start")
        first = k["report_id"]
    check(cut >= 3, "7.0 the kill hit a running comparison several times", cut)
    check(not s.left(), "7.3 no temporary files left", s.left())
    # an orderly stop while comparing
    s.compare(t, "release", rels[0])
    info("7.4 orderly stop while comparing took %.1f s" % s.stop())
    s.start()
    k = s.card(t)
    check(k.get("job") != "running", "7.4 not stuck at running", k.get("job"))
    s.stop()
    r = subprocess.run([os.path.join(BIN, "new.exe"), "diff-fsck", "-config", s.cfg], capture_output=True, text=True, encoding="utf-8", errors="replace")
    info("7.5 diff-fsck exit=%d %s" % (r.returncode, (r.stdout + r.stderr).strip()[-400:]))
    check(r.returncode == 0, "7.5 the store is sound after all the kills")


def shapes():
    """Names, long paths, encodings: what is listed = what was changed."""
    s = Srv("shapes", 18281).start()
    s.rule()
    a, r = rel("P2612", "SP32"), rel("P2701", "SP33")
    odd = ["a..b.txt", " lead.txt", "100%#1&2+3.txt", "é×.txt", "模块说明（新）.txt", "x" * 120 + "_甲.txt", "x" * 120 + "_乙.txt"]
    deep = "/".join(["很长的目录名字很长的目录名字%02d" % i for i in range(14)]) + "/deep.yml"

    def gbk(files):
        buf = io.BytesIO()
        with zipfile.ZipFile(buf, "w") as z:
            for n, d in files.items():
                z.writestr("Q%03dQ.txt" % len(z.namelist()), d)
        raw = buf.getvalue()
        for i, n in enumerate(files):
            b = n.encode("gbk")
            assert len(b) == 9, n
            raw = raw.replace(b"Q%03dQ.txt" % i, b)
        return raw

    def content(v):
        one = {"BOOT-INF/classes/" + n: "%s %d\n" % (n, v if i % 2 == 0 else 0) for i, n in enumerate(odd)}
        return ({"demo-order": module("demo-order", str(v), one)},
                {"exe/config/" + deep: b"v=%d\n" % v, "exe/config/gbk.yml": "名字: 值%d\n".encode("gbk") % () if False else ("名字: 值%d\n" % v).encode("gbk"),
                 "exe/config/zero.yml": b"", "exe/config/bom.yml": b"\xef\xbb\xbfk: %d\n" % v})
    if WIN:  # writing them needs the long form as well
        s.root = "\\\\?\\" + s.root
    for v, x in ((1, a), (2, r)):
        m, loose = content(v)
        d = s.put(x, m, x.split("_")[-1], loose=loose)
        z = os.path.join(d, "exe", "tsf_%s.zip" % x.split("/")[-1])
        with open(z, "rb") as f:
            zz = zipfile.ZipFile(io.BytesIO(f.read()))
            files = {n: zz.read(n) for n in zz.namelist()}
        files["demo-gbk/demo-gbk-%d.jar" % v] = gbk({"配置甲1.t": "v%d" % v, "配置乙1.t": "same"}) if False else module("demo-gbk", str(v), {"BOOT-INF/classes/in.zip": gbk({"甲.txt" + "abc": "v%d" % v, "乙.txt" + "abc": "same"})})
        with open(z, "wb") as f:
            f.write(pack(files))
        info("s longest path: %d characters" % max(len(os.path.join(p, f)) for p, _, fs in os.walk(d) for f in fs))
        st, t = s.seal(layer_of(x))
        check(t.get("state") == "done", "s.1 sealing with long paths and odd names", (st, json.dumps(t, ensure_ascii=False)[:300]))
        k = s.settled(x)
        check(k.get("state") == "not_compared", "s.1 data prepared", (k.get("state"), k.get("error")))
        time.sleep(1.1)
    s.compare(r)
    rep = s.report(r)
    got = names(rep.get("modified"))
    for i, n in enumerate(odd):
        hit = any(g.endswith("BOOT-INF/classes/" + n) for g in got)
        check(hit == (i % 2 == 0), "s.2 %s: %s" % ("changed and listed" if i % 2 == 0 else "unchanged and not listed", n if len(n) < 40 else n[:10] + "…" + n[-6:]))
    for n in (deep, "gbk.yml", "bom.yml"):
        check(any(g.endswith(n) for g in got), "s.3 config listed: " + n[-20:])
    check(any("甲.txtabc" in g for g in got) and not any("乙.txtabc" in g for g in got), "s.4 GBK names in a package inside the module are readable", [g for g in got if "in.zip" in g])
    info("s paths: %s" % [g[-60:] for g in got + names(rep.get("added")) + names(rep.get("removed")) + names(rep.get("deleted"))])
    info("s keys: %s" % {k: (v if not isinstance(v, (list, dict)) else len(v)) for k, v in rep.items()})
    line = json.dumps([f for f in rep["modified"] if f["path"].endswith("gbk.yml")], ensure_ascii=False)
    check("值2" in line, "s.5 the lines of a GBK file are readable", line[:300])
    info("s listed: %s" % len(got))
    s.stop()


def holds():
    """Short and long holds, a held or damaged config.json, a damaged module."""
    s = Srv("holds", 18321).start()
    s.rule()
    s.api("/api/admin/diff/config/set", {"own_modules": ["demo-core"]})

    def two(batch, tag, mb):
        r, b = rel(batch, tag), rel(batch, tag, "A")
        f = os.path.join(s.put(r, {"demo-order": module("demo-order", tag, {"BOOT-INF/classes/o.properties": "v=%s\n" % tag})}, tag), "exe", "tsf_%s.zip" % r.split("/")[-1])
        s.put(b, {"demo-big": pack({"BOOT-INF/classes/big.bin": blob(mb, 7)})}, tag)
        s.seal(layer_of(r))
        h = Hold(f)
        t = time.time()
        while time.time() - t < 60 and s.card(b).get("state") == "pending":
            time.sleep(0.01)
        return r, h
    r, h = two("P2612", "SP32", 60)
    time.sleep(0.5)
    h.free()
    k = s.settled(r)
    check(k.get("state") == "not_compared", "h.1 held for 0.5 s when its turn comes: data prepared all the same", (k.get("state"), k.get("error")))
    first = r
    r, h = two("P2701", "SP33", 60)
    k = s.settled(r)
    info("h.1 held for long: %s %s" % (k.get("state"), k.get("error")))
    s.stop()
    h.free()
    s.start()
    w = s.heals(r, 30)
    check(w is not None, "h.1 made up for at the restart", w)
    # config.json
    p = os.path.join(s.data, "diff", "config.json")
    s.stop()
    before = open(p, "rb").read()
    h = Hold(p)
    s.start()
    st, j = s.api("/api/admin/diff/config/set", {"own_modules": ["demo-else"]})
    check(st == 503, "h.2 held at start: saving another setting is refused", (st, j.get("error")))
    info("h.2 on the page: " + re.sub(r"<[^>]+>|\s+", " ", s.raw("GET", "/diff")[1].decode().split('id="diff-paused"')[-1])[:420])
    check(s.raw("GET", "/browse/")[0] == 200 and s.raw("GET", "/browse/", anon=True)[0] == 200, "h.2 the rest goes on")
    r2 = rel("P2702", "SP34")
    s.put(r2, {"demo-order": module("demo-order", "SP34", {"BOOT-INF/classes/o.properties": "v=SP34\n"})}, "SP34")
    st, t = s.seal(layer_of(r2))
    check(t.get("state") == "done", "h.2 sealing goes on meanwhile")
    st, j = s.compare(r)
    info("h.2 comparing meanwhile: HTTP %d %s" % (st, j))
    time.sleep(70)
    info("h.2 a minute later, still held: %s" % s.config())
    h.free()
    t = time.time()
    while time.time() - t < 150 and "refused" in s.config():
        time.sleep(0.5)
    c = s.config()
    check(c.get("version_pattern") == RULE and c.get("own_modules") == ["demo-core"], "h.2 back by itself with the site's settings", "after %.0f s" % (time.time() - t))
    w = s.heals(r2)
    check(w is not None, "h.2 the version sealed meanwhile gets its data", w)
    check(open(p, "rb").read() == before, "h.2 the file is unchanged")
    s.compare(r2)
    check(parts(s.report(r2)).get("demo-order", {}).get("base", {}).get("version_name", "").endswith("SP33"), "h.2 and compares with the right release")
    st, j = s.api("/api/admin/diff/config/set", {"own_modules": ["demo-core", "demo-x"]})
    s.stop()
    s.start()
    c = s.config()
    check(st == 200 and c.get("version_pattern") == RULE and c.get("own_modules") == ["demo-core", "demo-x"], "h.2 saving works again and lasts")
    s.stop()
    # held at the start, freed, the button pressed
    h = Hold(p)
    s.start()
    st0, _ = s.api("/api/diff/migrate-retry", {})
    h.free()
    st, j = s.api("/api/diff/migrate-retry", {})
    check(st0 >= 400 and st == 200 and s.config().get("version_pattern") == RULE, "h.3 the button: refused while held, works afterwards", (st0, st, j))
    s.stop()
    raw = open(p, "rb").read()
    open(p, "wb").write(raw[:40])
    s.start()
    info("h.4 damaged config.json: %s" % s.config())
    check(s.config().get("refused") == 503 and open(p, "rb").read() == raw[:40], "h.4 damaged config.json: said so and left alone")
    s.stop()
    open(p, "wb").write(raw)
    s.start()
    # a large module damaged inside the package
    r3 = rel("P2703", "SP35")
    s.put(r3, {"demo-order": module("demo-order", "x"), "demo-big": pack({"BOOT-INF/classes/big.bin": blob(70, 9)})}, "SP35")
    f = os.path.join(s.root, *r3.split("/"), "exe", "tsf_%s.zip" % r3.split("/")[-1])
    files = {}
    with zipfile.ZipFile(f) as z:
        for n in z.namelist():
            files[n] = z.read(n)
    raw = bytearray(pack(files))
    i = raw.find(b"demo-big/")
    for x in range(i + 40000000, i + 40300000):
        raw[x] = 0xFF
    open(f, "wb").write(raw)
    s.seal(layer_of(r3))
    k = s.settled(r3)
    check(k.get("state") == "not_compared", "h.5 a damaged large module does not cost the version its data", (k.get("state"), k.get("error")))
    s.stop()


def can(p):
    try:
        open(p, "rb").close()
        return True
    except PermissionError:
        return False


def disks():
    """data_dir on another, nearly full volume."""
    if not WIN:
        info("d needs Windows")
        return
    img = os.path.join(WORK, "small.vhd")
    txt = os.path.join(WORK, "dp.txt")
    open(txt, "w").write("create vdisk file=\"%s\" maximum=700 type=expandable\nselect vdisk file=\"%s\"\nattach vdisk\ncreate partition primary\nformat fs=ntfs quick label=DEMO\nassign letter=V\n" % (img, img))
    o = subprocess.run(["diskpart", "/s", txt], capture_output=True, text=True, errors="replace")
    if not os.path.isdir("V:\\"):
        info("d no virtual disk: " + o.stdout[-300:])
        fails.append("d no virtual disk")
        return
    s = Srv("disk", 18291, data="V:\\data", extra="space:\n  safety_margin_gb: 0.01\n", tmp="  tmp_dir: '%s'\n" % os.path.join(WORK, "disk", "tmp")).start()
    s.rule()
    pay = blob(200, 11)
    a, r = rel("P2612", "SP32"), rel("P2701", "SP33")

    def mk(c):
        return {"demo-big": pack({"BOOT-INF/classes/big.bin": pay, "BOOT-INF/classes/demo/Main.class": c * 200}, stored=["BOOT-INF/classes/big.bin"]), "demo-order": module("demo-order", c.decode(), {"BOOT-INF/classes/o.properties": "v=%s\n" % c.decode()})}
    s.put(a, mk(b"A"), "SP32")
    s.seal(layer_of(a))
    k = s.settled(a)
    check(k.get("state") == "not_compared" and not s.left(), "d.1 data_dir on another volume: large module prepared, nothing left", (k.get("state"), k.get("error"), s.left()))
    free = shutil.disk_usage("V:\\").free
    fill = "V:\\fill.bin"
    with open(fill, "wb") as f:
        f.write(b"\0" * (free - (60 << 20)))
    s.put(r, mk(b"B"), "SP33")
    st, t = s.seal(layer_of(r))
    k = s.settled(r)
    info("d.2 60 MB left: seal=%s card=%s error=%s left=%s" % (t.get("state"), k.get("state"), k.get("error"), s.left()))
    check(t.get("state") == "done", "d.2 disk nearly full: sealing itself is not affected", t.get("error"))
    check(not s.left(), "d.2 no half file left", s.left())
    check(k.get("state") == "failed" and "磁盘已满" in k.get("error", ""), "d.2 the card says that the disk is full")
    os.remove(fill)
    w = s.heals(r)
    s.compare(r)
    rep = s.report(r)
    got = [n for n in names(rep.get("modified")) if "demo-big" in n]
    check(got and got[0].endswith("Main.class"), "d.3 with room again it makes up for it by itself", (w, got, rep.get("unopened")))
    # really full
    r = rel("P2702", "SP34")
    s.put(r, {"demo-order": module("demo-order", "C", {"BOOT-INF/classes/n%d.properties" % i: secrets.token_hex(3000) for i in range(300)})}, "SP34")
    free = shutil.disk_usage("V:\\").free
    with open(fill, "wb") as f:
        f.write(b"\0" * max(0, free - (1 << 20)))
    try:
        st, t = s.seal(layer_of(r))
        k = s.settled(r, 30)
        info("d.4 1 MB left: seal HTTP %s %s, card=%s error=%s left=%s" % (st, json.dumps(t, ensure_ascii=False)[:250], k.get("state"), k.get("error"), s.left()))
        check(k.get("state") != "ready", "d.4 full disk: no result is claimed", k.get("state"))
        check(no_paths(k.get("error") or "", s), "d.4 no server path in the message")
    finally:
        os.remove(fill)
    check(s.heals(r) is not None, "d.4 made up for by itself with room again")
    if k.get("state") == "not_compared":
        s.compare(r)
        rep = s.report(r)
        info("d.4 compared after that: %s added=%d legacy=%s" % (rep.get("summary_text"), len(rep.get("added") or []), rep.get("sql_partial")))
    st, h = s.raw("GET", "/api/health")
    check(st == 200, "d.4 the service goes on")
    s.stop()
    subprocess.run([os.path.join(BIN, "new.exe"), "diff-fsck", "-config", s.cfg])


def several():
    """Two people at once; pushing without a comparison; a queue of comparisons."""
    s = Srv("many", 18301).start()
    s.rule()
    rels = []
    for i in range(6):
        r = rel("P27%02d" % (i + 1), "SP%d" % (40 + i))
        rels.append(r)
        s.put(r, {"demo-m%d" % m: module("demo-m%d" % m, str(i), {"BOOT-INF/classes/demo/C%04d.class" % n: b"%d-%d" % (i if n % 2 else 0, n) * 30 for n in range(3000)}) for m in range(3)}, "SP%d" % (40 + i))
        s.seal(layer_of(r))
    for r in rels:
        s.settled(r)
    ids = s.snaps()
    t = time.time()
    st, j = s.api("/api/diff/compare", {"items": [{"new_id": ids[r]["id"], "pick": "suggested"} for r in rels]})
    again = s.api("/api/diff/compare", {"items": [{"new_id": ids[rels[0]]["id"], "pick": "suggested"}, {"new_id": ids[rels[5]]["id"], "pick": "suggested"}]})
    lat = []
    while any(c.get("job") == "running" for c in (s.card(r) for r in rels)):
        t1 = time.time()
        s.raw("GET", "/browse/")
        lat.append(time.time() - t1)
    info("m.1 six comparisons in %.1f s, second person got HTTP %d %s; pages meanwhile at most %.2f s" % (time.time() - t, again[0], json.dumps(again[1], ensure_ascii=False)[:200], max(lat or [0])))
    check(all(s.card(r)["state"] == "ready" for r in rels), "m.1 all six have a result")
    r = rel("P2801", "SP60")
    s.put(r, {"demo-m0": module("demo-m0", "n")}, "SP60")
    s.seal(layer_of(r))
    st, j = s.api("/api/publish/start", {"path": layer_of(r), "layer": layer_of(r), "folders": [r.split("/")[-1]]})
    info("m.2 publish without a comparison: HTTP %d %s" % (st, json.dumps(j, ensure_ascii=False)[:300]))
    t = time.time()
    p = {}
    while time.time() - t < 60:
        p = s.api("/api/publish/status", {"path": layer_of(r), "layer": layer_of(r)})[1]
        if "publishing" not in json.dumps(p):
            break
        time.sleep(0.3)
    check('"published"' in json.dumps(p), "m.2 a version nobody compared can be pushed", json.dumps(p, ensure_ascii=False)[:300])
    s.stop()


def browser():
    """quality/compare.mjs in a real browser: items 1, 4, 8 and 9."""
    s = Srv("browser", 18311)
    here = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    subprocess.run([sys.executable, os.path.join(here, "quality", "compare-seed.py"), s.root], check=True)
    s.start()
    o = subprocess.run(["node", os.path.join(here, "quality", "compare.mjs")], capture_output=True, text=True, encoding="utf-8", errors="replace",
                       env=dict(os.environ, BASE_URL=s.base, SMOKE_USER=USER, SMOKE_PASS=s.pw, SMOKE_OUT=os.path.join(WORK, "shots")))
    print(o.stdout + o.stderr[-1500:])
    check(o.returncode == 0, "1/4/8/9 in the browser")
    s.stop()


try:
    os.makedirs(WORK, exist_ok=True)
    {"browser": browser, "permissions": permissions, "upgrade": upgrade, "big": big, "listing": listing, "reseal": reseal, "occupied": occupied, "killed": killed, "shapes": shapes, "disks": disks, "holds": holds, "several": several}[SCEN]()
except Exception:
    traceback.print_exc()
    fails.append("the script stopped")
for f in fails:
    print("FAILED " + f)
print("%s: %d failed" % (SCEN, len(fails)))
sys.exit(1 if fails else 0)
