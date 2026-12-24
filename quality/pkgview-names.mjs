// 包内浏览：名字像真包时，列出来的和包里的是不是一样，每一个点不点得开（docs/真实使用清单.md）。
// 先造数据：python3 quality/real-names-seed.py <存储根目录>
// 用法：BASE_URL=http://127.0.0.1:18099 SMOKE_USER=… SMOKE_PASS=… node quality/pkgview-names.mjs
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const VER = "DEMO-NAMES/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.09";
const LONG = "demo-order-settlement-service-with-a-rather-long-artifact-name-and-qualifier-2.13.4-20261224.081500-17";
const errors = [];
const expect = (what, ok, got) => { if (!ok) errors.push(what + (got === undefined ? "" : "：" + JSON.stringify(got))); };

const browser = await chromium.launch({ channel: process.env.BROWSER_CHANNEL });
const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
page.setDefaultTimeout(15000);
page.on("pageerror", (e) => errors.push("页面报错：" + e.message));

await page.goto(base + "/login");
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([page.waitForURL((u) => !u.pathname.startsWith("/login")), page.click('button[type="submit"]')]);
await page.goto(base + "/browse/" + VER.split("/").map(encodeURIComponent).join("/") + "/");
await page.locator('button:has-text("包内浏览")').click();

const rows = page.locator(".pkg-row");
const names = () => page.locator(".pkg-row-name").evaluateAll((l) => l.map((e) => e.firstChild.textContent));
const open = async (name, count) => {
  await rows.filter({ hasText: name }).first().click();
  await page.locator(".pkg-count", { hasText: "共 " + count + " 项" }).waitFor();
};
// 点一个文件，返回右边显示的内容；同时确认“下载”真能取到。
const preview = async (name) => {
  const row = rows.filter({ hasText: name }).first();
  await row.click();
  await page.locator("#pkg-preview-body .pkg-code, #pkg-preview-body .banner").first().waitFor();
  const href = await row.locator(".pkg-row-dl").getAttribute("href");
  expect(name + " 下载不了", (await page.request.get(base + href)).ok());
  return page.locator("#pkg-preview-body").innerText();
};

await page.locator(".pkg-count", { hasText: "共 6 项" }).waitFor();
const want = ["部署说明", "数据库脚本", "demo-app.jar", "50%off&a=b#c+d.txt", LONG + ".txt"];
const got = await names();
expect("根目录列得不对", want.every((n) => got.includes(n)), got);
expect("特殊字符的名字打不开", (await preview("50%off")).includes("特殊字符"));
expect("长名字打不开", (await preview(LONG)).includes("长名字"));
await open("部署说明", 1);
expect("中文名打不开", (await preview("升级步骤（必读）.txt")).includes("第一步"));
await page.locator(".pkg-crumb-btn", { hasText: "根目录" }).click();
await open("数据库脚本", 1);
expect("带两个点的名字打不开", (await preview("01_建表 v1..v2.sql")).includes("select 1"));
await page.locator(".pkg-crumb-btn", { hasText: "根目录" }).click();
await open("很多文件", 2100);
expect("第一次显示的行数", (await rows.count()) === 2000, await rows.count());
await page.locator("#pkg-more", { hasText: "还有 100 项" }).click();
await rows.nth(2099).waitFor();
expect("全部显示后还有按钮", (await page.locator("#pkg-more").count()) === 0);
expect("最后一个文件打不开", (await preview("2099.txt")).includes("x"));
await page.locator(".pkg-crumb-btn", { hasText: "根目录" }).click();
await open("demo-app.jar", 2);
await open("BOOT-INF", 2);
await open("lib", 260);
expect("lib 里的 jar 点开没有说明", (await preview(LONG + "-259.jar")).includes("只列出"));
const cut = await page.locator(".pkg-row-name").evaluateAll((l) => l.filter((e) => e.scrollWidth > e.clientWidth + 1).length);
expect("名字被截断的行数", cut === 0, cut);
if (process.env.SHOT) await page.screenshot({ path: process.env.SHOT });
await page.fill("#pkg-search", "没有这个类");
await page.locator(".pkg-note", { hasText: "搜不到" }).waitFor();
await page.fill("#pkg-search", "demo-order");
await page.locator(".pkg-count", { hasText: "还有更多" }).waitFor();

await browser.close();
if (errors.length) { console.error("PKG NAMES FAIL（" + errors.length + "）\n" + errors.join("\n")); process.exit(1); }
console.log("PKG NAMES PASS");
