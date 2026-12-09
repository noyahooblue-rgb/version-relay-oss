// Shared helpers for the release-gate walk suite (M5
// post-review condition C5: this suite is a MUST-RUN gate for
// every release candidate — see docs/plan-0.8.0.md §11).
//
// The suite drives a locally running FIXTURE instance with a
// headless Chromium (playwright-core). It never talks to a
// production deployment.
//
// Configuration is entirely via environment variables; the
// suite contains no credentials:
//   VR_WALK_BASE     fixture base URL (default http://127.0.0.1:18099)
//   VR_WALK_USER     fixture login (default walk-legacy)
//   VR_WALK_PASS     fixture password (REQUIRED, no default)
//   VR_WALK_OUT      screenshot/log output dir (default ./out)
//   VR_CHROME        Chromium executable (default: the local
//                    ms-playwright cache build)
//   VR_FIXTURE_DIR   fixture instance dir (storage/ + data/);
//                    required by c2/c4 (filesystem probes)
//   VR_STUB_STATE    jfrog stub state file (default
//                    $VR_FIXTURE_DIR/jfrog-state.json)
const { chromium } = require('playwright-core');
const fs = require('fs');
const path = require('path');
const EXE = process.env.VR_CHROME || '/home/hatch/.cache/ms-playwright/chromium-1134/chrome-linux/chrome';
const BASE = process.env.VR_WALK_BASE || 'http://127.0.0.1:18099';
const OUT = process.env.VR_WALK_OUT || path.join(__dirname, 'out');
const USER = process.env.VR_WALK_USER || 'walk-legacy';
const PASS = process.env.VR_WALK_PASS;
if (!PASS) {
  console.error('VR_WALK_PASS is required (fixture account password; the suite ships no credentials).');
  process.exit(2);
}
const FIXTURE = process.env.VR_FIXTURE_DIR || '';
const STORAGE = FIXTURE ? FIXTURE + '/storage' : '';
const STUB_STATE = process.env.VR_STUB_STATE || (FIXTURE ? FIXTURE + '/jfrog-state.json' : '');
fs.mkdirSync(OUT, { recursive: true });
const LOGF = OUT + '/walk.log';
function log(...a) {
  const line = a.join(' ');
  console.log(line);
  fs.appendFileSync(LOGF, line + '\n');
}
let failures = 0;
function check(name, cond, extra) {
  log((cond ? '  PASS ' : '  FAIL ') + name + (extra !== undefined ? ' :: ' + extra : ''));
  if (!cond) failures++;
  return cond;
}
async function launch(opts = {}) {
  const browser = await chromium.launch({ executablePath: EXE, args: ['--no-sandbox', '--no-proxy-server'] });
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, ...opts });
  const page = await ctx.newPage();
  page.on('pageerror', e => log('  [pageerror]', e.message.slice(0, 200)));
  page.on('console', m => { if (m.type() === 'error') log('  [console.error]', m.text().slice(0, 200)); });
  return { browser, ctx, page };
}
async function shot(page, name) {
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage: false });
  log('  [shot]', name + '.png');
}
const enc = encodeURIComponent;
const LAYER_FORMAL = `/browse/${enc('走查项目')}/${enc('B2026')}/${enc('正式版本')}`;
const LAYER_FUNC = `/browse/${enc('走查项目')}/${enc('B2026')}/${enc('功能版本')}`;
async function login(page, user = USER, pass = PASS) {
  await page.goto(BASE + '/login', { waitUntil: 'networkidle' });
  await page.fill('input[name="username"], input#username, input[type="text"]', user);
  await page.fill('input[name="password"], input#password, input[type="password"]', pass);
  await Promise.all([
    page.waitForLoadState('networkidle'),
    page.click('button[type="submit"], button:has-text("登录")'),
  ]);
  if (page.url().includes('/login')) throw new Error('login failed for ' + user + ' @ ' + page.url());
  log('  logged in as', user);
}
async function api(page, path2, obj) {
  const call = () => page.evaluate(async ([p, o]) => {
    const csrf = (window.__VR__ || {}).csrf || '';
    const r = await fetch(p, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf },
      body: JSON.stringify(o || {}),
    });
    const t = await r.text();
    let j = null;
    try { j = JSON.parse(t); } catch (e) {}
    return { status: r.status, body: j, text: t.slice(0, 300) };
  }, [path2, obj]);
  let res = await call();
  // The first call right after login can race the session/CSRF
  // rotation and 403 once; reload (fresh token) and retry once.
  if (res.status === 403 && res.text.includes('CSRF')) {
    await page.reload({ waitUntil: 'networkidle' }).catch(() => {});
    res = await call();
  }
  return res;
}
function done(tag) {
  log(`== ${tag} finished: ${failures} failure(s) ==`);
  process.exit(failures ? 1 : 0);
}
module.exports = { chromium, EXE, launch, shot, log, check, done, login, api, BASE, OUT, USER, PASS, FIXTURE, STORAGE, STUB_STATE, LAYER_FORMAL, LAYER_FUNC, enc };
