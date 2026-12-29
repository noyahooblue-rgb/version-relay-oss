// rc5 batch 6 (design-rc5-field-fixes §6.2) in a real browser: a
// 5000-line file changed at line 4000 shows that hunk with its line
// numbers, nothing truncated. Seed with quality/rc5-batch6-seed.py.
// Usage: BASE_URL=... SMOKE_USER=... SMOKE_PASS=... node quality/rc5-batch6.mjs
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const fails = [];
const ok = [];
const check = (cond, label) => (cond ? ok : fails).push(label);
const browser = await chromium.launch();
const page = await (await browser.newContext({ viewport: { width: 1440, height: 900 } })).newPage();
page.on("pageerror", e => fails.push("pageerror: " + e.message));
page.on("console", m => { if (m.type() === "error" && !/^Failed to load resource/.test(m.text())) fails.push("console error: " + m.text()); });

await page.goto(base + "/login", { waitUntil: "domcontentloaded" });
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([
  page.waitForURL(u => !u.pathname.startsWith("/login"), { timeout: 5000 }).catch(() => {}),
  page.click('button[type="submit"]'),
]);

const layer = "DEMO-PROJ/DEMO-BATCH6/正式版本";
const enc = p => p.split("/").map(encodeURIComponent).join("/");
await page.goto(base + "/browse/" + enc(layer) + "/", { waitUntil: "domcontentloaded" });
const csrf = await page.evaluate(() => (window.__VR__ && window.__VR__.csrf) || "");
const st = await page.evaluate(async ({ tok, path }) => (await fetch("/api/seal", { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": tok }, body: JSON.stringify({ path }) })).status, { tok: csrf, path: layer });
check(st < 400, "seal DEMO-BATCH6 (" + st + ")");

// 0.9.4: sealing only stores what is needed; a person starts the comparison.
async function compareSuggested(rel) {
  let snap = null;
  for (let i = 0; i < 40 && !snap; i++) {
    await page.waitForTimeout(400);
    const all = await page.request.get(base + "/api/diff/snapshots").then(x => x.json()).catch(() => ({}));
    snap = (all.snapshots || []).find(s => s.version_rel === rel);
  }
  if (!snap) return null;
  await page.evaluate(({ tok, id }) => fetch("/api/diff/compare", { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": tok }, body: JSON.stringify({ items: [{ new_id: id, pick: "suggested" }] }) }), { tok: csrf, id: snap.id });
  for (let i = 0; i < 40; i++) {
    await page.waitForTimeout(400);
    const r = await page.request.get(base + "/api/diff/cards?layer=" + encodeURIComponent(layer)).then(x => x.json()).catch(() => null);
    const c = r && r.cards && r.cards[rel.split("/").pop()];
    if (c && c.state === "ready" && c.report_id) return c;
  }
  return null;
}
const card = await compareSuggested(layer + "/DEMO-G-APP_V01.1Y_B46.02");
check(!!card && card.modified_count === 1, "B46.02 card: 1 modified file, got " + (card && card.modified_count));

if (card) {
  await page.goto(base + "/diff/" + card.report_id, { waitUntil: "networkidle" });
  await page.getByRole("tab", { name: /文件差异/ }).click();
  const txt = await page.textContent("#diff-files-body");
  check(/@@ -3997,7 \+3997,7 @@/.test(txt), "hunk header around line 4000");
  check(txt.includes('value="changed"') && txt.includes('value="v4000"'), "both sides of line 4000 shown");
  const n = await page.$$eval("#diff-files-body .diff-line", els => els.length);
  check(n === 9, "only the hunk is shown (header + 3 + 2 + 3 = 9 rows), got " + n);
  check(!txt.includes("省略"), "nothing truncated");
  await page.screenshot({ path: (process.env.SMOKE_OUT || ".") + "/rc5-b6-line-diff.png", fullPage: true }).catch(() => {});
}

for (const l of ok) console.log("PASS " + l);
for (const l of fails) console.log("FAIL " + l);
console.log(`${ok.length} passed, ${fails.length} failed`);
await browser.close();
process.exit(fails.length ? 1 : 0);
