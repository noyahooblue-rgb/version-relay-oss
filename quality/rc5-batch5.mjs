// rc5 batch 5 in a real browser: the global search on a narrow screen
// (antigravity P2-3, P2-4 on PR #4) and the search index answering a
// just-made folder through the write event (§6.1).
// Usage: BASE_URL=... SMOKE_USER=... SMOKE_PASS=... node quality/rc5-batch5.mjs
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const fails = [];
const ok = [];
const check = (cond, label) => (cond ? ok : fails).push(label);
const browser = await chromium.launch();
const page = await (await browser.newContext({ viewport: { width: 1000, height: 800 } })).newPage();
page.on("pageerror", e => fails.push("pageerror: " + e.message));
page.on("console", m => { if (m.type() === "error" && !/^Failed to load resource/.test(m.text())) fails.push("console error: " + m.text()); });

await page.goto(base + "/login", { waitUntil: "domcontentloaded" });
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([
  page.waitForURL(u => !u.pathname.startsWith("/login"), { timeout: 5000 }).catch(() => {}),
  page.click('button[type="submit"]'),
]);
await page.goto(base + "/browse/", { waitUntil: "networkidle" });

// P2-3: below 1280 px the box opens over the bar; a click elsewhere
// closes it even with text typed in.
await page.click("#vr-search-toggle");
await page.fill("#vr-global-search", "DEMO");
await page.waitForTimeout(500);
check(await page.$eval("#topbar-search", el => el.classList.contains("is-open")), "narrow: search opens over the bar");
await page.mouse.click(500, 600);
await page.waitForTimeout(200);
check(!(await page.$eval("#topbar-search", el => el.classList.contains("is-open"))), "narrow: click outside closes it with text typed");

// P2-4: Escape in the search box closes the search only; it does not
// reach page-level handlers (drawers close on Escape).
await page.evaluate(() => { window.__escSeen = 0; document.addEventListener("keydown", e => { if (e.key === "Escape") window.__escSeen++; }); });
await page.evaluate(() => window.VRC.openGlobalSearch());
await page.fill("#vr-global-search", "DEMO");
await page.press("#vr-global-search", "Escape");
await page.waitForTimeout(100);
check(!(await page.$eval("#topbar-search", el => el.classList.contains("is-open"))), "Escape closes the search");
check((await page.evaluate(() => window.__escSeen)) === 0, "Escape in the search does not reach the page");

// §6.1: a folder made through the page is searchable within 2 s.
const csrf = await page.evaluate(() => (window.__VR__ && window.__VR__.csrf) || "");
const name = "DEMO-G-APP_V01.1Y_B55.01";
const mk = await page.evaluate(async ([csrf, paths]) => {
  let last = 0;
  for (const path of paths) {
    const r = await fetch("/api/mkdir", { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf }, body: JSON.stringify({ path }) });
    last = r.status;
    if (last >= 400) break;
  }
  return last;
}, [csrf, ["DEMO-PROJ/DEMO-BATCH5", "DEMO-PROJ/DEMO-BATCH5/功能版本", "DEMO-PROJ/DEMO-BATCH5/功能版本/" + name]]);
check(mk < 400, "mkdir batch, layer and version folder (" + mk + ")");
let found = false;
for (let i = 0; i < 20 && !found; i++) {
  const d = await page.evaluate(async q => (await fetch("/api/search?q=" + encodeURIComponent(q))).json(), "B55.01");
  found = (d.results || []).some(h => h.version_name === name);
  if (!found) await page.waitForTimeout(100);
}
check(found, "new folder searchable within 2 s");

for (const l of ok) console.log("PASS " + l);
for (const l of fails) console.log("FAIL " + l);
console.log(`${ok.length} passed, ${fails.length} failed`);
await browser.close();
process.exit(fails.length ? 1 : 0);
