// G1 (0.8.2 UI batch, group 1): browse page §3 (levels 0–2 + the
// publish page's 「删除本层」) and the audit page §8. New gate
// script; uses common.js only and changes no existing script.
//
// Asserted:
//   B1  a project page renders one batch card per batch and, inside
//       each, one type-layer row per layer of POST /api/space/status
//       (name, seal capsule text, 「JFrog：<jfrog_summary>」); a row
//       links to that type layer's page; the batch page's type cards
//       carry the same seal state; anonymous: no type rows and no
//       delete entry
//   G1-3 project delete (level 1): a blocked project (live
//       reservation) → POST /api/space/delete-preview first, the
//       blockers shown one per line verbatim, NO dialog, no delete
//       request; a deletable project → typed confirm 「请输入「名」
//       以确认」 + copy button + live 「与「名」不一致」, then
//       POST /api/space/delete-project {path, confirm}, a per-item
//       result line, the card gone
//   §3.2 batch delete (level 2): blocked batch → reasons, no dialog;
//       a reservation opened between confirm and delete →
//       batch_blocked card, nothing deleted; type-layer delete
//       (level 3) from the batch page → result line
//   G1-4 R10 publish page 「更多 → 删除本层」: preview first; blocked →
//       reasons, no dialog, no delete-layer request; deletable →
//       typed confirm → result card → back to the batch page
//   G1-6 a dialog opened from 「更多」 hands focus back to #btn-more
//   G1-2 History (§0.5 items 4–6) on the sealed 功能版本 layer, with
//       a synthetic History row injected into jfrog/latest that also
//       looks blocked (worst case): ① 「复制给 JFrog 管理员」 text
//       has no History path; ② the auto recheck sends no request for
//       a History folder, and a folder_not_in_manifest refusal shows
//       no error toast / error line; ③ the Hero count equals
//       layer-status folders, not the folder_status row count
//   §8  audit page: default load sends no from/to (server default 7
//       days) and page 1; rows = entries, newest first; user / action
//       filters reach the request; 下一页 re-sends the applied query
//       with page 2 (when truncated); 「最近 90 天」 is accepted; a
//       120-day custom range shows the server's
//       audit_range_too_long text + detail verbatim; legacy rows show
//       「旧格式」 + raw; markup in log fields renders as text; a 403
//       leaves an explanation, not a blank table
//   static: browse.js / audit.js / seal.js / jfrog.js have no Chinese
//       message-text matching; audit.js never assigns innerHTML
//
// Fixture contract: needs VR_FIXTURE_DIR and the SYSADMIN fixture
// account (recalibrate, audit list). Creates throw-away projects
// 走查G1 (batches G1-A / G1-B), 走查G1X and 走查G1B directly in
// storage and recalibrates; G1-2 needs the 功能版本 layer SEALED
// (run after c4, like p1-publish — the injected History row needs
// no real History folder). Leaves no reservation behind; restores
// every deleted probe from the trash, removes the probe projects
// from disk and recalibrates again. The audit page shell
// (GET /admin/audit) must be registered. Other fixture data is
// untouched; can run at any position after c4.
const fs = require('fs');
const path = require('path');
const { launch, shot, log, check, done, login, api, BASE, STORAGE, LAYER_FUNC, enc } = require('./common');
const P = '走查G1', PX = '走查G1X', PB = '走查G1B';
const A = P + '/G1-A', B = P + '/G1-B';
const FUNC_REL = '走查项目/B2026/功能版本';
const href = rel => '/browse/' + rel.split('/').map(enc).join('/');

function mkLayer(rel) {
  const dir = path.join(STORAGE, rel, 'V1');
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'probe.bin'), Buffer.alloc(16, 0x67));
}
async function waitFor(page, fn, arg, ms = 10000) {
  return page.waitForFunction(fn, arg, { timeout: ms }).then(() => true).catch(() => false);
}
function watchRequests(page, re) {
  const reqs = [];
  page.on('request', r => { if (re.test(r.url())) reqs.push(r.url().replace(BASE, '') + ' ' + (r.postData() || '')); });
  return reqs;
}
async function outcome(page) {
  return page.evaluate(() => {
    const c = document.querySelector('#delete-outcome [data-kind]');
    return c && { kind: c.getAttribute('data-kind'), h: c.querySelector('h3').textContent,
      rows: [...c.querySelectorAll('li')].map(li => ({ rel: li.dataset.rel || '', ok: li.dataset.ok || '', code: li.dataset.code || '', t: li.innerText.trim() })) };
  });
}
async function reserve(page, target, sessions) {
  const r = await api(page, '/api/space/reserve', { files: [{ target, size: 16 }] });
  if (r.body && r.body.session_id) sessions.push(r.body.session_id);
  return r;
}
async function release(page, sessions) {
  while (sessions.length) await api(page, '/api/space/reserve/abort', { session_id: sessions.pop() });
}
async function typed(page, text) {
  await page.waitForSelector('#vr-confirm-type');
  await page.fill('#vr-confirm-type', text);
  await page.click('.modal [data-act="ok"]');
}

(async () => {
  log('== G1 browse levels + audit (§3 / §8) ==');
  if (!STORAGE) { log('  VR_FIXTURE_DIR is required'); process.exit(2); }
  const { browser, ctx, page } = await launch({ viewport: { width: 1280, height: 900 } });
  await login(page);
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  const sessions = [];

  mkLayer(A + '/功能版本');
  mkLayer(A + '/正式版本');
  mkLayer(B + '/功能版本');
  mkLayer(PX + '/X1/功能版本');
  mkLayer(PB + '/B1/功能版本');
  const cal = await api(page, '/api/space/recalibrate', {});
  check('setup: recalibrate (sysadmin fixture account)', cal.status === 200, cal.text.slice(0, 120));

  try {
    // ---------- B1: project page = batch cards with type-layer rows ----------
    const st = (await api(page, '/api/space/status', {})).body || {};
    const mine = (st.batches || []).filter(b => b.project === P);
    await page.goto(BASE + href(P), { waitUntil: 'networkidle' });
    await waitFor(page, () => !document.querySelector('[data-types-for] .skel'));
    const cards = await page.evaluate(() => [...document.querySelectorAll('#br-cards .br-batch')].map(c => ({
      rel: c.dataset.rel,
      rows: [...c.querySelectorAll('.type-row')].map(r => ({ rel: r.dataset.layer, href: r.getAttribute('href'),
        name: r.querySelector('.name').textContent, cap: r.querySelector('.cap').textContent.trim(),
        tone: r.querySelector('.cap').dataset.tone, sub: (r.querySelector('.sub') || {}).textContent || '' })),
    })));
    log('  cards:', JSON.stringify(cards).slice(0, 400));
    const SEAL = { sealed: '已封版', unsealed: '未封版', sealing: '封版中', abnormal: '封版异常' };
    check('B1 one batch card per batch of space/status', JSON.stringify(cards.map(c => c.rel).sort()) === JSON.stringify(mine.map(b => b.rel).sort()));
    check('B1 one type row per layer: name, seal capsule, version count/size sub, link to the layer page',
      mine.length > 0 && mine.every(b => {
        const c = cards.find(x => x.rel === b.rel);
        return c && c.rows.length === (b.layers || []).length && (b.layers || []).every(l => {
          const r = c.rows.find(x => x.rel === l.rel);
          return r && r.name === l.name && r.cap === SEAL[l.seal_state || 'unsealed'] && r.href === href(l.rel) &&
            /^\d+ 个版本/.test(r.sub);
        });
      }), JSON.stringify(mine).slice(0, 300));
    await shot(page, 'g1-project');
    await Promise.all([page.waitForNavigation({ waitUntil: 'networkidle' }), page.click(`.type-row[data-layer="${A}/功能版本"]`)]);
    check('B1 a type row opens that type layer\'s page', decodeURIComponent(new URL(page.url()).pathname) === '/browse/' + A + '/功能版本', page.url());
    // Also verify JFrog status capsule on a type-layer row with active JFrog status (走查项目/B2026/功能版本).
    await page.goto(BASE + href('走查项目'), { waitUntil: 'networkidle' });
    await waitFor(page, () => document.querySelectorAll(`.type-row[data-layer="${FUNC_REL}"] .br-caps .cap`).length >= 2, null, 8000);
    const jfCaps = await page.evaluate((rel) => [...document.querySelectorAll(`.type-row[data-layer="${rel}"] .br-caps .cap`)].map(c => c.textContent.trim()), FUNC_REL);
    check('B1 type row renders JFrog status capsule alongside seal capsule', jfCaps.some(t => t.includes('已封版')) && jfCaps.some(t => t.includes('JFrog')), JSON.stringify(jfCaps));
    await page.goto(BASE + href(A), { waitUntil: 'networkidle' });
    const layersA = (mine.find(b => b.rel === A) || {}).layers || [];
    await waitFor(page, (n) => document.querySelectorAll('#br-cards .br-type .br-seal .cap').length >= n, layersA.length);
    const tcards = await page.evaluate(() => [...document.querySelectorAll('#br-cards .br-type')].map(c => ({ rel: c.dataset.rel, cap: (c.querySelector('.br-seal .cap') || {}).textContent })));
    check('level 2: type cards carry the seal state of space/status', layersA.length > 0 && layersA.every(l => (tcards.find(t => t.rel === l.rel) || {}).cap === SEAL[l.seal_state || 'unsealed']), JSON.stringify(tcards));
    {
      const anon = await browser.newContext({ viewport: { width: 1280, height: 900 } });
      const ap = await anon.newPage();
      await ap.goto(BASE + href(P), { waitUntil: 'networkidle' });
      const a = await ap.evaluate(() => ({ cards: document.querySelectorAll('#br-cards [data-card]').length, rows: document.querySelectorAll('.type-row').length, del: document.querySelectorAll('[data-space-del], [data-del-path]').length }));
      check('anonymous level 1: cards render, no type rows, no delete entry', a.cards > 0 && a.rows === 0 && a.del === 0, JSON.stringify(a));
      await anon.close();
    }

    // ---------- G1-3: project delete (level 1) ----------
    await reserve(page, PB + '/B1/功能版本/V1/held.bin', sessions);
    await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
    let reqs = watchRequests(page, /\/api\/space\/delete-/);
    await page.click(`[data-space-del="project"][data-del-rel="${PB}"]`);
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind]'));
    const pv = ((await api(page, '/api/space/delete-preview', { batches: [PB] })).body || {}).batches || [];
    const wantPB = ((pv[0] || {}).blockers || []).map(b => b.text);
    let o = await outcome(page);
    check('project blocked: preview first, reasons verbatim, one per line', !!o && o.kind === 'project_blocked' && wantPB.length > 0 && JSON.stringify(o.rows.map(r => r.t)) === JSON.stringify(wantPB), JSON.stringify(o));
    check('project blocked: no dialog, no delete-project request', (await page.locator('.modal').count()) === 0 && !reqs.some(r => r.includes('delete-project')) && reqs[0] && reqs[0].includes('delete-preview'), reqs.join(' | '));
    await release(page, sessions);
    reqs.length = 0;
    await page.click(`[data-space-del="project"][data-del-rel="${PX}"]`);
    await page.waitForSelector('#vr-confirm-type');
    const dlg = await page.evaluate(() => ({ label: document.querySelector('label[for="vr-confirm-type"]').textContent, copy: !!document.querySelector('.modal [data-copy]'),
      cons: [...document.querySelectorAll('.modal .cons li')].map(l => l.innerText.trim()), focus: (document.activeElement || {}).getAttribute && document.activeElement.getAttribute('data-act') }));
    check('project confirm: 请输入「名」以确认 + 复制 button, focus on 取消', dlg.label === `请输入「${PX}」以确认` && dlg.copy && dlg.focus === 'cancel', JSON.stringify(dlg));
    check('S1417 project confirm: says local delete leaves JFrog content alone', dlg.cons.some(c => c.includes('JFrog')), JSON.stringify(dlg.cons));
    await page.fill('#vr-confirm-type', PX + 'x');
    const mis = await page.evaluate(() => ({ hint: !document.getElementById('vr-confirm-hint').hidden && document.getElementById('vr-confirm-hint').textContent, dis: document.querySelector('.modal [data-act=ok]').disabled }));
    check('project confirm: live 「与「名」不一致」, confirm disabled', mis.hint === `与「${PX}」不一致` && mis.dis, JSON.stringify(mis));
    await typed(page, PX);
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind="results"]'));
    o = await outcome(page);
    check('project delete: POST delete-project {path, confirm}', reqs.some(r => r.startsWith('/api/space/delete-project') && r.includes(`"path":"${PX}"`) && r.includes(`"confirm":"${PX}"`)), reqs.join(' | '));
    check('project delete: per-item result 已移入回收区, card gone', !!o && o.rows.length === 1 && o.rows[0].rel === PX && o.rows[0].ok === '1' && o.rows[0].t.includes('已移入回收区') &&
      (await page.locator(`#br-cards [data-rel="${PX}"]`).count()) === 0, JSON.stringify(o));
    await shot(page, 'g1-project-deleted');

    // ---------- §3.2 batch delete (level 2) ----------
    await reserve(page, B + '/功能版本/V1/held.bin', sessions);
    await page.goto(BASE + href(P), { waitUntil: 'networkidle' });
    reqs = watchRequests(page, /\/api\/space\/delete-/);
    await page.click(`[data-space-del="batch"][data-del-rel="${B}"]`);
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind]'));
    o = await outcome(page);
    check('batch blocked: reasons, no dialog, no delete-batches', !!o && o.kind === 'batch_preview_blocked' && o.rows.length > 0 && (await page.locator('.modal').count()) === 0 && !reqs.some(r => r.includes('delete-batches')), JSON.stringify(o));
    await release(page, sessions);
    let raced = false;
    await page.route('**/api/space/delete-batches', async (route) => {
      if (!raced) { raced = true; await reserve(page, A + '/功能版本/V1/race.bin', sessions); }
      await route.continue();
    });
    await page.click(`[data-space-del="batch"][data-del-rel="${A}"]`);
    await typed(page, 'G1-A');
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind="batch_blocked"]'));
    o = await outcome(page);
    const still = ((await api(page, '/api/space/status', {})).body || {}).batches.map(b => b.rel);
    check('batch_blocked (race): card lists the batch with its reason, nothing deleted', !!o && o.kind === 'batch_blocked' && o.rows.length === 1 && o.rows[0].rel === A && still.includes(A), JSON.stringify(o));
    await page.unroute('**/api/space/delete-batches');
    await release(page, sessions);

    // ---------- level 3: type-layer delete from the batch page ----------
    await page.goto(BASE + href(A), { waitUntil: 'networkidle' });
    await page.click(`[data-space-del="layer"][data-del-rel="${A}/正式版本"]`);
    await typed(page, '正式版本');
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind="results"]'));
    o = await outcome(page);
    check('type-layer delete (level 3): result line, card gone', !!o && o.rows[0] && o.rows[0].ok === '1' && (await page.locator(`#br-cards [data-rel="${A}/正式版本"]`).count()) === 0, JSON.stringify(o));

    // ---------- G1-4 R10 + G1-6: publish page 「更多 → 删除本层」 ----------
    const LAYER = A + '/功能版本';
    await reserve(page, LAYER + '/V1/held.bin', sessions);
    await page.goto(BASE + href(LAYER), { waitUntil: 'networkidle' });
    reqs = watchRequests(page, /\/api\/space\/delete-/);
    await page.click('#btn-more');
    await page.click('#btn-delete-layer');
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind]'));
    o = await outcome(page);
    check('R10 blocked layer: delete-preview first, reasons listed, no dialog, no delete-layer',
      !!o && o.kind === 'layer_blocked' && o.rows.length > 0 && (await page.locator('.modal').count()) === 0 &&
      (reqs[0] || '').startsWith('/api/space/delete-preview') && !reqs.some(r => r.includes('delete-layer')), reqs.join(' | '));
    await release(page, sessions);
    await page.click('#delete-outcome [data-outcome-close]');
    await page.click('#btn-more');
    await page.click('#btn-delete-layer');
    await page.waitForSelector('#vr-confirm-type');
    await page.keyboard.press('Escape');
    await page.waitForTimeout(500);
    check('G1-6 dialog from 「更多」 closed with Esc → focus on #btn-more', await page.evaluate(() => (document.activeElement || {}).id) === 'btn-more', await page.evaluate(() => (document.activeElement || {}).id || document.activeElement.tagName));
    await page.click('#btn-more');
    await page.focus('#btn-history');
    await page.keyboard.press('Escape');
    check('G1-6 Esc inside the 「更多」 menu → focus on #btn-more', await page.evaluate(() => (document.activeElement || {}).id) === 'btn-more');
    reqs.length = 0;
    await page.click('#btn-more');
    await page.click('#btn-delete-layer');
    await typed(page, '功能版本');
    await waitFor(page, () => !!document.querySelector('#delete-outcome [data-kind="results"]'));
    o = await outcome(page);
    check('R10 deletable layer: POST delete-layer {path, confirm} → result card', !!o && o.rows[0] && o.rows[0].ok === '1' &&
      reqs.some(r => r.startsWith('/api/space/delete-layer') && r.includes('"confirm":"功能版本"')), JSON.stringify(o));
    await page.waitForURL(u => decodeURIComponent(u.pathname) === '/browse/' + A, { timeout: 6000 }).catch(() => {});
    check('R10: after the delete the page returns to the batch page', decodeURIComponent(new URL(page.url()).pathname) === '/browse/' + A, page.url());

    // ---------- G1-2: History (§0.5 items 4–6) ----------
    const lstat = (await api(page, '/api/seal/layer-status', { path: FUNC_REL })).body || {};
    check('G1-2 fixture: 功能版本 layer sealed', lstat.state === 'sealed', lstat.state);
    const GHOST = 'WALK_G1_GHOST';
    let refuse = '';
    const hp = await ctx.newPage();
    hp.errors = [];
    hp.on('pageerror', e => hp.errors.push(e.message));
    await hp.addInitScript(() => {
      window.__copied = [];
      try { Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: (t) => { window.__copied.push(t); return Promise.resolve(); } } }); } catch (e) {}
    });
    await hp.route('**/api/jfrog/latest', async (route) => {
      const res = await route.fetch();
      const j = await res.json();
      const rows = j.folder_status || [];
      const live = rows.find(f => f.blocked && !f.history);
      if (live && !refuse) refuse = live.name;
      // worst case: a History row that still carries a blocked block
      rows.push({ name: GHOST, status: '已删除（历史记录）', status_key: 'j-history', history: true, last_result: '上次结果：需先清理远端',
        target_prefix: 'example-repo/' + GHOST + '/', blocked: { target_prefix: 'example-repo/' + GHOST + '/', mismatches: [{ rel: GHOST + '/a.bin', kind: 'different', detail: 'x' }] } });
      j.folder_status = rows;
      await route.fulfill({ response: res, json: j });
    });
    const rechecked = [];
    await hp.route('**/api/jfrog/recheck', async (route) => {
      let f = '';
      try { f = JSON.parse(route.request().postData() || '{}').folder; } catch (e) {}
      rechecked.push(f);
      if (f && f === refuse) {
        await route.fulfill({ status: 400, json: { code: 'folder_not_in_manifest', error: `版本文件夹 "${f}" 不在当前封版清单中，拒绝发起上传` } });
        return;
      }
      await route.continue();
    });
    if (hp.clock) await hp.clock.install();
    await hp.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
    await hp.waitForTimeout(1200);
    const heroN = await hp.evaluate(() => (document.getElementById('stat-folders') || {}).textContent);
    check('G1-2 ③ Hero count = layer-status folders (not folder_status rows)', heroN === String((lstat.folders || []).length), 'hero=' + heroN + ' manifest=' + (lstat.folders || []).length);
    check('G1-2 the injected History row is only in the fold', await hp.evaluate((g) => !document.querySelector(`#jfrog-detail [data-folder="${g}"]`) && !!document.querySelector(`#history-list [data-folder="${g}"]`), GHOST));
    const copyBtn = await hp.$('#btn-copy-admin');
    if (copyBtn) {
      await copyBtn.click();
      await hp.waitForTimeout(300);
      const txt = (await hp.evaluate(() => window.__copied.slice(-1)[0])) || '';
      check('G1-2 ① 复制给 JFrog 管理员 text has no History path', txt.length > 0 && !txt.includes(GHOST), txt.replace(/\n/g, ' | ').slice(0, 200));
    } else {
      check('G1-2 ① 复制给 JFrog 管理员 strip present (fixture needs ≥2 blocked: run after c4)', false);
    }
    if (hp.clock) await hp.clock.fastForward('00:32'); else await hp.waitForTimeout(36000);
    await hp.waitForTimeout(1500);
    const ui = await hp.evaluate(() => ({ toasts: [...document.querySelectorAll('.toast[data-tone="danger"]')].map(t => t.innerText), msg: (document.getElementById('jfrog-result') || {}).className }));
    log('  rechecked:', JSON.stringify(rechecked), 'refused:', refuse);
    check('G1-2 ② auto recheck ran, never for the History folder', rechecked.length > 0 && !rechecked.includes(GHOST), JSON.stringify(rechecked));
    check('G1-2 ② folder_not_in_manifest refusal: no error toast, no error line', ui.toasts.length === 0 && !/\berr\b/.test(ui.msg || ''), JSON.stringify(ui));
    check('G1-2 no page errors', hp.errors.length === 0, hp.errors.join(' | '));
    await hp.close();

    // ---------- §8 audit page ----------
    const ap = await ctx.newPage();
    ap.errors = [];
    ap.on('pageerror', e => ap.errors.push(e.message));
    const bodies = [];
    ap.on('request', r => { if (r.url().endsWith('/api/admin/audit/list')) { try { bodies.push(JSON.parse(r.postData() || '{}')); } catch (e) {} } });
    const first = ap.waitForResponse(r => r.url().endsWith('/api/admin/audit/list'));
    await ap.goto(BASE + '/admin/audit', { waitUntil: 'networkidle' });
    const r0 = await (await first).json();
    await waitFor(ap, () => !document.getElementById('aud-table').hasAttribute('aria-busy'));
    const b0 = bodies[0] || {};
    check('audit default: no from/to (server default 7 days), page 1', !('from' in b0) && !('to' in b0) && b0.page === 1, JSON.stringify(b0));
    const rows0 = await ap.evaluate(() => [...document.querySelectorAll('#aud-rows .aud-row')].map(r => ({ t: r.querySelector('.aud-time').textContent, legacy: r.dataset.legacy === '1' })));
    check('audit: one row per entry', rows0.length === (r0.entries || []).length, rows0.length + ' / ' + (r0.entries || []).length);
    check('audit: newest first', rows0.every((x, i) => i === 0 || rows0[i - 1].t >= x.t));
    const sum0 = await ap.evaluate(() => document.getElementById('aud-sum').textContent);
    check('audit: summary carries total', r0.total === 0 ? sum0.includes('没有匹配') : sum0.includes('共 ' + r0.total + ' 条'), sum0);
    await shot(ap, 'g1-audit');
    // filters
    bodies.length = 0;
    const USER = (r0.entries || []).map(e => e.login).filter(Boolean)[0] || 'walk';
    await ap.fill('#aud-user', USER);
    await ap.fill('#aud-action', '审计');
    await Promise.all([ap.waitForResponse(r => r.url().endsWith('/api/admin/audit/list')), ap.click('#aud-go')]);
    check('audit filters reach the request (user / action, page 1)', bodies[0] && bodies[0].user === USER && bodies[0].action === '审计' && bodies[0].page === 1, JSON.stringify(bodies[0]));
    // 90 days + paging
    await ap.fill('#aud-user', '');
    await ap.fill('#aud-action', '');
    await ap.click('.seg label:has(input[name="aud-quick"][value="90"])');
    bodies.length = 0;
    const r90 = await (await Promise.all([ap.waitForResponse(r => r.url().endsWith('/api/admin/audit/list')), ap.click('#aud-go')]))[0].json();
    const b90 = Object.assign({}, bodies[0]);
    check('audit 「最近 90 天」 accepted by the server', !!r90.entries && !!b90.from && !!b90.to, JSON.stringify(b90));
    if (r90.truncated) {
      bodies.length = 0;
      await Promise.all([ap.waitForResponse(r => r.url().endsWith('/api/admin/audit/list')), ap.click('#aud-next')]);
      const b2 = bodies[0] || {};
      check('audit 下一页 re-sends the applied query with page 2', b2.page === 2 && b2.from === b90.from && b2.to === b90.to && !b2.user && !b2.action, JSON.stringify(b2));
    } else {
      log('  [info] fewer than 100 entries in 90 days: paging not exercised on this fixture');
    }
    // legacy + markup rendered as text (synthetic rows appended to the real answer)
    await ap.route('**/api/admin/audit/list', async (route) => {
      const res = await route.fetch();
      const j = await res.json();
      j.entries = [{ time: new Date().toISOString(), login: 'x', name: '<i>斜体</i>', ip: '192.0.2.1', action: '<img src=x onerror=window.__pwned=1>', object: '<b>粗</b>', result: '成功', legacy: false },
        { time: new Date(Date.now() - 1000).toISOString(), legacy: true, raw: '2026-01-01T00:00:00Z demo-user-b DEMO-USER-B 192.0.2.11 <script>window.__pwned=2</script>' }].concat(j.entries || []);
      await route.fulfill({ response: res, json: j });
    });
    await Promise.all([ap.waitForResponse(r => r.url().endsWith('/api/admin/audit/list')), ap.click('#aud-go')]);
    await ap.waitForTimeout(200);
    const mk = await ap.evaluate(() => {
      const rows = [...document.querySelectorAll('#aud-rows .aud-row')];
      const leg = rows.find(r => r.dataset.legacy === '1');
      return { pwned: window.__pwned || 0, img: document.querySelectorAll('#aud-rows img, #aud-rows b, #aud-rows i, #aud-rows script').length,
        action: rows[0] && rows[0].querySelector('.aud-action').textContent, legacy: leg && { badge: (leg.querySelector('.cap') || {}).textContent, raw: (leg.querySelector('.aud-raw-text') || {}).textContent } };
    });
    check('audit: markup in log fields renders as text (no element created)', mk.pwned === 0 && mk.img === 0 && mk.action === '<img src=x onerror=window.__pwned=1>', JSON.stringify(mk));
    check('audit: legacy row shows 「旧格式」 + raw verbatim', !!mk.legacy && mk.legacy.badge === '旧格式' && mk.legacy.raw.includes('<script>window.__pwned=2</script>'), JSON.stringify(mk.legacy));
    await ap.unroute('**/api/admin/audit/list');
    // 120-day custom range → audit_range_too_long verbatim
    await ap.click('.seg label:has(input[name="aud-quick"][value="custom"])');
    await ap.waitForSelector('#aud-from');
    const pad = n => String(n).padStart(2, '0');
    const loc = d => `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
    await ap.fill('#aud-from', loc(new Date(Date.now() - 120 * 86400000)));
    await ap.fill('#aud-to', '');
    const rr = await (await Promise.all([ap.waitForResponse(r => r.url().endsWith('/api/admin/audit/list')), ap.click('#aud-go')]))[0];
    const rj = await rr.json();
    await ap.waitForTimeout(200);
    const m120 = await ap.evaluate(() => ({
      t: (document.querySelector('.aud-blank p') || document.getElementById('aud-msg') || {}).textContent || '',
      tone: (document.querySelector('.aud-blank-art') || {}).getAttribute ? document.querySelector('.aud-blank-art').getAttribute('data-tone') : '',
    }));
    check('audit 120 days → 400 audit_range_too_long, error + detail shown verbatim', rr.status() === 400 && rj.code === 'audit_range_too_long' &&
      m120.t === rj.error + (rj.detail ? '（' + rj.detail + '）' : '') && m120.tone === 'danger', JSON.stringify(m120));
    // 403 never blank
    await ap.route('**/api/admin/audit/list', route => route.fulfill({ status: 403, json: { code: 'admin_required', error: '只有系统管理员可以执行此操作' } }));
    await ap.goto(BASE + '/admin/audit', { waitUntil: 'networkidle' });
    await ap.waitForTimeout(300);
    const f403 = await ap.evaluate(() => ({
      empty: (document.querySelector('.aud-blank h3') || {}).textContent || '',
      msg: (document.querySelector('.aud-blank p') || {}).textContent || '',
    }));
    check('audit 403: explicit notice, not a blank table', f403.empty === '没有权限查看审计日志' && f403.msg.includes('只有系统管理员'), JSON.stringify(f403));
    check('audit: no page errors', ap.errors.length === 0, ap.errors.join(' | '));
    await ap.close();

    // ---------- static ----------
    const repoRoot = path.resolve(__dirname, '../..');
    for (const [label, filePath, kind] of [
      ['web/src/browse/main.tsx', path.join(repoRoot, 'web/src/browse/main.tsx'), 'src'],
      ['web/src/audit/main.tsx', path.join(repoRoot, 'web/src/audit/main.tsx'), 'audit-src'],
      ['seal.js', '/static/seal.js', 'http'],
      ['jfrog.js', '/static/jfrog.js', 'http'],
    ]) {
      const src = kind === 'http'
        ? await page.evaluate(async (u) => (await fetch(u)).text(), filePath)
        : fs.readFileSync(filePath, 'utf8');
      const bad = src.split('\n').filter(l => !l.trim().startsWith('//') && /(indexOf|includes|startsWith|endsWith|match|test|search)\(\s*["'`\/][^"'`]*[\u4e00-\u9fff]/.test(l));
      check(`static: ${label} has no Chinese message-text matching`, bad.length === 0, bad.join(' || ').slice(0, 200));
      if (kind === 'audit-src') {
        check('static: audit/main.tsx never assigns innerHTML or dangerouslySetInnerHTML', !/\.innerHTML\s*=|dangerouslySetInnerHTML/.test(src));
      }
    }
  } finally {
    await release(page, sessions);
    const st2 = (await api(page, '/api/space/status', {})).body || {};
    for (const a of (st2.archives || []).filter(x => [P, PX, PB].some(p => String(x.rel) === p || String(x.rel).startsWith(p + '/')))) {
      const r = await api(page, '/api/trash/restore', { session: a.trash_session });
      log('  restore', a.rel, r.status);
    }
    for (const p of [P, PX, PB]) fs.rmSync(path.join(STORAGE, p), { recursive: true, force: true });
    await api(page, '/api/space/recalibrate', {});
    const st3 = (await api(page, '/api/space/status', {})).body || {};
    check('cleanup: no probe project left', !(st3.batches || []).some(b => [P, PX, PB].includes(b.project)));
  }
  await browser.close();
  done('G1 browse + audit');
})().catch(e => { log('G1 ERROR', e.message); process.exit(2); });
