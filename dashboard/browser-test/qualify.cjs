const assert = require('node:assert/strict');
const { chromium, webkit } = require('playwright-core');
const { withDashboard } = require('./server.cjs');

const routes = {
  'live-network': { api: ['core'], selector: '.net-panel', evidence: 'Peers 40' },
  imports: { api: ['bridge'], selector: '.import-list', evidence: 'Winter Atlas' },
  'service-health': { api: ['version', 'core', 'bridge'], selector: '.checks', evidence: '2026.12.1' },
};
const shell = ['/', '/app.mjs', '/style.css'];
const assets = id => id === 'service-health' ? [] : ['/' + id + '.css', '/' + id + '.mjs'];
const paths = [...shell, ...Object.keys(routes).flatMap(assets), '/api/version', '/api/core', '/api/bridge'];

async function loaded(page, id) {
  const { selector, evidence } = routes[id];
  await page.waitForSelector('main[aria-busy=false] ' + selector);
  assert.ok((await page.locator('main').textContent()).includes(evidence), 'missing data for ' + id);
  assert.equal(await page.locator('#views a[aria-current=page]').getAttribute('href'), '#' + id);
}

async function navigation(page, lab) {
  const search = page.getByRole('searchbox', { name: 'Search titles' });
  assert.ok((await page.locator('main').textContent()).includes('Hidden title'));
  await search.fill('Paper');
  assert.equal(await page.locator('.import-list tbody tr').count(), 1);
  await page.getByRole('button', { name: 'Reset', exact: true }).click();
  assert.equal(await page.locator('.import-list tbody tr').count(), 3);
  lab.expect([]);

  await page.locator('#find').fill('Live network');
  await page.keyboard.press('ArrowDown');
  await page.keyboard.press('Enter');
  await loaded(page, 'live-network');
  lab.expect(['core'], assets('live-network'));

  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator('#open').click();
  await page.waitForSelector('#drawer[open]');
  await page.keyboard.press('Escape');
  await page.waitForSelector('#drawer', { state: 'hidden' });
  await page.locator('#open').click();
  await page.locator('#drawer a[href="#service-health"]').click();
  await loaded(page, 'service-health');
  await page.waitForSelector('#drawer', { state: 'hidden' });
  lab.expect(routes['service-health'].api);
}

async function recovery(page, lab) {
  const status = page.locator('.health-cards .state');
  const online = ['Online', 'Online', 'Online'];
  assert.deepEqual(await status.allTextContents(), online);
  lab.failCore = true;
  await page.locator('#refresh').click();
  await page.waitForSelector('main[aria-busy=false] .health-cards [data-state=error]');
  assert.deepEqual(await status.allTextContents(), ['Online', 'Unavailable', 'Online']);
  lab.expect(routes['service-health'].api);
  lab.failCore = false;
  await page.locator('#refresh').click();
  await loaded(page, 'service-health');
  assert.deepEqual(await status.allTextContents(), online);
  lab.expect(routes['service-health'].api);
}

async function visit(browser, lab, id) {
  const context = await browser.newContext({
    httpCredentials: lab.credentials, ignoreHTTPSErrors: true, serviceWorkers: 'block',
    viewport: { width: 1440, height: 940 }, colorScheme: 'light', reducedMotion: 'reduce',
  });
  const errors = [];
  try {
    await context.route('**/*', route => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.origin === lab.origin && request.method() === 'GET' && !url.search && paths.includes(url.pathname)) {
        return route.continue();
      }
      errors.push('unexpected browser request');
      return route.abort();
    });
    await context.routeWebSocket('**/*', socket => {
      errors.push('unexpected WebSocket');
      socket.close();
    });
    const page = await context.newPage();
    page.setDefaultTimeout(8000);
    page.on('pageerror', () => errors.push('uncaught browser error'));
    page.on('console', message => {
      if (!lab.safe(message.text())) errors.push('private console marker');
      if (message.type() !== 'error') return;
      // Chrome and WebKit can report the deliberately failed HTTP response.
      if (lab.failCore && message.location().url === lab.origin + '/api/core' &&
          /^Failed to load resource: .*502/.test(message.text())) return;
      errors.push('browser console error');
    });

    await page.goto(lab.origin + '/#' + id);
    await loaded(page, id);
    lab.expect(routes[id].api, [...shell, ...assets(id)]);
    assert.ok(lab.safe(await page.content()), 'private DOM marker');
    await page.getByText('Dark', { exact: true }).click();
    assert.equal(await page.locator('html').getAttribute('data-theme'), 'dark');
    for (const width of [1440, 390, 320]) {
      await page.setViewportSize({ width, height: 844 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
        'horizontal overflow at ' + width);
    }
    await page.setViewportSize({ width: 1440, height: 940 });
    await page.getByText('Light', { exact: true }).click();
    assert.equal(await page.locator('html').getAttribute('data-theme'), 'light');
    lab.expect([]);
    if (id === 'imports') await navigation(page, lab);
    if (id === 'service-health') await recovery(page, lab);
    assert.ok(lab.safe(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))));
  } finally {
    await context.close();
  }
  assert.deepEqual(errors, []);
  lab.expect([]);
  console.log(id, 'passed');
}

async function qualify() {
  const [binary, webkitExecutable] = process.argv.slice(2);
  assert.ok(binary, 'Pass the compiled Dashboard binary path');
  const engines = [[chromium, { channel: 'chrome' }]];
  if (webkitExecutable) engines.push([webkit, { executablePath: webkitExecutable }]);
  await withDashboard(binary, async lab => {
    await lab.checkBoundary(paths);
    for (const [engine, options] of engines) {
      const browser = await engine.launch(options);
      try {
        console.log(engine.name(), browser.version());
        for (const id of Object.keys(routes)) await visit(browser, lab, id);
      } finally {
        await browser.close();
      }
    }
  });
}

qualify().catch(error => {
  // Avoid printing request data, credentials or response bodies on failure.
  console.error(error.name, error.stack.split('\n').filter(line => /(?:qualify|server)\.cjs:\d+/.test(line)).join('\n'));
  process.exitCode = 1;
});
