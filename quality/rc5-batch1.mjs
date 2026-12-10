// rc5 batch 1 (design-rc5-field-fixes §1.4 and §5.3): real-browser checks.
// Usage: BASE_URL=http://127.0.0.1:18099 SMOKE_USER=... SMOKE_PASS=... node quality/rc5-batch1.mjs
// Run it after quality/browser-smoke.mjs on the same server: the class-name search check needs
// the snapshot that the smoke's seal step produces (same seeded DEMO data as the CI job).
// Exit 1 on any failed check or any console error / page error.
import { chromium } from "playwright";
import fs from "node:fs";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const out = process.env.SMOKE_OUT || "rc5-b1-artifacts";
fs.mkdirSync(out, { recursive: true });
const fails = [];
const ok = [];
const check = (cond, label) => (cond ? ok : fails).push(label);

const browser = await chromium.launch();

async function newPage(opts = {}) {
  const ctx = await browser.newContext({ viewport: { width: opts.width || 1440, height: 900 } });
  const page = await ctx.newPage();
  page.on("pageerror", e => fails.push("pageerror: " + e.message));
  page.on("console", m => { if (m.type() === "error" && !/^Failed to load resource/.test(m.text())) fails.push("console error: " + m.text()); });
  if (opts.clockSkewMs !== undefined) await page.clock.install({ time: Date.now() + opts.clockSkewMs });
  if (opts.theme) await ctx.addInitScript(t => { try { localStorage.setItem("vr-theme", t); } catch (e) {} }, opts.theme);
  if (process.env.SMOKE_USER) {
    await page.goto(base + "/login", { waitUntil: "domcontentloaded" });
    await page.fill('input[name="username"]', process.env.SMOKE_USER);
    await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
    await Promise.all([
      page.waitForURL(u => !u.pathname.startsWith("/login"), { timeout: 5000 }).catch(() => {}),
      page.click('button[type="submit"]'),
    ]);
    if (new URL(page.url()).pathname.startsWith("/login")) fails.push("login failed");
  }
  return { ctx, page };
}

const verRel = process.env.VER_REL || "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.02";
const enc = p => p.split("/").map(encodeURIComponent).join("/");
const pages = [["browse", "/browse/"], ["version", "/browse/" + enc(verRel) + "/"], ["diff", "/diff"], ["space", "/settings/space"]];

// §1.4-1 / §1.4-4: one search box in the topbar on every page, visible
// border and fill before any click, light and dark.
for (const theme of ["light", "dark"]) {
  const { ctx, page } = await newPage({ theme });
  for (const [name, path] of pages) {
    await page.goto(base + path, { waitUntil: "networkidle" });
    const r = await page.evaluate(() => {
      const bar = document.querySelector("header.topbar");
      const inBar = bar ? bar.querySelectorAll('input[type="search"]') : [];
      const all = document.querySelectorAll("#vr-global-search");
      const inp = document.getElementById("vr-global-search");
      if (!inp) return { inBar: inBar.length, all: all.length };
      const cs = getComputedStyle(inp);
      const bcs = getComputedStyle(bar);
      return {
        inBar: inBar.length, all: all.length, id: inBar[0] && inBar[0].id,
        border: parseFloat(cs.borderTopWidth), borderColor: cs.borderTopColor,
        bg: cs.backgroundColor, barBg: bcs.backgroundColor,
        placeholder: inp.getAttribute("placeholder"),
      };
    });
    const tag = `[${theme}] ${name}`;
    check(r.inBar === 1 && r.all === 1 && r.id === "vr-global-search", `${tag}: exactly one search box in the topbar (got inBar=${r.inBar}, all=${r.all})`);
    check(r.border >= 1 && !/rgba\(0, 0, 0, 0\)|transparent/.test(r.borderColor || "transparent"), `${tag}: unfocused border visible (${r.border}px ${r.borderColor})`);
    check(r.bg && r.bg !== "rgba(0, 0, 0, 0)" && r.bg !== r.barBg, `${tag}: fill differs from topbar (${r.bg} vs ${r.barBg})`);
    check(r.placeholder === "搜索版本、文件、类名", `${tag}: placeholder (${r.placeholder})`);
    await page.screenshot({ path: `${out}/${theme}-${name}.png` });
  }
  await ctx.close();
}

// §1.4-2: page filter lives in the list card header and only filters
// this list; the global search finds version / file / class.
{
  const { ctx, page } = await newPage();
  await page.goto(base + "/browse/DEMO-PROJ/", { waitUntil: "networkidle" });
  const f = await page.evaluate(() => {
    const el = document.getElementById("entry-filter");
    if (!el) return null;
    return { inBar: !!el.closest(".topbar"), inHead: !!el.closest(".section-head"), ph: el.getAttribute("placeholder"), visible: el.offsetParent !== null };
  });
  check(f && !f.inBar && f.inHead && f.visible && f.ph === "筛选本页", `page filter in card header, visible, 筛选本页 (${JSON.stringify(f)})`);
  const before = await page.locator("#br-cards [data-card]:visible").count();
  await page.fill("#entry-filter", "BATCH2", { timeout: 3000 }).catch(() => {});
  const after = await page.locator("#br-cards [data-card]:visible").count();
  check(before > 1 && after === 1, `page filter narrows the list (${before} -> ${after})`);

  await page.goto(base + "/browse/", { waitUntil: "networkidle" });
  // 「/」 focuses the global search.
  await page.keyboard.press("/");
  const focused = await page.evaluate(() => document.activeElement && document.activeElement.id);
  check(focused === "vr-global-search", `「/」 focuses the global search (${focused})`);
  for (const [kind, q, group] of [["version", "DEMO-G-APP_V01.1Y_B44", "版本"], ["file", "demo.jar", "文件"], ["class", "NewService", "类"]]) {
    await page.fill("#vr-global-search", q, { timeout: 3000 }).catch(() => {});
    // Wait for THIS query's answer (the box keeps the previous one until it lands).
    await page.waitForFunction(g => {
      const box = document.getElementById("vr-global-search-results");
      return box && Array.from(box.querySelectorAll(".vr-search-group")).some(x => x.textContent.trim() === g);
    }, group, { timeout: 4000 }).catch(() => {});
    const res = await page.evaluate(() => {
      const box = document.getElementById("vr-global-search-results");
      return {
        visible: !!box && !box.hidden && box.offsetParent !== null,
        hits: box ? box.querySelectorAll(".vr-search-hit").length : 0,
        groups: box ? Array.from(box.querySelectorAll(".vr-search-group")).map(g => g.textContent.trim()) : [],
        inBar: !!(box && box.closest(".topbar")),
      };
    });
    check(res.visible && res.hits > 0 && res.groups.includes(group) && res.inBar, `global search ${kind}=${q}: ${res.hits} hit(s), groups ${res.groups.join("/")}`);
  }
  await page.screenshot({ path: `${out}/global-search-results.png` });
  await page.keyboard.press("Escape");
  check(await page.locator("#vr-global-search-results").isHidden(), "Esc closes the results");
  await page.fill("#vr-global-search", "DEMO-G-APP_V01.1Y_B44", { timeout: 3000 }).catch(() => {});
  await page.waitForSelector("#vr-global-search-results .vr-search-hit", { timeout: 4000 }).catch(() => {});
  const firstHref = await page.locator("#vr-global-search-results .vr-search-hit").first().getAttribute("href").catch(() => null);
  await Promise.all([page.waitForURL(u => u.href !== base + "/browse/", { timeout: 5000 }).catch(() => {}), page.press("#vr-global-search", "Enter", { timeout: 3000 }).catch(() => {})]);
  // /p/<rel> permalinks redirect to /browse/<rel>/: the landing page must be that version.
  const want = firstHref ? decodeURIComponent(firstHref).replace(/^\/(p|dl)\//, "").replace(/\/$/, "") : "\u0000";
  check(firstHref && decodeURIComponent(page.url()).replace(/\/$/, "").endsWith(want), `Enter opens the first hit (${firstHref} -> ${decodeURIComponent(page.url())})`);
  await ctx.close();
}

// §1.2: narrow screen (<1280) collapses the search to an icon; a click
// opens it as a full-width field.
{
  const { ctx, page } = await newPage({ width: 1100 });
  await page.goto(base + "/browse/", { waitUntil: "networkidle" });
  const collapsed = await page.locator("#vr-global-search").isHidden();
  const btn = page.locator("#vr-search-toggle");
  const hasBtn = await btn.isVisible().catch(() => false);
  check(collapsed && hasBtn, "narrow: search collapsed to the icon button");
  if (hasBtn) await btn.click({ timeout: 3000 }).catch(() => {});
  const opened = await page.evaluate(() => { const i = document.getElementById("vr-global-search"); return !!i && i.offsetParent !== null && document.activeElement === i; });
  check(opened, "narrow: icon opens the search and focuses it");
  await page.screenshot({ path: `${out}/narrow-open.png` });
  await page.keyboard.press("Escape");
  await ctx.close();
}

// §5.3: browser clock skewed against the server: the live stage timer
// still starts from the server's elapsed ms; without it, "—".
for (const skew of [60_000, 3_600_000, -60_000]) {
  const { ctx, page } = await newPage({ clockSkewMs: skew });
  await page.goto(base + "/browse/", { waitUntil: "domcontentloaded" });
  const serverStart = new Date(Date.now() - 5000).toISOString(); // the server started this stage 5 s ago
  const r = await page.evaluate(([s]) => {
    const host = document.createElement("div");
    host.innerHTML = window.VRC.elapsedHTML(s, 5000);
    document.body.appendChild(host);
    const first = host.textContent;
    const without = window.VRC.elapsedHTML(s);
    return { first, without };
  }, [serverStart]);
  await page.clock.runFor(2000);
  const later = await page.evaluate(() => { window.VRC.tickElapsed(); return document.body.lastElementChild.textContent; });
  check(r.first === "0:05", `skew ${skew / 1000}s: stage timer shows ${r.first}, want 0:05`);
  check(later === "0:07", `skew ${skew / 1000}s: ticks to ${later}, want 0:07`);
  check(r.without === "—", `skew ${skew / 1000}s: no server elapsed -> "${r.without}", want "—"`);
  await ctx.close();
}

await browser.close();
for (const l of ok) console.log("PASS", l);
for (const l of fails) console.log("FAIL", l);
console.log(`rc5 batch 1 browser checks: ${ok.length} passed, ${fails.length} failed`);
process.exit(fails.length ? 1 : 0);
