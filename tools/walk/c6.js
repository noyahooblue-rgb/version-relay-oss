// C6 (UI side): delete a file inside a version folder, undo the
// delete from the toast, and the trash must show NO phantom
// 0-byte folder item afterwards (the Go tests cover the store
// mechanics; this is the rendered evidence).
const { launch, shot, log, check, done, login, api, BASE, LAYER_FUNC, enc } = require('./common');
(async () => {
  const { browser, page } = await launch();
  log('== C6 trash residue (UI) ==');
  // Only entries deleted during THIS run count: a reused
  // fixture may hold legitimate trash from earlier runs
  // (an aborted run never reached its cleanup), which is not
  // residue of this run's undo.
  const runStart = new Date().toISOString().slice(0, 19).replace('T', ' ');
  await login(page);
  const folderURL = BASE + LAYER_FUNC + '/' + enc('WALK_1.1.0-beta2_B2026');
  await page.goto(folderURL, { waitUntil: 'networkidle' });
  await page.setInputFiles('#file-input', { name: 'c6-undo.txt', mimeType: 'text/plain', buffer: Buffer.from('c6 undo probe\n') });
  await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
  await page.waitForTimeout(1500);
  await page.click('#ud-close').catch(() => {});
  await page.reload({ waitUntil: 'networkidle' });
  // delete it via the row button + confirm (V-5: the grade-1
  // confirm is the inline .popover now)
  await page.locator('[data-del-path$="c6-undo.txt"]').click();
  await page.waitForSelector('.popover', { timeout: 5000 });
  await page.click('.popover [data-ok]');
  await page.waitForSelector('.toast', { timeout: 5000 });
  const toastText = await page.evaluate(() => document.querySelector('.toast').innerText);
  log('  toast:', toastText.replace(/\n/g, ' '));
  // undo via the toast button
  await page.click('.toast button:has-text("撤销")');
  await page.waitForTimeout(800);
  const backAgain = await page.evaluate(() => document.body.innerText.includes('c6-undo.txt'));
  check('C6 undo restores the file in the listing', backAgain);
  const list = await api(page, '/api/trash/list', {});
  const items = (list.body && list.body.items) || [];
  // Other runs' legitimate trash may exist; the C6 claim is
  // specific: no entry for the undone file, and no 0-byte DIR
  // phantom pointing at the version folder.
  const phantom = items.filter(it =>
    (it.deleted_at || '') >= runStart &&
    (it.rel.endsWith('c6-undo.txt') ||
    (it.is_dir && it.size === 0 && it.rel.endsWith('WALK_1.1.0-beta2_B2026'))));
  check('C6 no phantom entry after undo', phantom.length === 0,
    'items=' + items.length + ' phantom=' + JSON.stringify(phantom).slice(0, 160));
  await page.goto(BASE + '/settings/space', { waitUntil: 'networkidle' });
  await page.waitForTimeout(600);
  const spaceText = await page.evaluate(() => document.body.innerText);
  const trashSection = spaceText.includes('回收区') && !/c6-undo|0 B/.test(spaceText.split('回收区')[1] || '');
  check('C6 space page shows no residue entry', trashSection);
  await shot(page, 'c6-space-after-undo');
  // cleanup: delete the probe file for real and empty the trash
  // (there is no per-item permanent-delete endpoint; 清空回收区
  // is /api/trash/empty — an earlier draft of this script called
  // a non-existent /api/trash/delete and silently accumulated
  // trash across runs, which masqueraded as residue).
  await api(page, '/api/fs/delete', { path: '走查项目/B2026/功能版本/WALK_1.1.0-beta2_B2026/c6-undo.txt' });
  await api(page, '/api/trash/empty', { confirm: '删除' });
  log('  cleanup done');
  await browser.close();
  done('C6');
})().catch(e => { log('C6 ERROR', e.message); process.exit(2); });
