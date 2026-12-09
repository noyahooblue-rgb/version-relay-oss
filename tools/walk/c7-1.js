// C7①: slow remote search (stub delay 4s). While a recheck is
// in flight, a second click must NOT start an overlapping one
// (same folder: one recheck at a time, manual and auto share
// the guard); the stub's search counter proves it.
const fs = require('fs');
const { launch, shot, log, check, done, login, BASE, LAYER_FUNC } = require('./common');
const STATE = require('./common').STUB_STATE;
const searches = () => JSON.parse(fs.readFileSync(STATE, 'utf8')).searches || 0;
(async () => {
  const { browser, page } = await launch();
  log('== C7① slow search / recheck overlap ==');
  await login(page);
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(800);
  const card = page.locator('.jrow.is-blocked', { hasText: 'WALK_1.1.0-beta_B2026' }).first();
  const btn = card.locator('[data-recheck]');
  check('C7① blocked card with recheck button present', await btn.count() === 1);
  const before = searches();
  await btn.click();
  await page.waitForTimeout(600);
  const midText = await page.evaluate(() => document.querySelector('#jfrog-result').innerText);
  log('  during recheck, result line:', midText);
  check('C7① pending state shown while search runs', midText.includes('正在重新检查'));
  // second click while in flight
  await btn.click();
  await page.waitForTimeout(600);
  const midText2 = await page.evaluate(() => document.querySelector('#jfrog-result').innerText);
  log('  after second click:', midText2);
  check('C7① second click is refused with a hint', midText2.includes('正在检查中'));
  await shot(page, 'c7-1-slow-recheck');
  // wait for completion (4s delay + margin)
  await page.waitForFunction(() => {
    const el = document.querySelector('#jfrog-result');
    return el && el.innerText.includes('重新检查完成');
  }, null, { timeout: 20000 }).catch(() => {});
  const after = searches();
  log('  stub searches before/after:', before, '->', after);
  // One recheck of this folder costs exactly 2 stub searches:
  // SearchPrefix paginates until an EMPTY page (M2
  // pagination decision), so 6 files = 1 data page + 1 empty
  // page. The refused second click must add NONE.
  check('C7① exactly one recheck ran (2 paginated searches, no overlap)', after - before === 2, 'delta=' + (after - before));
  const finalText = await page.evaluate(() => document.querySelector('#jfrog-result').innerText);
  check('C7① recheck completes normally', finalText.includes('重新检查完成'), finalText);
  await browser.close();
  done('C7①');
})().catch(e => { log('C7① ERROR', e.message); process.exit(2); });
