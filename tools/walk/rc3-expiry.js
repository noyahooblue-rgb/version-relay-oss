// rc3 gate (rc2 incremental review, item 1): reservation
// expiry semantics end to end. The fixture for this script runs
// with reserve_idle_minutes=1 (the run harness restarts it with
// the shortened config; every other script runs at the default
// 10). Three parts:
//
//  A. Long queue, short idle: a batch whose hashing + transfer
//     spans several idle windows still completes in full —
//     chunk activity and the hashing keep-alive renew the
//     session (§14.3 renewal-by-any-progress) — and the
//     reservation is back at ZERO when the batch ends
//     (confirmation 3 in the real UI).
//  B. Re-reserve branch, deterministic: request interception
//     answers the probe's first init with the server's
//     reservation-expiry 400 (what the queue sees after the
//     cleanup loop reaps an idled-out session). The queue must
//     re-reserve (a second /api/space/reserve) and retry init;
//     the file completes.
//  C. Refused re-reserve: the re-reserve itself is answered
//     409 with §14.3 numbers. The item must end with the
//     over-limit treatment (top alert + 空间不足）, NOT the
//     generic 「失败：」 path.
//
// Fixture contract: owns the 功能版本 layer's seal state like
// main-flow (records on entry, restores on exit). Part A's
// landed files are deleted again before exit.
const fs = require('fs');
const path = require('path');
const os = require('os');
const { launch, shot, log, check, done, login, api, BASE, FIXTURE, LAYER_FUNC, enc } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
const DEV = 'WALK_1.2.0-dev_B2026';
const PROBE_B = 'rc3-rereserve.txt';
const PROBE_C = 'rc3-refused.txt';
const EXPIRY_TEXT = '预留会话不存在或已过期，请重新打开上传会话';

async function layerState(page) {
  const st = await api(page, '/api/seal/layer-status', { path: FUNC_REL });
  return st.body && st.body.state;
}
async function sealLayer(page) {
  if ((await layerState(page)) === 'sealed') return;
  const r = await api(page, '/api/seal', { path: FUNC_REL });
  if (r.body && r.body.task_id) {
    for (let i = 0; i < 90; i++) {
      const s = await api(page, '/api/seal/status', { task_id: r.body.task_id });
      if (s.body && (s.body.state === 'done' || s.body.state === 'failed')) break;
      await page.waitForTimeout(400);
    }
  }
}
async function unsealLayer(page) {
  if ((await layerState(page)) !== 'sealed') return;
  await api(page, '/api/unseal', { path: FUNC_REL, confirm_name: '功能版本' });
  for (let i = 0; i < 30; i++) {
    if ((await layerState(page)) !== 'sealed') break;
    await page.waitForTimeout(400);
  }
}
async function drawerDone(page, n, timeoutMs) {
  const t0 = Date.now();
  while (Date.now() - t0 < timeoutMs) {
    const sum = await page.evaluate(() => (document.querySelector('#ud-line3') || {}).innerText || '');
    const m = sum.match(/已完成 (\d+)\/(\d+)/);
    if (m && +m[1] === n && +m[2] === n) return sum;
    await page.waitForTimeout(2000);
  }
  return '';
}
async function reservedNow(page) {
  const st = await api(page, '/api/space/status', {});
  return st.body ? st.body.reserved : -1;
}

(async () => {
  log('== RC3 EXPIRY: short idle + long queue + re-reserve ==');
  if (!FIXTURE) { log('  VR_FIXTURE_DIR is required (part A stages 640MB of probe files there)'); process.exit(2); }
  const { browser, ctx, page } = await launch();
  await login(page);
  const wasSealed = (await layerState(page)) === 'sealed';
  log('  layer initially:', wasSealed ? 'sealed' : 'unsealed');
  await unsealLayer(page);
  const devURL = BASE + LAYER_FUNC + '/' + enc(DEV);

  // ---------- A. long queue under a 1-minute idle window ----------
  const tmpDir = fs.mkdtempSync(path.join(FIXTURE || os.tmpdir(), 'rc3-walk-'));
  const files = [];
  for (let i = 0; i < 4; i++) {
    const p = path.join(tmpDir, 'rc3-batch-' + i + '.bin');
    fs.writeFileSync(p, Buffer.alloc(160 * 1024 * 1024));
    files.push(p);
  }
  const cdp = await ctx.newCDPSession(page);
  await cdp.send('Emulation.setCPUThrottlingRate', { rate: 10 });
  await page.goto(devURL, { waitUntil: 'networkidle' });
  const t0 = Date.now();
  await page.setInputFiles('#file-input', files);
  await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 10000 });
  const sumA = await drawerDone(page, 4, 600000);
  const elapsedA = Math.round((Date.now() - t0) / 1000);
  log('  batch A elapsed:', elapsedA + 's');
  check('RC3-A long queue completes in full under idle=1min', !!sumA, sumA || 'timeout');
  check('RC3-A batch spanned more than one idle window', elapsedA > 60, elapsedA + 's');
  await cdp.send('Emulation.setCPUThrottlingRate', { rate: 1 });
  check('RC3-A reservation back at zero after the batch', (await reservedNow(page)) === 0);
  await shot(page, 'rc3-long-queue-done');
  for (let i = 0; i < 4; i++) {
    const del = await api(page, '/api/fs/delete', { path: FUNC_REL + '/' + DEV + '/rc3-batch-' + i + '.bin' });
    log('  cleanup batch file', i, del.status);
  }
  // Empty the drawer so part B's completion summary counts
  // from a clean list.
  await page.click('#ud-clear').catch(() => {});
  await page.waitForTimeout(400);

  // ---------- B. init meets a reaped reservation -> re-reserve once ----------
  let reserveHits = 0, initBlocked = 0;
  await page.route('**/api/space/reserve', async route => { reserveHits++; await route.continue(); });
  await page.route('**/api/upload/init', async route => {
    const body = route.request().postData() || '';
    if (body.includes(PROBE_B) && initBlocked === 0) {
      initBlocked++;
      return route.fulfill({
        status: 404, contentType: 'application/json',
        body: JSON.stringify({ error: EXPIRY_TEXT, code: 'session_not_found' }),
      });
    }
    return route.continue();
  });
  await page.goto(devURL, { waitUntil: 'networkidle' });
  await page.setInputFiles('#file-input', { name: PROBE_B, mimeType: 'text/plain', buffer: Buffer.from('rereserve probe\n') });
  await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
  const sumB = await drawerDone(page, 1, 60000);
  check('RC3-B probe completes after the expiry refusal', !!sumB, sumB || 'timeout');
  check('RC3-B exactly one init was refused as expired', initBlocked === 1, 'blocked=' + initBlocked);
  check('RC3-B the queue re-reserved (batch reserve + one re-reserve)', reserveHits === 2, 'reserve calls=' + reserveHits);
  await page.unroute('**/api/upload/init');
  await page.unroute('**/api/space/reserve');
  await page.reload({ waitUntil: 'networkidle' });
  const listedB = await page.evaluate(n => document.body.innerText.includes(n), PROBE_B);
  check('RC3-B probe file landed on disk', listedB);
  await shot(page, 'rc3-rereserve-done');
  const delB = await api(page, '/api/fs/delete', { path: FUNC_REL + '/' + DEV + '/' + PROBE_B });
  log('  cleanup probe B:', delB.status);

  // ---------- C. re-reserve refused -> over-limit treatment, not 上传失败 ----------
  const page2 = await ctx.newPage();
  // No login() here: page2 shares the context's session cookie,
  // so /login would redirect away and the form fill would time
  // out. The goto below lands on the folder page directly,
  // already authenticated.
  let reserveHitsC = 0, initBlockedC = 0;
  await page2.route('**/api/space/reserve', async route => {
    reserveHitsC++;
    if (reserveHitsC === 2) {
      return route.fulfill({
        status: 409, contentType: 'application/json',
        body: JSON.stringify({
          error: '超过存储上限: 已用 0 + 预留 0 + 本次 21 超过上限 1',
          numbers: { used: 0, reserved: 0, this_total: 21, limit: 1, limit_set: true, free: 1099511627776 },
        }),
      });
    }
    return route.continue();
  });
  await page2.route('**/api/upload/init', async route => {
    const body = route.request().postData() || '';
    if (body.includes(PROBE_C) && initBlockedC === 0) {
      initBlockedC++;
      return route.fulfill({
        status: 404, contentType: 'application/json',
        body: JSON.stringify({ error: EXPIRY_TEXT, code: 'session_not_found' }),
      });
    }
    return route.continue();
  });
  await page2.goto(devURL, { waitUntil: 'networkidle' });
  await page2.setInputFiles('#file-input', { name: PROBE_C, mimeType: 'text/plain', buffer: Buffer.from('refused rereserve probe\n') });
  await page2.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
  await page2.waitForFunction(() => {
    const a = document.querySelector('#ud-alerts');
    return a && a.innerText.includes('存储空间不足');
  }, null, { timeout: 30000 }).catch(() => {});
  const alertText = await page2.evaluate(() => (document.querySelector('#ud-alerts') || {}).innerText || '');
  check('RC3-C top alert shows the over-limit treatment', alertText.includes('存储空间不足'), alertText.replace(/\n/g, ' ').slice(0, 120));
  const rowText = await page2.evaluate(n => {
    const rows = [...document.querySelectorAll('.qitem')];
    const row = rows.find(r => r.innerText.includes(n));
    return row ? row.innerText.replace(/\n/g, ' ') : '';
  }, PROBE_C);
  check('RC3-C item carries 空间不足， not the generic failure', rowText.includes('空间不足') && !rowText.includes('失败：'), rowText.slice(0, 160));
  await shot(page2, 'rc3-rereserve-refused');
  await page2.close();

  // ---------- restore fixture state ----------
  fs.rmSync(tmpDir, { recursive: true, force: true });
  if (wasSealed) { await sealLayer(page); log('  layer re-sealed to its entry state'); }
  check('RC3 fixture seal state restored', ((await layerState(page)) === 'sealed') === wasSealed);

  await browser.close();
  done('RC3 EXPIRY');
})().catch(e => { log('RC3 EXPIRY ERROR', e.message); process.exit(2); });
