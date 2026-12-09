// C1: keyboard reachability & focus management (automated walk).
const { launch, shot, log, check, done, login, api, BASE, LAYER_FUNC, enc } = require('./common');
const fs = require('fs');
const os = require('os');
const path = require('path');
// Upload fixture for the drawer probe: created fresh in the OS
// temp dir (override the location with VR_C1_FILE). Only its
// basename reaches the server; the cleanup call below deletes
// that name from the fixture folder again.
const C1_FILE = process.env.VR_C1_FILE || path.join(os.tmpdir(), 'vr-walk-c1.txt');
const C1_NAME = path.basename(C1_FILE);
fs.writeFileSync(C1_FILE, 'c1 keyboard/focus walk fixture\n');

const focusDesc = () => {
  const el = document.activeElement;
  if (!el) return 'none';
  return {
    tag: el.tagName, id: el.id || '', cls: (el.className || '').toString().slice(0, 40),
    text: (el.innerText || el.value || '').trim().slice(0, 24),
    inHeader: !!el.closest('header, .topbar, nav'),
    inModal: !!el.closest('.modal'),
  };
};

(async () => {
  const { browser, ctx, page } = await launch();
  log('== C1 keyboard & focus ==');
  await login(page);

  // ---- Tab order on the browse root: topbar first, then main ----
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  await page.evaluate(() => { if (document.activeElement) document.activeElement.blur(); });
  const stops = [];
  for (let i = 0; i < 12; i++) {
    await page.keyboard.press('Tab');
    stops.push(await page.evaluate(focusDesc));
  }
  stops.forEach((s, i) => log(`  tab[${i}]`, JSON.stringify(s)));
  check('C1 tab-order: first stop is in the topbar', stops[0].inHeader, JSON.stringify(stops[0]));
  const firstMain = stops.findIndex(s => !s.inHeader);
  check('C1 tab-order: topbar stops precede main content', firstMain > 0, 'firstMain=' + firstMain);

  // ---- light confirm popover (V-5, design-consistency pass):
  // single-file delete is the grade-1 .popover now, not the modal.
  // Its focus contract (components.md §11): focus starts on 「取消」,
  // Esc dismisses, focus returns to the trigger. (The modal focus
  // trap itself is exercised by the sheet section below and c2's
  // folder/unseal cases.)
  const folderURL = BASE + LAYER_FUNC + '/' + enc('WALK_1.1.0-beta2_B2026');
  await page.goto(folderURL, { waitUntil: 'networkidle' });
  const delBtn = page.locator('[data-del-path]:not([data-del-dir="1"])').first();
  await delBtn.scrollIntoViewIfNeeded();
  await delBtn.click();
  await page.waitForSelector('.popover', { timeout: 5000 });
  let f = await page.evaluate(focusDesc);
  check('C1 confirm: initial focus is the cancel button', f.text === '取消', JSON.stringify(f));
  await shot(page, 'c1-confirm-trap');
  await page.keyboard.press('Escape');
  await page.waitForSelector('.popover', { state: 'detached', timeout: 5000 }).catch(() => {});
  const modalGone = await page.evaluate(() => !document.querySelector('.popover'));
  check('C1 confirm: Esc closes the dialog', modalGone);
  f = await page.evaluate(focusDesc);
  const backOnDel = await page.evaluate(() => {
    const el = document.activeElement;
    return !!el && el.hasAttribute('data-del-path');
  });
  check('C1 confirm: focus returns to the trigger button', backOnDel, JSON.stringify(f));

  // ---- admin sheet: focus first field, Esc closes, focus returns ----
  await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
  const newBtn = page.locator('#btn-new-user, button:has-text("新增版本管理员")').first();
  await newBtn.click();
  await page.waitForSelector('#user-sheet.is-open', { timeout: 5000 });
  f = await page.evaluate(focusDesc);
  check('C1 sheet: focus lands on the first field', f.id === 'f-name', JSON.stringify(f));
  await page.keyboard.press('Escape');
  await page.waitForFunction(() => !document.querySelector('#user-sheet.is-open'), null, { timeout: 5000 }).catch(() => {});
  const sheetClosed = await page.evaluate(() => !document.querySelector('#user-sheet.is-open'));
  check('C1 sheet: Esc closes the sheet', sheetClosed);
  f = await page.evaluate(focusDesc);
  check('C1 sheet: focus returns to the trigger', (f.text || '').includes('新增'), JSON.stringify(f));
  await page.keyboard.press('Escape'); // no-op safety

  // The 已锁定 capsule tooltip-on-focus check lives in
  // c1-locked.js: it needs a persisted lock fixture
  // (patch-lock.py), because failed logins only count from an
  // IP inside the account's own binding and the sandbox cannot
  // originate such traffic (its LAN address hairpins through
  // the egress gateway).

  // ---- upload drawer focus transfer ----
  await page.goto(folderURL, { waitUntil: 'networkidle' });
  await page.setInputFiles('#file-input', C1_FILE);
  await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
  f = await page.evaluate(focusDesc);
  check('C1 drawer: opening moves focus into the drawer', f.id === 'ud-close', JSON.stringify(f));
  await page.waitForFunction(() => {
    const t = document.querySelector('#ud-title');
    return t && t.innerText.includes('已完成') || document.querySelector('.toast');
  }, null, { timeout: 20000 }).catch(() => {});
  await page.click('#ud-close');
  await page.waitForSelector('#upload-fab:not([hidden])', { timeout: 5000 }).catch(() => {});
  f = await page.evaluate(focusDesc);
  check('C1 drawer: closing returns focus to the pill', f.id === 'upload-fab', JSON.stringify(f));
  await shot(page, 'c1-drawer-focus');
  // cleanup the uploaded file
  const del = await api(page, '/api/fs/delete', { path: '走查项目/B2026/功能版本/WALK_1.1.0-beta2_B2026/' + C1_NAME });
  log('  cleanup uploaded file:', del.status);

  // ---- focus ring on keyboard focus (browse root) ----
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  let kbShadow = '';
  for (let i = 0; i < 12 && !kbShadow; i++) {
    await page.keyboard.press('Tab');
    kbShadow = await page.evaluate(() => {
      const el = document.activeElement;
      if (!el || el === document.body) return '';
      const cs = getComputedStyle(el);
      return cs.boxShadow && cs.boxShadow !== 'none' ? cs.boxShadow : '';
    });
  }
  check('C1 focus ring visible on keyboard focus', !!kbShadow, kbShadow.slice(0, 80));

  await browser.close();
  done('C1');
})().catch(e => { log('C1 ERROR', e.message); process.exit(2); });
