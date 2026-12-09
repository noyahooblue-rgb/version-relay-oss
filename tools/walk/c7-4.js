// C7④ + the C2 停止任务 case. A long upload task runs in
// context A; first the 停止 confirm is probed (opens focused on
// 取消, Enter must not stop the task). Then context B changes
// the same account's password — per S4 that kills session A
// but keeps B. A must show the re-login guidance (never
// 「任务失败」) while the task itself completes server-side.
const { chromium } = require('playwright-core');
const fs = require('fs');
const { log, check, done, login, api, BASE, LAYER_FUNC, OUT, EXE, PASS } = require('./common');
const FUNC_REL = '走查项目/B2026/功能版本';
const shots = [];
async function shot(page, name) {
  const p = OUT + '/' + name + '.png';
  await page.screenshot({ path: p });
  shots.push(p);
  log('  [shot]', name + '.png');
}
(async () => {
  const browser = await chromium.launch({ executablePath: EXE, args: ['--no-sandbox', '--no-proxy-server'] });
  log('== C7④ session expiry mid-task (+ C2 stop) ==');
  // --- context A: start the task
  const ctxA = await browser.newContext({ viewport: { width: 1280, height: 860 } });
  const A = await ctxA.newPage();
  await login(A);
  // make both folders uploadable (rechecks passed in prep)
  await A.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await A.waitForTimeout(800);
  await A.click('#btn-jfrog');
  await A.waitForSelector('#btn-jfrog-go', { timeout: 30000 });
  await A.click('#btn-jfrog-go');
  await A.waitForSelector('#btn-jfrog-stop', { timeout: 15000 });
  log('  task running, stop button visible');
  const stA = await api(A, '/api/jfrog/latest', { path: FUNC_REL });
  const taskId = stA.body && stA.body.task && stA.body.task.task_id;
  log('  task id:', taskId, 'state:', stA.body && stA.body.task && stA.body.task.state);
  check('C7④ task is running', !!taskId);

  // --- C2 停止任务 probe: dialog opens on 取消; Enter must not stop
  await A.click('#btn-jfrog-stop');
  await A.waitForSelector('.modal', { timeout: 5000 });
  await A.waitForTimeout(250);
  const focusInfo = await A.evaluate(() => {
    const ae = document.activeElement;
    const ok = document.querySelector('.modal .btn-danger');
    return { aeText: ae ? ae.textContent.trim() : '', aeIsDanger: ae === ok, title: (document.querySelector('.modal h2') || {}).textContent || '' };
  });
  log('  stop dialog:', JSON.stringify(focusInfo));
  check('C2 stop dialog opens on 取消 (not the danger button)', !focusInfo.aeIsDanger && focusInfo.aeText.includes('取消'));
  await A.keyboard.press('Enter');
  await A.waitForTimeout(700);
  const stAfter = await api(A, '/api/jfrog/latest', { path: FUNC_REL });
  const stillRunning = stAfter.body && stAfter.body.task && stAfter.body.task.task_id === taskId &&
    ['running', 'queued'].includes(stAfter.body.task.state);
  check('C2 Enter does not stop the task', stillRunning, 'state=' + (stAfter.body && stAfter.body.task && stAfter.body.task.state));
  await A.keyboard.press('Escape');
  await A.waitForTimeout(300);
  await shot(A, 'c7-4-stop-dialog');

  // --- context B: same account changes its own password (S4)
  const ctxB = await browser.newContext({ viewport: { width: 1280, height: 860 } });
  const B = await ctxB.newPage();
  await login(B);
  await B.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  await B.click('.user-chip');
  await B.waitForSelector('#menu-password', { state: 'visible', timeout: 5000 });
  await B.click('#menu-password');
  await B.waitForSelector('#pw-cur', { timeout: 5000 });
  await B.fill('#pw-cur', PASS);
  await B.fill('#pw-new', PASS + 'b');
  await B.click('.modal [data-act="ok"]');
  const toastB = await B.waitForFunction(
    () => document.body.innerText.includes('密码已修改'), null, { timeout: 8000 }
  ).then(() => true).catch(() => false);
  check('C7④ password changed in context B (B session survives)', toastB);

  // --- A discovers its session is gone while polling
  await A.waitForFunction(() => {
    const el = document.querySelector('#jfrog-result');
    return el && el.innerText.includes('登录已过期');
  }, null, { timeout: 20000 }).catch(() => {});
  const msgA = await A.evaluate(() => document.querySelector('#jfrog-result').innerText);
  log('  A result line:', msgA);
  check('C7④ A is told to re-login', msgA.includes('登录已过期') && msgA.includes('重新登录'));
  check('C7④ A is told the task continues server-side', msgA.includes('后台任务仍在服务器上继续运行'));
  const bodyA = await A.evaluate(() => document.body.innerText);
  check('C7④ A never shows 任务失败', !bodyA.includes('任务失败'));
  await shot(A, 'c7-4-session-expired');

  // --- the task completes server-side regardless (verify via B)
  let finalState = '';
  for (let i = 0; i < 30; i++) {
    const st = await api(B, '/api/jfrog/latest', { path: FUNC_REL });
    finalState = st.body && st.body.task && st.body.task.state;
    if (['done', 'partial', 'failed', 'stopped'].includes(finalState)) break;
    await B.waitForTimeout(1500);
  }
  log('  final task state via B:', finalState);
  check('C7④ task completed server-side despite A expiring', finalState === 'done' || finalState === 'partial', 'state=' + finalState);
  // restore the fixture password for the next run (B's session
  // survived its own change, so B can change it back)
  await B.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  await B.click('.user-chip');
  await B.waitForSelector('#menu-password', { state: 'visible', timeout: 5000 });
  await B.click('#menu-password');
  await B.waitForSelector('#pw-cur', { timeout: 5000 });
  await B.fill('#pw-cur', PASS + 'b');
  await B.fill('#pw-new', PASS);
  await B.click('.modal [data-act="ok"]');
  await B.waitForFunction(() => document.body.innerText.includes('密码已修改'), null, { timeout: 8000 }).catch(() => {});
  log('  fixture password restored');
  fs.writeFileSync('/tmp/c7-4-shots.json', JSON.stringify(shots));
  await browser.close();
  done('C7④');
})().catch(e => { log('C7④ ERROR', e.message); process.exit(2); });
