// C1 (locked capsule): with a persisted lock fixture in place
// (patch-lock.py lock), the 已锁定 capsule on the admin page is
// keyboard-focusable and its remaining-time tooltip appears on
// focus (not only on mouse hover).
const { launch, shot, log, check, done, login, api, BASE } = require('./common');
(async () => {
  const { browser, page } = await launch();
  log('== C1 locked capsule ==');
  await login(page);
  await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
  const rowText = await page.evaluate(() => {
    const rows = [...document.querySelectorAll('.arow, tr, li')];
    const r = rows.find(el => el.innerText && el.innerText.includes('walk-user'));
    return r ? r.innerText.slice(0, 200) : '';
  });
  log('  walk-user row:', rowText.replace(/\n/g, ' | '));
  check('C1 locked: walk-user shows 已锁定', rowText.includes('已锁定'));
  const capFound = await page.evaluate(() => {
    const caps = [...document.querySelectorAll('.cap[tabindex="0"]')];
    const c = caps.find(el => el.innerText.includes('已锁定'));
    if (c) { c.focus(); return true; }
    return false;
  });
  check('C1 locked capsule is keyboard-focusable', capFound);
  await page.waitForSelector('.tip', { timeout: 3000 }).catch(() => {});
  const tipText = await page.evaluate(() => {
    const t = document.querySelector('.tip');
    return t ? t.innerText : '';
  });
  check('C1 locked capsule tooltip shows on focus', tipText.includes('锁定'), tipText.slice(0, 60));
  await shot(page, 'c1-locked-tooltip');
  const unlock = await api(page, '/api/admin/users/unlock', { login: 'walk-user' });
  log('  cleanup unlock:', unlock.status);
  await browser.close();
  done('C1-locked');
})().catch(e => { log('C1-locked ERROR', e.message); process.exit(2); });
