// 0.9.4 选版本比对 in a real browser, on packages shaped like real ones
// (seed: quality/compare-seed.py; fresh server, nothing sealed yet).
// Seals three batches, checks that nothing is compared by itself, picks the
// versions on /diff, reads the result, changes the 比对名单 and looks at the
// home page. Usage: BASE_URL=... SMOKE_USER=... SMOKE_PASS=... node quality/compare.mjs
import { mkdirSync } from "node:fs";
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const out = process.env.SMOKE_OUT || "compare-artifacts";
const scale = Number(process.env.SHOT_SCALE || 1);
mkdirSync(out, { recursive: true });
const ok = [], fails = [];
const check = (cond, label) => { (cond ? ok : fails).push(label); console.log((cond ? "PASS " : "FAIL ") + label); };
const browser = await chromium.launch();
const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: scale });
const page = await ctx.newPage();
page.on("pageerror", e => fails.push("pageerror: " + e.message));
page.on("console", m => { if (m.type() === "error") fails.push("console error: " + m.text()); });
const shot = async name => {
  for (const scheme of ["light", "dark"]) {
    await page.emulateMedia({ colorScheme: scheme });
    await page.waitForTimeout(150);
    await page.screenshot({ path: `${out}/${name}-${scheme}.png`, fullPage: true });
  }
  await page.emulateMedia({ colorScheme: "light" });
};

await page.goto(base + "/login", { waitUntil: "domcontentloaded" });
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([page.waitForURL(u => !u.pathname.startsWith("/login")), page.click('button[type="submit"]')]);

const enc = p => p.split("/").map(encodeURIComponent).join("/");
const layerOf = batch => `DEMO-PROJ/${batch}/正式版本`;
const ver = (x, build) => `DEMO-G-APP_V01.1${x}_${build}`;
await page.goto(base + "/browse/" + enc(layerOf("P2701")) + "/", { waitUntil: "domcontentloaded" });
const csrf = await page.evaluate(() => window.__VR__.csrf);
const post = (path, body) => page.evaluate(async ({ path, body, tok }) => {
  const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": tok }, body: JSON.stringify(body) });
  return { ok: r.ok, status: r.status };
}, { path, body, tok: csrf });

// SP and PTF are read by a rule of the site's own.
const rule = await post("/api/admin/diff/config/set", {
  version_pattern: "^(?P<region>DEMO)-(?P<app>.+)_V(?P<ver>[\\d.]+)(?P<sub>[A-Z])_(?:B|SP|PTF)(?P<build>\\d+(?:\\.\\d+)?)$",
});
check(rule.ok, "naming rule for SP and PTF saved (" + rule.status + ")");

const cardsOf = batch => page.request.get(base + "/api/diff/cards?layer=" + encodeURIComponent(layerOf(batch))).then(r => r.json()).then(r => r.cards || {});
for (const [batch, n] of [["P2612", 3], ["20261228", 1], ["P2701", 3]]) {
  const r = await post("/api/seal", { path: layerOf(batch) });
  let cards = {};
  for (let i = 0; i < 60; i++) {
    cards = await cardsOf(batch);
    if (Object.keys(cards).length === n && Object.values(cards).every(c => c.state !== "pending")) break;
    await page.waitForTimeout(250);
  }
  const states = Object.values(cards).map(c => c.state);
  check(r.ok && states.length === n && states.every(s => s === "not_compared"), `${batch}: sealed, nothing compared by itself (${states})`);
  await page.waitForTimeout(1100); // the next one is sealed in a later second
}

await page.goto(base + "/browse/" + enc(layerOf("P2701")) + "/", { waitUntil: "networkidle" });
const card = page.locator(`.vf-card[data-folder="${ver("Y", "SP33")}"]`);
check((await card.innerText()).includes("未比对"), "version card says 未比对");
await shot("1-cards-before");

// 选版本比对: the suggestion, module by module.
await page.goto(base + "/diff?target=" + encodeURIComponent(layerOf("P2701") + "/" + ver("Y", "SP33")), { waitUntil: "networkidle" });
const plan = page.locator(".df-plan").first();
await plan.waitFor();
const row = name => plan.locator(".df-plan-table tbody tr").filter({ has: page.locator("td:first-child", { hasText: new RegExp("^" + name + "$") }) });
const shown = async name => (await row(name).evaluate(tr => {
  const s = tr.children[1].querySelector("select");
  return (s ? s.selectedOptions[0].textContent : tr.children[1].textContent) + " | " + tr.children[2].textContent;
}));
check((await shown("demo-order")).startsWith(ver("Y", "SP32") + " |"), "demo-order: last shipped in SP32: " + await shown("demo-order"));
check((await shown("demo-pay")).startsWith(ver("Y", "PTF30") + " |"), "demo-pay: last shipped in PTF30: " + await shown("demo-pay"));
check((await shown("demo-notice")).includes("首次出现"), "demo-notice: never shipped before: " + await shown("demo-notice"));
check((await plan.innerText()).includes("本次没有出的模块 2 个"), "modules this release does not ship are listed");
await shot("2-plan");

// Whole baseline: an older one, and one that lacks modules.
const all = plan.locator('select[data-pick="all"]');
await all.selectOption(await all.locator("option", { hasText: ver("Y", "PTF30") }).getAttribute("value"));
check((await shown("demo-order")).includes("所选版本没出这个模块"), "PTF30 for all: demo-order is not in it");
await all.selectOption(await all.locator("option", { hasText: ver("Y", "SP32") }).getAttribute("value"));
check((await shown("demo-pay")).includes("中间还出过 " + ver("Y", "PTF30")), "SP32 for all: the fix in between is pointed out");
await shot("3-plan-older");
await all.selectOption("suggested");

// Three sub-versions in one go.
for (const c of await page.locator(".df-also input").all()) await c.check({ force: true });
await page.locator(".df-plan").nth(2).waitFor();
await page.locator("#btn-run-compare:not([disabled])").waitFor();
await page.click("#btn-run-compare");
await page.locator("#diff-job-results li").nth(2).waitFor({ timeout: 60000 });
const results = await page.locator("#diff-job-results").innerText();
check((results.match(/已比完/g) || []).length === 3, "three sub-versions compared: " + results.replace(/\s+/g, " "));
await shot("4-results");

await page.goto(base + "/browse/" + enc(layerOf("P2701")) + "/", { waitUntil: "networkidle" });
const cardText = (await card.innerText()).replace(/\s+/g, " ");
check(!cardText.includes("未比对") && cardText.includes("（" + process.env.SMOKE_USER + "，"), "card shows the result and who compared: " + cardText.slice(0, 300));
await shot("5-cards-after");

// The report.
await card.locator('a[href^="/diff/"]').first().click();
await page.waitForURL(u => u.pathname.startsWith("/diff/"));
await page.locator("#diff-overview-body").waitFor();
const over = await page.locator("#diff-overview-body").innerText();
check((await page.locator("#df-reverted").innerText()).includes("pay.properties"), "the lost fix is on top");
check(over.includes("demo-report") && over.includes("demo-user"), "modules not shipped are listed");
check((await page.locator("#df-scripts").innerText()).includes("以前出过，内容相同"), "a repeated database script is marked");
check((await page.locator("#df-configs").innerText()).includes("修改 1"), "config file compared");
await shot("6-report-overview");
await page.getByRole("tab", { name: /文件差异/ }).click();
const files = await page.locator("#diff-files-body").innerText();
check(files.includes("order-new.properties") && !files.includes("application.yml"), "only what changed is listed");
await shot("7-report-files");
await page.getByRole("tab", { name: /第三方 JAR/ }).click();
check((await page.locator("#diff-jars-body").innerText()).includes("thirdparty-xml"), "a new third-party jar is marked");
await shot("8-report-jars");
await page.getByRole("tab", { name: /SQL/ }).click();
check((await page.locator("#diff-sql-body").innerText()).includes("findOrder"), "SQL change listed");

// 比对名单
await page.goto(base + "/diff", { waitUntil: "networkidle" });
await page.locator("#diff-own-box > summary").click();
await page.locator("#diff-own-box textarea").waitFor();
await page.waitForTimeout(500);
await shot("9-own-jars");
await page.locator("#diff-own-box textarea").fill("demo-core\ndemo-typo");
check((await page.locator("#diff-own-box").innerText()).includes("demo-typo"), "a name no package has is pointed out");
await page.locator("#diff-own-box textarea").fill("demo-core");
await page.locator('#diff-own-box button[type="submit"]').click();
await page.waitForFunction(() => document.querySelector("#diff-own-box").innerText.includes("名单已保存"));
let core = "";
for (let i = 0; i < 40 && !core; i++) { // captured again in the background
  await page.waitForTimeout(250);
  const c = (await cardsOf("P2701"))[ver("Y", "SP33")];
  if (c && c.rules_changed) core = "changed";
}
check(core === "changed", "the old result is marked: the list was changed");

// Home: SP33, PTF30 and SP32, with their letters.
await page.goto(base + "/browse/", { waitUntil: "networkidle" });
const home = (await page.locator("main").innerText()).replace(/\s+/g, " ");
check(/SP\s?33/.test(home) && /PTF\s?30/.test(home) && /SP\s?32/.test(home), "home lists the last three releases");
await shot("10-home");

// A visitor sees the result, not who compared, and cannot start one.
const anon = await (await browser.newContext({ viewport: { width: 1440, height: 900 } })).newPage();
await anon.goto(base + "/browse/" + enc(layerOf("P2701")) + "/", { waitUntil: "networkidle" });
check(!(await anon.locator("#anon-cards").innerText()).includes(process.env.SMOKE_USER), "visitor does not see who compared");
await anon.screenshot({ path: `${out}/11-visitor.png`, fullPage: true });

await browser.close();

for (const l of fails) console.log("FAIL " + l);
console.log(ok.length + " passed, " + fails.length + " failed");
process.exit(fails.length ? 1 : 0);
