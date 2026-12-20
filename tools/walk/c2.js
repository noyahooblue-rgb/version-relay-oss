// C2: every dangerous confirmation opens with focus NOT on the
// danger button, and Enter never executes the action (Enter on
// the initially focused cancel simply dismisses; Enter inside
// a typed-name input is inert — the inputs are not in a form).
const fs = require('fs');
const { launch, shot, log, check, done, login, api, BASE, LAYER_FORMAL, LAYER_FUNC, enc, STORAGE } = require('./common');

const FUNC_REL = '走查项目/B2026/功能版本';
const FORMAL_REL = '走查项目/B2026/正式版本';
const PROBE_NAME = 'WALK_C2_PROBE';
const PROBE_REL = FUNC_REL + '/' + PROBE_NAME;

async function modalState(page) {
  return page.evaluate(() => {
    const m = document.querySelector('.modal');
    if (!m) return null;
    const ae = document.activeElement;
    const ok = m.querySelector('[data-act="ok"]');
    return {
      title: (m.querySelector('h2') || {}).innerText || '',
      focusText: ae ? (ae.innerText || ae.value || '').trim() : '',
      focusIsDanger: !!ae && ae === ok,
      okText: ok ? ok.innerText.trim() : '',
      okDisabled: ok ? ok.disabled : null,
      hasTypeInput: !!m.querySelector('#vr-confirm-type'),
    };
  });
}

async function probe(page, name, openFn, probeFn, opts = {}) {
  log(' -- case:', name);
  await openFn();
  await page.waitForSelector('.modal', { timeout: 6000 }).catch(() => {});
  let st = await modalState(page);
  if (!check(`C2 ${name}: dialog opens`, !!st)) return;
  log('    title:', st.title, '| ok:', st.okText, '| focus:', st.focusText);
  check(`C2 ${name}: initial focus is not the danger button`, !st.focusIsDanger && st.focusText !== st.okText, 'focus=' + st.focusText);
  if (opts.typedText) {
    // First: Enter on the initially focused (cancel) button.
    await page.keyboard.press('Enter');
    await page.waitForTimeout(400);
    check(`C2 ${name}: Enter does not execute`, await probeFn(), 'after Enter on cancel-focus');
    // Reopen for the typed-input probe.
    await openFn();
    await page.waitForSelector('.modal', { timeout: 6000 }).catch(() => {});
    st = await modalState(page);
    if (st && st.hasTypeInput) {
      await page.fill('#vr-confirm-type', opts.typedText);
      await page.keyboard.press('Enter');
      await page.waitForTimeout(400);
      const still = await modalState(page);
      check(`C2 ${name}: Enter inside typed-name input is inert`, !!still && (await probeFn()), 'dialog still open, no action');
    }
    await page.keyboard.press('Escape');
    await page.waitForTimeout(300);
  } else {
    await page.keyboard.press('Enter');
    await page.waitForTimeout(400);
    check(`C2 ${name}: Enter does not execute`, await probeFn(), 'after Enter');
    const still = await modalState(page);
    if (still) { await page.keyboard.press('Escape'); await page.waitForTimeout(300); }
  }
  if (opts.dangerFocus) {
    // G-2（设计一致性批）: focus ON the danger button, Enter must
    // be inert — the dialog stays open and nothing executes.
    // Typed-name dialogs start with the button disabled; fill the
    // name first (opts.dangerTypedText) so the button can take
    // focus at all.
    await openFn();
    await page.waitForSelector('.modal', { timeout: 6000 }).catch(() => {});
    if (opts.dangerTypedText) await page.fill('#vr-confirm-type', opts.dangerTypedText);
    await page.evaluate(() => { const ok = document.querySelector('.modal [data-act="ok"]'); if (ok) ok.focus(); });
    await page.keyboard.press('Enter');
    await page.waitForTimeout(400);
    const still2 = await modalState(page);
    check(`C2 ${name}: Enter on the danger button is blocked (G-2)`, !!still2 && (await probeFn()), 'dialog still open, no action');
    await page.keyboard.press('Escape');
    await page.waitForTimeout(300);
  }
}

(async () => {
  log('== C2 dangerous confirmations ==');
  if (!STORAGE) { log('  VR_FIXTURE_DIR is required'); process.exit(2); }
  const { browser, page } = await launch();
  await login(page);
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  const initFunc = (await api(page, '/api/seal/layer-status', { path: FUNC_REL })).body || {};
  const wasSealed = initFunc.state === 'sealed';
  // Under v1.5 unseal guard, append-unseal keeps existing manifest folders
  // locked while allowing a fresh probe folder (WALK_C2_PROBE) inside 功能版本
  // to be freely tested for file-delete / version-delete / R4 replace.
  if (wasSealed) {
    await api(page, '/api/unseal', { path: FUNC_REL, confirm_name: '功能版本', mode: 'append' });
  }
  await api(page, '/api/unseal', { path: FORMAL_REL, confirm_name: '正式版本', mode: 'append' }).catch(() => {});
  const probeDir = STORAGE + '/' + PROBE_REL;
  fs.mkdirSync(probeDir, { recursive: true });
  fs.writeFileSync(probeDir + '/发布说明.md', '# C2 probe\nwalk fixture\n');
  fs.writeFileSync(probeDir + '/probe.bin', 'c2-probe-data\n');

  try {
  // 1) delete file (level 1) — V-5（设计一致性批）: the light grade
  // is now the inline .popover, focus starting on 「取消」; Enter
  // there dismisses, Enter on the danger button is blocked (G-2).
  log(' -- case: 删文件（气泡）');
  await page.goto(BASE + LAYER_FUNC + '/' + enc(PROBE_NAME), { waitUntil: 'networkidle' });
  await page.locator('[data-del-path]:not([data-del-dir="1"])').first().click();
  await page.waitForSelector('.popover', { timeout: 6000 }).catch(() => {});
  const pop1 = await page.evaluate(() => {
    const p = document.querySelector('.popover');
    if (!p) return null;
    const ae = document.activeElement;
    return { focusIsCancel: !!ae && ae.hasAttribute('data-x'), focusText: ae ? (ae.innerText || '').trim() : '' };
  });
  check('C2 删文件: popover opens with focus on 取消', !!pop1 && pop1.focusIsCancel, JSON.stringify(pop1));
  await page.keyboard.press('Enter');
  await page.waitForTimeout(400);
  check('C2 删文件: Enter on 取消 dismisses, file untouched',
    !(await page.evaluate(() => !!document.querySelector('.popover'))) &&
    fs.existsSync(probeDir + '/发布说明.md'));
  await page.locator('[data-del-path]:not([data-del-dir="1"])').first().click();
  await page.waitForSelector('.popover', { timeout: 6000 }).catch(() => {});
  await page.locator('.popover [data-ok]').focus();
  await page.keyboard.press('Enter');
  await page.waitForTimeout(400);
  check('C2 删文件: Enter on the danger button is blocked (G-2)',
    !!(await page.evaluate(() => !!document.querySelector('.popover'))) &&
    fs.existsSync(probeDir + '/发布说明.md'));
  await page.keyboard.press('Escape');
  await page.waitForTimeout(300);

  // 2) delete folder (level 2, shows file count)
  await probe(page, '删文件夹',
    async () => {
      await page.goto(BASE + LAYER_FORMAL + '/' + enc('WALK_1.0.0_B2026'), { waitUntil: 'networkidle' });
      await page.locator('[data-del-path][data-del-dir="1"]').first().click();
    },
    async () => fs.existsSync(STORAGE + '/走查项目/B2026/正式版本/WALK_1.0.0_B2026/子目录'),
    { dangerFocus: true });

  // 3) delete version folder (level 3, typed name) — runs on the unsealed probe folder.
  await probe(page, '删版本文件夹',
    async () => {
      await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
      const sel = '[data-vf-del="' + PROBE_NAME + '"], [data-del-version][data-del-path="' + PROBE_REL + '"]';
      await page.locator(sel).first().waitFor({ timeout: 8000 });
      await page.locator(sel).first().click();
    },
    async () => fs.existsSync(probeDir),
    { typedText: PROBE_NAME });

  // 5) delete layer (space page, typed name)
  await probe(page, '删层',
    async () => {
      await page.goto(BASE + '/settings/space', { waitUntil: 'networkidle' });
      await page.locator('[data-del-layer="' + FUNC_REL + '"]').click();
    },
    async () => fs.existsSync(STORAGE + '/' + FUNC_REL),
    { typedText: '功能版本' });

  // 6) delete batch (space page, typed name)
  await probe(page, '删批次',
    async () => {
      await page.goto(BASE + '/settings/space', { waitUntil: 'networkidle' });
      await page.locator('[data-del-batch]').first().click();
    },
    async () => fs.existsSync(STORAGE + '/走查项目/B2026'),
    { typedText: 'B2026' });

  // 7) empty trash (level 2) — seed one trash item first
  fs.writeFileSync(probeDir + '/c2-trash.txt', 'trash probe\n');
  const delRes = await api(page, '/api/fs/delete', { path: PROBE_REL + '/c2-trash.txt' });
  log('  seed trash item:', delRes.status);
  await probe(page, '清空回收区',
    async () => {
      await page.goto(BASE + '/settings/space', { waitUntil: 'networkidle' });
      await page.click('#btn-empty-trash');
    },
    async () => {
      const l = await api(page, '/api/trash/list', {});
      return (l.body.items || []).length >= 1;
    });
  // cleanup: restore + delete + empty via API (permanent
  // clearing is /api/trash/empty; there is no per-item delete)
  const tl = await api(page, '/api/trash/list', {});
  for (const it of (tl.body.items || [])) await api(page, '/api/trash/restore', { session: it.session });
  await api(page, '/api/fs/delete', { path: PROBE_REL + '/c2-trash.txt' });
  await api(page, '/api/trash/empty', { confirm: '删除' });

  // 8) delete account (level 3, typed login + G-2 Enter blocked on danger button)
  const adminMenuAct = async (loginName, act) => {
    const row = page.locator('.arow[data-login="' + loginName + '"]');
    await row.waitFor({ timeout: 6000 });
    await row.locator('[data-menu-btn]').click();
    await row.locator('[data-act="' + act + '"]').click();
  };
  await probe(page, '删账号',
    async () => {
      await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
      await adminMenuAct('walk-user', 'delete');
    },
    async () => {
      const l = await api(page, '/api/admin/users/list', {});
      return (l.body.users || []).some(u => u.login === 'walk-user');
    },
    { typedText: 'walk-user', dangerFocus: true, dangerTypedText: 'walk-user' });

  // 9) disable account (level 2 + G-2 Enter blocked on danger button)
  await probe(page, '禁用账号',
    async () => {
      await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
      await adminMenuAct('walk-user', 'disable');
    },
    async () => {
      const l = await api(page, '/api/admin/users/list', {});
      const u = (l.body.users || []).find(x => x.login === 'walk-user');
      return !!u && u.status === '正常';
    },
    { dangerFocus: true });

  // 10) (retired in redesign v2: there are no IP bindings to change)

  // 11) R4 batch replace: go button disabled until the checkbox
  // is ticked; Enter never starts a replace upload.
  log(' -- case: R4整批替换');
  await page.goto(BASE + LAYER_FUNC + '/' + enc(PROBE_NAME), { waitUntil: 'networkidle' });
  const initReqs = [];
  page.on('request', r => { if (r.url().includes('/api/upload/init')) initReqs.push(r.url()); });
  // Buffer payload: a filesystem path with a non-ASCII name
  // does not fire the input's change event under CDP file
  // injection in this environment (verified by probe).
  await page.setInputFiles('#file-input', {
    name: '发布说明.md', mimeType: 'text/plain',
    buffer: Buffer.from('R4 probe — must NOT overwrite without the checkbox\n'),
  });
  await page.waitForSelector('#ud-r4', { timeout: 8000 }).catch(() => {});
  const r4 = await page.evaluate(() => {
    const go = document.querySelector('#ud-r4-go');
    const cb = document.querySelector('#ud-r4-check');
    return { hasArea: !!document.querySelector('#ud-r4'), goDisabled: go ? go.disabled : null, checked: cb ? cb.checked : null };
  });
  log('    r4 area:', JSON.stringify(r4));
  check('C2 R4: confirm area appears for same-name file', r4.hasArea);
  check('C2 R4: go button disabled until checkbox ticked', r4.goDisabled === true && r4.checked === false);
  await page.keyboard.press('Enter');
  await page.waitForTimeout(600);
  check('C2 R4: Enter does not start the replace upload', initReqs.length === 0, 'init requests=' + initReqs.length);
  await shot(page, 'c2-r4');
  const drawerOpen = await page.evaluate(() => {
    const d = document.querySelector('#upload-drawer');
    return d && !d.hidden;
  });
  if (drawerOpen) await page.click('#ud-close');
  await page.waitForTimeout(400);
  const settled = await page.evaluate(() => {
    const b = document.querySelector('#ud-body');
    return !!b && b.textContent.includes('已存在，未替换');
  });
  check('C2 R4: closing settles the item as 未替换', settled);
  const after = fs.readFileSync(probeDir + '/发布说明.md', 'utf8');
  check('C2 R4: on-disk file untouched', !after.includes('R4 probe'), after.slice(0, 40));

  // Remove the probe folder before sealing so 功能版本 returns to its original fixture folders.
  fs.rmSync(probeDir, { recursive: true, force: true });

  // 12) unseal layer (v1.5 unseal guard modal + G-2 Enter blocked on danger button)
  const sealRes = await api(page, '/api/seal', { path: FUNC_REL });
  log('  seal 功能版本 for unseal probe:', sealRes.status, sealRes.text);
  if (sealRes.body && sealRes.body.task_id) {
    for (let i = 0; i < 40; i++) {
      const st = await api(page, '/api/seal/status', { task_id: sealRes.body.task_id });
      if (st.body && (st.body.state === 'done' || st.body.state === 'failed')) break;
      await page.waitForTimeout(500);
    }
  }
  await probe(page, '解封',
    async () => {
      await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
      await page.click('#btn-more');
      await page.click('#btn-unseal');
    },
    async () => {
      await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
      return page.evaluate(() => (window.__VR__ || {}).sealed === true);
    },
    { dangerFocus: true, dangerTypedText: '功能版本' });
  } finally {
    fs.rmSync(probeDir, { recursive: true, force: true });
    try {
      const curFunc = (await api(page, '/api/seal/layer-status', { path: FUNC_REL })).body || {};
      if (wasSealed && curFunc.state !== 'sealed') {
        const rs = await api(page, '/api/seal', { path: FUNC_REL });
        if (rs.body && rs.body.task_id) {
          for (let i = 0; i < 40; i++) {
            const st = await api(page, '/api/seal/status', { task_id: rs.body.task_id });
            if (st.body && (st.body.state === 'done' || st.body.state === 'failed')) break;
            await page.waitForTimeout(500);
          }
        }
      } else if (!wasSealed && curFunc.state === 'sealed') {
        await api(page, '/api/unseal', { path: FUNC_REL, confirm_name: '功能版本', mode: 'append' });
      }
    } catch (e) {
      log('  [warn] restore 功能版本 seal state:', e.message);
    }
  }

  await browser.close();
  done('C2');
})().catch(e => { log('C2 ERROR', e.message); process.exit(2); });
