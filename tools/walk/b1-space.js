// B1 (final-acceptance on rc1): the
// upload queue must open a §14.3 space reservation per batch
// BEFORE anything starts. This scenario drives the real drawer
// against a fixture whose storage limit is temporarily set to
// (current usage + 1 MiB): a two-file batch totalling 3 MiB
// must be refused AS A WHOLE — no init, no landed bytes — with
// the drawer's top alert showing the SERVER's numbers
// (本次 3.0 MB，剩余空间 1.0 MB，还差 2.0 MB) and a working
// 「去清理空间」 jump to /settings/space.
//
// Fixture contract: needs the sysadmin fixture account
// (VR_WALK_USER must be able to set the limit; walk-legacy is
// one) and an UNSEALED 功能版本 layer for the upload step.
// The script records the layer's seal state and the previous
// limit on entry and restores both before exit, so it can run
// at any position in the suite order.
const fs = require('fs');
const { launch, shot, log, check, done, login, api, BASE, STORAGE, LAYER_FUNC, enc } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
const DEV = 'WALK_1.2.0-dev_B2026';
const GIB = 1073741824;
const MIB = 1048576;

async function layerState(page) {
  const st = await api(page, '/api/seal/layer-status', { path: FUNC_REL });
  return st.body && st.body.state;
}
async function unsealLayer(page) {
  if ((await layerState(page)) !== 'sealed') return;
  const r = await api(page, '/api/unseal', { path: FUNC_REL, confirm_name: '功能版本' });
  log('  unseal:', r.status, r.text.slice(0, 120));
  for (let i = 0; i < 30; i++) {
    if ((await layerState(page)) !== 'sealed') break;
    await page.waitForTimeout(400);
  }
}
async function sealLayer(page) {
  if ((await layerState(page)) === 'sealed') return;
  const r = await api(page, '/api/seal', { path: FUNC_REL });
  log('  seal:', r.status, r.text.slice(0, 120));
  if (r.body && r.body.task_id) {
    for (let i = 0; i < 90; i++) {
      const s = await api(page, '/api/seal/status', { task_id: r.body.task_id });
      if (s.body && (s.body.state === 'done' || s.body.state === 'failed')) break;
      await page.waitForTimeout(400);
    }
  }
}

(async () => {
  log('== B1 space reservation: over-limit batch never starts ==');
  const { browser, page } = await launch();
  await login(page);

  // ---- record fixture state (restored at the end) ----
  const st0 = await api(page, '/api/space/status', {});
  check('B1 space status readable', st0.status === 200, st0.text.slice(0, 120));
  const used0 = st0.body.used;
  const limit0 = st0.body.limit_set ? st0.body.limit : null;
  log('  used0:', used0, 'limit0:', limit0);

  // ---- F-7 (traceability closure): the topbar space hint ----
  // Anonymous visitors never see the usage cap; a logged-in
  // visitor sees it with tone idle while under the §14.5 alert
  // thresholds (the over-limit tone is asserted further below,
  // once this script has squeezed the limit under the usage).
  const capOf = async (p) => p.evaluate(() => {
    const a = [...document.querySelectorAll('header .cap')].find(x => (x.getAttribute('data-tip') || '').includes('存储空间'));
    return a ? a.getAttribute('data-tone') : null;
  });
  {
    const actx = await browser.newContext();
    const apage = await actx.newPage();
    await apage.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
    check('F-7 topbar hint: anonymous sees no usage cap', (await capOf(apage)) === null);
    await actx.close();
  }
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  check('F-7 topbar hint: logged-in cap present, tone idle under threshold', (await capOf(page)) === 'idle');
  const wasSealed = (await layerState(page)) === 'sealed';
  await unsealLayer(page);
  check('B1 layer unsealed for the upload step', (await layerState(page)) !== 'sealed');

  // ---- squeeze the limit to used + 1 MiB ----
  const squeezed = await api(page, '/api/space/limit', { limit_gb: (used0 + MIB) / GIB });
  check('B1 limit squeezed to used+1MiB', squeezed.status === 200, squeezed.text.slice(0, 160));

  // ---- add a 2 MiB + 1 MiB batch through the real picker ----
  const devURL = BASE + LAYER_FUNC + '/' + enc(DEV);
  await page.goto(devURL, { waitUntil: 'networkidle' });
  await page.setInputFiles('#file-input', [
    { name: 'b1-over-a.bin', mimeType: 'application/octet-stream', buffer: Buffer.alloc(2 * MIB, 0x61) },
    { name: 'b1-over-b.bin', mimeType: 'application/octet-stream', buffer: Buffer.alloc(1 * MIB, 0x62) },
  ]);
  await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
  check('B1 drawer opens', true);

  // The refusal renders the alert at the top of the drawer.
  await page.waitForFunction(() => {
    const a = document.querySelector('#ud-alerts');
    return a && a.innerText.includes('存储空间不足');
  }, null, { timeout: 15000 }).catch(() => {});
  const alertText = await page.evaluate(() => (document.querySelector('#ud-alerts') || {}).innerText || '');
  log('  alert:', alertText.replace(/\n/g, ' '));
  check('B1 alert shows the server numbers',
    alertText.includes('本次 3.0 MB') && alertText.includes('剩余空间 1.0 MB') &&
    alertText.includes('还差 2.0 MB') && alertText.includes('请先清理旧批次'),
    alertText.replace(/\n/g, ' '));

  // Both items end refused, neither starts: caps say 空间不足,
  // the drawer summary stays at 0 done, and no bytes land.
  const caps = await page.evaluate(() =>
    [...document.querySelectorAll('#ud-body .qitem .cap-slot')].map(e => e.innerText));
  log('  item caps:', JSON.stringify(caps));
  check('B1 both items refused as 空间不足',
    caps.length === 2 && caps.every(c => c.includes('空间不足')), JSON.stringify(caps));
  const line3 = await page.evaluate(() => (document.querySelector('#ud-line3') || {}).innerText || '');
  check('B1 nothing completed', line3.includes('已完成 0/2'), line3);
  if (STORAGE) {
    const dir = STORAGE + '/' + FUNC_REL + '/' + DEV;
    check('B1 no file landed on disk',
      !fs.existsSync(dir + '/b1-over-a.bin') && !fs.existsSync(dir + '/b1-over-b.bin'), dir);
  }
  const st1 = await api(page, '/api/space/status', {});
  check('B1 refusal left no dangling reservation', st1.body && st1.body.reserved === 0,
    st1.text.slice(0, 120));
  await shot(page, 'b1-space-refused');

  // ---- the cleanup button jumps to the space page ----
  const btn = await page.evaluate(() => {
    const a = document.querySelector('#ud-alerts a[href="/settings/space"]');
    return a ? a.innerText : '';
  });
  check('B1 alert carries the 去清理空间 button', btn.includes('去清理空间'), btn);
  await page.click('#ud-alerts a[href="/settings/space"]');
  await page.waitForLoadState('networkidle');
  check('B1 button lands on /settings/space', page.url().endsWith('/settings/space'), page.url());
  const spaceText = await page.evaluate(() => document.body.innerText);
  check('B1 space page renders', spaceText.includes('空间'), page.url());
  await shot(page, 'b1-space-page');

  // ---- F-7 continued: with the limit squeezed below the usage
  // the §14.5 alert fires and the topbar cap turns pending ----
  await api(page, '/api/space/limit', { limit_gb: (used0 / 2) / GIB });
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  check('F-7 topbar hint: over-limit switches the cap tone to pending', (await capOf(page)) === 'pending');

  // ---- restore the fixture: limit and seal state ----
  const restored = await api(page, '/api/space/limit', { limit_gb: limit0 === null ? null : limit0 / GIB });
  check('B1 limit restored', restored.status === 200, restored.text.slice(0, 120));
  if (wasSealed) { await sealLayer(page); log('  layer re-sealed to its entry state'); }
  check('B1 fixture seal state restored', ((await layerState(page)) === 'sealed') === wasSealed);

  await browser.close();
  done('B1 SPACE');
})().catch(e => { log('B1 SPACE ERROR', e.message); process.exit(2); });
