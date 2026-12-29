// The page groups version cards with the same naming rule as the server.
// VR.verParts / VR.verGroups live in web/static/app.js (a plain script),
// so the section is cut out and run with a stand-in page.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

type Parts = { key: string; sub: string; build: string; num: string; ver: string; app: string };
type Group = { sub: string; label: string; latest: { name: string }; older: { name: string }[] };
type VR = { verParts(n: string): Parts; verGroups(n: string[], rank?: string[]): Group[]; bigBuild(p: Parts): string; esc(s: string): string };

const root = new URL("../../../", import.meta.url);
const app = readFileSync(new URL("web/static/app.js", root), "utf8");
const section = app.slice(app.indexOf("// ---------- 版本分组"), app.indexOf("VR.groupAnonCards = "));
const chain = readFileSync(new URL("internal/diffstore/chain.go", root), "utf8");
const rules = readFileSync(new URL("internal/diffstore/versionrule.go", root), "utf8");
const standard = /DefaultVersionPattern = `([^`]+)`/.exec(chain)![1]!;

function presetPattern(id: string): string {
  if (id === "standard") return standard;
  return new RegExp('\\{"' + id + '",[^`]*`([^`]+)`').exec(rules)![1]!;
}

function load(pattern: string | null): VR {
  const VR = { esc: (s: string) => s } as VR;
  const meta = pattern === null ? null : {
    getAttribute: (n: string) => (n === "content" ? pattern : pattern === standard ? "1" : "0"),
  };
  new Function("VR", "document", section)(VR, { querySelector: () => meta });
  return VR;
}

type Case = { preset?: string; pattern?: string; name: string; product?: string; ver?: string; sub?: string; build?: string; unrecognized?: boolean };
const fixture = JSON.parse(readFileSync(new URL("internal/diffstore/testdata/version-names.json", root), "utf8")) as {
  cases: Case[]; orders: { preset: string; names: string[] }[];
};

test("names read the same as on the server", () => {
  assert.ok(fixture.cases.length > 5);
  for (const c of fixture.cases) {
    const p = load(c.preset ? presetPattern(c.preset) : c.pattern!).verParts(c.name);
    if (c.unrecognized) {
      assert.equal(p.key, c.name, c.name);
      continue;
    }
    if (c.preset === "standard" && c.sub) continue; // the letter form keeps its own keys, tested below
    assert.equal(p.key, c.product + "|" + c.sub, c.name);
    assert.equal(p.ver, c.ver, c.name);
    assert.equal(p.build.replace(/^[A-Za-z]/, ""), c.build, c.name);
  }
});

test("names with a sub-version letter group exactly as before 0.9.0", () => {
  for (const vr of [load(standard), load(null)]) {
    const g = vr.verGroups(["DEMO-G-APP_V01.1Y_B53.02", "DEMO-G-APP_V01.1Y_B53.10", "DEMO-G-APP_V01.1Y_B53", "DEMO-G-APP_V01.1M_B9"]);
    assert.deepEqual(g.map((x) => [x.label, x.latest.name, x.older.map((o) => o.name)]), [
      ["子版本 1Y", "DEMO-G-APP_V01.1Y_B53.10", ["DEMO-G-APP_V01.1Y_B53.02", "DEMO-G-APP_V01.1Y_B53"]],
      ["子版本 1M", "DEMO-G-APP_V01.1M_B9", []],
    ]);
    assert.equal(vr.bigBuild(vr.verParts("DEMO-G-APP_V01.1Y_B53.10")), "<small>B53.</small>10");
  }
});

test("a product without sub-versions is one group, newest version first", () => {
  const vr = load(standard);
  const [g, ...rest] = vr.verGroups(["DEMO-O-DEMO_V2.3.9_B99", "DEMO-O-DEMO_V2.3.18_B7.1", "DEMO-O-DEMO_V2.3.18_B7.10"]);
  assert.equal(rest.length, 0);
  assert.equal(g!.latest.name, "DEMO-O-DEMO_V2.3.18_B7.10");
  assert.equal(g!.label, "DEMO-O-DEMO");
  assert.deepEqual(g!.older.map((o) => o.name), ["DEMO-O-DEMO_V2.3.18_B7.1", "DEMO-O-DEMO_V2.3.9_B99"]);
  assert.equal(vr.verParts("DEMO-O-DEMO_V2.3.18_B7.1").build, "B7.1");
  assert.equal(vr.bigBuild(vr.verParts("DEMO-O-DEMO_V2.3.18_B7.10")), "<small>2.3.18 B7.</small>10");
  const semver = load(presetPattern("semver"));
  assert.equal(semver.bigBuild(semver.verParts("demo2-2.3.18")), "<small>2.3.</small>18");
});

test("versions of different length sort the same as on the server", () => {
  assert.ok(fixture.orders.length > 3);
  for (const o of fixture.orders) {
    const [g, ...rest] = load(presetPattern(o.preset)).verGroups(o.names);
    assert.equal(rest.length, 0, o.preset);
    assert.deepEqual([g!.latest.name, ...g!.older.map((x) => x.name)], [...o.names].reverse());
  }
});

test("a suffix that repeats the build number does not move the build", () => {
  const vr = load("^(?P<app>[A-Z-]+)_V(?P<ver>[\\d.]+)_B(?P<build>\\d+)(?:_R\\d+)?$");
  const p = vr.verParts("DEMO-APP_V2.3_B7_R7") as Parts & { full: string; nums: number[][] };
  assert.equal(p.build, "B7");
  assert.equal(p.full, "2.3 B7");
  // 2.3.7 where the build follows the version directly, with the same number in the suffix
  const q = load("^(?P<app>[A-Z-]+)_V(?P<ver>\\d+\\.\\d+)\\.(?P<build>\\d+)(?:-r\\d+)?$");
  assert.deepEqual(q.verGroups(["DEMO_V2.3.7-r7", "DEMO_V2.4.1", "DEMO_V2.3.9-r9"]).map((g) => [g.latest.name, ...g.older.map((o) => o.name)]),
    [["DEMO_V2.4.1", "DEMO_V2.3.9-r9", "DEMO_V2.3.7-r7"]]);
});

test("formal releases show the letters before the number", () => {
  const vr = load("^(?P<app>.+)_V(?P<ver>[\\d.]+)(?P<sub>[A-Z])_(?:B|SP|PTF)(?P<build>\\d+(?:\\.\\d+)?)$");
  assert.deepEqual(["SP33", "PTF30", "B53.12"].map((b) => vr.verParts("DEMO-G-APP_V01.1Y_" + b).build), ["SP33", "PTF30", "B53.12"]);
});

test("the server's order wins over the numbers in the names", () => {
  const vr = load("^(?P<app>.+)_V(?P<ver>[\\d.]+)(?P<sub>[A-Z])_(?:B|SP|PTF)(?P<build>\\d+)$");
  const n = (b: string) => "DEMO-G-APP_V01.1Y_" + b;
  const builds = (rank?: string[]) => {
    const [g] = vr.verGroups([n("SP33"), n("PTF34"), n("SP32")], rank);
    return [g!.latest, ...g!.older].map((p) => vr.verParts(p.name).build);
  };
  assert.deepEqual(builds(), ["PTF34", "SP33", "SP32"]);
  assert.deepEqual(builds([n("SP33"), n("PTF34"), n("SP32")]), ["SP33", "PTF34", "SP32"]);
  // just uploaded, not in the order yet: on top
  assert.deepEqual(builds([n("SP33"), n("SP32")]), ["PTF34", "SP33", "SP32"]);
});
