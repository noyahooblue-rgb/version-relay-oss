// rc5 batch 3a (design-rc5-field-fixes §3.3): real-browser checks of
// the version-comparison dropdowns after a layer is sealed again.
// Run after quality/browser-smoke.mjs on the same server (it seals
// DEMO-BATCH1 and DEMO-BATCH2 once). This script unseals and reseals
// DEMO-BATCH2 twice without changes, then checks:
//   - no version is captured again (one snapshot per version, API);
//   - each dropdown lists every version name once, grouped by
//     batch / type / sub-version (<optgroup>);
//   - "与…比对" (?target=) picks the target and suggests the release that
//     shipped its module last (0.9.4).
// Usage: BASE_URL=... SMOKE_USER=... SMOKE_PASS=... node quality/rc5-batch3.mjs
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const fails = [];
const ok = [];
const check = (cond, label) => (cond ? ok : fails).push(label);
const browser = await chromium.launch();
const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
const page = await ctx.newPage();
page.on("pageerror", e => fails.push("pageerror: " + e.message));
page.on("console", m => { if (m.type() === "error" && !/^Failed to load resource/.test(m.text())) fails.push("console error: " + m.text()); });

await page.goto(base + "/login", { waitUntil: "domcontentloaded" });
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([
  page.waitForURL(u => !u.pathname.startsWith("/login"), { timeout: 5000 }).catch(() => {}),
  page.click('button[type="submit"]'),
]);

const layer = "DEMO-PROJ/DEMO-BATCH2/正式版本";
const enc = p => p.split("/").map(encodeURIComponent).join("/");
await page.goto(base + "/browse/" + enc(layer) + "/", { waitUntil: "domcontentloaded" });
const csrf = await page.evaluate(() => (window.__VR__ && window.__VR__.csrf) || "");
check(!!csrf, "csrf token on the layer page");

async function post(path, body) {
  return page.evaluate(async ({ path, body, tok }) => {
    const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": tok }, body: JSON.stringify(body) });
    return r.status;
  }, { path, body, tok: csrf });
}
async function settle() {
  for (let i = 0; i < 30; i++) {
    await page.waitForTimeout(400);
    const st = await page.request.get(base + "/api/diff/cards?layer=" + encodeURIComponent(layer)).then(x => x.json()).catch(() => null);
    const cards = st && st.cards ? Object.values(st.cards) : [];
    if (cards.length > 0 && cards.every(c => c.state !== "pending")) return;
  }
}

for (let round = 1; round <= 2; round++) {
  const u = await post("/api/unseal", { path: layer, confirm_name: layer.split("/").pop() });
  const s = await post("/api/seal", { path: layer });
  check(u < 400 && s < 400, `round ${round}: unseal ${u} / seal ${s}`);
  await settle();
}

const all = await page.request.get(base + "/api/diff/snapshots?include_superseded=1").then(r => r.json());
const perVersion = {};
for (const s of all.snapshots || []) {
  if (s.version_rel.startsWith(layer + "/")) perVersion[s.version_rel] = (perVersion[s.version_rel] || 0) + 1;
}
check(Object.keys(perVersion).length === 3, "three versions in DEMO-BATCH2 have snapshots (" + Object.keys(perVersion).length + ")");
for (const [rel, n] of Object.entries(perVersion)) check(n === 1, `${rel.split("/").pop()}: ${n} snapshot(s) after two unchanged reseals, want 1`);

// "与…比对" picks the target. Dropdowns: unique option text, grouped.
const target = layer + "/DEMO-G-APP_V01.1Y_B44";
await page.goto(base + "/diff?target=" + encodeURIComponent(target), { waitUntil: "networkidle" });
await page.locator(".df-plan").first().waitFor({ timeout: 10000 }).catch(() => {});
for (const [sel, least, groups] of [["#sel-new-snap", 4, 2], ['[data-pick="all"]', 2, 1]]) {
  const r = await page.evaluate(id => {
    const el = document.querySelector(id);
    const texts = Array.from(el.querySelectorAll("option")).map(o => o.textContent);
    return { texts, groups: el.querySelectorAll("optgroup").length };
  }, sel);
  const dup = r.texts.filter((t, i) => r.texts.indexOf(t) !== i);
  check(r.texts.length >= least && dup.length === 0, `${sel}: ${r.texts.length} options, duplicates: ${JSON.stringify(dup)}`);
  check(r.groups >= groups, `${sel}: grouped into ${r.groups} optgroup(s)`);
}
const picked = await page.evaluate(() => ({
  version: document.querySelector("#sel-new-snap").selectedOptions[0].textContent,
  modules: Array.from(document.querySelectorAll(".df-plan-table select")).map(s => s.selectedOptions[0].textContent),
}));
check(picked.version.startsWith("DEMO-G-APP_V01.1Y_B44"), "the target is picked: " + picked.version);
check(picked.modules.length === 1 && picked.modules[0] === "DEMO-G-APP_V01.1Y_B43", "its module is compared with B43 (previous batch): " + picked.modules);

await browser.close();
for (const l of ok) console.log("PASS " + l);
for (const l of fails) console.log("FAIL " + l);
console.log(ok.length + " passed, " + fails.length + " failed");
process.exit(fails.length ? 1 : 0);
