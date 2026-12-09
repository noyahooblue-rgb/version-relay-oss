// p6-landing.js — B-1 regression gate (0.8.2 backend
// walkthrough, conditional pass on the seal-progress +
// defect-fix batches).
//
// The defect: a page that LANDS on a type layer while it is
// sealing rendered the determinate progress bar once, from the
// one-shot layer-status snapshot taken at page load, and then
// froze (e.g. stuck at 「计算校验值 37 / 416 · 9%」) — the page
// looked hung, worse than the old indeterminate animation.
// layer-status now also carries the running task's id and the
// landing page joins the seal/status poll loop (seal.js
// joinLandingPoll), so the numbers keep advancing and the page
// reloads into the sealed state when the task finishes.
//
// Method: a throwaway layer 走查项目/WALKB1/功能版本 with
// 3 × 4 MiB files is written straight into fixture storage.
// THE FIXTURE INSTANCE MUST RUN WITH seal.read_limit_mb_s: 1
// (a dedicated config), stretching the seal (two hashing passes
// over 12 MiB) to ~25 s. Page 1 starts the seal via the API; a
// SECOND tab opened mid-seal samples its progress text — the
// hashed count must strictly advance across samples — and must
// then follow the task to completion. Cleanup unseals and
// removes the WALKB1 tree (its seal-history records stay in the
// fixture data dir, inert — same residue class as p1's probe).
const fs = require('fs');
const path = require('path');
const { launch, shot, log, check, done, login, api, enc, STORAGE } = require('./common');
const REL = '走查项目/WALKB1/功能版本';
const LAYER_URL = `/browse/${enc('走查项目')}/${enc('WALKB1')}/${enc('功能版本')}`;

async function progressOf(page) {
  return page.evaluate(() => {
    const el = document.getElementById('seal-progress-text');
    const num = document.getElementById('seal-progress-num');
    return { text: el ? el.textContent : '', num: num ? num.textContent : '' };
  });
}

function hashedCount(text) {
  const m = /计算校验值\s*(\d+)\s*\/\s*(\d+)/.exec(text || '');
  return m ? { done: parseInt(m[1], 10), total: parseInt(m[2], 10) } : null;
}

(async () => {
  if (!STORAGE) { log('  VR_FIXTURE_DIR not set — cannot build the WALKB1 layer'); process.exit(2); }
  const layerDir = path.join(STORAGE, REL, 'V1');
  fs.mkdirSync(layerDir, { recursive: true });
  const blob = Buffer.alloc(4 << 20, 7);
  for (const name of ['big-a.bin', 'big-b.bin', 'big-c.bin']) {
    fs.writeFileSync(path.join(layerDir, name), blob);
  }

  const { browser, ctx, page } = await launch();
  await login(page);
  let taskId = '';
  try {
    const started = await api(page, '/api/seal', { path: REL });
    taskId = started.body && started.body.task_id;
    check('B-1 seal started on the WALKB1 layer', !!taskId, JSON.stringify(started.body || {}).slice(0, 160));
    if (!taskId) throw new Error('seal did not start');

    // The landing tab: opened AFTER the seal is already running.
    const page2 = await ctx.newPage();
    await page2.goto((process.env.VR_WALK_BASE || 'http://127.0.0.1:18099') + LAYER_URL, { waitUntil: 'networkidle' });

    // Sample until the determinate text appears, then keep
    // sampling: the hashed count must strictly advance at least
    // once (the frozen-bar defect never advances).
    const samples = [];
    const deadline = Date.now() + 30000;
    while (Date.now() < deadline) {
      const p = await progressOf(page2);
      const hc = hashedCount(p.text);
      if (hc) {
        if (!samples.length || samples[samples.length - 1].done !== hc.done) samples.push(hc);
        if (hc.done >= hc.total) break;
      }
      await page2.waitForTimeout(1200);
    }
    log('  B-1 samples:', JSON.stringify(samples));
    check('B-1 landing page shows determinate progress mid-seal', samples.length > 0,
      samples.length ? JSON.stringify(samples[0]) : 'no determinate text seen (fixture rate limit missing?)');
    const advanced = samples.length > 1 && samples[samples.length - 1].done > samples[0].done;
    check('B-1 landing page progress ADVANCES (not frozen)', advanced, JSON.stringify(samples));
    await shot(page2, 'p6-landing-mid-seal');

    // The joined poll must carry the page to completion:
    // layer seals, then the page reloads and the bar goes away.
    let sealed = false;
    for (let i = 0; i < 60; i++) {
      const st = await api(page, '/api/seal/layer-status', { path: REL });
      if (st.body && st.body.state === 'sealed') { sealed = true; break; }
      await page.waitForTimeout(1000);
    }
    check('B-1 WALKB1 layer reaches sealed state', sealed);
    await page2.waitForTimeout(3000); // pollTask done → toast → reload (900 ms)
    const after = await progressOf(page2).catch(() => ({ text: '', num: '' }));
    const barGone = await page2.evaluate(() => {
      const el = document.getElementById('seal-progress');
      return !el || el.hidden;
    }).catch(() => false);
    check('B-1 landing page reloads out of the sealing bar after completion', barGone,
      'progress text after completion: ' + JSON.stringify(after));
    await shot(page2, 'p6-landing-after-seal');

    // N-3 (walkthrough): the landing page is a
    // BYSTANDER — its completion reload must not carry #upload,
    // or jfrog.js would open the JFrog plan sheet on this page
    // too (and fire a remote precheck). Only the initiator's
    // page does that. Give jfrog.js time to act on any hash,
    // then assert the sheet stayed closed.
    await page2.waitForTimeout(2500);
    const dragged = await page2.evaluate(() => {
      const sheetEl = document.getElementById('jfrog-sheet');
      return {
        hash: window.location.hash,
        sheetOpen: !!(sheetEl && sheetEl.classList.contains('is-open'))
      };
    }).catch(() => ({ hash: '?', sheetOpen: null }));
    check('N-3 landing page is NOT dragged into the upload sheet after completion',
      dragged.sheetOpen === false && dragged.hash !== '#upload', JSON.stringify(dragged));
    await page2.close();
  } finally {
    // Cleanup: unseal (best effort) + drop the throwaway tree.
    try { await api(page, '/api/unseal', { path: REL, confirm_name: '功能版本' }); } catch (e) { /* best effort */ }
    fs.rmSync(path.join(STORAGE, '走查项目', 'WALKB1'), { recursive: true, force: true });
    await browser.close();
  }
  done('P6 landing (B-1)');
})().catch(e => { log('P6 ERROR', e.message); process.exit(2); });
