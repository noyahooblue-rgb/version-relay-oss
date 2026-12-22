// 在真 Windows 浏览器里给四个弹框截图，看文字糊不糊（rc7 现场反馈过发糊）。
// 有窗口的浏览器，按 Windows 的 100%、125%、150% 缩放各跑一遍；同一份脚本也能对着旧版本跑，方便对比。
// 除了截图，还量弹框本身：背景必须不透明、没有背景模糊、没有停在非整数的位移或缩放上。
// 用法：BASE_URL=… SMOKE_USER=… SMOKE_PASS=… SHOTS_OUT=目录 [BROWSER_CHANNEL=msedge] node quality/dialog-shots.mjs
// 样例层由 .github/workflows/windows-ui.yml 建好。旧版本用 SHOTS_REPORT_ONLY=1，只记录不判红。
import { chromium } from "playwright";
import { mkdirSync } from "node:fs";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const out = process.env.SHOTS_OUT || "dialog-shots";
const url = base + "/browse/" + "DEMO-PROJ/DEMO-UI/功能版本".split("/").map(encodeURIComponent).join("/");
mkdirSync(out, { recursive: true });
const dialogs = { 封版: "#btn-seal", 删除版本: "#jfrog-detail .btn-del", 清理旧版: "#btn-fclean-all", 上传到JFrog: "#btn-jfrog" };
let failed = 0;

// 封版弹框要在封版之前截，其余三个在之后：先把三种缩放的封版截完，再封版。
const rounds = [true, false].flatMap((before) => [1, 1.25, 1.5].map((scale) => [before, scale]));
for (const [before, scale] of rounds) {
  const browser = await chromium.launch({
    channel: process.env.BROWSER_CHANNEL,
    headless: process.env.SHOTS_HEADLESS === "1",
    args: ["--force-device-scale-factor=" + scale, "--window-size=1280,900"],
  });
  const page = await (await browser.newContext({ viewport: null })).newPage();
  page.setDefaultTimeout(15000);
  await page.goto(base + "/login");
  await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
  await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
  await Promise.all([page.waitForURL((u) => !u.pathname.startsWith("/login")), page.click('button[type="submit"]')]);
  for (const [name, button] of Object.entries(dialogs)) {
    if ((name === "封版") !== before) continue;
    const where = Math.round(scale * 100) + "% " + name;
    try {
      await page.goto(url, { waitUntil: "load" });
      await page.waitForTimeout(1500);
      await page.locator(button).first().click();
      const box = page.locator(".modal, .sheet.is-open, .upload-drawer.is-open").filter({ visible: true }).first();
      await box.waitFor();
      await page.waitForTimeout(1200);
      const m = await box.evaluate((e) => {
        const c = getComputedStyle(e);
        const a = /rgba\(.*, ([\d.]+)\)/.exec(c.backgroundColor);
        return { dpr: window.devicePixelRatio, alpha: a ? +a[1] : 1, blur: c.backdropFilter || "none", transform: c.transform };
      });
      const t = /matrix\((.*)\)/.exec(m.transform);
      const [a, , , d, x, y] = t ? t[1].split(",").map(Number) : [1, 0, 0, 1, 0, 0];
      const px = (v) => Math.abs(v * m.dpr - Math.round(v * m.dpr)) < 0.01;
      const ok = m.dpr === scale && m.alpha === 1 && m.blur === "none" && a === 1 && d === 1 && px(x) && px(y);
      if (!ok) failed++;
      console.log((ok ? "PASS " : "FAIL ") + where + " " + JSON.stringify(m));
    } catch (e) {
      failed++;
      console.log("FAIL " + where + " 打不开：" + String(e).split("\n")[0]);
    }
    await page.screenshot({ path: out + "/" + Math.round(scale * 100) + "-" + name + ".png" });
    if (before && scale === 1.5) {
      const r = await page.evaluate(async (path) => {
        const x = await fetch("/api/seal", { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": window.__VR__.csrf }, body: JSON.stringify({ path }) });
        return x.status;
      }, "DEMO-PROJ/DEMO-UI/功能版本");
      console.log("封版接口 HTTP " + r);
      await page.waitForTimeout(4000);
    }
  }
  await browser.close();
}
console.log(failed ? "DIALOG FAIL：" + failed + " 处" : "DIALOG PASS");
process.exit(failed && process.env.SHOTS_REPORT_ONLY !== "1" ? 1 : 0);
