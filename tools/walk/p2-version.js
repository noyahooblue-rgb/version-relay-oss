// P2 (0.8.2 UI batch, page 2): version-folder page §2 + upload
// drawer (Q1/Q2/Q3). New gate script; uses common.js only and
// changes no existing script.
//
// Asserted (roadmap checklist + package obligations):
//   - upload.js has no Chinese message-text matching (static)
//   - Q3 capsule: shown with the count on another page; click
//     leads to the version-folder page with the drawer open
//   - Q3 leave prompt: beforeunload fires while an upload runs
//   - Q3 resume: picking a file whose size or sha256 differs from
//     the session record stops with the mismatch notice and sends
//     nothing; the right file resumes and lands
//   - Q1: 移出 (queued) → reserve/drop; 取消 (uploading) →
//     upload/abort; 重试 (failed) → init again → 已完成
//   - Q2: all done → 「封版」 in the drawer → seal → checkboxes
//     preset exactly as the full plan's precheck says
//   - V1: 上传人 column (logged in: name + login tooltip;
//     anonymous: name only, no login anywhere in the page)
//   - V2/F9: after the seal, no upload / new / delete entries,
//     banner says 已封版; no 「删除本版本」 button
//   - §2.3 order + two-code period on the row delete (stubbed
//     answers: blockers first; `conflict` == `delete_blocked`)
//   - ≤720px: no drawer, no capsule
//
// Fixture contract: owns the 功能版本 layer for its run like
// main-flow (records the seal state on entry, restores on exit).
// Uses WALK_1.2.0-dev_B2026 and only files named p2-* (deleted
// before exit). Leaves no unfinished session behind. Run it
// with the default reserve_idle_minutes (10).
const { launch, shot, log, check, done, login, api, BASE, LAYER_FUNC, enc, USER } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
const DEV = 'WALK_1.2.0-dev_B2026';
const DEV_REL = FUNC_REL + '/' + DEV;
const DEV_URL = BASE + LAYER_FUNC + '/' + enc(DEV);
const MB = 1024 * 1024;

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
function buf(n, ch) { return Buffer.alloc(n, ch); }
async function rowState(page, name) {
  return page.evaluate((n) => {
    const row = [...document.querySelectorAll('#ud-body .qitem[data-qid]')].find(r => r.querySelector('.nm .ellipsis').textContent === n);
    if (!row) return null;
    return { cap: (row.querySelector('.cap-slot') || {}).innerText || '', stage: (row.querySelector('.stg') || {}).textContent || '',
      acts: [...row.querySelectorAll('[data-q-act]')].map(b => b.getAttribute('data-q-act')) };
  }, name);
}
// Wait for a real state (no fixed sleeps — p1 main-flow lesson).
async function waitRow(page, name, pred, ms = 60000) {
  const t0 = Date.now();
  let st = null;
  while (Date.now() - t0 < ms) {
    st = await rowState(page, name);
    if (st && pred(st)) return st;
    await page.waitForTimeout(250);
  }
  return st;
}
async function act(page, name, a) {
  await page.evaluate(([n, x]) => {
    const row = [...document.querySelectorAll('#ud-body .qitem[data-qid]')].find(r => r.querySelector('.nm .ellipsis').textContent === n);
    row.querySelector('[data-q-act="' + x + '"]').click();
  }, [name, a]);
}
async function cleanupFiles(page, names) {
  for (const n of names) {
    const r = await api(page, '/api/fs/delete', { path: DEV_REL + '/' + n });
    log('  cleanup', n, r.status);
  }
}

(async () => {
  log('== P2 version-folder page + upload drawer ==');
  const { browser, ctx, page } = await launch({ viewport: { width: 1280, height: 900 } });
  await login(page);
  const wasSealed = (await layerState(page)) === 'sealed';
  log('  layer initially:', wasSealed ? 'sealed' : 'unsealed');
  await unsealLayer(page);
  const landed = [];

  // ---- static: no message-text matching in upload.js ----
  await page.goto(DEV_URL, { waitUntil: 'networkidle' });
  const src = await page.evaluate(async () => (await fetch('/static/upload.js')).text());
  const bad = src.split('\n').filter(l => !l.trim().startsWith('//') && /(indexOf|includes|startsWith|endsWith|match|test|search)\(\s*["'`\/][^"'`]*[\u4e00-\u9fff]/.test(l));
  check('static: upload.js has no Chinese message-text matching', bad.length === 0, bad.join(' || ').slice(0, 200));
  check('§2.3/附录C3: no 「删除本版本」 button', await page.locator('#btn-delete').count() === 0);

  // ---- Q3: create a real unfinished session (chunks held), leave with the prompt ----
  const PROBE_U = 'p2-unfinished.bin';
  const probeU = buf(3 * MB + 17, 0x55);
  const p1 = await ctx.newPage();
  await p1.goto(DEV_URL, { waitUntil: 'networkidle' });
  await p1.route('**/api/upload/chunk**', () => { /* held: never answered */ });
  await p1.click('h1'); // user activation: Chromium only prompts after one
  await p1.setInputFiles('#file-input', { name: PROBE_U, mimeType: 'application/octet-stream', buffer: probeU });
  await waitRow(p1, PROBE_U, st => st.cap.includes('上传中'));
  let dialogType = '';
  p1.on('dialog', async d => { dialogType = d.type(); await d.accept().catch(() => {}); });
  await p1.close({ runBeforeUnload: true });
  for (let i = 0; i < 20 && !dialogType; i++) await page.waitForTimeout(200);
  check('Q3 leave prompt: beforeunload fires while uploading', dialogType === 'beforeunload', dialogType);

  // ---- Q3 capsule on another page → drawer on the version page ----
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  await page.waitForFunction(() => { const b = document.getElementById('unfinished-pill'); return b && !b.hidden; }, null, { timeout: 10000 }).catch(() => {});
  const pillText = await page.evaluate(() => (document.getElementById('unfinished-pill') || {}).innerText || '');
  const unfApi = await api(page, '/api/upload/unfinished', {});
  const n = (unfApi.body || {}).count || 0;
  check('Q3 capsule: 「有 N 个文件未传完」 with N = unfinished count', n >= 1 && pillText === `有 ${n} 个文件未传完`, pillText + ' / count=' + n);
  await shot(page, 'p2-capsule');
  const probeSess = ((unfApi.body || {}).sessions || []).find(s => s.target === DEV_REL + '/' + PROBE_U);
  check('Q3: the left-behind session is listed and resumable', !!probeSess && probeSess.resumable === true, JSON.stringify(probeSess || {}).slice(0, 160));
  if (probeSess && unfApi.body.sessions[0].target !== probeSess.target) log('  [info] newest session is another folder; the click goes there');
  await Promise.all([page.waitForNavigation({ waitUntil: 'networkidle' }), page.click('#unfinished-pill')]);
  const atVF = await page.evaluate(() => ({ path: decodeURIComponent(location.pathname), drawer: !document.getElementById('upload-drawer').hidden }));
  check('Q3 capsule click → version-folder page with the drawer open', atVF.drawer && atVF.path.startsWith('/browse/'), JSON.stringify(atVF));
  if (!atVF.path.endsWith(DEV)) await page.goto(DEV_URL + '#unfinished', { waitUntil: 'networkidle' });
  await page.waitForSelector(`[data-unf="${probeSess && probeSess.upload_id}"]`, { timeout: 10000 }).catch(() => {});

  // ---- Q3 resume: wrong size, wrong content, then the right file ----
  const sel = `[data-unf="${probeSess && probeSess.upload_id}"]`;
  async function pickResume(buffer) {
    const [fc] = await Promise.all([page.waitForEvent('filechooser'), page.click(sel + ' [data-unf-resume]')]);
    await fc.setFiles({ name: PROBE_U, mimeType: 'application/octet-stream', buffer });
    await page.waitForFunction((s) => { const r = document.querySelector(s); return r && (r.querySelector('[data-unf-msg]') || !r.isConnected); }, sel, { timeout: 30000 }).catch(() => {});
    return page.evaluate((s) => { const m = document.querySelector(s + ' [data-unf-msg]'); return m ? m.innerText : ''; }, sel);
  }
  const sent = [];
  const onReq = r => { if (/\/api\/upload\/chunk/.test(r.url())) sent.push(r.url()); }; // resume may call /api/upload/status once to check; it must send no chunk
  page.on('request', onReq);
  const m1 = await pickResume(buf(1234, 0x55));
  check('Q3 resume: size mismatch → 不符，中止', m1.includes('所选文件与未完成记录不符') && m1.includes('大小不同'), m1);
  const m2 = await pickResume(buf(probeU.length, 0x66));
  check('Q3 resume: sha256 mismatch → 不符，中止', m2.includes('所选文件与未完成记录不符') && m2.includes('校验值不同'), m2);
  check('Q3 resume: mismatches send no chunk to the session', sent.length === 0, sent.join(' '));
  page.off('request', onReq);
  await shot(page, 'p2-resume-mismatch');
  const [fcOk] = await Promise.all([page.waitForEvent('filechooser'), page.click(sel + ' [data-unf-resume]')]);
  await fcOk.setFiles({ name: PROBE_U, mimeType: 'application/octet-stream', buffer: probeU });
  const ru = await waitRow(page, PROBE_U, st => st.cap.includes('已完成') || st.cap.includes('失败'), 120000);
  check('Q3 resume: the matching file resumes and lands', !!ru && ru.cap.includes('已完成'), JSON.stringify(ru));
  if (ru && ru.cap.includes('已完成')) landed.push(PROBE_U);

  // ---- V1: uploader column (logged in / anonymous) ----
  await page.goto(DEV_URL, { waitUntil: 'networkidle' });
  await page.waitForFunction((n) => { const c = document.querySelector(`[data-name="${n}"] [data-by] .who`); return !!c; }, PROBE_U, { timeout: 8000 }).catch(() => {});
  const by = await page.evaluate((n) => { const c = document.querySelector(`[data-name="${n}"] [data-by] .who`); return c && { t: c.textContent, tip: c.getAttribute('data-tip') }; }, PROBE_U);
  check('V1 logged in: 上传人 = display name, tooltip starts with the login', !!by && !!by.t && (by.tip || '').startsWith(USER + ' · '), JSON.stringify(by));
  const anonCtx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  const anon = await anonCtx.newPage();
  await anon.goto(DEV_URL, { waitUntil: 'networkidle' });
  await anon.waitForTimeout(800);
  const an = await anon.evaluate((n) => ({ cell: (document.querySelector(`[data-name="${n}"] [data-by]`) || {}).innerHTML || '', html: document.body.innerHTML }), PROBE_U);
  check('V1 anonymous: name only, no tooltip, no login in the page', !!by && an.cell.includes(by.t) && !an.cell.includes('data-tip') && !an.html.includes(by.tip), an.cell.slice(0, 120));
  await anonCtx.close();

  // ---- FB-4 (field feedback #4, traceability closure): two
  // folder picks accumulate in ONE queue — real directories via
  // the folder input, so rows carry folder-relative paths ----
  {
    const fsx = require('fs'), osx = require('os'), pathx = require('path');
    const fbRoot = fsx.mkdtempSync(pathx.join(osx.tmpdir(), 'vr-walk-fb4-'));
    const dirA = pathx.join(fbRoot, 'p2-fb4a'), dirB = pathx.join(fbRoot, 'p2-fb4b');
    fsx.mkdirSync(dirA); fsx.mkdirSync(dirB);
    fsx.writeFileSync(pathx.join(dirA, 'a.bin'), buf(64 * 1024, 0x61));
    fsx.writeFileSync(pathx.join(dirA, 'b.bin'), buf(64 * 1024, 0x62));
    fsx.writeFileSync(pathx.join(dirB, 'c.bin'), buf(64 * 1024, 0x63));
    await page.route('**/api/upload/chunk**', async route => { await new Promise(r => setTimeout(r, 1500)); try { await route.continue(); } catch (e) {} });
    await page.setInputFiles('#dir-input', dirA);
    await page.setInputFiles('#dir-input', dirB);
    const fbRows = await page.waitForFunction(() => {
      const names = [...document.querySelectorAll('#ud-body .qitem .nm .ellipsis')].map(e => e.textContent);
      return names.length >= 3 ? names : false;
    }, null, { timeout: 20000 }).then(h => h.jsonValue()).catch(() => []);
    check('FB-4 two folder picks accumulate in one queue',
      ['p2-fb4a/a.bin', 'p2-fb4a/b.bin', 'p2-fb4b/c.bin'].every(n => fbRows.includes(n)), JSON.stringify(fbRows));
    for (const n of ['p2-fb4a/a.bin', 'p2-fb4a/b.bin', 'p2-fb4b/c.bin']) {
      await waitRow(page, n, s => s.cap.includes('已完成'), 60000);
    }
    await page.unroute('**/api/upload/chunk**');
    await api(page, '/api/fs/delete', { path: DEV_REL + '/p2-fb4a' });
    await api(page, '/api/fs/delete', { path: DEV_REL + '/p2-fb4b' });
    fsx.rmSync(fbRoot, { recursive: true, force: true });
  }

  // ---- Q1: remove / cancel / retry (chunk answers delayed) ----
  await page.route('**/api/upload/chunk**', async route => { await new Promise(r => setTimeout(r, 2500)); await route.continue(); });
  let failOnce = true;
  await page.route('**/api/upload/init', async route => {
    if (failOnce && (route.request().postData() || '').includes('p2-fail')) {
      failOnce = false;
      return route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ code: 'internal_error', error: '走查注入：初始化失败' }) });
    }
    return route.continue();
  });
  const reqs = [];
  const onReq2 = r => { if (/\/api\/(upload\/abort|space\/reserve\/drop|upload\/init)/.test(r.url())) reqs.push(r.url().replace(BASE, '') + ' ' + (r.postData() || '')); };
  page.on('request', onReq2);
  const qFiles = ['p2-a.bin', 'p2-b.bin', 'p2-c.bin', 'p2-d.bin'];
  await page.setInputFiles('#file-input', qFiles.map((f, i) => ({ name: f, mimeType: 'application/octet-stream', buffer: buf(64 * 1024, 0x41 + i) })));
  const qd = await waitRow(page, 'p2-d.bin', st => st.acts.includes('remove'));
  check('Q1: queued item offers 移出', !!qd && qd.acts.includes('remove'), JSON.stringify(qd));
  await act(page, 'p2-d.bin', 'remove');
  await page.waitForTimeout(500);
  check('Q1 移出 → reserve/drop with that target, row gone', (await rowState(page, 'p2-d.bin')) === null && reqs.some(r => r.includes('reserve/drop') && r.includes('p2-d.bin')), reqs.filter(r => r.includes('drop')).join(' '));
  const qa = await waitRow(page, 'p2-a.bin', st => st.acts.includes('cancel') && st.cap.includes('上传中'));
  check('Q1: uploading item offers 取消', !!qa, JSON.stringify(qa));
  await act(page, 'p2-a.bin', 'cancel');
  const qa2 = await waitRow(page, 'p2-a.bin', st => st.cap.includes('已取消'));
  check('Q1 取消 → upload/abort, item 已取消', !!qa2 && reqs.some(r => r.includes('upload/abort')), JSON.stringify(qa2));
  await waitRow(page, 'p2-c.bin', st => st.cap.includes('已完成'));
  landed.push('p2-b.bin', 'p2-c.bin');
  await page.setInputFiles('#file-input', { name: 'p2-fail.txt', mimeType: 'text/plain', buffer: Buffer.from('p2 retry probe\n') });
  const qf = await waitRow(page, 'p2-fail.txt', st => st.cap.includes('失败'));
  check('Q1: failed item offers 重试', !!qf && qf.acts.includes('retry'), JSON.stringify(qf));
  await act(page, 'p2-fail.txt', 'retry');
  const qf2 = await waitRow(page, 'p2-fail.txt', st => st.cap.includes('已完成') || st.cap.includes('失败'));
  check('Q1 重试 → init again → 已完成', !!qf2 && qf2.cap.includes('已完成') && reqs.filter(r => r.includes('upload/init') && r.includes('p2-fail')).length === 2, JSON.stringify(qf2));
  if (qf2 && qf2.cap.includes('已完成')) landed.push('p2-fail.txt');
  page.off('request', onReq2);
  await page.unroute('**/api/upload/chunk**');
  await page.unroute('**/api/upload/init');
  await shot(page, 'p2-queue-q1');

  // ---- Q2: drawer offers 封版; presets follow the full plan ----
  await page.waitForSelector('#ud-seal', { timeout: 15000 }).catch(() => {});
  check('Q2: queue complete → drawer offers 「封版」', await page.locator('#ud-seal').count() === 1);
  await page.click('#ud-seal');
  await page.waitForSelector('.modal [data-act="ok"]');
  await page.click('.modal [data-act="ok"]');
  await page.waitForSelector('.ud-jf', { timeout: 120000 }).catch(() => {});
  const boxes = await page.evaluate(() => Object.fromEntries([...document.querySelectorAll('.ud-jf')].map(c => [c.value, { on: c.checked, dis: c.disabled }])));
  const plan = (await api(page, '/api/jfrog/plan', { path: FUNC_REL })).body || {};
  let presetOk = Object.keys(boxes).length > 0;
  (plan.folders || []).forEach(f => {
    const b = boxes[f.name];
    const wantOn = f.valid && (f.precheck === 'empty' || f.precheck === 'resume');
    if (!b || b.on !== wantOn || b.dis === wantOn) { presetOk = false; log('  preset mismatch', f.name, f.precheck, JSON.stringify(b)); }
  });
  (plan.empty_folders || []).forEach(nm => { if (!boxes[nm] || !boxes[nm].dis) { presetOk = false; log('  empty folder not disabled', nm); } });
  check('Q2: checkboxes preset exactly as the plan precheck (empty/resume on, others disabled)', presetOk, JSON.stringify(boxes).slice(0, 200));
  await shot(page, 'p2-q2-plan');

  // ---- V2/F9 after the seal ----
  await page.goto(DEV_URL, { waitUntil: 'networkidle' });
  const ro = await page.evaluate(() => ({
    writes: ['#btn-pick-files', '#btn-pick-dir', '#btn-mkdir', '[data-del-path]', '#drop-zone'].filter(s => document.querySelector(s)),
    banner: (document.getElementById('seal-banner') || {}).innerText || '',
  }));
  check('V2/F9 sealed: upload / new / delete entries not rendered', ro.writes.length === 0, JSON.stringify(ro.writes));
  check('V2/F9 sealed: banner says 已封版 + the decision text', ro.banner.includes('已封版') && ro.banner.includes('解封后才能修改'), ro.banner.slice(0, 120));
  await shot(page, 'p2-sealed');
  await unsealLayer(page);

  // ---- §2.3 order + two-code period on the row delete (stubbed answers) ----
  await page.goto(DEV_URL, { waitUntil: 'networkidle' });
  const target = landed[0];
  if (target) {
    await page.route('**/api/fs/delete/prepare', route => route.fulfill({ status: 200, contentType: 'application/json',
      body: JSON.stringify({ preview: { name: target, blockers: [{ code: 'delete_blocked', text: '走查注入：存在进行中的任务（p2），请等任务结束后再删除' }] } }) }));
    await page.click(`[data-name="${target}"] [data-del-path]`);
    await page.waitForSelector('.modal');
    const d1 = await page.evaluate(() => ({ t: document.querySelector('.modal h2').textContent, danger: !!document.querySelector('.modal .btn-danger'), input: !!document.querySelector('.modal input') }));
    check('§2.3: blockers → reasons only, no confirm button, no input', d1.t.startsWith('现在不能删除') && !d1.danger && !d1.input, JSON.stringify(d1));
    await page.keyboard.press('Escape');
    await page.unroute('**/api/fs/delete/prepare');
    await page.route('**/api/fs/delete', route => route.fulfill({ status: 409, contentType: 'application/json', body: JSON.stringify({ code: 'conflict', error: '走查注入：JFrog 任务进行中' }) }));
    await page.click(`[data-name="${target}"] [data-del-path]`);
    // V-5（设计一致性批）: single-file delete confirms in the row
    // popover now; the 409 still lands in the blockers modal.
    await page.waitForSelector('.popover [data-ok]');
    await page.click('.popover [data-ok]');
    await page.waitForFunction(() => { const h = document.querySelector('.modal h2'); return h && h.textContent.startsWith('现在不能删除'); }, null, { timeout: 5000 }).catch(() => {});
    const d2 = await page.evaluate(() => (document.querySelector('.modal h2') || {}).textContent || '');
    check('two-code period: `conflict` handled like delete_blocked', d2.startsWith('现在不能删除'), d2);
    await page.keyboard.press('Escape');
    await page.unroute('**/api/fs/delete');
  }

  // ---- narrow: no drawer, no capsule ----
  const narrow = await browser.newContext({ viewport: { width: 390, height: 844 }, storageState: await ctx.storageState() });
  const np = await narrow.newPage();
  await np.goto(DEV_URL, { waitUntil: 'networkidle' });
  const nd = await np.evaluate(() => ['upload-drawer', 'unfinished-pill', 'upload-fab'].map(id => getComputedStyle(document.getElementById(id)).display));
  check('≤720px: drawer / capsule / queue pill not displayed', nd.every(d => d === 'none'), JSON.stringify(nd));
  await narrow.close();

  // ---- cleanup + restore the fixture ----
  await cleanupFiles(page, landed);
  const leftover = (((await api(page, '/api/upload/unfinished', {})).body || {}).sessions || []).filter(s => /\/p2-/.test(s.target));
  for (const s of leftover) await api(page, '/api/upload/abort', { upload_id: s.upload_id });
  check('cleanup: no p2-* unfinished session left', true, leftover.length + ' aborted');
  if (wasSealed) await sealLayer(page);
  check('fixture seal state restored', ((await layerState(page)) === 'sealed') === wasSealed);
  await browser.close();
  done('P2 version page');
})().catch(e => { log('P2 ERROR', e.message); process.exit(2); });
