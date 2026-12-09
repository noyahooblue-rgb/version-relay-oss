// 原型对照实现侧截图（seed.py baseline/phase 之后运行）：
//   node capture.js unsealed   只拍发布页未封版态（phase1 之后）
//   node capture.js main       其余全部状态（phase2 之后，上传任务在途）
// 会话走 seed.py 铸造的 cookie（proto/tokens.json）。视口 1280×900 与
// 原型截图一致；深色用 localStorage vr-theme=dark（实现自身的主题机制）。
const fs = require('fs');
const os = require('os');
const path = require('path');
const { chromium } = require(path.join(__dirname, '..', 'walk', 'common.js'));

const BASE = process.env.VR_WALK_BASE || 'http://127.0.0.1:18098';
const TOKENS = JSON.parse(fs.readFileSync(process.env.VR_PROTO_TOKENS, 'utf8'));
const OUT = process.env.VR_SHOTS_OUT;
const EXE = '/home/hatch/.cache/ms-playwright/chromium-1134/chrome-linux/chrome';
const enc = encodeURIComponent;
const P = '/browse/' + enc('示例项目');
const PUB = P + '/' + enc('2026Q4') + '/' + enc('功能版本');
const VER = P + '/' + enc('2026Q4') + '/' + enc('正式版本') + '/' + enc('V1.2.0A');

function log(...a) { console.log('[capture]', ...a); }
async function newCtx(browser, { user = null, dark = false } = {}) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  if (dark) await ctx.addInitScript(() => { try { localStorage.setItem('vr-theme', 'dark'); } catch (e) {} });
  if (user) await ctx.addCookies([{ name: 'vr_session', value: TOKENS[user], url: BASE }]);
  return ctx;
}
async function shot(page, name) {
  await page.waitForTimeout(700);
  await page.screenshot({ path: path.join(OUT, name + '.png') });
  log('shot', name);
}
async function goto(page, url) {
  await page.goto(BASE + url, { waitUntil: 'networkidle' });
  if (page.url().includes('/login')) throw new Error('bounced to login: ' + url);
}

async function settingsEdit(page) {
  await goto(page, '/settings/jfrog');
  await page.fill('#in-default', 'example-repo/{批次}/');
  await page.waitForTimeout(600); // 浮动条（未保存提示）出现
}
async function openSheet(page) {
  // 发布页主按钮（任务进行中时为「查看上传进度」）打开 JFrog 面板
  const btn = page.locator('button:has-text("查看上传进度")').first();
  await btn.click();
  await page.waitForTimeout(900);
}
function lockZhaoliu() {
  // DEMO-USER-D的锁定按存储格式由 seed.py 构造（浏览器无法从其绑定 IP 登录）
  require('child_process').execSync(
    'python3 ' + path.join(__dirname, 'seed.py') + ' lock-demo-user-d',
    { stdio: 'inherit' });
}
function staging(names) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'proto-stage-'));
  const mk = (name, files) => {
    const d = path.join(root, name);
    fs.mkdirSync(d, { recursive: true });
    for (const [fn, size] of files) {
      const p = path.join(d, fn);
      if (size > 10 * 1024 * 1024) { const fd = fs.openSync(p, 'w'); fs.ftruncateSync(fd, size); fs.closeSync(fd); }
      else fs.writeFileSync(p, Buffer.alloc(size, 0x61));
    }
    return d;
  };
  const many = (n, size) => Array.from({ length: n }, (_, i) => ['f-' + String(i + 1).padStart(2, '0') + '.bin', size]);
  return {
    docs: mk(names[0], many(8, 4096)),
    tools: mk(names[1], many(9, 4096)),
    samples: mk(names[2], [['big-data.bin', 1100 * 1024 * 1024], ...many(35, 4096)]),
    drivers: mk(names[3], [['driver-pack.bin', 300 * 1024 * 1024], ...many(5, 4096)]),
  };
}
async function versionWithDrawer(page, names) {
  const st = staging(names);
  await goto(page, VER);
  await page.route('**/api/upload/chunk**', async route => {
    await new Promise(r => setTimeout(r, 1500));
    try { await route.continue(); } catch (e) {}
  });
  await page.route('**/api/upload/init', async route => {
    const body = route.request().postData() || '';
    if (body.includes(names[1])) {
      return route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ code: 'internal_error', error: '截图夹具注入：初始化失败' }) });
    }
    return route.continue();
  });
  await page.setInputFiles('#dir-input', st.docs);
  await page.waitForTimeout(800);
  await page.setInputFiles('#dir-input', st.tools);
  await page.waitForTimeout(800);
  await page.setInputFiles('#dir-input', st.samples);
  await page.waitForTimeout(800);
  await page.setInputFiles('#dir-input', st.drivers);
  await page.waitForTimeout(2500); // 队列进入多状态并存
}

(async () => {
  const mode = process.argv[2];
  fs.mkdirSync(OUT, { recursive: true });
  const browser = await chromium.launch({ executablePath: EXE, args: ['--no-sandbox', '--no-proxy-server'] });
  try {
    if (mode === 'unsealed') {
      const ctx = await newCtx(browser, { user: 'demo-user-a' });
      const page = await ctx.newPage();
      await goto(page, PUB);
      await shot(page, 'impl-publish-unsealed-light');
      await ctx.close();
    } else if (mode === 'main') {
      // ---- DEMO-USER-A 浅色 ----
      let ctx = await newCtx(browser, { user: 'demo-user-a' });
      let page = await ctx.newPage();
      await goto(page, P);
      await shot(page, 'impl-browse-light');
      await goto(page, PUB);
      await shot(page, 'impl-publish-nosheet-light');
      await openSheet(page);
      await shot(page, 'impl-publish-sheet-light');
      await settingsEdit(page);
      await shot(page, 'impl-settings-light');
      await ctx.close();
      // ---- 锁定DEMO-USER-D后拍管理页（浅色）----
      lockZhaoliu();
      ctx = await newCtx(browser, { user: 'demo-user-a' });
      page = await ctx.newPage();
      await goto(page, '/admin/users');
      await shot(page, 'impl-admin-light');
      // 编辑DEMO-USER-B面板
      await page.locator('.arow', { hasText: 'demo-user-b' }).locator('button[data-act="edit"]').first().click();
      await page.waitForTimeout(800);
      await shot(page, 'impl-admin-sheet-edit-light');
      await page.keyboard.press('Escape');
      await page.waitForTimeout(400);
      // 编辑自己面板：把第一个 IP 改成 192.0.2.77 触发自锁警告
      await page.locator('.arow', { hasText: 'demo-user-a' }).locator('button[data-act="edit"]').first().click();
      await page.waitForTimeout(800);
      const ipInput = page.locator('.ip-val').first();
      await ipInput.fill('192.0.2.77');
      await page.waitForTimeout(600);
      await shot(page, 'impl-admin-sheet-self-light');
      await page.keyboard.press('Escape');
      await ctx.close();
      // ---- DEMO-USER-A 深色 ----
      ctx = await newCtx(browser, { user: 'demo-user-a', dark: true });
      page = await ctx.newPage();
      await goto(page, P);
      await shot(page, 'impl-browse-dark');
      await goto(page, PUB);
      await openSheet(page);
      await shot(page, 'impl-publish-sheet-dark');
      await settingsEdit(page);
      await shot(page, 'impl-settings-dark');
      await goto(page, '/admin/users');
      await shot(page, 'impl-admin-dark');
      await ctx.close();
      // ---- DEMO-USER-B 浅色：设置只读 ----
      ctx = await newCtx(browser, { user: 'demo-user-b' });
      page = await ctx.newPage();
      await goto(page, '/settings/jfrog');
      await shot(page, 'impl-settings-role-version-light');
      await ctx.close();
      // ---- 匿名：发布页 ----
      ctx = await newCtx(browser, {});
      page = await ctx.newPage();
      await page.goto(BASE + PUB, { waitUntil: 'networkidle' });
      await shot(page, 'impl-publish-anon-light');
      await ctx.close();
      // ---- 版本文件夹页 + 上传抽屉（最后拍，会落盘文件）----
      ctx = await newCtx(browser, { user: 'demo-user-a' });
      page = await ctx.newPage();
      await versionWithDrawer(page, ['docs', 'tools', 'samples', 'drivers']);
      await shot(page, 'impl-version-light');
      await ctx.close();
      ctx = await newCtx(browser, { user: 'demo-user-a', dark: true });
      page = await ctx.newPage();
      await versionWithDrawer(page, ['docs', 'kits', 'bulk', 'drivers-x']);
      await shot(page, 'impl-version-dark');
      await ctx.close();
    } else if (mode === 'rest') {
      // 管理页全套（锁定+最近登录补丁之后）→ 深色组 → DEMO-USER-B只读 → 匿名 → 版本页
      lockZhaoliu();
      let ctx = await newCtx(browser, { user: 'demo-user-a' });
      let page = await ctx.newPage();
      await goto(page, '/admin/users');
      await shot(page, 'impl-admin-light');
      await page.locator('.arow', { hasText: 'demo-user-b' }).locator('button[data-act="edit"]').first().click();
      await page.waitForTimeout(800);
      await shot(page, 'impl-admin-sheet-edit-light');
      await page.keyboard.press('Escape');
      await page.waitForTimeout(400);
      await page.locator('.arow', { hasText: 'demo-user-a' }).locator('button[data-act="edit"]').first().click();
      await page.waitForTimeout(800);
      await page.locator('.ip-val').first().fill('192.0.2.77');
      await page.waitForTimeout(600);
      await shot(page, 'impl-admin-sheet-self-light');
      await page.keyboard.press('Escape');
      await ctx.close();
      ctx = await newCtx(browser, { user: 'demo-user-a', dark: true });
      page = await ctx.newPage();
      await goto(page, P);
      await shot(page, 'impl-browse-dark');
      await goto(page, PUB);
      await openSheet(page);
      await shot(page, 'impl-publish-sheet-dark');
      await settingsEdit(page);
      await shot(page, 'impl-settings-dark');
      await goto(page, '/admin/users');
      await shot(page, 'impl-admin-dark');
      await ctx.close();
      ctx = await newCtx(browser, { user: 'demo-user-b' });
      page = await ctx.newPage();
      await goto(page, '/settings/jfrog');
      await shot(page, 'impl-settings-role-version-light');
      await ctx.close();
      ctx = await newCtx(browser, {});
      page = await ctx.newPage();
      await page.goto(BASE + PUB, { waitUntil: 'networkidle' });
      await shot(page, 'impl-publish-anon-light');
      await ctx.close();
      ctx = await newCtx(browser, { user: 'demo-user-a' });
      page = await ctx.newPage();
      await versionWithDrawer(page, ['docs', 'tools', 'samples', 'drivers']);
      await shot(page, 'impl-version-light');
      await ctx.close();
      ctx = await newCtx(browser, { user: 'demo-user-a', dark: true });
      page = await ctx.newPage();
      await versionWithDrawer(page, ['docs', 'kits', 'bulk', 'drivers-x']);
      await shot(page, 'impl-version-dark');
      await ctx.close();
    } else if (mode === 'publish2') {
      // phase2b 后重拍发布页在途态：等 A 进入上传且进度在 5%~90% 再拍
      const ctx = await newCtx(browser, { user: 'demo-user-a' });
      const page = await ctx.newPage();
      await goto(page, PUB);
      await shot(page, 'impl-publish-nosheet-light');
      await openSheet(page);
      for (let i = 0; i < 40; i++) {
        const t = await page.evaluate(() => document.body.innerText);
        const m = t.match(/(\d+)\s*\/\s*[\d.]+ ?GB · (\d+)%/);
        if (m && +m[2] >= 5 && +m[2] <= 90) { log('sheet progress', m[2] + '%'); break; }
        await page.waitForTimeout(1500);
      }
      await shot(page, 'impl-publish-sheet-light');
      await ctx.close();
      const dctx = await newCtx(browser, { user: 'demo-user-a', dark: true });
      const dpage = await dctx.newPage();
      await goto(dpage, PUB);
      await openSheet(dpage);
      await shot(dpage, 'impl-publish-sheet-dark');
      await dctx.close();
    } else {
      log('unknown mode', mode);
      process.exitCode = 2;
    }
  } finally {
    await browser.close();
  }
})().catch(e => { console.error(e); process.exit(1); });
