// rc5 batch 4 (design-rc5-field-fixes §4.3(6)(7), §4.4): the report's
// SQL tab in a real browser. quality/rc5-batch4-seed.py seeds two
// formal versions (rc6: same-batch line) of DEMO-BATCH4 whose mapper changes a shared
// fragment, an <if test> and a DDL statement. This script seals the
// layer and checks the SQL tab: statement identity, type, module, DDL
// folded apart, the modules list and the scope note.
// Usage: BASE_URL=... SMOKE_USER=... SMOKE_PASS=... node quality/rc5-batch4.mjs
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

const layer = "DEMO-PROJ/DEMO-BATCH4/正式版本";
const enc = p => p.split("/").map(encodeURIComponent).join("/");
await page.goto(base + "/browse/" + enc(layer) + "/", { waitUntil: "domcontentloaded" });
const csrf = await page.evaluate(() => (window.__VR__ && window.__VR__.csrf) || "");
const st = await page.evaluate(async ({ tok, path }) => (await fetch("/api/seal", { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": tok }, body: JSON.stringify({ path }) })).status, { tok: csrf, path: layer });
check(st < 400, "seal DEMO-BATCH4 (" + st + ")");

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
const card = await compareSuggested(layer + "/DEMO-G-APP_V01.1Y_B44.02");
check(!!card && card.sql_change_count === 2, "B44.02 card: 2 SQL changes (q1 via the fragment, q2 via <if test>), got " + (card && card.sql_change_count));

if (card) {
  await page.goto(base + "/diff/" + card.report_id, { waitUntil: "networkidle" });
  await page.click("#tab-btn-sql");
  await page.waitForTimeout(300);
  const txt = await page.textContent("#diff-sql-body");
  check(txt.includes("com.demo.sql.OrderMapper.q1") && txt.includes("com.demo.sql.OrderMapper.q2"), "SQL tab lists q1 and q2 by statement identity");
  check(txt.includes("查询"), "statement type shown");
  check(txt.includes("demo-sql"), "module shown");
  check(/其他：DDL 1 条/.test(txt), "DDL change folded apart (其他：DDL 1 条)");
  check(txt.includes("涉及 SQL 的模块"), "modules list shown");
  check(txt.includes("清单只含 mapper/sqlMap XML 中的语句"), "scope note at the bottom");
  check(txt.includes("[IF"), "dynamic structure kept in the statement text");
  await page.screenshot({ path: (process.env.SMOKE_OUT || ".") + "/rc5-b4-sql-tab.png", fullPage: true }).catch(() => {});
}

// §4.3(1): the excluded-packages rule is a setting on the page.
await page.goto(base + "/diff", { waitUntil: "networkidle" });
const exclSel = "#inp-cfg-sqlexcl";
// 管理区默认折叠（details），每次交互前展开并等元素可见；reload 后会重新折叠。
const openAdminBox = async () => {
  await page.waitForSelector("#diff-admin-box", { state: "attached" });
  await page.evaluate(() => { const d = document.querySelector("#diff-admin-box"); if (d) d.open = true; });
  await page.waitForSelector(exclSel, { state: "visible" });
};
await openAdminBox();
const hasExcl = (await page.$(exclSel)) !== null;
check(hasExcl, "SQL 清单排除包 setting on the page");
if (hasExcl) {
  check((await page.inputValue(exclSel)).includes("database-*.zip"), "default exclude rule database-*.zip shown");
  await page.fill(exclSel, "database-*.zip, demo-ddl-*.jar");
  await page.click("#btn-save-diff-cfg");
  await page.waitForTimeout(400);
  await page.reload({ waitUntil: "networkidle" });
  await openAdminBox();
  check((await page.inputValue(exclSel)).includes("demo-ddl-*.jar"), "exclude rule saved and shown after reload");
  await page.fill(exclSel, "database-*.zip");
  await page.click("#btn-save-diff-cfg");
  await page.waitForTimeout(400);
}

for (const l of ok) console.log("PASS " + l);
for (const l of fails) console.log("FAIL " + l);
console.log(`${ok.length} passed, ${fails.length} failed`);
await browser.close();
process.exit(fails.length ? 1 : 0);
