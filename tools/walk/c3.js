// C3: reduced-motion full pass + dark-mode cold start.
// Under prefers-reduced-motion, run the main flows while sampling
// document.getAnimations(); assert no animation carries transform
// keyframes. Then cold-start in dark mode and measure the first
// frame's luminance (no white flash).
const { chromium, launch, shot, log, check, done, login, BASE, OUT, LAYER_FUNC, enc, EXE } = require('./common');

async function withAnimationSampling(page, fn) {
  // Node-side polling: page navigations wipe any in-page state,
  // so sample from here and merge. A sample lost to a navigation
  // is fine — interactions are re-sampled on the next page.
  const merged = {};
  let stop = false;
  const poller = (async () => {
    while (!stop) {
      try {
        const props = await page.evaluate(() => {
          const out = {};
          for (const a of document.getAnimations()) {
            try {
              const kfs = a.effect && a.effect.getKeyframes ? a.effect.getKeyframes() : [];
              for (const k of kfs) {
                for (const p of Object.keys(k)) {
                  if (p !== 'composite' && p !== 'easing' && p !== 'offset') out[p] = 1;
                }
              }
            } catch (e) {}
          }
          return out;
        });
        for (const p of Object.keys(props)) merged[p] = (merged[p] || 0) + 1;
      } catch (e) { /* navigation in flight */ }
      await new Promise(r => setTimeout(r, 50));
    }
  })();
  await fn();
  stop = true;
  await poller;
  return merged;
}

(async () => {
  log('== C3 reduced motion + dark cold start ==');
  // ---- reduced motion pass ----
  const { browser, page } = await launch({ reducedMotion: 'reduce' });
  await login(page);
  const rm = await page.evaluate(() => window.matchMedia('(prefers-reduced-motion: reduce)').matches);
  check('C3 context really is reduced-motion', rm === true);

  const props = await withAnimationSampling(page, async () => {
    await page.goto(BASE + LAYER_FUNC + '/' + enc('WALK_1.1.0-beta2_B2026'), { waitUntil: 'networkidle' });
    // light confirm popover open/close (V-5: single-file delete
    // opens the .popover, not the modal)
    await page.locator('[data-del-path]:not([data-del-dir="1"])').first().click();
    await page.waitForSelector('.popover', { timeout: 5000 });
    await page.waitForTimeout(500);
    await page.keyboard.press('Escape');
    await page.waitForTimeout(400);
    // upload drawer open/close (WAAPI) + toast
    await page.setInputFiles('#file-input', { name: 'c3-motion.txt', mimeType: 'text/plain', buffer: Buffer.from('motion\n') });
    await page.waitForSelector('#upload-drawer:not([hidden])', { timeout: 8000 });
    await page.waitForTimeout(1200);
    await page.click('#ud-close');
    await page.waitForTimeout(400);
    // admin sheet open/close (CSS transition)
    await page.goto(BASE + '/admin/users', { waitUntil: 'networkidle' });
    await page.click('#btn-new-user');
    await page.waitForSelector('#user-sheet.is-open', { timeout: 5000 });
    await page.waitForTimeout(500);
    await page.keyboard.press('Escape');
    await page.waitForTimeout(400);
    // space page (progress bars etc.)
    await page.goto(BASE + '/settings/space', { waitUntil: 'networkidle' });
    await page.waitForTimeout(600);
  });
  log('  animation keyframe properties seen:', JSON.stringify(props));
  const transformProps = Object.keys(props).filter(p => ['transform', 'translate', 'scale', 'rotate'].includes(p));
  check('C3 reduced-motion: no transform keyframes in main flows', transformProps.length === 0, transformProps.join(',') || 'none');
  check('C3 reduced-motion: opacity fades still occur', (props.opacity || 0) > 0, 'opacity samples=' + (props.opacity || 0));
  await shot(page, 'c3-reduced-space');
  // cleanup uploaded file
  await page.evaluate(async () => {
    const csrf = (window.__VR__ || {}).csrf || '';
    await fetch('/api/fs/delete', {
      method: 'POST', headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf },
      body: JSON.stringify({ path: '走查项目/B2026/功能版本/WALK_1.1.0-beta2_B2026/c3-motion.txt' }),
    });
  });
  await browser.close();

  // ---- dark cold start ----
  const browser2 = await chromium.launch({ executablePath: EXE, args: ['--no-sandbox', '--no-proxy-server'] });
  const ctx2 = await browser2.newContext({ viewport: { width: 1440, height: 900 } });
  await ctx2.addInitScript(() => { try { localStorage.setItem('vr-theme', 'dark'); } catch (e) {} });
  const p2 = await ctx2.newPage();
  await p2.goto(BASE + '/browse/', { waitUntil: 'commit' });
  await p2.waitForTimeout(120);
  await p2.screenshot({ path: OUT + '/c3-dark-first-frame.png' });
  const lum = await p2.evaluate(async () => {
    const resp = await fetch('/api/health'); // warm-up no-op
    return document.documentElement.getAttribute('data-theme');
  });
  log('  data-theme at first frame:', lum);
  // Decode the screenshot in-page and average the luminance of
  // the four corners + center (background areas).
  const fs = require('fs');
  const b64 = fs.readFileSync(OUT + '/c3-dark-first-frame.png').toString('base64');
  const stats = await p2.evaluate(async (data) => {
    const img = new Image();
    await new Promise((res, rej) => { img.onload = res; img.onerror = rej; img.src = 'data:image/png;base64,' + data; });
    const cv = document.createElement('canvas');
    cv.width = img.width; cv.height = img.height;
    const g = cv.getContext('2d');
    g.drawImage(img, 0, 0);
    const pts = [[8, 8], [img.width - 8, 8], [8, img.height - 8], [img.width - 8, img.height - 8], [img.width / 2, img.height - 6]];
    let sum = 0;
    for (const [x, y] of pts) {
      const d = g.getImageData(x, y, 1, 1).data;
      sum += 0.2126 * d[0] + 0.7152 * d[1] + 0.0722 * d[2];
    }
    return sum / pts.length;
  }, b64);
  log('  first-frame mean luminance (corners+bottom-center):', stats.toFixed(1));
  check('C3 dark cold start: data-theme=dark from the first frame', lum === 'dark');
  check('C3 dark cold start: no white flash (mean luminance < 80)', stats < 80, stats.toFixed(1));
  await p2.waitForLoadState('networkidle');
  await p2.screenshot({ path: OUT + '/c3-dark-settled.png' });
  await browser2.close();
  done('C3');
})().catch(e => { log('C3 ERROR', e.message); process.exit(2); });
