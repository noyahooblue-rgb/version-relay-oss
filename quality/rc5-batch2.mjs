// rc5 batch 2 (design-rc5-field-fixes §12.3): the "重试迁移" button on a
// degraded server. Point BASE_URL at a server whose diff migration failed
// (corrupt diff/state.json before first start), logged in as an admin.
// Usage: BASE_URL=... SMOKE_USER=... SMOKE_PASS=... node quality/rc5-batch2.mjs
// The retry endpoint is stubbed in the browser (HTTP 500), so the server
// stays degraded and the check can be re-run; nothing is retried for real.
// Exit 1 on any failed check or any console error / page error.
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18100";
const fails = [];
const ok = [];
const check = (cond, label) => (cond ? ok : fails).push(label);
const browser = await chromium.launch();

async function newPage() {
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
  if (new URL(page.url()).pathname.startsWith("/login")) fails.push("login failed");
  return { ctx, page };
}

// Stub the retry endpoint and count how many requests one click sends.
async function countRetryPosts(page) {
  let n = 0;
  await page.route("**/api/diff/migrate-retry", route => {
    n++;
    route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "stub: still broken" }) });
  });
  return () => n;
}

async function clickOnce(page, label) {
  const btn = page.locator("#diff-migrate-retry");
  check(await btn.count() === 1, label + ": retry button present");
  if (await btn.count() !== 1) return;
  await btn.click();
  // Give any duplicate listeners time to fire and the toast to show.
  await page.waitForTimeout(800);
  check(await btn.isEnabled(), label + ": button enabled again after a failed retry");
}

// 1. Normal page load: one click sends exactly one request.
{
  const { ctx, page } = await newPage();
  const count = await countRetryPosts(page);
  await page.goto(base + "/diff", { waitUntil: "networkidle" });
  check(await page.locator("#diff-paused").count() === 1, "normal load: paused banner shown");
  await clickOnce(page, "normal load");
  check(count() === 1, "normal load: one click sends one request (got " + count() + ")");
  // A second click after the failure also sends exactly one more.
  await page.locator("#diff-migrate-retry").click();
  await page.waitForTimeout(800);
  check(count() === 2, "normal load: second click sends one more request (got " + count() + ")");
  await ctx.close();
}

// 2. The space data endpoints fail: the button must still work.
{
  const { ctx, page } = await newPage();
  const count = await countRetryPosts(page);
  for (const p of ["**/api/diff/snapshots*", "**/api/admin/diff/config/get*"]) {
    await page.route(p, route => route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "stub" }) }));
  }
  await page.goto(base + "/diff", { waitUntil: "networkidle" });
  await clickOnce(page, "space API down");
  check(count() === 1, "space API down: one click sends one request (got " + count() + ")");
  await ctx.close();
}

await browser.close();
for (const l of ok) console.log("PASS " + l);
for (const l of fails) console.log("FAIL " + l);
console.log(ok.length + " passed, " + fails.length + " failed");
process.exit(fails.length ? 1 : 0);
