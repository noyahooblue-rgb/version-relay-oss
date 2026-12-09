// C4: copy actions where the async Clipboard API is absent.
// A genuine non-loopback origin is unreachable from inside this
// sandbox (the LAN address hairpins through the egress gateway,
// direct TCP to non-loopback addresses is denied, and there is
// no NET_ADMIN), so the field condition is reproduced by
// removing navigator.clipboard in the real page — the exact
// condition VR.copyText branches on — and exercising the real
// fallback chain on the real buttons:
//   tier 1: hidden textarea + execCommand('copy') succeeds
//   tier 2: execCommand refused -> manual-copy dialog (design §9)
// The IP-binding observations are genuine: from this source
// (127.0.0.1, not in walk-user's binding) its login is refused
// with the current-IP hint, while the transition account logs
// in. A real-LAN-origin pass remains a field (M8) item.
const { launch, shot, log, check, done, login, api, BASE, LAYER_FUNC, OUT, PASS, STUB_STATE } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';

async function sealLayer(page) {
  const st = await api(page, '/api/seal/layer-status', { path: FUNC_REL });
  log('  layer-status:', st.status, st.text.slice(0, 120));
  if (st.body && st.body.state === 'sealed') return;
  const r = await api(page, '/api/seal', { path: FUNC_REL });
  log('  seal:', r.status, r.text.slice(0, 120));
  if (r.body && r.body.task_id) {
    for (let i = 0; i < 60; i++) {
      const s = await api(page, '/api/seal/status', { task_id: r.body.task_id });
      if (s.body && (s.body.state === 'done' || s.body.state === 'failed')) { log('  seal task:', s.body.state); break; }
      await page.waitForTimeout(400);
    }
  }
}

(async () => {
  log('== C4 copies without the Clipboard API ==');
  const { browser, page } = await launch();
  await login(page);
  await sealLayer(page);
  // Blocked cards only derive within one seal generation: the
  // folders must first be UPLOADED under the current seal, then
  // the remote is corrupted, then a recheck surfaces 需先清理远端.
  const lp = await api(page, '/api/jfrog/plan', { path: FUNC_REL, light: true }); // H3：先取轻量计划 digest 再发起（0.8.2 UI p1 集成同步）
  const up = await api(page, '/api/jfrog/upload', { path: FUNC_REL, folders: ['WALK_1.1.0-beta_B2026', 'WALK_1.1.0-beta2_B2026'], plan_digest: (lp.body || {}).plan_digest || '' });
  log('  upload task:', up.status, up.text.slice(0, 120));
  if (up.body && up.body.task_id) {
    for (let i = 0; i < 60; i++) {
      const s = await api(page, '/api/jfrog/status', { task_id: up.body.task_id });
      if (s.body && ['done', 'partial', 'failed', 'stopped', 'interrupted'].includes(s.body.state)) { log('  task state:', s.body.state); break; }
      await page.waitForTimeout(500);
    }
  }
  // Corrupt the remote copies of both folders' 发布说明.md.
  // The state path comes from common.js (VR_STUB_STATE, else
  // $VR_FIXTURE_DIR/jfrog-state.json) and is handed to the
  // Python snippet through its environment.
  if (!STUB_STATE) { log('  VR_STUB_STATE / VR_FIXTURE_DIR not set — cannot corrupt the stub remote'); process.exit(2); }
  require('child_process').execSync(`python3 -c "
import json, os
p=os.environ['VR_STUB_STATE']
st=json.load(open(p))
for k in list(st['files']):
    if k.endswith('/发布说明.md') and 'beta' in k: st['files'][k]='0'*64
json.dump(st, open(p,'w'), ensure_ascii=False)
print('corrupted remote hashes')
"`, { stdio: 'inherit', env: { ...process.env, VR_STUB_STATE: STUB_STATE } });
  for (const f of ['WALK_1.1.0-beta_B2026', 'WALK_1.1.0-beta2_B2026']) {
    const rc = await api(page, '/api/jfrog/recheck', { path: FUNC_REL, folder: f });
    log('  recheck', f, rc.status, rc.text.slice(0, 100));
  }

  // ---- IP binding from an unbound source (fresh context) ----
  const ctx2 = await browser.newContext();
  const p2 = await ctx2.newPage();
  await p2.goto(BASE + '/login', { waitUntil: 'networkidle' });
  await p2.fill('input[name="username"], input#username, input[type="text"]', 'walk-user');
  await p2.fill('input[name="password"], input#password, input[type="password"]', PASS);
  await Promise.all([
    p2.waitForLoadState('networkidle').catch(() => {}),
    p2.click('button[type="submit"], button:has-text("登录")'),
  ]);
  const failText = await p2.evaluate(() => document.body.innerText);
  check('C4 IP-bound account refused from an unbound source', p2.url().includes('/login'));
  const hint = failText.match(/你当前的 IP 是 [^\n]*/);
  check('C4 login page shows the current-IP hint', !!hint, hint ? hint[0] : failText.slice(0, 120));
  await p2.screenshot({ path: OUT + '/c4-login-ip-hint.png' });
  await ctx2.close();

  // ---- copy fallback on the JFrog panel ----
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(1200);
  const cards = await page.evaluate(() => ({
    blockedCards: document.querySelectorAll('.jrow.is-blocked').length,
    copyPathBtns: document.querySelectorAll('[data-copy]').length,
    adminBtn: !!document.querySelector('#btn-copy-admin'),
  }));
  log('  jfrog panel:', JSON.stringify(cards));
  check('C4 two blocked cards render', cards.blockedCards >= 2, JSON.stringify(cards));
  check('C4 复制给管理员 strip present', cards.adminBtn);

  await page.evaluate(() => {
    // Remove the async Clipboard API (the non-secure-context
    // condition) and record execCommand calls.
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
    window.__exec = [];
    window.__origExec = document.execCommand.bind(document);
    document.execCommand = function (cmd) {
      let r = false;
      try { r = window.__origExec(cmd); } catch (e) {}
      window.__exec.push({ cmd, result: r });
      return r;
    };
  });
  const clipNow = await page.evaluate(() => typeof navigator.clipboard);
  check('C4 clipboard API removed for the test', clipNow === 'undefined');

  async function clickCopy(selector, label) {
    await page.evaluate(() => { window.__exec = []; });
    await page.locator(selector).first().click();
    await page.waitForTimeout(700);
    const res = await page.evaluate(() => ({ exec: window.__exec, manual: !!document.querySelector('#vr-manual-copy') }));
    const btnText = await page.locator(selector).first().innerText().catch(() => '');
    log(`  ${label}: exec=`, JSON.stringify(res.exec), 'manual=', res.manual, 'btn=', btnText.trim());
    check(`C4 ${label}: tier-1 fallback (execCommand) copies`, res.exec.some(e => e.cmd === 'copy' && e.result) && btnText.includes('已复制'));
  }
  await clickCopy('[data-copy]', '复制路径');
  await clickCopy('#btn-copy-admin', '复制给 JFrog 管理员');
  await shot(page, 'c4-blocked-cards');

  // Tier 2: execCommand refused -> manual-copy dialog.
  await page.evaluate(() => {
    document.execCommand = function (cmd) { window.__exec.push({ cmd, result: false }); return false; };
  });
  await page.locator('[data-copy]').first().click();
  await page.waitForSelector('#vr-manual-copy', { timeout: 5000 }).catch(() => {});
  const manual = await page.evaluate(() => {
    const ta = document.querySelector('#vr-manual-copy');
    return ta ? { present: true, value: ta.value, selected: ta.selectionStart === 0 && ta.selectionEnd === ta.value.length } : { present: false };
  });
  log('  manual-copy dialog:', JSON.stringify(manual));
  check('C4 tier-2: manual-copy dialog shows the text selected', manual.present && manual.selected && manual.value.length > 0, JSON.stringify(manual));
  await shot(page, 'c4-manual-copy');
  await page.keyboard.press('Escape');

  // F2 (0.8.1, §13.9 item 10): the
  // 「复制给 JFrog 管理员」 text ends with 「提交人：<姓名>」.
  // execCommand still refuses (tier-2 mode), so the manual
  // dialog carries the full text.
  await page.locator('#btn-copy-admin').first().click();
  await page.waitForSelector('#vr-manual-copy', { timeout: 5000 }).catch(() => {});
  const adminText = await page.evaluate(() => {
    const ta = document.querySelector('#vr-manual-copy');
    return ta ? ta.value : '';
  });
  const lastLine = (adminText.trim().split('\n').pop() || '');
  log('  admin copy text last line:', lastLine);
  check('C4 F2: admin copy text ends with 提交人：<姓名>', /^提交人：.+/.test(lastLine), lastLine);
  await page.keyboard.press('Escape');
  await browser.close();
  done('C4');
})().catch(e => { log('C4 ERROR', e.message); process.exit(2); });
