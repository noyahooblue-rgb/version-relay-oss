// Prints the text of the version cards as a signed-in person sees them.
import { chromium } from "playwright";
const [base, path, shot] = process.argv.slice(2);
const b = await chromium.launch(process.env.LOOK_CHROME ? { executablePath: process.env.LOOK_CHROME } : {});
const p = await (await b.newContext({ viewport: { width: 1440, height: 900 } })).newPage();
await p.goto(base + "/login", { waitUntil: "domcontentloaded" });
await p.fill('input[name="username"]', process.env.LOOK_USER);
await p.fill('input[name="password"]', process.env.LOOK_PASS);
await Promise.all([p.waitForURL(u => !u.pathname.startsWith("/login")), p.click('button[type="submit"]')]);
await p.goto(base + path, { waitUntil: "networkidle" });
await p.waitForTimeout(1500);
console.log((await p.locator("main").innerText()).replace(/\s+/g, " "));
if (shot) await p.screenshot({ path: shot, fullPage: true });
await b.close();
