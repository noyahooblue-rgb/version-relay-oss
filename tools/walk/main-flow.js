// Main flow: the end-to-end path every release candidate must
// survive, in the order a user walks it:
//   anonymous browse -> login -> upload-queue enqueue (drawer)
//   -> seal the type layer -> JFrog upload runs into the
//   intercept card -> blocked card auto-rechecks on its own ->
//   clean the stub remote -> card flips to recheck-passed ->
//   re-upload from the card button -> 已上传 -> delete a file
//   and undo it from the toast.
// Setup steps (seal/unseal, starting the first upload task,
// cleaning the remote) ride the API like the other scripts do;
// every user-visible verdict is asserted on the rendered page.
//
// Fixture contract: owns the 功能版本 layer for its run. It
// records the layer's seal state and the beta folder's remote
// corruption preset on entry and restores both before exit, so
// the suite order in README is unaffected. Uses the dev folder
// (WALK_1.2.0-dev_B2026) for the local-upload/delete probes and
// the beta folder (WALK_1.1.0-beta_B2026) for the JFrog chain;
// the beta folder's remote 发布说明.md must start corrupted
// (the c4 preset: hash zeroed in the stub state file).
const { launch, shot, log, check, done, login, api, BASE, OUT, STUB_STATE, LAYER_FUNC, enc } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
const DEV = 'WALK_1.2.0-dev_B2026';
const BETA = 'WALK_1.1.0-beta_B2026';
const PROBE = 'mainflow-probe.txt';
const STATUSES = ['可上传（重新检查已通过）', '需先清理远端', '失败（可重试）', '已停止（可续传）', '已上传到旧路径', '有多余文件', '待重传', '已上传', '未上传'];

async function layerState(page) {
  const st = await api(page, '/api/seal/layer-status', { path: FUNC_REL });
  return st.body && st.body.state;
}
async function sealLayer(page) {
  if ((await layerState(page)) === 'sealed') return;
  const r = await api(page, '/api/seal', { path: FUNC_REL });
  log('  seal:', r.status, r.text.slice(0, 120));
  if (r.body && r.body.task_id) {
    for (let i = 0; i < 90; i++) {
      const s = await api(page, '/api/seal/status', { task_id: r.body.task_id });
      if (s.body && (s.body.state === 'done' || s.body.state === 'failed')) { log('  seal task:', s.body.state); break; }
      await page.waitForTimeout(400);
    }
  }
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
async function cardStatus(page, name) {
  return page.evaluate(([n, statuses]) => {
    const art = [...document.querySelectorAll('.jrow')].find(a => {
      const h = a.querySelector('h3');
      return h && h.textContent === n;
    });
    if (!art) return null;
    const head = (art.querySelector('header') || art).innerText;
    return {
      blocked: art.classList.contains('is-blocked'),
      status: statuses.find(s => head.includes(s)) || '',
      hasRetry: !!art.querySelector('[data-retry]'),
      head: head.replace(/\n/g, ' ').slice(0, 160),
    };
  }, [name, STATUSES]);
}
function stubEdit(page, py) {
  if (!STUB_STATE) { log('  VR_STUB_STATE / VR_FIXTURE_DIR not set'); process.exit(2); }
  require('child_process').execSync('python3 -c "' + py + '"',
    { stdio: 'inherit', env: { ...process.env, VR_STUB_STATE: STUB_STATE } });
}

(async () => {
  log('== MAIN FLOW end-to-end ==');
  const { browser, page } = await launch();

  // ---- 1. anonymous browse ----
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  const anonText = await page.evaluate(() => document.body.innerText);
  check('MF anonymous browse renders the layer listing',
    !page.url().includes('/login') && anonText.includes(BETA), page.url());
  check('MF anonymous sees no upload input', await page.evaluate(() => !document.querySelector('#file-input')));
  await shot(page, 'mainflow-anon-browse');

  // ---- 2. login ----
  await login(page);

  // ---- 3. record fixture state; unseal for the local steps ----
  const wasSealed = (await layerState(page)) === 'sealed';
  log('  layer initially:', wasSealed ? 'sealed' : 'unsealed');
  await unsealLayer(page);
  check('MF layer unsealed for local steps', (await layerState(page)) !== 'sealed');

  // ---- 4. upload-queue enqueue via the drawer ----
  const devURL = BASE + LAYER_FUNC + '/' + enc(DEV);
  await page.goto(devURL, { waitUntil: 'networkidle' });
  await page.setInputFiles('#file-input', { name: PROBE, mimeType: 'text/plain', buffer: Buffer.from('main flow probe\n') });
  await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
  check('MF enqueue opens the upload drawer', true);
  // The drawer title always reads 上传队列 · N 项; completion
  // is the #ud-line3 summary (总进度 100% · 已完成 N/N).
  await page.waitForFunction(() => {
    const t = document.querySelector('#ud-line3');
    const m = t && t.innerText.match(/已完成 (\d+)\/(\d+)/);
    return (m && m[1] === m[2]) || document.querySelector('.toast');
  }, null, { timeout: 30000 }).catch(() => {});
  const drawerSum = await page.evaluate(() => (document.querySelector('#ud-line3') || {}).innerText || '');
  check('MF queued upload completes', /已完成 (\d+)\/\1/.test(drawerSum), drawerSum);
  await page.click('#ud-close').catch(() => {});
  await page.reload({ waitUntil: 'networkidle' });
  const listed = await page.evaluate(() => document.body.innerText);
  check('MF probe file listed after upload', listed.includes(PROBE));
  await shot(page, 'mainflow-enqueued');

  // ---- 5. seal the layer ----
  await sealLayer(page);
  check('MF layer sealed', (await layerState(page)) === 'sealed');

  // ---- 6. JFrog upload runs into the intercept ----
  const lp = await api(page, '/api/jfrog/plan', { path: FUNC_REL, light: true }); // H3：先取轻量计划 digest 再发起（0.8.2 UI p1 集成同步）
  const up = await api(page, '/api/jfrog/upload', { path: FUNC_REL, folders: [BETA], plan_digest: (lp.body || {}).plan_digest || '' });
  log('  upload task:', up.status, up.text.slice(0, 120));
  if (up.body && up.body.task_id) {
    for (let i = 0; i < 90; i++) {
      const s = await api(page, '/api/jfrog/status', { task_id: up.body.task_id });
      if (s.body && ['done', 'partial', 'failed', 'stopped', 'interrupted'].includes(s.body.state)) { log('  task state:', s.body.state); break; }
      await page.waitForTimeout(500);
    }
  }
  const latest = await api(page, '/api/jfrog/latest', { path: FUNC_REL });
  const fsBeta = ((latest.body || {}).folder_status || []).find(f => f.name === BETA);
  log('  latest beta:', JSON.stringify(fsBeta).slice(0, 220));
  check('MF upload sub-result is the intercept', !!fsBeta && (fsBeta.status === '需先清理远端' || !!fsBeta.blocked),
    fsBeta ? fsBeta.status : 'missing');

  // ---- 7. intercept card on the rendered page ----
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(1200);
  let card = await cardStatus(page, BETA);
  log('  card:', JSON.stringify(card));
  check('MF intercept card renders blocked', !!card && card.blocked && card.status === '需先清理远端',
    card ? card.head : 'no card');
  await shot(page, 'mainflow-blocked-card');

  // ---- 8. clean the stub remote (drop the corrupted entry) ----
  stubEdit(page, `
import json, os
p = os.environ['VR_STUB_STATE']
st = json.load(open(p))
gone = [k for k in list(st['files']) if k.endswith('/${BETA}/发布说明.md')]
for k in gone: del st['files'][k]
json.dump(st, open(p, 'w'), ensure_ascii=False)
print('removed corrupted remote entries:', gone)
`);

  // ---- 9. blocked card auto-rechecks and flips ----
  // No reloads: the in-page auto-recheck chain (30s) re-renders
  // itself; polling evaluate only observes.
  let flipped = null;
  for (let i = 0; i < 90; i++) {
    card = await cardStatus(page, BETA);
    if (card && card.status === '可上传（重新检查已通过）') { flipped = card; break; }
    await page.waitForTimeout(2000);
  }
  log('  card after auto-recheck:', JSON.stringify(flipped || card));
  check('MF auto-recheck flips the card to recheck-passed', !!flipped,
    flipped ? flipped.head : (card ? card.head : 'no card'));
  check('MF recheck-passed card carries the upload button', !!flipped && flipped.hasRetry);
  await shot(page, 'mainflow-recheck-passed');

  // ---- 10. re-upload from the card button ----
  await page.evaluate((n) => {
    const art = [...document.querySelectorAll('.jrow')].find(a => {
      const h = a.querySelector('h3');
      return h && h.textContent === n;
    });
    const btn = art && art.querySelector('[data-retry]');
    if (btn) btn.click();
  }, BETA);
  let uploaded = null;
  for (let i = 0; i < 60; i++) {
    await page.waitForTimeout(2000);
    card = await cardStatus(page, BETA);
    if (card && card.status === '已上传') { uploaded = card; break; }
  }
  log('  card after re-upload:', JSON.stringify(uploaded || card));
  check('MF re-upload from the card completes as 已上传', !!uploaded,
    uploaded ? uploaded.head : (card ? card.head : 'no card'));
  await shot(page, 'mainflow-uploaded');

  // ---- 11. unseal, then delete + undo from the toast ----
  await unsealLayer(page);
  await page.goto(devURL, { waitUntil: 'networkidle' });
  await page.locator(`[data-del-path$="${PROBE}"]`).click();
  await page.waitForSelector('.popover', { timeout: 5000 });
  await page.click('.popover [data-ok]');
  await page.waitForSelector('.toast', { timeout: 5000 });
  const toastText = await page.evaluate(() => document.querySelector('.toast').innerText);
  log('  toast:', toastText.replace(/\n/g, ' '));
  await page.click('.toast button:has-text("撤销")');
  await page.waitForTimeout(800);
  const backAgain = await page.evaluate((n) => document.body.innerText.includes(n), PROBE);
  check('MF undo restores the deleted file', backAgain);
  await shot(page, 'mainflow-delete-undo');

  // ---- 12. cleanup + restore the fixture state found on entry ----
  const del = await api(page, '/api/fs/delete', { path: FUNC_REL + '/' + DEV + '/' + PROBE });
  log('  cleanup probe delete:', del.status);
  stubEdit(page, `
import json, os
p = os.environ['VR_STUB_STATE']
st = json.load(open(p))
for k in list(st['files']):
    if k.endswith('/${BETA}/发布说明.md'): st['files'][k] = '0' * 64
json.dump(st, open(p, 'w'), ensure_ascii=False)
print('beta remote corruption preset restored')
`);
  if (wasSealed) { await sealLayer(page); log('  layer re-sealed to its entry state'); }
  check('MF fixture seal state restored', ((await layerState(page)) === 'sealed') === wasSealed);

  await browser.close();
  done('MAIN FLOW');
})().catch(e => { log('MAIN FLOW ERROR', e.message); process.exit(2); });
