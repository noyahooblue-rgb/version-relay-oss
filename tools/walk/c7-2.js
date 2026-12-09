// C7②: error responses from the remote (HTML page on stdout
// with exit 0, or on stderr with exit 1 — the driver restarts
// the scratch server with the matching stub knob and passes
// MODE=garbage|htmlerr). The UI must show 失败（无法判定）with a
// readable reason, never dump the raw response, and a failed
// recheck must not wash away the existing block (R2).
const { launch, shot, log, check, done, login, BASE, LAYER_FUNC } = require('./common');
const MODE = process.env.MODE || 'garbage';
(async () => {
  const { browser, page } = await launch();
  log('== C7② error responses, mode =', MODE, '==');
  await login(page);
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(800);
  const card = page.locator('.jrow.is-blocked', { hasText: 'WALK_1.1.0-beta_B2026' }).first();
  check('C7② blocked card present before', await card.count() === 1);
  await card.locator('[data-recheck]').click();
  await page.waitForFunction(() => {
    const el = document.querySelector('#jfrog-result');
    return el && el.innerText.includes('重新检查失败');
  }, null, { timeout: 15000 }).catch(() => {});
  const msg = await page.evaluate(() => document.querySelector('#jfrog-result').innerText);
  log('  result line:', msg);
  check('C7② UI reports the failure readably', msg.includes('重新检查失败'));
  check('C7② reason names the remote query failure', msg.includes('远端查询失败') || msg.includes('无法判定'), msg.slice(0, 120));
  const bodyText = await page.evaluate(() => document.body.innerText);
  check('C7② raw error page is never dumped into the UI',
    !bodyText.includes('Bad Gateway') && !bodyText.includes('Service Unavailable') && !/<html/i.test(bodyText));
  const stillBlocked = await page.evaluate(() => {
    const cards = [...document.querySelectorAll('.jrow')];
    const c = cards.find(x => x.innerText.includes('WALK_1.1.0-beta_B2026'));
    return !!c && c.innerText.includes('需先清理远端');
  });
  check('C7② failed recheck keeps the existing block (R2)', stillBlocked);
  await shot(page, 'c7-2-' + MODE);
  await browser.close();
  done('C7②-' + MODE);
})().catch(e => { log('C7② ERROR', e.message); process.exit(2); });
