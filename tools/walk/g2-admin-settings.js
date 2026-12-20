// G2 (0.8.2 UI batch, group 2): admin page §7 + JFrog settings
// page §6 (G2 floating bar). New gate script; uses common.js only
// and changes no existing script.
//
// Asserted:
//   v2   (redesign 12-19) no IP column, no transition banner, no
//        IP editor on the admin page
//   §7.1 one row per account of /api/admin/users/list, role cell =
//        role_label
//   K3   a row menu opens on Enter and closes on Escape, focus back
//        on its menu button (also after a mouse open)
//   §7.2 delete (grade 3, §0.3): typed login — a wrong text keeps
//        「删除账号」 disabled with 「与「X」不一致」, the exact login
//        enables it; the request carries confirm_login; the row goes
//   §6.3 floating bar: hidden while nothing changed; editing a field
//        shows it with 「未保存」 on that field, 「放弃修改」 restores
//        the saved value and hides it; an illegal template (server
//        400 on preview) disables 「保存」 and shows the server text
//        verbatim; a legal edit saves (targets/set with revision) and
//        updates 「当前生效值」
//   §6.1 revision conflict: another writer saves in between → the
//        page's save is refused (409), the error is shown, the
//        current-values block is refreshed from targets/get, the
//        user's input stays, nothing is overwritten
//   §0.7 a version admin gets both shells read-only: admin page =
//        the explanation card, no list, no admin.js; settings page =
//        no inputs, no 「保存」, the bar without buttons
//   static: admin.js / settings-jfrog.js have no Chinese
//        message-text matching, no bare fetch(, assign nothing on C
//
// Fixture contract: VR_WALK_USER must be the SYSADMIN fixture
// account (walk-admin); the read-only part logs in as
// VR_WALK_RO_USER (default walk-user, a version admin) with
// VR_WALK_RO_PASS (default VR_WALK_PASS) — that account is bound to
// 198.19.0.0/24, so the walk host must reach the fixture from that
// range or the account must be bound to the walk host's IP for this
// run. Creates the probe account walk-g2-probe (IP 203.0.113.77) and
// deletes it through the UI; changes the JFrog path templates and
// restores the values it found on entry (latest revision) on exit.
// Other fixture data is untouched; can run at any position.
const { launch, shot, log, check, done, login, api, BASE, PASS } = require('./common');
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
// Probe-account passwords are generated per run: the probes are created
// and deleted inside this walk and never log in.
const probePass = () => 'walk-' + crypto.randomBytes(12).toString('hex');
const RO_USER = process.env.VR_WALK_RO_USER || 'walk-user';
const RO_PASS = process.env.VR_WALK_RO_PASS || PASS;
const PROBE = 'walk-g2-' + crypto.randomBytes(3).toString('hex');
const PROBE_IP = '203.0.113.77';

async function waitFor(page, fn, arg, ms = 10000) {
  return page.waitForFunction(fn, arg, { timeout: ms }).then(() => true).catch(() => false);
}
const activeId = page => page.evaluate(() => {
  const a = document.activeElement;
  if (!a || a === document.body) return 'body';
  return a.id || (a.hasAttribute('data-menu-btn') ? 'menu-btn:' + (a.closest('.arow') || {}).dataset.login : a.tagName.toLowerCase() + ':' + (a.textContent || '').trim().slice(0, 10));
});
function rowSel(login) { return `#admin-rows .arow[data-login="${login}"]`; }

(async () => {
  log('== G2 admin page + settings page (§7 / §6) ==');
  const { browser, ctx, page } = await launch({ viewport: { width: 1280, height: 900 } });
  await login(page);
  // API helper page: the admin page carries __VR__.csrf (common.api reads it).
  await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
  const lst = await api(page, '/api/admin/users/list', {});
  if (lst.status !== 200) { log('  VR_WALK_USER must be the sysadmin fixture account (list answered ' + lst.status + ')'); process.exit(2); }
  let tgOrig = null;
  let probeMade = false;

  try {
    // ---------- §7.1 list + F8 ----------
    const L = lst.body;
    await waitFor(page, () => document.querySelectorAll('#admin-rows .arow').length > 0);
    const rows = await page.evaluate(() => [...document.querySelectorAll('#admin-rows .arow')].map(r => ({ login: r.dataset.login, role: (r.querySelector('.role') || {}).textContent })));
    check('§7.1 one row per account, role cell = role_label', rows.length === L.users.length &&
      L.users.every(u => { const r = rows.find(x => x.login === u.login); return r && r.role.trim() === String(u.role_label || '').trim(); }), JSON.stringify(rows).slice(0, 200));
    const noip = await page.evaluate(() => ({ banner: !!document.getElementById('admin-banner'), ipEditor: !!document.getElementById('f-ips'), ipCol: [...document.querySelectorAll('#admin-table th, #admin-table .arow.head [role=columnheader]')].some(h => h.textContent.includes('允许的 IP')) }));
    check('v2 no IP column / banner / IP editor', !noip.banner && !noip.ipEditor && !noip.ipCol, JSON.stringify(noip));
    await shot(page, 'g2-admin');

    // ---------- K3 row menu Esc ----------
    const first = L.users.find(u => u.login !== PROBE) || L.users[0];
    await page.focus(`${rowSel(first.login)} [data-menu-btn]`);
    await page.keyboard.press('Enter');
    const opened = await page.evaluate(s => !!document.querySelector(s + ' .menu.is-open'), rowSel(first.login));
    await page.keyboard.press('Escape');
    await page.waitForTimeout(80);
    const k3 = await page.evaluate(s => ({ open: !!document.querySelector(s + ' .menu.is-open'), exp: document.querySelector(s + ' [data-menu-btn]').getAttribute('aria-expanded') }), rowSel(first.login));
    check('K3 row menu: Enter opens, Escape closes (aria-expanded=false)', opened && !k3.open && k3.exp === 'false', JSON.stringify(k3));
    check('K3 focus back on the row\'s menu button', (await activeId(page)) === 'menu-btn:' + first.login, await activeId(page));
    await page.click(`${rowSel(first.login)} [data-menu-btn]`);
    await page.keyboard.press('Escape');
    check('K3 mouse-opened menu: Escape closes it too', !(await page.evaluate(s => !!document.querySelector(s + ' .menu.is-open'), rowSel(first.login))));

    // ---------- §7.2 delete with typed login ----------
    const mk = await api(page, '/api/admin/users/create', { display_name: '走查探针（G2）', login: PROBE, password: probePass(), role: 'manager' });
    probeMade = mk.status === 200;
    check('setup: probe account created', probeMade, mk.text.slice(0, 160));
    await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
    await waitFor(page, s => !!document.querySelector(s), rowSel(PROBE));
    const reqs = [];
    page.on('request', r => { if (r.url().includes('/api/admin/users/delete')) reqs.push(r.postData() || ''); });
    await page.click(`${rowSel(PROBE)} [data-menu-btn]`);
    await page.click(`${rowSel(PROBE)} [data-act="delete"]`);
    await page.waitForSelector('#vr-confirm-type');
    const lab = await page.evaluate(() => ({ label: document.querySelector('label[for="vr-confirm-type"]').textContent, copy: !!document.querySelector('.modal [data-copy]') }));
    check('delete: 请输入「登录名」以确认 + 复制 button', lab.label === `请输入「${PROBE}」以确认` && lab.copy, JSON.stringify(lab));
    await page.fill('#vr-confirm-type', PROBE + 'x');
    const bad = await page.evaluate(() => ({ dis: document.querySelector('.modal [data-act="ok"]').disabled, hint: !document.getElementById('vr-confirm-hint').hidden && document.getElementById('vr-confirm-hint').textContent }));
    check('delete: a wrong text keeps 「删除账号」 disabled + live mismatch hint', bad.dis && bad.hint === `与「${PROBE}」不一致`, JSON.stringify(bad));
    await page.keyboard.press('Enter');
    await page.waitForTimeout(300);
    check('delete: Enter with a wrong text sends nothing', reqs.length === 0 && (await page.locator('.modal').count()) === 1);
    await page.fill('#vr-confirm-type', PROBE);
    check('delete: the exact login enables 「删除账号」', !(await page.evaluate(() => document.querySelector('.modal [data-act="ok"]').disabled)));
    await page.click('.modal [data-act="ok"]');
    const gone = await waitFor(page, s => !document.querySelector(s), rowSel(PROBE));
    check('delete: request carries confirm_login, row gone', gone && reqs.some(b => b.includes(`"login":"${PROBE}"`) && b.includes(`"confirm_login":"${PROBE}"`)), reqs.join(' | '));
    if (gone) probeMade = false;

    // ---------- §6 settings: floating bar ----------
    tgOrig = (await api(page, '/api/jfrog/targets/get', {})).body;
    check('setup: targets/get answered with a revision', !!tgOrig && typeof tgOrig.revision === 'number', JSON.stringify(tgOrig).slice(0, 160));
    const sp = await ctx.newPage();
    sp.errors = [];
    sp.on('pageerror', e => sp.errors.push(e.message));
    const pvAnswer = () => sp.waitForResponse(r => r.url().endsWith('/api/jfrog/targets/preview'), { timeout: 8000 }).catch(() => null);
    let pv = pvAnswer();
    await sp.goto(BASE + '/settings/jfrog', { waitUntil: 'networkidle' });
    await pv;
    const s0 = await sp.evaluate(() => ({ bar: document.getElementById('set-bar').hidden, marks: [...document.querySelectorAll('[data-unsaved-for]')].filter(m => !m.hidden).length }));
    check('§6.3 bar hidden while nothing changed, no 「未保存」', s0.bar && s0.marks === 0, JSON.stringify(s0));
    const origFunc = await sp.inputValue('#in-func');
    const LEGAL = 'example-repo/walk-g2/{批次}/';
    // T-3（设计一致性批）: the override inputs live in the 「高级」
    // <details> now — open it before filling, as a user would.
    await sp.evaluate(() => { const d = document.getElementById('set-adv'); if (d && !d.open) d.querySelector('summary').click(); });
    pv = pvAnswer();
    await sp.fill('#in-func', LEGAL);
    await pv;
    await sp.waitForTimeout(150);
    const s1 = await sp.evaluate(() => ({ bar: document.getElementById('set-bar').hidden, mark: !document.querySelector('[data-unsaved-for="in-func"]').hidden, save: document.getElementById('btn-save').disabled, txt: document.getElementById('set-bar-txt').textContent }));
    check('§6.3 edit → bar shown, 「未保存」 on the field, 保存 enabled', !s1.bar && s1.mark && !s1.save && s1.txt.includes('1 处未保存'), JSON.stringify(s1));
    await shot(sp, 'g2-settings-dirty');
    await sp.click('#btn-discard');
    await sp.waitForTimeout(200);
    const s2 = await sp.evaluate(() => ({ v: document.getElementById('in-func').value, bar: document.getElementById('set-bar').hidden, focus: (document.activeElement || {}).id }));
    check('§6.3 放弃修改 → saved value back, bar hidden, focus in the form', s2.v === origFunc && s2.bar && s2.focus === 'in-default', JSON.stringify(s2));
    pv = pvAnswer();
    await sp.fill('#in-default', 'example-repo/{版本号}/');
    const pr = await pv;
    const pj = pr ? await pr.json().catch(() => ({})) : {};
    await sp.waitForTimeout(150);
    const s3 = await sp.evaluate(() => ({ save: document.getElementById('btn-save').disabled, msg: document.getElementById('settings-result').textContent, cls: document.getElementById('settings-result').className, txt: document.getElementById('set-bar-txt').textContent }));
    check('§6.1 illegal template: preview 400, its text verbatim, 保存 disabled', !!pr && pr.status() === 400 && s3.save && s3.msg === pj.error && s3.cls.includes('err') && s3.txt.includes('路径有误'), JSON.stringify(s3) + ' status=' + (pr && pr.status()));
    await shot(sp, 'g2-settings-invalid');
    await sp.click('#btn-discard');
    // legal save
    pv = pvAnswer();
    await sp.fill('#in-func', LEGAL);
    await pv;
    const setReq = [];
    sp.on('request', r => { if (r.url().endsWith('/api/jfrog/targets/set') || r.url().endsWith('/api/jfrog/targets/get')) setReq.push(r.url().replace(BASE, '') + ' ' + (r.postData() || '')); });
    const sr = await (await Promise.all([sp.waitForResponse(r => r.url().endsWith('/api/jfrog/targets/set')), sp.click('#btn-save')]))[0];
    const sj = await sr.json().catch(() => ({}));
    await sp.waitForTimeout(300);
    const s4 = await sp.evaluate(() => ({ cur: document.getElementById('cur-func').textContent, bar: document.getElementById('set-bar').hidden }));
    check('§6.1 legal save: set carries revision, 当前生效值 updated, bar hidden', sr.status() === 200 && setReq[0].includes(`"revision":${tgOrig.revision}`) && s4.cur === LEGAL && s4.bar, JSON.stringify(s4) + ' ' + setReq[0]);
    // revision conflict: another writer saves in between
    const other = await api(page, '/api/jfrog/targets/set', { default: tgOrig.default, formal_override: tgOrig.formal_override || '', func_override: origFunc, revision: sj.revision });
    check('setup: another writer saved (revision bumped)', other.status === 200, other.text.slice(0, 120));
    setReq.length = 0;
    pv = pvAnswer();
    await sp.fill('#in-func', LEGAL + 'x/');
    await pv;
    const cr = await (await Promise.all([sp.waitForResponse(r => r.url().endsWith('/api/jfrog/targets/set')), sp.click('#btn-save')]))[0];
    const cj = await cr.json().catch(() => ({}));
    await waitFor(sp, () => document.getElementById('settings-result').textContent.includes('当前生效值'), null, 6000);
    const s5 = await sp.evaluate(() => ({ msg: document.getElementById('settings-result').textContent, cls: document.getElementById('settings-result').className, cur: document.getElementById('cur-func').textContent, input: document.getElementById('in-func').value, bar: document.getElementById('set-bar').hidden }));
    const now = (await api(page, '/api/jfrog/targets/get', {})).body || {};
    check('§6.1 conflict: set refused (409), the error shown', cr.status() === 409 && s5.cls.includes('err') && s5.msg.includes(cj.error || '\u0000'), JSON.stringify(s5).slice(0, 240));
    check('§6.1 conflict: 当前生效值 refreshed from targets/get, input kept, bar still shown', setReq.some(r => r.startsWith('/api/jfrog/targets/get')) && s5.cur === (now.func_override || '（空，用默认）') && s5.input === LEGAL + 'x/' && !s5.bar, JSON.stringify(s5).slice(0, 240));
    check('§6.1 conflict: nothing overwritten (server still has the other writer\'s value)', (now.func_override || '') === origFunc, now.func_override);
    await shot(sp, 'g2-settings-conflict');
    check('settings: no page errors', sp.errors.length === 0, sp.errors.join(' | '));
    await sp.close();

    // ---------- §0.7 version admin: read-only shells ----------
    const roCtx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    const rp = await roCtx.newPage();
    let roOk = true;
    try { await login(rp, RO_USER, RO_PASS); } catch (e) { roOk = false; log('  [info] ' + e.message); }
    check(`read-only: version admin ${RO_USER} logs in (see fixture contract in the header)`, roOk);
    if (roOk) {
      await rp.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
      const a = await rp.evaluate(() => ({ card: !!document.getElementById('admin-noadmin'), rows: !!document.getElementById('admin-rows'), js: [...document.querySelectorAll('script[src]')].some(s => s.getAttribute('src') === '/static/admin.js' || s.getAttribute('src') === '/static/dist/admin.js'), banner: !!document.getElementById('admin-banner') }));
      check('read-only admin page: explanation card, no list, no banner, no admin.js', a.card && !a.rows && !a.banner && !a.js, JSON.stringify(a));
      await rp.goto(BASE + '/settings/jfrog', { waitUntil: 'networkidle' });
      const st = await rp.evaluate(() => ({ inputs: document.querySelectorAll('#in-default, #in-formal, #in-func').length, save: !!document.getElementById('btn-save'), roBanner: !!document.getElementById('set-ro-banner'), barBtns: document.querySelectorAll('#set-ro-banner button, .actionbar button').length, cur: (document.getElementById('cur-default') || {}).textContent || '' }));
      check('read-only settings page: no inputs, no 保存, read-only notice without buttons, current values shown', st.inputs === 0 && !st.save && st.roBanner && st.barBtns === 0 && st.cur.length > 0, JSON.stringify(st));
      await shot(rp, 'g2-settings-readonly');
    }
    await roCtx.close();

    // ---------- static ----------
    const repoRoot = path.resolve(__dirname, '../..');
    for (const [label, rel] of [
      ['web/src/admin/main.tsx', 'web/src/admin/main.tsx'],
      ['web/src/settings-jfrog/main.tsx', 'web/src/settings-jfrog/main.tsx'],
    ]) {
      const src = fs.readFileSync(path.join(repoRoot, rel), 'utf8');
      const lines = src.split('\n').filter(l => !l.trim().startsWith('//'));
      const badText = lines.filter(l => /(indexOf|includes|startsWith|endsWith|match|test|search)\(\s*["'`\/][^"'`]*[\u4e00-\u9fff]/.test(l));
      check(`static: ${label} has no Chinese message-text matching`, badText.length === 0, badText.join(' || ').slice(0, 200));
      check(`static: ${label} has no bare fetch( and assigns nothing on C`, !lines.some(l => /(^|[^.\w])fetch\(/.test(l)) && !lines.some(l => /\bC\.[A-Za-z_$]+\s*=[^=]/.test(l)));
    }
  } finally {
    if (probeMade) await api(page, '/api/admin/users/delete', { login: PROBE, confirm_login: PROBE });
    if (tgOrig) {
      const cur = (await api(page, '/api/jfrog/targets/get', {})).body || {};
      const r = await api(page, '/api/jfrog/targets/set', { default: tgOrig.default, formal_override: tgOrig.formal_override || '', func_override: tgOrig.func_override || '', revision: cur.revision });
      log('  restore JFrog path templates', r.status);
      const back = (await api(page, '/api/jfrog/targets/get', {})).body || {};
      check('cleanup: path templates back to the values found on entry', back.default === tgOrig.default && (back.formal_override || '') === (tgOrig.formal_override || '') && (back.func_override || '') === (tgOrig.func_override || ''));
    }
    const left = ((await api(page, '/api/admin/users/list', {})).body || {}).users || [];
    check('cleanup: no probe account left', !left.some(u => u.login === PROBE));
  }
  await browser.close();
  done('G2 admin + settings');
})().catch(e => { log('G2 ERROR', e.message); process.exit(2); });
