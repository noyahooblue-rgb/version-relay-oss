// C7③: a mismatch list with thousands of entries must not
// freeze rendering — the DOM caps at 200 entries, states the
// true total, and 复制全部清单 carries the full list.
const { launch, shot, log, check, done, login, api, BASE, LAYER_FUNC } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
(async () => {
  const { browser, page } = await launch();
  log('== C7③ thousands of mismatches ==');
  await login(page);
  const rc = await api(page, '/api/jfrog/recheck', { path: FUNC_REL, folder: 'WALK_1.1.0-beta2_B2026' });
  log('  recheck beta2:', rc.status, rc.text.slice(0, 110));
  // clipboard access for the copy-all assertion (secure origin)
  await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin: BASE });
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(1000);
  const t0 = Date.now();
  const open = await page.evaluate(() => {
    const cards = [...document.querySelectorAll('.jrow.is-blocked')];
    const card = cards.find(c => c.innerText.includes('WALK_1.1.0-beta2'));
    if (!card) return { found: false };
    const det = card.querySelector('details.detail');
    if (det) det.open = true;
    return {
      found: true,
      lis: card.querySelectorAll('details.detail li').length,
      text: card.innerText,
      hasCopyAll: !!card.querySelector('[data-mm-copy]'),
    };
  });
  const dt = Date.now() - t0;
  log('  expand render:', JSON.stringify(open).slice(0, 500), 'in', dt + 'ms');
  check('C7③ blocked card found', open.found);
  check('C7③ rendered entries capped (<= 210 incl. overflow notes)', open.lis > 0 && open.lis <= 210, 'lis=' + open.lis);
  check('C7③ total stated with truncation note', /共 \d{4,} 个文件，仅显示前 200 个/.test(open.text || ''), (open.text || '').replace(/\n/g, ' ').slice(0, 200));
  check('C7③ copy-all button present', open.hasCopyAll);
  check('C7③ render not frozen (< 3s)', dt < 3000, dt + 'ms');
  if (open.hasCopyAll) {
    await page.evaluate(() => {
      const cards = [...document.querySelectorAll('.jrow.is-blocked')];
      const card = cards.find(c => c.innerText.includes('WALK_1.1.0-beta2'));
      card.querySelector('[data-mm-copy]').click();
    });
    await page.waitForTimeout(600);
    const clip = await page.evaluate(async () => {
      try { return await navigator.clipboard.readText(); } catch (e) { return 'ERR:' + e.message; }
    });
    const lines = clip.split('\n').length;
    log('  clipboard lines:', lines, 'head:', clip.split('\n')[0]);
    check('C7③ copy-all carries the full list (>3000 lines)', lines > 3000, 'lines=' + lines);
  }
  await shot(page, 'c7-3-long-list');
  await browser.close();
  done('C7③');
})().catch(e => { log('C7③ ERROR', e.message); process.exit(2); });
