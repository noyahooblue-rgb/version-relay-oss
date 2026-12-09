// P1 (0.8.2 UI batch, page 1): publish page §1 + anonymous
// publish page §4. New gate script; uses common.js only and
// changes no existing script.
//
// Roadmap checklist items asserted here:
//   ① 「复制给 JFrog 管理员」 text contains no History folder path
//   ② the 30s auto recheck sends NO request for a History folder
//   ③ the Hero version-folder count comes from layer-status
//      (seal-manifest view), not from the folder_status row count
//   + History fold: title 「历史记录（已删除的文件夹）· N 个」,
//     closed by default, last_result plain text (no capsule), no
//     buttons in the rows
//   + step ④ completes iff layer_summary_key === "all_uploaded"
//   + 7C banner iff some folder is not_in_manifest
//   + P5: exactly one visible primary; 「更多」 holds verify /
//     history / unseal (sealed)
//   + §4: anonymous page renders no write entry, loads only
//     app.js, and its login link carries next=<this page>
//   + scripts this page owns branch on error codes: no message-
//     text indexOf/includes in jfrog.js / seal.js (upload.js is
//     the §2 batch's obligation — logged, not asserted here)
//
// Fixture contract: needs the 功能版本 layer SEALED with the
// JFrog stub running and the c4 preset in place (two beta
// folders blocked), i.e. run it after c4 (before c7-*), and
// VR_FIXTURE_DIR set. To have a History folder it creates one:
// unseal → write the probe folder WALK_P1_HIST_B2026 (one small
// file) straight into storage → seal → upload the probe through
// the light plan (stub accepts it; this gives it task history)
// → unseal → remove the probe folder from disk → seal. The layer
// ends SEALED as on entry, the beta presets are not touched; the
// probe stays as a History row until task-history retention
// clears it (by design: History has no manual clear in 0.8.2),
// and its files stay on the stub remote.
const fs = require('fs');
const path = require('path');
const { launch, shot, log, check, done, login, api, BASE, LAYER_FUNC, STORAGE } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
const PROBE = 'WALK_P1_HIST_B2026';

async function waitSeal(page, taskId) {
  for (let i = 0; i < 120; i++) {
    const s = await api(page, '/api/seal/status', { task_id: taskId });
    if (s.body && (s.body.state === 'done' || s.body.state === 'failed')) {
      if (s.body.state === 'done') {
        // P6 (0.8.2 封版进度批): the finished seal task carries
        // the determinate progress fields — done lands exactly on
        // the total, which equals the sealed file count — and
        // the folder count for the completion toast.
        check('P1 seal task P6 progress fields',
          s.body.progress_total > 0 &&
          s.body.progress_done === s.body.progress_total &&
          s.body.progress_total === s.body.file_count &&
          typeof s.body.folder_count === 'number',
          JSON.stringify({ done: s.body.progress_done, total: s.body.progress_total, files: s.body.file_count, folders: s.body.folder_count }));
      }
      return s.body.state;
    }
    await page.waitForTimeout(400);
  }
  return 'timeout';
}
async function layerState(page) {
  const st = await api(page, '/api/seal/layer-status', { path: FUNC_REL });
  return st.body && st.body.state;
}
async function seal(page) {
  if ((await layerState(page)) === 'sealed') return true;
  const r = await api(page, '/api/seal', { path: FUNC_REL });
  return r.body && r.body.task_id ? (await waitSeal(page, r.body.task_id)) === 'done' : false;
}
async function unseal(page) {
  if ((await layerState(page)) !== 'sealed') return true;
  const r = await api(page, '/api/unseal', { path: FUNC_REL, confirm_name: '功能版本' });
  return r.status === 200;
}
async function waitTask(page, id) {
  for (let i = 0; i < 120; i++) {
    const s = await api(page, '/api/jfrog/status', { task_id: id });
    if (s.body && !['running', 'queued'].includes(s.body.state)) return s.body.state;
    await page.waitForTimeout(500);
  }
  return 'timeout';
}

async function makeHistory(page) {
  if (!STORAGE) { log('  VR_FIXTURE_DIR not set — cannot create the History probe'); process.exit(2); }
  const dir = path.join(STORAGE, FUNC_REL, PROBE);
  if (!(await unseal(page))) throw new Error('unseal failed');
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'p1-probe.txt'), 'p1 history probe\n');
  if (!(await seal(page))) throw new Error('seal with probe failed');
  const plan = await api(page, '/api/jfrog/plan', { path: FUNC_REL, light: true });
  const digest = plan.body && plan.body.plan_digest;
  const up = await api(page, '/api/jfrog/upload', { path: FUNC_REL, folders: [PROBE], plan_digest: digest });
  log('  probe upload:', up.status, up.text.slice(0, 100));
  if (up.body && up.body.task_id) log('  probe task:', await waitTask(page, up.body.task_id));
  if (!(await unseal(page))) throw new Error('unseal (2) failed');
  fs.rmSync(dir, { recursive: true, force: true });
  if (!(await seal(page))) throw new Error('reseal failed');
}

(async () => {
  log('== P1 publish page (§1 + §4) ==');
  const { browser, ctx, page } = await launch({ viewport: { width: 1280, height: 900 } });
  await login(page);
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  const entry = await layerState(page);
  check('P1 fixture: layer sealed on entry', entry === 'sealed', entry);
  await makeHistory(page);

  const latest = (await api(page, '/api/jfrog/latest', { path: FUNC_REL })).body || {};
  const lstat = (await api(page, '/api/seal/layer-status', { path: FUNC_REL })).body || {};
  const rows = latest.folder_status || [];
  const hist = rows.filter(f => f.history || f.status_key === 'j-history').map(f => f.name);
  const extras = rows.filter(f => f.not_in_manifest && !f.history).map(f => f.name);
  log('  history:', JSON.stringify(hist), 'not_in_manifest:', JSON.stringify(extras), 'key:', latest.layer_summary_key);
  check('P1 fixture: probe folder is History', hist.includes(PROBE), JSON.stringify(hist));

  // ② watch every recheck request from here on
  const rechecked = [];
  await page.route('**/api/jfrog/recheck', async (route) => {
    try { rechecked.push(JSON.parse(route.request().postData() || '{}').folder); } catch (e) {}
    await route.continue();
  });
  // ① capture copied text (async Clipboard API stub)
  await page.addInitScript(() => {
    window.__copied = [];
    try {
      Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: (t) => { window.__copied.push(t); return Promise.resolve(); } } });
    } catch (e) {}
  });
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(1500);

  // ③ Hero count
  const heroN = await page.evaluate(() => (document.getElementById('stat-folders') || {}).textContent);
  check('③ Hero folder count = layer-status folders length', heroN === String((lstat.folders || []).length),
    'hero=' + heroN + ' manifest=' + (lstat.folders || []).length + ' folder_status rows=' + rows.length);

  // P-3 (traceability closure): the version-folder cards on the
  // layer page render in the 3-column grid at the 1280px viewport.
  const grid3 = await page.evaluate(() => {
    const g = document.getElementById('jfrog-detail');
    if (!g) return 'missing';
    return getComputedStyle(g).gridTemplateColumns.split(' ').filter(Boolean).length + ' cols / ' +
      g.querySelectorAll('.vf-card').length + ' cards';
  });
  check('P-3 version-folder cards render in a 3-column grid at 1280px', grid3.startsWith('3 cols'), grid3);

  // P-1 (traceability closure): Hero sub-parts — tile, kind label,
  // seal badge, summary capsule, the four stats, and the 详情 fold
  // actually folding the detail grid.
  const heroParts = await page.evaluate(async () => {
    const h = document.getElementById('layer-hero');
    const det = document.getElementById('hero-detail');
    const more = document.getElementById('hero-more');
    const sum = more && more.querySelector('summary');
    let fold = 'n/a';
    if (sum && det) {
      sum.click();
      await new Promise(r => setTimeout(r, 80));
      const afterOpen = !det.hidden;
      sum.click();
      await new Promise(r => setTimeout(r, 80));
      const afterClose = det.hidden;
      sum.click();
      await new Promise(r => setTimeout(r, 80));
      fold = afterOpen && afterClose && !det.hidden ? 'ok' : 'bad(open=' + afterOpen + ',close=' + afterClose + ')';
    }
    return {
      tile: !!(h && h.querySelector('.tile')),
      kind: h ? ((h.querySelector('.kind') || {}).textContent || '') : '',
      cap: (document.getElementById('seal-cap') || {}).textContent || '',
      capTone: (document.getElementById('seal-cap') || {}).getAttribute('data-tone') || '',
      sumCap: !!document.getElementById('sum-cap'),
      stats: ['stat-folders', 'stat-files', 'stat-size', 'stat-sealed'].every(id => !!document.getElementById(id)),
      fold,
    };
  });
  check('P-1 Hero parts: tile / kind / seal badge / summary capsule / stats / detail fold',
    !!heroParts && heroParts.tile && heroParts.kind === '功能版本' && heroParts.cap.includes('已封版') &&
    heroParts.capTone === 'sealed' && heroParts.sumCap && heroParts.stats && heroParts.fold === 'ok',
    JSON.stringify(heroParts));

  // K-3 (traceability closure): the legacy-release button shows
  // exactly when the layer carries legacy seals, and its label
  // carries the count.
  const legacyBtn = await page.evaluate(() => {
    const b = document.getElementById('btn-legacy-all');
    const t = document.getElementById('legacy-all-text');
    return b ? { hidden: b.hidden, text: t ? t.textContent : '' } : null;
  });
  const legacyN = (lstat.legacy_seals || []).length;
  check('K-3 legacy-release button visible iff legacy_seals > 0, label carries the count',
    !!legacyBtn && legacyBtn.hidden === (legacyN === 0) &&
    (legacyN === 0 || legacyBtn.text === `解除 0.7.0 旧版封版（${legacyN} 个）`),
    JSON.stringify(legacyBtn) + ' server legacy_seals=' + legacyN);

  // fold
  const fold = await page.evaluate(() => {
    const d = document.getElementById('history-fold');
    if (!d) return null;
    return { hidden: d.hidden, open: d.open, title: (document.getElementById('history-title') || {}).textContent,
      ctrls: d.querySelectorAll('.hist-list button, .hist-list a, .hist-list [data-retry], .hist-list [data-recheck]').length,
      caps: d.querySelectorAll('.cap').length, rows: [...d.querySelectorAll('.hist-row')].map(r => r.getAttribute('data-folder')) };
  });
  log('  fold:', JSON.stringify(fold));
  check('fold title 「历史记录（已删除的文件夹）· N 个」', !!fold && fold.title === `历史记录（已删除的文件夹）· ${hist.length} 个`, fold && fold.title);
  check('fold closed by default', !!fold && !fold.hidden && !fold.open);
  check('fold rows: no buttons, no capsules', !!fold && fold.ctrls === 0 && fold.caps === 0);
  check('History only in the fold, never as a card', await page.evaluate((h) =>
    [...document.querySelectorAll('#jfrog-detail article[data-folder]')].every(a => !h.includes(a.getAttribute('data-folder'))), hist));

  // ① admin copy text
  const copyBtn = await page.$('#btn-copy-admin');
  if (copyBtn) {
    await copyBtn.click();
    await page.waitForTimeout(400);
    const txt = (await page.evaluate(() => window.__copied.slice(-1)[0])) || '';
    log('  admin text:', txt.replace(/\n/g, ' | ').slice(0, 300));
    check('① admin copy text contains no History folder', txt.length > 0 && !hist.some(n => txt.includes(n)));
    check('admin copy text ends with 提交人：<姓名>', /\n提交人：.+$/.test(txt));
  } else {
    check('① 复制给 JFrog 管理员 strip present (fixture needs ≥2 blocked: run after c4)', false);
  }

  // step ④ / 7C / primary / menu
  const ui = await page.evaluate(() => ({
    s4: (document.querySelector('#layer-steps [data-step="jfrog"]') || {}).dataset ? document.querySelector('#layer-steps [data-step="jfrog"]').dataset.state : '',
    banner7c: !!document.getElementById('banner-7c') && !document.getElementById('banner-7c').hidden,
    primaries: [...document.querySelectorAll('main .btn-primary')].filter(b => { const r = b.getBoundingClientRect(); return r.width && r.height && !b.closest('.menu'); }).map(b => b.id),
    menu: [...document.querySelectorAll('#more-menu > button')].filter(b => !b.hidden).map(b => b.id),
  }));
  log('  ui:', JSON.stringify(ui));
  check('step ④ done iff layer_summary_key=all_uploaded', (ui.s4 === 'done') === (latest.layer_summary_key === 'all_uploaded'), ui.s4 + ' / ' + latest.layer_summary_key);
  check('7C banner iff a folder is not_in_manifest', ui.banner7c === (extras.length > 0));
  check('P5 exactly one visible primary (sealed: #btn-jfrog)', JSON.stringify(ui.primaries) === '["btn-jfrog"]', JSON.stringify(ui.primaries));
  check('「更多」 holds verify / history / unseal', ['btn-verify', 'btn-history', 'btn-unseal'].every(x => ui.menu.includes(x)), JSON.stringify(ui.menu));

  // P-2 (traceability closure): completed/current step hover
  // content — the seal step's tip names the sealer + the time,
  // the JFrog step's tip names the completer once the layer is
  // 全部已上传 (N-03(b)) or the initiator
  // before that, and the current step carries
  // aria-current="step".
  const stepTips = await page.evaluate(() => {
    const g = id => document.querySelector('#layer-steps [data-step="' + id + '"]');
    const seal = g('seal'), jf = g('jfrog');
    const cur = document.querySelector('#layer-steps .step[aria-current="step"]');
    return {
      sealState: seal && seal.getAttribute('data-state'),
      sealTip: (seal && seal.getAttribute('data-tip')) || '',
      jfTip: (jf && jf.getAttribute('data-tip')) || '',
      cur: cur && cur.getAttribute('data-step'),
    };
  });
  check('P-2 steps: seal tip carries sealer + time, JFrog tip carries completer (N-03) or initiator, current step has aria-current',
    !!stepTips && stepTips.sealState === 'done' && stepTips.sealTip.startsWith('封版人 ') && stepTips.sealTip.includes('·') &&
    (latest.layer_summary_key === 'all_uploaded' ? stepTips.jfTip.startsWith('完成人 ') : stepTips.jfTip.startsWith('发起人 ')) && !!stepTips.cur, JSON.stringify(stepTips));
  await shot(page, 'p1-publish-sealed');

  // ② let the auto recheck fire at least once (30s + margin)
  log('  waiting 36s for the auto recheck…');
  await page.waitForTimeout(36000);
  log('  rechecked:', JSON.stringify(rechecked));
  check('② auto recheck ran for blocked folders', rechecked.length > 0, JSON.stringify(rechecked));
  check('② no recheck request for a History folder', !rechecked.some(n => hist.includes(n)), JSON.stringify(rechecked));
  check('② no recheck request for a not-in-manifest folder', !rechecked.some(n => extras.includes(n)));

  // P-4 (traceability closure): the JFrog flow lives in the glass
  // sheet — it opens as an overlay (not inline in the page) and
  // Esc closes it.
  await page.click('#btn-jfrog');
  await page.waitForFunction(() => {
    const s = document.getElementById('jfrog-sheet');
    return s && s.classList.contains('is-open');
  }, null, { timeout: 10000 }).catch(() => {});
  check('P-4 JFrog flow opens in the glass sheet', await page.evaluate(() => {
    const s = document.getElementById('jfrog-sheet');
    return !!s && s.classList.contains('is-open') && s.getAttribute('aria-hidden') === 'false';
  }));
  await page.keyboard.press('Escape');
  await page.waitForFunction(() => {
    const s = document.getElementById('jfrog-sheet');
    return s && !s.classList.contains('is-open');
  }, null, { timeout: 5000 }).catch(() => {});
  check('P-4 sheet closes on Esc', await page.evaluate(() => {
    const s = document.getElementById('jfrog-sheet');
    return !!s && !s.classList.contains('is-open') && s.getAttribute('aria-hidden') === 'true';
  }));

  // code-not-text in the scripts this page owns
  for (const f of ['jfrog.js', 'seal.js']) {
    const src = await page.evaluate(async (u) => (await fetch(u)).text(), '/static/' + f);
    const hits = src.split('\n').filter(l => !l.trim().startsWith('//') && /(message|error|errText)[^;]*\.(indexOf|includes)\(/.test(l));
    check(`${f} branches on code, not on message text`, hits.length === 0, hits.join(' || ').slice(0, 200));
  }
  const up = await page.evaluate(async () => (await fetch('/static/upload.js')).text());
  log('  [info] upload.js message-text matches left for the §2 batch:', up.split('\n').filter(l => /indexOf\("/.test(l)).length);

  // §4 anonymous
  const anonCtx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  const anon = await anonCtx.newPage();
  await anon.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  const a = await anon.evaluate(() => ({
    writes: ['#btn-seal', '#btn-jfrog', '#btn-more', '#btn-unseal', '#btn-verify', '#btn-pick-files', '#btn-pick-dir', '#btn-mkdir', '[data-del-path]', '#jfrog-sheet', '[data-retry]', '[data-recheck]'].filter(s => document.querySelector(s)),
    scripts: [...document.querySelectorAll('script[src]')].map(s => s.getAttribute('src')),
    login: (document.getElementById('anon-login') || {}).href || '',
    note: (document.getElementById('anon-note') || {}).innerText || '',
  }));
  log('  anon:', JSON.stringify(a).slice(0, 300));
  check('§4 anonymous page renders no write entry', a.writes.length === 0, JSON.stringify(a.writes));
  check('§4 anonymous page loads only app.js', JSON.stringify(a.scripts) === '["/static/app.js"]', JSON.stringify(a.scripts));
  check('§4 login link returns to this page', (() => { try { const u = new URL(a.login); return u.pathname === '/login' && decodeURIComponent(u.searchParams.get('next') || '') === decodeURIComponent(LAYER_FUNC); } catch (e) { return false; } })(), a.login);
  check('§4 notice names the layer and the login requirement', a.note.includes('「功能版本」类型层的发布页') && a.note.includes('需要版本管理员登录'));
  await shot(anon, 'p1-publish-anon');
  await anonCtx.close();

  const final = await layerState(page);
  check('P1 fixture: layer sealed on exit (as on entry)', final === 'sealed', final);
  await browser.close();
  done('P1 publish');
})().catch(e => { log('P1 ERROR', e.message); process.exit(2); });
