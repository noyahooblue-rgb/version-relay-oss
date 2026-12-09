// P3 (0.8.2 UI batch, page 3): space page §5 — F4 multi-select
// cleanup, whole-batch refusal, per-item
// results, and the unfinished-upload capsule on the space shell.
// New gate script; uses common.js only; changes no existing file.
//
// Asserted:
//   - a batch whose preview `blockers` is non-empty renders greyed,
//     its checkbox disabled, every reason text shown verbatim
//   - ticking calls delete-preview with the ticked set; the bar's
//     readout (data-bytes) equals the preview's total_bytes /
//     used_bytes / used_after_bytes / quota_bytes exactly
//   - total_bytes counts deletable rows only
//   - 删除所选 re-previews, then the typed confirm (several →
//     「删除」) shows the C6 copy verbatim
//   - batch_blocked (a reservation opened between confirm and the
//     delete request): 「以下 N 项刚刚变为不可删除」 + path/reason,
//     nothing deleted; 「去掉这 N 项后继续删除其余」 runs a NEW
//     preview and a NEW typed confirm (input empty) — no delete is
//     sent before it; the retry carries only the rest
//   - results render one line per batch; no 「已删除 N 个」 text
//   - capsule: shown on /settings/space with the unfinished count,
//     click leads to the version-folder page #unfinished; hidden
//     when count is 0; not displayed at 390px
//   - space.js has no Chinese message-text matching (static)
//
// Fixture contract: needs VR_FIXTURE_DIR and the sysadmin fixture
// account (recalibrate). Creates a throw-away project 走查P3 with
// batches P3-A / P3-B / P3-C / P3-U directly in storage, then
// recalibrates. Leaves no reservation or upload session behind;
// restores the deleted P3-A from the trash, removes 走查P3 from
// disk and recalibrates again. Other fixture data is untouched;
// can run at any position in the suite order.
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const { launch, shot, log, check, done, login, api, BASE, STORAGE, enc } = require('./common');
const PROJ = '走查P3';
const A = PROJ + '/P3-A', B = PROJ + '/P3-B', Cb = PROJ + '/P3-C', U = PROJ + '/P3-U';
const SPACE = BASE + '/settings/space';

function mkBatch(rel, bytes) {
  const dir = path.join(STORAGE, rel, '功能版本', 'V1');
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'probe.bin'), Buffer.alloc(bytes, 0x70));
}
async function waitFor(page, fn, arg, ms = 10000) {
  return page.waitForFunction(fn, arg, { timeout: ms }).then(() => true).catch(() => false);
}
async function readout(page) {
  return page.evaluate(() => Object.fromEntries([...document.querySelectorAll('#cleanup-sum [data-field]')].map(e => [e.getAttribute('data-field'), e.getAttribute('data-bytes')])));
}
async function tick(page, rel) {
  const [resp] = await Promise.all([
    page.waitForResponse(r => r.url().endsWith('/api/space/delete-preview') && r.request().method() === 'POST'),
    page.click(`.batch-card[data-batch="${rel}"] .check`),
  ]);
  const body = await resp.json();
  await waitFor(page, (t) => { const e = document.querySelector('#cleanup-sum [data-field="total_bytes"]'); return e && e.getAttribute('data-bytes') === String(t); }, body.total_bytes);
  return body;
}
async function typeConfirm(page, text) {
  await page.waitForSelector('#vr-confirm-type');
  await page.fill('#vr-confirm-type', text);
  await page.click('.modal [data-act="ok"]');
}

(async () => {
  log('== P3 space page (§5 F4 / capsule) ==');
  if (!STORAGE) { log('  VR_FIXTURE_DIR is required'); process.exit(2); }
  const { browser, ctx, page } = await launch({ viewport: { width: 1280, height: 900 } });
  await login(page);
  await page.goto(SPACE, { waitUntil: 'networkidle' });
  const sessions = [];   // reservations to abort at the end
  let uploadId = '';

  // ---- setup: four probe batches ----
  mkBatch(A, 3 * 1024 * 1024);
  mkBatch(B, 2 * 1024 * 1024);
  mkBatch(Cb, 1024 * 1024);
  mkBatch(U, 1024);
  const cal = await api(page, '/api/space/recalibrate', {});
  check('setup: recalibrate (sysadmin fixture account)', cal.status === 200, cal.text.slice(0, 120));
  const st = await api(page, '/api/space/status', {});
  const listed = ((st.body || {}).batches || []).map(b => b.rel);
  check('setup: probe batches listed by space/status', [A, B, Cb, U].every(r => listed.includes(r)), JSON.stringify(listed.filter(r => r.startsWith(PROJ))));
  const rc = await api(page, '/api/space/reserve', { files: [{ target: Cb + '/功能版本/V1/held.bin', size: 16 }] });
  if (rc.body && rc.body.session_id) sessions.push(rc.body.session_id);
  check('setup: a live reservation blocks P3-C', rc.status === 200, rc.text.slice(0, 120));

  try {
    // ---- capsule on the space shell ----
    const data = Buffer.alloc(4096, 0x75);
    const sha = crypto.createHash('sha256').update(data).digest('hex');
    const init = await api(page, '/api/upload/init', { target: U + '/功能版本/V1/unfinished.bin', size: data.length, sha256: sha, space_session: '' });
    uploadId = (init.body || {}).upload_id || '';
    check('setup: an unfinished upload session exists', !!uploadId, init.text.slice(0, 120));
    const unf = ((await api(page, '/api/upload/unfinished', {})).body || {});
    await page.goto(SPACE, { waitUntil: 'networkidle' });
    const shown = await waitFor(page, () => { const b = document.getElementById('unfinished-pill'); return b && !b.hidden; });
    const pillText = await page.evaluate(() => (document.getElementById('unfinished-pill') || {}).innerText || '');
    check('capsule: 「有 N 个文件未传完」 with N = unfinished count', shown && pillText.trim() === `有 ${unf.count} 个文件未传完`, pillText + ' / ' + unf.count);
    await shot(page, 'p3-capsule');
    const narrow = await browser.newContext({ viewport: { width: 390, height: 844 }, storageState: await ctx.storageState() });
    const np = await narrow.newPage();
    await np.goto(SPACE, { waitUntil: 'networkidle' });
    await waitFor(np, () => !!document.getElementById('unfinished-pill'));
    check('capsule: not displayed at 390px', await np.evaluate(() => getComputedStyle(document.getElementById('unfinished-pill')).display) === 'none');
    await narrow.close();
    const newest = (unf.sessions || [])[0];
    await Promise.all([page.waitForNavigation({ waitUntil: 'networkidle' }), page.click('#unfinished-pill')]);
    // The navigation target does carry #unfinished (upload.js pill
    // handler), but the landing page consumes the hash on load —
    // opens the drawer, then strips it via history.replaceState
    // (§2 batch behavior) — so the durable, checkable outcome is:
    // the newest session's folder page + the drawer open.
    const wantPath = '/browse/' + String(newest.target).split('/').slice(0, 4).map(enc).join('/');
    await waitFor(page, () => { const d = document.getElementById('upload-drawer'); return d && !d.hidden; }).catch(() => {});
    const landedAt = await page.evaluate(() => ({ path: location.pathname, drawer: !document.getElementById('upload-drawer').hidden }));
    check('capsule click → version-folder page #unfinished of the newest session', landedAt.path.endsWith(wantPath) && landedAt.drawer, JSON.stringify(landedAt));
    await api(page, '/api/upload/abort', { upload_id: uploadId });
    uploadId = '';
    const unf2 = ((await api(page, '/api/upload/unfinished', {})).body || {});
    if (!unf2.count) {
      await page.goto(SPACE, { waitUntil: 'networkidle' });
      await page.waitForTimeout(400); // first poll answers on load; nothing to wait for when count is 0
      check('capsule: hidden when count is 0', await page.evaluate(() => document.getElementById('unfinished-pill').hidden));
    } else {
      log('  [info] other unfinished sessions exist on the fixture; hidden-state check skipped');
    }

    // ---- greyed row ----
    await page.goto(SPACE, { waitUntil: 'networkidle' });
    await waitFor(page, (r) => { const c = document.querySelector(`.batch-card[data-batch="${r}"]`); return c && c.classList.contains('is-blocked'); }, Cb);
    const pv = await api(page, '/api/space/delete-preview', { batches: [Cb] });
    const want3 = ((pv.body || {}).batches || [{}])[0].blockers || [];
    const g = await page.evaluate((r) => {
      const c = document.querySelector(`.batch-card[data-batch="${r}"]`);
      return { blocked: c.classList.contains('is-blocked'), dis: c.querySelector('.bsel').disabled, reasons: [...c.querySelectorAll('.blockers li')].map(li => li.innerText.trim()) };
    }, Cb);
    check('blocked batch: greyed + checkbox disabled', g.blocked && g.dis);
    check('blocked batch: every preview blocker text rendered verbatim', want3.length > 0 && JSON.stringify(g.reasons) === JSON.stringify(want3.map(b => b.text)), JSON.stringify(g.reasons));

    // ---- readout = preview fields ----
    const p1 = await tick(page, A);
    let ro = await readout(page);
    check('tick A: readout equals preview fields', ro.total_bytes == p1.total_bytes && ro.used_bytes == p1.used_bytes && ro.used_after_bytes == p1.used_after_bytes && (p1.quota_set ? ro.quota_bytes == p1.quota_bytes : ro.quota_bytes === ''), JSON.stringify(ro));
    const p2 = await tick(page, B);
    ro = await readout(page);
    check('tick B: readout follows the new preview', ro.total_bytes == p2.total_bytes && ro.used_after_bytes == p2.used_after_bytes, JSON.stringify(ro));
    const p3 = await api(page, '/api/space/delete-preview', { batches: [A, B, Cb] });
    const rows3 = (p3.body || {}).batches || [];
    const sizeOf = r => (rows3.find(x => x.rel === r) || {}).size_bytes;
    check('total_bytes counts deletable rows only (server)', p3.body.total_bytes === sizeOf(A) + sizeOf(B), p3.body.total_bytes);
    await shot(page, 'p3-selected');

    // ---- confirm → batch_blocked (B gets a reservation in between) ----
    const reqs = [];
    page.on('request', r => { if (/\/api\/space\/delete-(preview|batches)/.test(r.url())) reqs.push(r.url().replace(BASE, '') + ' ' + (r.postData() || '')); });
    let raced = false;
    await page.route('**/api/space/delete-batches', async (route) => {
      if (!raced) {
        raced = true;
        const rb = await api(page, '/api/space/reserve', { files: [{ target: B + '/功能版本/V1/race.bin', size: 16 }] });
        if (rb.body && rb.body.session_id) sessions.push(rb.body.session_id);
      }
      await route.continue();
    });
    await page.click('#btn-cleanup-go');
    await page.waitForSelector('#vr-confirm-type');
    const c1 = await page.evaluate(() => ({ label: document.querySelector('label[for="vr-confirm-type"]').textContent, cons: [...document.querySelectorAll('.modal .cons li')].map(l => l.innerText.trim()) }));
    check('S1412 multi confirm: 请输入「删除」以确认', c1.label === '请输入「删除」以确认', c1.label);
    check('C6 copy verbatim', /^删除后可释放上限额度 .+ GB；磁盘空间要清空回收区后才释放$/.test(c1.cons[0] || '') && c1.cons[1] === 'JFrog 上已上传的内容不受影响', JSON.stringify(c1.cons));
    await typeConfirm(page, '删除');
    const gotBB = await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind="batch_blocked"]'));
    const bb = await page.evaluate(() => { const c = document.querySelector('#delete-outcome [data-kind="batch_blocked"]'); return c && { h: c.querySelector('h3').textContent, rows: [...c.querySelectorAll('li')].map(li => li.getAttribute('data-rel')), btn: (c.querySelector('[data-drop-blocked]') || {}).textContent }; });
    check('batch_blocked: 「以下 1 项刚刚变为不可删除」 lists B', gotBB && bb.h.startsWith('以下 1 项刚刚变为不可删除') && JSON.stringify(bb.rows) === JSON.stringify([B]), JSON.stringify(bb));
    check('batch_blocked: 「去掉这 1 项后继续删除其余」 offered', !!bb && bb.btn === '去掉这 1 项后继续删除其余', bb && bb.btn);
    const after = ((await api(page, '/api/space/status', {})).body || {}).batches.map(b => b.rel);
    check('batch_blocked: nothing deleted (A and B still listed)', after.includes(A) && after.includes(B));
    await shot(page, 'p3-batch-blocked');
    await page.unroute('**/api/space/delete-batches');

    // ---- drop → NEW preview + NEW typed confirm ----
    reqs.length = 0;
    await page.click('[data-drop-blocked]');
    await page.waitForSelector('#vr-confirm-type');
    const c2 = await page.evaluate(() => ({ label: document.querySelector('label[for="vr-confirm-type"]').textContent, val: document.getElementById('vr-confirm-type').value, dis: document.querySelector('.modal [data-act="ok"]').disabled }));
    check('drop → a new preview of the rest was requested', reqs.some(r => r.startsWith('/api/space/delete-preview') && r.includes(A) && !r.includes(B)), reqs.join(' | '));
    check('drop → no delete before the new confirm', !reqs.some(r => r.startsWith('/api/space/delete-batches')));
    check('drop → fresh typed confirm (single → 「P3-A」, empty, disabled)', c2.label === '请输入「P3-A」以确认' && c2.val === '' && c2.dis, JSON.stringify(c2));
    await typeConfirm(page, 'P3-A');
    const gotRes = await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind="results"] li'));
    const res = await page.evaluate(() => [...document.querySelectorAll('#delete-outcome [data-kind="results"] li')].map(li => ({ rel: li.dataset.rel, ok: li.dataset.ok, t: li.innerText })));
    check('retry carried only the rest with its own confirm', reqs.some(r => r.startsWith('/api/space/delete-batches') && r.includes('"confirm":"P3-A"') && !r.includes('P3-B')), reqs.join(' | '));
    check('results: one line per batch (A → 已移入回收区)', gotRes && res.length === 1 && res[0].rel === A && res[0].ok === '1' && res[0].t.includes('已移入回收区'), JSON.stringify(res));
    check('no 「已删除 N 个」 roll-up', !/已删除\s*\d+\s*个/.test(await page.evaluate(() => document.body.innerText)));
    await shot(page, 'p3-results');

    // ---- static ----
    const src = await page.evaluate(async () => (await fetch('/static/space.js')).text());
    const bad = src.split('\n').filter(l => !l.trim().startsWith('//') && /(indexOf|includes|startsWith|endsWith|match|test|search)\(\s*["'`\/][^"'`]*[\u4e00-\u9fff]/.test(l));
    check('static: space.js has no Chinese message-text matching', bad.length === 0, bad.join(' || ').slice(0, 200));
  } finally {
    // ---- cleanup ----
    if (uploadId) await api(page, '/api/upload/abort', { upload_id: uploadId });
    for (const s of sessions) await api(page, '/api/space/reserve/abort', { session_id: s });
    const st2 = (await api(page, '/api/space/status', {})).body || {};
    for (const a of (st2.archives || []).filter(x => String(x.rel).startsWith(PROJ + '/'))) {
      const r = await api(page, '/api/trash/restore', { session: a.trash_session });
      log('  restore', a.rel, r.status);
    }
    fs.rmSync(path.join(STORAGE, PROJ), { recursive: true, force: true });
    await api(page, '/api/space/recalibrate', {});
    const st3 = (await api(page, '/api/space/status', {})).body || {};
    check('cleanup: no probe batch left, no reservation held by the probes', !(st3.batches || []).some(b => String(b.rel).startsWith(PROJ + '/')));
  }
  await browser.close();
  done('P3 space');
})().catch(e => { log('P3 ERROR', e.message); process.exit(2); });
