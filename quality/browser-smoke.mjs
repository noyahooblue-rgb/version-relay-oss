// G-A: real-browser smoke. Any pageerror/console error = fail.
// Usage: BASE_URL=http://127.0.0.1:18099 node quality/browser-smoke.mjs
import { chromium } from "playwright";
import fs from "node:fs";
const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const out = process.env.SMOKE_OUT || "smoke-artifacts";
fs.mkdirSync(out, { recursive: true });
const errors = [];
const notes = []; const stopPosts = []; // recorded, not failing (see ERR_ABORTED below)
const browser = await chromium.launch({ channel: process.env.BROWSER_CHANNEL });
const page = await browser.newPage();
page.on("pageerror", e => errors.push("pageerror: " + e.message));
page.on("console", m => {
  if (m.type() !== "error") return;
  const t = m.text();
  // "Failed to load resource" console lines carry no URL and duplicate the
  // response/requestfailed events below, which name the URL + status and
  // are the authoritative record. Dropping the duplicate does not mask
  // anything: a real 4xx/5xx still fails via the response listener, and
  // a real network failure still fails via requestfailed.
  if (/^Failed to load resource/.test(t)) { notes.push("console(dup): " + t); return; }
  errors.push("console: " + t);
});
// Name the failing resource so a 404/401 is diagnosable, not just "console".
page.on("response", r => { if (r.request().method()==="POST" && new URL(r.url()).pathname==="/api/jfrog/stop") stopPosts.push(r.status());
  if (r.status() < 400) return;
  const method = r.request().method(), url = r.url();
  // Clicking the JFrog targets "preview" button with no target selected
  // POSTs an empty preview, which the server correctly rejects with 400
  // validation. That is the smoke harness exercising a button with empty
  // state, not a page defect (run 47871055070: 0.8.6's only error).
  // Record as note; any other status on this endpoint still fails.
  if (r.status() === 400 && method === "POST" && new URL(url).pathname === "/api/jfrog/targets/preview") {
    notes.push("empty-preview validation (expected): HTTP 400 POST " + url);
    return;
  }
  errors.push("HTTP " + r.status() + " " + method + " " + url);
});
page.on("requestfailed", r => {
  const f = r.failure()?.errorText || "unknown";
  // ERR_ABORTED = the browser cancelled an in-flight request, in practice
  // our own page.goto() interrupting the page's polling fetch (e.g. the
  // version-page status poll). It is client-side cancellation, not a
  // server error; server-side failures surface as HTTP >=400 above or as
  // ERR_CONNECTION_* here. Record it, don't fail on it.
  if (f.includes("ERR_ABORTED")) { notes.push("aborted: " + r.method() + " " + r.url()); return; }
  errors.push("requestfailed: " + f + " " + r.method() + " " + r.url());
});
// Real routes in both v0.8.6 and rc2 (routes.go): /admin, /audit, /settings
// do not exist and 404 — that was the first 0.8.6 false red. /login is
// visited once, before login, below; revisiting it in this loop and
// clicking its (empty) submit button POSTed an empty login -> 401, the
// second 0.8.6 false red.
// version page, access settings, diff, package browse entry.
const verRel = "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.02";
const paths = ["/", "/browse/", "/browse/" + verRel.split("/").map(encodeURIComponent).join("/") + "/",
  "/settings/access", "/settings/naming", "/diff", "/help", "/admin/users", "/admin/audit", "/settings/jfrog", "/settings/space"];
// login first so authenticated pages (jfrog.js etc.) are exercised
await page.goto(base + "/login", { waitUntil: "domcontentloaded" }).catch(() => {});
if (process.env.SMOKE_USER) {
  await page.fill('input[name="username"]', process.env.SMOKE_USER).catch(() => {});
  await page.fill('input[name="password"]', process.env.SMOKE_PASS || "").catch(() => {});
  await Promise.all([
    page.waitForURL(u => !u.pathname.startsWith("/login"), { timeout: 5000 }).catch(() => {}),
    page.click('button[type="submit"], input[type="submit"]').catch(() => {}),
  ]);
  await page.waitForTimeout(800).catch(() => {});
  // A failed login must be a loud, named failure — not a trail of 401s
  // from authenticated pages visited anonymously.
  if (new URL(page.url()).pathname.startsWith("/login")) {
    errors.push("login failed: still on " + page.url() + " after submit (check SMOKE_USER/IP binding)");
  } else {
    console.log("login ok ->", page.url());
  }
}
for (const p of paths) {
  console.log("smoke", p);
  const r = await page.goto(base + p, { waitUntil: "domcontentloaded" }).catch(e => { errors.push(p + " goto: " + e.message); return null; });
  await page.waitForTimeout(600);
  if (r && r.status() >= 400) errors.push(p + " HTTP " + r.status());
  if (new URL(page.url()).pathname.startsWith("/login") && p !== "/login") {
    errors.push(p + " redirected to login (session lost): " + page.url());
  }
  // verify page actually rendered (not template error text / missing root).
  const bodyText = await page.evaluate(() => document.body ? document.body.innerText : "").catch(() => "");
  if (/渲染.*失败|html\/template:|is undefined/.test(bodyText)) {
    errors.push(p + " rendered template/error text: " + bodyText.slice(0, 160).replace(/\s+/g, " "));
  }
  if (p === "/diff" && (await page.locator("#diff-app").count().catch(() => 0)) === 0) {
    errors.push("/diff missing #diff-app root element");
  }
  // click every button/menu toggle that is visible and safe
  const btns = await page.$$("button, [data-menu-btn], summary");
  for (const b of btns) {
    try {
      const label = (await b.innerText().catch(() => "")) + (await b.getAttribute("aria-label").catch(() => ""));
      if (/退出|注销|logout|删除|delete/i.test(label || "")) continue; // don't log out / destroy state mid-smoke
      // Form submits are actions, not menu toggles: clicking them posts
      // whatever the (empty) form holds — empty login 401, empty
      // settings/password posts, etc. Menu/dropdown toggles are
      // type=button; those are what this loop exists to exercise.
      const type = (await b.getAttribute("type").catch(() => "")) || "";
      if (type.toLowerCase() === "submit") continue;
      if (await b.isVisible()) await b.click({ timeout: 800, noWaitAfter: true });
    } catch {}
  }
  await page.waitForTimeout(400);
  await page.keyboard.press("Escape").catch(() => {});
  await page.screenshot({ path: `${out}/${p.replace(/\W+/g, "_") || "root"}.png`, fullPage: true });
}
// /latest/<chain> landing must be 200 (follow redirect).
{
  const chains = await page.request.get(base + "/api/home/chains").then(x => x.json()).catch(() => null);
  const latestUrl = chains?.chains?.[0]?.latest_url;
  if (!latestUrl) errors.push("latest: no chain latest_url from /api/home/chains");
  const r = latestUrl ? await page.goto(base + latestUrl, { waitUntil: "domcontentloaded" }).catch(e => null) : null;
  await page.waitForTimeout(600);
  console.log("latest landing ->", page.url(), r ? r.status() : 0);
  if (!r || r.status() !== 200) errors.push("latest landing HTTP " + (r ? r.status() : 0) + " " + page.url());
  await page.screenshot({ path: out + "/latest-landing.png", fullPage: true });
}
// package browse — open demo.jar from version page if clickable.
{
  await page.goto(base + "/browse/" + verRel.split("/").map(encodeURIComponent).join("/") + "/", { waitUntil: "domcontentloaded" }).catch(() => {});
  await page.waitForTimeout(600);
  const pkgBtn = page.locator('button:has-text("包内浏览")').first();
  if (await pkgBtn.count().catch(() => 0)) {
    await pkgBtn.click({ timeout: 1500 }).catch(() => {});
    await page.waitForTimeout(800);
    // Descend into com/demo inside demo.jar so a real file row (App.class) is visible.
    for (const dirName of ["com", "demo"]) {
      const dirRow = page.locator('.pkg-row', { hasText: dirName }).first();
      if (await dirRow.count().catch(() => 0)) {
        await dirRow.click({ timeout: 1500 }).catch(() => {});
        await page.waitForTimeout(500);
      }
    }
    // verify package tree file row exposes direct single-file download (/api/pkg/file).
    const treeDlCount = await page.locator('#pkg-tree a[href*="/api/pkg/file"], .pkg-row a[href*="/api/pkg/file"]').count().catch(() => 0);
    console.log("pkg tree direct download links:", treeDlCount);
    if (treeDlCount === 0) {
      errors.push("pkg browse tree missing direct single-file download link (/api/pkg/file)");
    }
  }
  else errors.push("package browse button ('包内浏览') absent on version page");
  await page.screenshot({ path: out + "/package-browse.png", fullPage: true });
}
// Seal two formal batches (BATCH1: 1Y_B43; BATCH2: 1Y_B44 + 1O_B44 + 1M_B44),
// verify topbar "版本比对", card "未比对" (0.9.4: nothing is compared by itself), card "与…比对",
// start the comparison on /diff and land on /diff/<id> with Y->Y baseline,
// and run global search smoke (version name / file name / class name).
{
  const encPath = (p) => "/browse/" + p.split("/").map(encodeURIComponent).join("/") + "/";
  const b1Layer = "DEMO-PROJ/DEMO-BATCH1/正式版本";
  const b2Layer = "DEMO-PROJ/DEMO-BATCH2/正式版本";

  async function sealLayerViaAPI(layerRel) {
    await page.goto(base + encPath(layerRel), { waitUntil: "domcontentloaded" }).catch(() => {});
    await page.waitForTimeout(500);
    const csrf = await page.evaluate(() => (window.__VR__ && window.__VR__.csrf) || "").catch(() => "");
    if (!csrf) return { ok: false, reason: "no csrf on " + layerRel };
    const r = await page.evaluate(async ({ rel, tok }) => {
      const resp = await fetch("/api/seal", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": tok },
        body: JSON.stringify({ path: rel })
      });
      return { status: resp.status, body: await resp.json().catch(() => ({})) };
    }, { rel: layerRel, tok: csrf });
    // Wait for async seal + async diff card calculation (up to 15s)
    for (let i = 0; i < 30; i++) {
      await page.waitForTimeout(500);
      const st = await page.request.get(base + "/api/diff/cards?layer=" + encodeURIComponent(layerRel)).then(x => x.json()).catch(() => null);
      const cards = st && st.cards ? Object.values(st.cards) : [];
      if (cards.length > 0 && cards.every(c => c.state !== "pending")) break;
    }
    return { ok: r.status < 400 || r.status === 409, status: r.status };
  }

  await sealLayerViaAPI(b1Layer);
  await page.waitForTimeout(1100); // ensure distinct sealed_at timestamp
  await sealLayerViaAPI(b2Layer);

  // Check topbar "版本比对" link (#3)
  await page.goto(base + encPath(b1Layer), { waitUntil: "domcontentloaded" }).catch(() => {});
  await page.waitForTimeout(800);
  const navDiffCount = await page.locator('header.topbar a[href="/diff"]').count().catch(() => 0);
  if (navDiffCount === 0) errors.push('topbar missing "版本比对" link (a[href="/diff"])');
  const b1CardText = await page.locator('.vf-card[data-folder="DEMO-G-APP_V01.1Y_B43"]').innerText().catch(() => "");
  if (!b1CardText.includes("未比对")) {
    errors.push("BATCH1 1Y card missing '未比对' text; got: " + b1CardText.slice(0, 140).replace(/\s+/g, " "));
  }
  await page.screenshot({ path: out + "/batch1-first-version.png", fullPage: true });

  // Open BATCH2 layer page, verify 1Y card has diff link + "与…比对", click into /diff/<id>
  await page.goto(base + encPath(b2Layer), { waitUntil: "domcontentloaded" }).catch(() => {});
  await page.waitForTimeout(1000);
  await page.screenshot({ path: out + "/batch2-layer-cards.png", fullPage: true });
  const cmpBtnCount = await page.locator('.vf-card[data-folder="DEMO-G-APP_V01.1Y_B44"] a:has-text("与…比对"), .vf-card[data-folder="DEMO-G-APP_V01.1Y_B44"] button:has-text("与…比对")').count().catch(() => 0);
  if (cmpBtnCount === 0) errors.push('version card missing "与…比对" action');

  await page.goto(base + "/diff?target=" + encodeURIComponent(b2Layer + "/DEMO-G-APP_V01.1Y_B44"), { waitUntil: "networkidle" }).catch(() => {});
  await page.locator("#btn-run-compare:not([disabled])").click({ timeout: 10000 }).catch(e => errors.push("开始比对: " + e.message));
  await page.waitForURL(u => u.pathname.startsWith("/diff/"), { timeout: 20000 }).catch(() => {});
  if (!new URL(page.url()).pathname.startsWith("/diff/")) {
    errors.push("comparison of BATCH2 1Y did not open its report");
  } else {
    await page.waitForTimeout(1000);
    const diffBody = await page.evaluate(() => document.body ? document.body.innerText : "").catch(() => "");
    if (/渲染.*失败|html\/template:|is undefined/.test(diffBody)) {
      errors.push("diff report page rendered error: " + diffBody.slice(0, 160).replace(/\s+/g, " "));
    }
    if ((await page.locator("#diff-app").count().catch(() => 0)) === 0) {
      errors.push("diff report page missing #diff-app");
    }
    const pairTitle = await page.locator("#diff-pair-title").innerText().catch(() => "");
    console.log("diff report pair title:", pairTitle);
    if (!pairTitle.includes("DEMO-G-APP_V01.1Y_B43") || !pairTitle.includes("DEMO-G-APP_V01.1Y_B44")) {
      errors.push("diff report baseline wrong (want Y_B43 -> Y_B44, got: " + pairTitle + ")");
    }
    if (/1O_B44|1M_B44/.test(pairTitle)) {
      errors.push("diff report compared across subversions (O/M): " + pairTitle);
    }
    await page.screenshot({ path: out + "/diff-report-y-to-y.png", fullPage: true });
  }

  // Global search smoke (#2): version name, file name, class name must all yield hits
  await page.goto(base + "/browse/", { waitUntil: "domcontentloaded" }).catch(() => {});
  await page.waitForTimeout(600);
  for (const [label, q] of [["version", "DEMO-G-APP_V01.1Y_B44"], ["file", "demo.jar"], ["class", "NewService.class"]]) {
    const inp = page.locator("#vr-global-search");
    await inp.fill("").catch(() => {});
    await inp.fill(q).catch(() => {});
    await page.waitForTimeout(700);
    const hitCount = await page.locator("#vr-global-search-results .vr-search-hit").count().catch(() => 0);
    const visible = await page.locator("#vr-global-search-results").isVisible().catch(() => false);
    console.log("global search", label, q, "visible=", visible, "hits=", hitCount);
    if (!visible || hitCount === 0) {
      errors.push("global search (" + label + "=" + q + ") returned no visible hits (visible=" + visible + ", hits=" + hitCount + ")");
    }
  }
  await page.screenshot({ path: out + "/global-search.png", fullPage: true });
}
// bookmark/link check: every same-origin href must not 4xx/5xx (incl. trailing-slash empty segment)
await page.goto(base + "/", { waitUntil: "domcontentloaded" }).catch(() => {});
await page.waitForTimeout(500);
const hrefs = await page.$$eval("a[href]", as => as.map(a => a.href)).catch(() => []);
for (const h of [...new Set(hrefs)]) {
  if (!h.startsWith(base)) continue;
  const r = await page.request.get(h).catch(e => null);
  if (!r || r.status() >= 400) errors.push("link " + h + " -> " + (r ? r.status() : "ERR"));
}
// Bookmark trailing-slash check: the field "latest" bookmark
// redirected to /browse/<rel>/ and died with empty-path-segment error.
// Seed dirs demo/sub exist in the smoke root (workflow); both the nested
// browse URL and a /latest/.../ bookmark must land on a working page.
for (const p of ["/browse/DEMO-PROJ/", "/browse/" + verRel.split("/").map(encodeURIComponent).join("/") + "/"]) {
  const r = await page.goto(base + p, { waitUntil: "domcontentloaded" }).catch(e => null);
  await page.waitForTimeout(500);
  const body = await page.content().catch(() => "");
  const st = r ? r.status() : 0;
  console.log("bookmark", p, "->", page.url(), st);
  if (!r || st >= 400) errors.push("bookmark " + p + " HTTP " + st);
  if (/路径不合法|路径段为空/.test(body)) errors.push("bookmark " + p + " empty-segment error page");
}
// Scenario 4: stop must work via browser button, not curl.
await page.goto(base + "/settings/jfrog", { waitUntil: "domcontentloaded" }).catch(() => {});
await page.waitForTimeout(600);
const stopBtn = page.locator('button:has-text("停止"), button:has-text("Stop")').first();
if (await stopBtn.count().catch(() => 0)) {
  await stopBtn.click({ timeout: 2000 }).catch(e => errors.push("stop button click: " + e.message));
  await page.waitForTimeout(1200);
  console.log("stop POST statuses:", JSON.stringify(stopPosts));
  if (!stopPosts.includes(200)) errors.push("stop button did not POST /api/jfrog/stop -> 200 (got " + JSON.stringify(stopPosts) + ")");
} else notes.push("no stop button visible on /settings/jfrog");
fs.writeFileSync(out + "/console-errors.txt",
  [...errors, ...notes.map(n => "note: " + n)].join("\n") + "\n");
await browser.close();
if (notes.length) console.log("SMOKE NOTES\n" + notes.join("\n"));
if (errors.length) { console.error("SMOKE FAIL\n" + errors.join("\n")); process.exit(1); }
console.log("SMOKE PASS");
