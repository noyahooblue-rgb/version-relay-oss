// 原型对照夹具的网页流程驱动（seed.py 调用）。登录走 seed.py 铸造的
// 夹具会话 cookie（proto/tokens.json；会话 IP 记为原型工位 IP，
// 等同本人先前已从工位机登录——见 seed.py 头注），不走登录表单。
// 子命令：
//   seal-layers  DEMO-USER-A封版 Q3 正式 / Q2 正式 / Q2 功能三层
//   seal-upload-b DEMO-USER-B封版 Q4 功能层 → 只传 V1.2.0B（造上次上传记录）
//   unseal-q4    DEMO-USER-A解封 Q4 功能层（→ 原型 flow=unsealed 态）
//   seal-q4      DEMO-USER-A封版 Q4 功能层
//   start-task   DEMO-USER-A发起 A/B/C 上传任务（B/C 被远端检查拦下），不等完成
const fs = require('fs');
const path = require('path');
const { launch, api, log } = require(path.join(__dirname, '..', 'walk', 'common.js'));

const BASE = process.env.VR_WALK_BASE;
const TOKENS = JSON.parse(fs.readFileSync(process.env.VR_PROTO_TOKENS, 'utf8'));
const PROJ = '示例项目';
const Q4_FUNC = PROJ + '/2026Q4/功能版本';
const LAYERS = [PROJ + '/2026Q3/正式版本', PROJ + '/2026Q2/正式版本', PROJ + '/2026Q2/功能版本'];

async function sessionPage(browser, user) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  await ctx.addCookies([{ name: 'vr_session', value: TOKENS[user], url: BASE }]);
  const page = await ctx.newPage();
  await page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  if (page.url().includes('/login')) throw new Error('minted session rejected for ' + user);
  log('  session ok as', user);
  return page;
}

async function waitSeal(page, taskId) {
  for (let i = 0; i < 300; i++) {
    const s = await api(page, '/api/seal/status', { task_id: taskId });
    if (s.body && (s.body.state === 'done' || s.body.state === 'failed')) return s.body.state;
    await page.waitForTimeout(500);
  }
  return 'timeout';
}
async function sealLayer(page, rel) {
  const st = await api(page, '/api/seal/layer-status', { path: rel });
  if (st.body && st.body.state === 'sealed') { log('already sealed:', rel); return true; }
  const r = await api(page, '/api/seal', { path: rel });
  if (!r.body || !r.body.task_id) { log('seal start failed:', rel, r.status, r.text); return false; }
  const done = await waitSeal(page, r.body.task_id);
  log('seal', rel, '->', done);
  return done === 'done';
}
async function waitTask(page, id, n) {
  for (let i = 0; i < (n || 240); i++) {
    const s = await api(page, '/api/jfrog/status', { task_id: id });
    if (s.body && !['running', 'queued'].includes(s.body.state)) return s.body.state;
    await page.waitForTimeout(500);
  }
  return 'timeout';
}

(async () => {
  const cmd = process.argv[2];
  const { browser } = await launch({ viewport: { width: 1280, height: 900 } });
  try {
    if (cmd === 'seal-layers') {
      const page = await sessionPage(browser, 'demo-user-a');
      for (const rel of LAYERS) if (!(await sealLayer(page, rel))) process.exitCode = 1;
    } else if (cmd === 'seal-upload-b') {
      const page = await sessionPage(browser, 'demo-user-b');
      if (!(await sealLayer(page, Q4_FUNC))) { process.exitCode = 1; return; }
      const plan = await api(page, '/api/jfrog/plan', { path: Q4_FUNC, light: true });
      const up = await api(page, '/api/jfrog/upload', {
        path: Q4_FUNC, folders: ['V1.2.0B'], plan_digest: plan.body && plan.body.plan_digest,
      });
      log('phase1 upload B:', up.status, up.text.slice(0, 120));
      if (up.body && up.body.task_id) log('  task ->', await waitTask(page, up.body.task_id));
      else process.exitCode = 1;
    } else if (cmd === 'unseal-q4') {
      const page = await sessionPage(browser, 'demo-user-a');
      const un = await api(page, '/api/unseal', { path: Q4_FUNC, confirm_name: '功能版本' });
      log('unseal:', un.status, un.text.slice(0, 120));
      if (un.status !== 200) process.exitCode = 1;
    } else if (cmd === 'seal-q4') {
      const page = await sessionPage(browser, 'demo-user-a');
      if (!(await sealLayer(page, Q4_FUNC))) process.exitCode = 1;
    } else if (cmd === 'start-task') {
      const page = await sessionPage(browser, 'demo-user-a');
      const plan = await api(page, '/api/jfrog/plan', { path: Q4_FUNC });
      log('plan folders:', JSON.stringify((plan.body && plan.body.folders || []).map(f => [f.name, f.precheck])).slice(0, 300));
      const up = await api(page, '/api/jfrog/upload', {
        path: Q4_FUNC, folders: ['V1.2.0A', 'V1.2.0B', 'V1.2.0C'],
        plan_digest: plan.body && plan.body.plan_digest,
      });
      log('start-task:', up.status, up.text.slice(0, 200));
      if (up.body && up.body.task_id) {
        for (let i = 0; i < 60; i++) {
          const s = await api(page, '/api/jfrog/status', { task_id: up.body.task_id });
          if (s.body && s.body.state === 'running') { log('task running'); break; }
          await page.waitForTimeout(500);
        }
      } else process.exitCode = 1;
    } else {
      log('unknown phase command:', cmd);
      process.exitCode = 2;
    }
  } finally {
    await browser.close();
  }
})().catch(e => { console.error(e); process.exit(1); });
