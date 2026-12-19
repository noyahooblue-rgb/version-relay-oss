// FB-10(a) structural assertions (the
// two-layer standard for FB-10: (a) structural assertions land
// in 0.8.2, (b) visual pixel-diff in 0.9). One command:
//
//   VR_WALK_PASS=… node fb10-structure.js
//
// Every check name carries page + state + component, so a
// failure line says exactly which page, which state and which
// component broke. Read-only against the fixture: it creates
// and deletes nothing.
const { launch, log, check, done, login, BASE, LAYER_FORMAL, LAYER_FUNC, enc } = require('./common');

const vis = (el) => {
  if (!el) return false;
  const r = el.getBoundingClientRect();
  return r.width > 0 && r.height > 0;
};

(async () => {
  log('== FB-10(a) structure: every page, every main state ==');
  const { browser, ctx, page } = await launch();
  await login(page);

  // ---------- 发布页 · 已封版层（功能版本） ----------
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForSelector('#layer-steps .step', { timeout: 10000 }).catch(() => {});
  await page.waitForFunction(() => window.VRC && window.VRC.layerStatus, { timeout: 5000 }).catch(() => {});
  await page.waitForTimeout(600);
  const sealed = await page.evaluate((visSrc) => {
    const visFn = eval('(' + visSrc + ')');
    const steps = [...document.querySelectorAll('#layer-steps .step')];
    const cards = [...document.querySelectorAll('#jfrog-detail > *')];
    const lsFolders = {};
    ((window.VRC.layerStatus || {}).folders || []).forEach(f => { lsFolders[f.name] = f; });
    return {
      hero: !!document.getElementById('layer-hero'),
      sealCap: (document.getElementById('seal-cap') || {}).textContent || '',
      stepOrder: steps.map(s => s.getAttribute('data-step')),
      ariaCur: steps.filter(s => s.getAttribute('aria-current') === 'step').map(s => s.getAttribute('data-step') + ':' + s.getAttribute('data-state')),
      primaries: [...document.querySelectorAll('main .btn-primary')].filter(b => visFn(b) && !b.closest('.menu')).map(b => b.id),
      sealBtn: visFn(document.getElementById('btn-seal')),
      pickFiles: visFn(document.getElementById('btn-pick-files')),
      mkdir: visFn(document.getElementById('btn-mkdir')),
      cards: cards.length,
      cardCaps: cards.map(c => c.querySelectorAll('.cap').length),
      cardMetas: cards.map(c => ({
        name: c.getAttribute('data-folder') || '',
        meta: (c.querySelector('.meta') || {}).textContent || '',
        want: (() => { const f = lsFolders[c.getAttribute('data-folder')]; return f ? f.file_count + ' 个文件 · ' + window.VRC.fmtSize(f.total_size) : null; })(),
        size: (() => { const f = lsFolders[c.getAttribute('data-folder')]; return f ? f.total_size : null; })(),
      })),
      jfBox: !!document.getElementById('jfrog-box'),
      // 收尾批 #2: cards the JFrog derivation judges blocked
      // (is-blocked) must not be ticked or tickable.
      blockedCards: cards.filter(c => c.classList.contains('is-blocked')).map(c => {
        const cb = c.querySelector('input.vf-pick');
        return { name: c.getAttribute('data-folder') || '', hasBox: !!cb,
          disabled: cb ? cb.disabled : null, checked: cb ? cb.checked : null,
          picked: c.classList.contains('is-picked') };
      }),
    };
  }, vis.toString());
  check('FB-10 发布页（已封版）: Hero 存在', sealed.hero);
  check('FB-10 发布页（已封版）: Hero 主胶囊为「已封版」', sealed.sealCap.includes('已封版'), sealed.sealCap.trim());
  check('FB-10 发布页（已封版）: 四步步骤条齐全且顺序 upload→seal→verify→jfrog',
    JSON.stringify(sealed.stepOrder) === '["upload","seal","verify","jfrog"]', JSON.stringify(sealed.stepOrder));
  check('FB-10 发布页（已封版）: aria-current=step 至多一个且落在 current/partial 步',
    sealed.ariaCur.length <= 1 && sealed.ariaCur.every(x => /:(current|partial)$/.test(x)), JSON.stringify(sealed.ariaCur));
  check('FB-10 发布页（已封版）: 只有一个主按钮（#btn-jfrog）',
    JSON.stringify(sealed.primaries) === '["btn-jfrog"]', JSON.stringify(sealed.primaries));
  check('FB-10 发布页（已封版）: 写操作按钮不出现（封版/上传文件/新建文件夹）',
    !sealed.sealBtn && !sealed.pickFiles && !sealed.mkdir, JSON.stringify(sealed));
  check('FB-10 发布页（已封版）: JFrog 区存在且版本文件夹卡片网格 ≥1 卡',
    sealed.jfBox && sealed.cards >= 1, 'cards=' + sealed.cards);
  check('FB-10 发布页（已封版）: 每卡恰好一个主胶囊',
    sealed.cards >= 1 && sealed.cardCaps.every(n => n === 1), JSON.stringify(sealed.cardCaps));
  // 收尾批 #2: a blocked folder is never in the
  // ticked state — box present, disabled, unchecked, and the
  // card carries no picked tint. Requires ≥1 blocked card in
  // the fixture so the assertion is not vacuous.
  check('收尾批 #2 发布页（已封版）: 拦截文件夹勾选框置灰且未勾选、无已选底色',
    sealed.blockedCards.length >= 1 && sealed.blockedCards.every(b => b.hasBox && b.disabled === true && b.checked === false && !b.picked),
    JSON.stringify(sealed.blockedCards));
  // #7 (0.8.3): the card meta line must render the manifest
  // folder's total_size — the pre-fix code read a nonexistent
  // `total_bytes` field and every card showed 「0 B」.
  const sizedCards = sealed.cardMetas.filter(m => m.want !== null && m.size > 0);
  check('#7 发布页（已封版）: 卡片大小按 total_size 呈现（非恒 0 B），与 layer-status 数据逐字一致',
    sizedCards.length >= 1 && sizedCards.every(m => m.meta === m.want),
    JSON.stringify(sealed.cardMetas).slice(0, 200));

  // 0.8.4 #1: on the blocked card, every expand arrow
  // sits on the same line as its text — the fold summary
  // (0.8.4 #2) and the mismatch-detail summary inside it — at
  // 1280 / 1440 / 1920. Same line = the arrow's vertical centre
  // lies within the first line box of the text and the two
  // centres differ by ≤ 3px; the arrow is not on a line of its
  // own. The folds are opened for the check and closed again.
  const vp0 = page.viewportSize();
  for (const w of [1280, 1440, 1920]) {
    await page.setViewportSize({ width: w, height: 900 });
    await page.waitForTimeout(300);
    const arrows = await page.evaluate(() => {
      const card = document.querySelector('#jfrog-detail article.is-blocked');
      if (!card) return { card: false, rows: [] };
      const opened = [...card.querySelectorAll('details')].filter(d => !d.open);
      opened.forEach(d => { d.open = true; });
      const firstLine = (sum, arrow) => {
        // the summary's first visible text (its first line), as rendered
        const walk = document.createTreeWalker(sum, NodeFilter.SHOW_TEXT);
        while (walk.nextNode()) {
          const n = walk.currentNode;
          if (!n.nodeValue.trim()) continue;
          if (n.parentElement.checkVisibility && !n.parentElement.checkVisibility()) continue;
          const r = document.createRange();
          r.selectNodeContents(n);
          const rects = [...r.getClientRects()].filter(x => x.width > 0);
          return rects.length ? rects[0] : null;
        }
        return null;
      };
      const rows = [...card.querySelectorAll('details > summary')].map(sum => {
        const arrow = sum.querySelector('svg.chev') || sum.querySelector('svg.i');
        const a = arrow ? arrow.getBoundingClientRect() : null;
        const t = arrow ? firstLine(sum, arrow) : null;
        if (!a || !t) return { ok: false, why: 'no arrow / text' };
        const ac = (a.top + a.bottom) / 2, tc = (t.top + t.bottom) / 2;
        return { ok: ac >= t.top && ac <= t.bottom && Math.abs(ac - tc) <= 3,
          kind: sum.parentElement.className, arrowMid: Math.round(ac), textTop: Math.round(t.top), textBottom: Math.round(t.bottom) };
      });
      opened.forEach(d => { d.open = false; });
      return { card: true, rows };
    });
    check('0.8.4 #1 发布页（已封版，' + w + '）: 拦截卡展开箭头与首行文字同行（折叠摘要 + 明细摘要）',
      arrows.card && arrows.rows.length >= 2 && arrows.rows.every(r => r.ok), JSON.stringify(arrows));
  }
  if (vp0) await page.setViewportSize(vp0);
  await page.waitForTimeout(200);

  // ---------- 发布页 · 未封版层（正式版本） ----------
  await page.goto(BASE + LAYER_FORMAL, { waitUntil: 'networkidle' });
  await page.waitForSelector('#layer-steps .step', { timeout: 10000 }).catch(() => {});
  await page.waitForFunction(() => window.VRC && window.VRC.layerStatus, { timeout: 5000 }).catch(() => {});
  await page.waitForTimeout(600);
  const open = await page.evaluate((visSrc) => {
    const visFn = eval('(' + visSrc + ')');
    const g = id => document.querySelector('#layer-steps [data-step="' + id + '"]');
    const steps = [...document.querySelectorAll('#layer-steps .step')];
    const ls = window.VRC.layerStatus || {};
    return {
      hero: !!document.getElementById('layer-hero'),
      sealCap: (document.getElementById('seal-cap') || {}).textContent || '',
      stepOrder: steps.map(s => s.getAttribute('data-step')),
      jfState: (g('jfrog') || {}).getAttribute ? g('jfrog').getAttribute('data-state') : '',
      jfTip: (g('jfrog') || {}).getAttribute ? (g('jfrog').getAttribute('data-tip') || '') : '',
      vfTip: (g('verify') || {}).getAttribute ? (g('verify').getAttribute('data-tip') || '') : '',
      sealBtn: visFn(document.getElementById('btn-seal')),
      jfBtn: visFn(document.getElementById('btn-jfrog')),
      primaries: [...document.querySelectorAll('main .btn-primary')].filter(b => visFn(b) && !b.closest('.menu')).map(b => b.id),
      lsState: ls.state || '',
      lsFiles: ls.file_count,
      lsSize: ls.total_size,
      statFiles: (document.getElementById('stat-files') || {}).textContent || '',
      statSize: (document.getElementById('stat-size') || {}).textContent || '',
    };
  }, vis.toString());
  check('FB-10 发布页（未封版）: Hero 存在且主胶囊为「未封版」', open.hero && open.sealCap.includes('未封版'), open.sealCap.trim());
  check('FB-10 发布页（未封版）: 四步步骤条齐全且顺序 upload→seal→verify→jfrog',
    JSON.stringify(open.stepOrder) === '["upload","seal","verify","jfrog"]', JSON.stringify(open.stepOrder));
  check('FB-10 发布页（未封版）: 只有一个主按钮（#btn-seal）且「上传到 JFrog」不出现',
    JSON.stringify(open.primaries) === '["btn-seal"]' && open.sealBtn && !open.jfBtn, JSON.stringify(open.primaries));
  check('N-03 发布页（未封版）: JFrog 步为 todo，悬停「尚未完成：…封版后可上传到 JFrog」',
    open.jfState === 'todo' && open.jfTip.startsWith('尚未完成') && open.jfTip.includes('封版后可上传到 JFrog'), open.jfState + ' / ' + open.jfTip);
  check('N-03 发布页（未封版）: 验证步悬停「尚未完成」开头',
    open.vfTip.startsWith('尚未完成'), open.vfTip);
  // #7 (0.8.3): an UNSEALED layer's status must still carry the
  // header statistics (server-side disk 口径）, and the Hero must
  // render them — pre-fix the API omitted file_count/total_size
  // unless a seal record existed, so both stats were blank/0.
  check('#7 发布页（未封版）: 头部统计（总文件数/总大小）在未封版时也呈现且与状态数据一致',
    open.lsState === 'unsealed' && open.lsFiles > 0 && open.lsSize > 0 &&
    open.statFiles === String(open.lsFiles) && open.statSize !== '' && open.statSize !== '0 B',
    'ls=' + open.lsFiles + '/' + open.lsSize + ' hero=' + open.statFiles + '/' + open.statSize);

  // ---------- 版本文件夹页（功能版本层内一个版本文件夹） ----------
  const FOLDER = `/browse/${enc('走查项目')}/${enc('B2026')}/${enc('功能版本')}/${enc('WALK_1.1.0-beta_B2026')}`;
  await page.goto(BASE + FOLDER, { waitUntil: 'networkidle' });
  await page.waitForTimeout(400);
  const folder = await page.evaluate((visSrc) => {
    const visFn = eval('(' + visSrc + ')');
    const head = document.querySelector('#entries .frow.head');
    const rows = [...document.querySelectorAll('#entries .frow[data-name]')];
    return {
      entries: !!document.getElementById('entries'),
      headText: head ? head.textContent : '',
      rows: rows.length,
      rowCaps: rows.map(r => r.querySelectorAll('.cap').length),
      primaries: [...document.querySelectorAll('main .btn-primary')].filter(b => visFn(b) && !b.closest('.menu')).map(b => b.id),
    };
  }, vis.toString());
  check('FB-10 版本文件夹页： 文件表存在且表头含「上传人」列（深度 5）',
    folder.entries && folder.headText.includes('上传人'), folder.headText.replace(/\s+/g, ' ').slice(0, 60));
  check('FB-10 版本文件夹页： 文件行 ≥1 且每行至多一个主胶囊',
    folder.rows >= 1 && folder.rowCaps.every(n => n <= 1), 'rows=' + folder.rows + ' caps=' + JSON.stringify(folder.rowCaps));
  check('FB-10 版本文件夹页： 主按钮至多一个', folder.primaries.length <= 1, JSON.stringify(folder.primaries));

  // ---------- 顶栏（第三批尾批：1280 回退修复， 要求补两条） ----------
  // Still on the folder page: its crumbs are five levels deep
  // (存储根 › 走查项目 › B2026 › 功能版本 › 本文件夹）, the trail
  // that overflowed at 1280 before the fix.
  const topbar = await page.evaluate(() => {
    const slot = document.getElementById('topbar-crumbs');
    const cur = slot ? slot.querySelector('[aria-current="page"]') : null;
    const uname = document.querySelector('.user-name');
    const sr = slot ? slot.getBoundingClientRect() : null;
    const cr = cur ? cur.getBoundingClientRect() : null;
    const nr = uname ? uname.getBoundingClientRect() : null;
    return {
      curText: cur ? (cur.textContent || '').trim() : '',
      curInside: !!(sr && cr && cr.width > 0 && cr.left >= sr.left - 1 && cr.right <= sr.right + 1),
      curNoCut: !!(cur && cur.scrollWidth <= cur.clientWidth + 1),
      userText: uname ? (uname.textContent || '').trim() : '',
      userNowrap: uname ? getComputedStyle(uname).whiteSpace === 'nowrap' : false,
      userOneLine: !!(nr && nr.height > 0 && nr.height < 30),
    };
  });
  check('FB-10 顶栏（尾批）: 当前层面包屑完整显示、不被截断',
    topbar.curText === 'WALK_1.1.0-beta_B2026' && topbar.curInside && topbar.curNoCut,
    JSON.stringify(topbar));
  check('FB-10 顶栏（尾批）: 用户名单行显示、不折行',
    topbar.userText.length > 0 && topbar.userNowrap && topbar.userOneLine,
    JSON.stringify(topbar));

  // ---------- 顶栏 1920（收尾批 #1,: 宽屏不得误折叠） ----------
  // On the publish page (the page in 1920 screenshot):
  // the four-level trail fits the 1200px bar once the search
  // box gives way first and the fit is measured on the settled
  // bar — no .is-folded, no hidden middle item, current layer
  // complete. (The folder page's five-level trail is a genuine
  // overflow — 464px of trail + two full-text capsules exceed
  // the column by ~134px even with the search at its minimum —
  // so it keeps folding there, as the rule allows.)
  await page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await page.waitForTimeout(600);
  await page.setViewportSize({ width: 1920, height: 900 });
  await page.waitForTimeout(700);
  const topbar1920 = await page.evaluate(() => {
    const slot = document.getElementById('topbar-crumbs');
    const cur = slot ? slot.querySelector('[aria-current="page"]') : null;
    const hidden = slot ? [...slot.querySelectorAll('[data-fold]')].filter(e => getComputedStyle(e).display === 'none').length : -1;
    return {
      folded: slot ? slot.classList.contains('is-folded') : null,
      hiddenFolded: hidden,
      curText: cur ? (cur.textContent || '').trim() : '',
      curNoCut: !!(cur && cur.scrollWidth <= cur.clientWidth + 1),
      trail: slot ? (slot.textContent || '').replace(/\s+/g, ' ').trim() : '',
    };
  });
  check('收尾批 #1 顶栏（1920）: 发布页面包屑不折叠、中间层全显、当前层完整',
    topbar1920.folded === false && topbar1920.hiddenFolded === 0 &&
    topbar1920.curText === '功能版本' && topbar1920.curNoCut,
    JSON.stringify(topbar1920));
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.waitForTimeout(300);

  // ---------- 空间页 /settings/space ----------
  await page.goto(BASE + '/settings/space', { waitUntil: 'networkidle' });
  await page.waitForTimeout(400);
  const space = await page.evaluate(() => ({
    numbers: (document.getElementById('space-numbers') || {}).textContent || '',
    metrics: document.querySelectorAll('.sp-metrics .sp-metric').length,
    batches: !!document.getElementById('batch-list'),
    trash: !!document.getElementById('trash-table'),
    barRole: (document.getElementById('space-bar') || {}).getAttribute ? document.getElementById('space-bar').getAttribute('role') : null,
  }));
  check('FB-10 空间页： 用量数字区 + 四项指标 + 批次区 + 回收区齐全（设上限时带 meter）',
    space.numbers.trim().length > 0 && space.metrics === 4 && space.batches && space.trash && (space.barRole === null || space.barRole === 'meter' || space.barRole === 'progressbar'),
    JSON.stringify(space).slice(0, 180));

  // ---------- 审计页 /admin/audit ----------
  await page.goto(BASE + '/admin/audit', { waitUntil: 'networkidle' });
  await page.waitForTimeout(400);
  const audit = await page.evaluate(() => ({
    form: !!document.getElementById('aud-form'),
    table: !!document.getElementById('aud-table') && (!!document.getElementById('aud-rows') || !!document.querySelector('#aud-table .aud-blank')),
    pager: !!document.getElementById('aud-pager'),
    msg: !!document.getElementById('aud-msg'),
    user: !!document.getElementById('aud-user'),
    action: !!document.getElementById('aud-action'),
  }));
  check('FB-10 审计页： 筛选表单（用户/动作）+ 结果表/空态 + 分页 + 消息区齐全',
    audit.form && audit.table && audit.pager && audit.msg && audit.user && audit.action, JSON.stringify(audit));

  // ---------- 管理页 /admin/users ----------
  await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
  await page.waitForTimeout(400);
  const admin = await page.evaluate((visSrc) => {
    const visFn = eval('(' + visSrc + ')');
    return {
      rows: document.querySelectorAll('#admin-rows .arow').length,
      primaries: [...document.querySelectorAll('main .btn-primary')].filter(b => visFn(b) && !b.closest('.menu') && !b.closest('.sheet')).map(b => b.id),
    };
  }, vis.toString());
  check('FB-10 管理页： 账号行 ≥1', admin.rows >= 1, 'rows=' + admin.rows);
  check('FB-10 管理页： 只有一个主按钮（#btn-new-user）',
    JSON.stringify(admin.primaries) === '["btn-new-user"]', JSON.stringify(admin.primaries));

  // ---------- 设置页 /settings/jfrog ----------
  await page.goto(BASE + '/settings/jfrog', { waitUntil: 'networkidle' });
  await page.waitForTimeout(400);
  const settings = await page.evaluate(() => ({
    def: !!document.getElementById('in-default'),
    func: !!document.getElementById('in-func'),
    bar: !!document.getElementById('set-bar'),
    save: !!document.getElementById('btn-save'),
  }));
  check('FB-10 设置页： 路径模板输入（默认/功能版本覆盖）+ 保存栏 + 保存按钮齐全',
    settings.def && settings.func && settings.bar && settings.save, JSON.stringify(settings));

  await browser.close();

  // ---------- 未登录 ----------
  const anon = await launch();
  await anon.page.goto(BASE + '/browse/', { waitUntil: 'networkidle' });
  await anon.page.waitForTimeout(400);
  const anonHome = await anon.page.evaluate(() => ({
    loginLink: [...document.querySelectorAll('a')].some(a => (a.getAttribute('href') || '') === '/login' && a.textContent.trim() === '登录系统'),
    adminLinks: [...document.querySelectorAll('a[href^="/admin"], a[href^="/settings"]')].filter(a => { const r = a.getBoundingClientRect(); return r.width && r.height; }).length,
    delBtns: document.querySelectorAll('[data-del-path]').length,
  }));
  check('FB-10 未登录： 顶栏只有「登录系统」入口', anonHome.loginLink, JSON.stringify(anonHome));
  check('FB-10 未登录： 不出现任何管理/设置入口与删除按钮', anonHome.adminLinks === 0 && anonHome.delBtns === 0, JSON.stringify(anonHome));
  await anon.page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
  check('FB-10 未登录： 管理页直达被挡到登录页', anon.page.url().includes('/login'), anon.page.url());
  await anon.page.goto(BASE + LAYER_FUNC, { waitUntil: 'networkidle' });
  await anon.page.waitForTimeout(400);
  const anonLayer = await anon.page.evaluate(() => ({
    seal: !!document.getElementById('btn-seal'),
    jf: !!document.getElementById('btn-jfrog'),
    del: document.querySelectorAll('[data-del-path]').length,
  }));
  check('FB-10 未登录： 发布页无封版/上传 JFrog 按钮、无删除按钮',
    !anonLayer.seal && !anonLayer.jf && anonLayer.del === 0, JSON.stringify(anonLayer));
  await anon.browser.close();

  done('FB-10(a) structure');
})().catch(e => { log('FB10 ERROR', e.message); process.exit(2); });
