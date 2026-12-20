const assert = require('node:assert/strict');
const { chromium, webkit } = require('playwright-core');
const { withDashboard } = require('./server.cjs');

const routes = {
  overview: { api: ['core'], selector: '.ov-session', evidence: '2 open · 1 confirmed' },
  'live-network': { api: ['core'], selector: '.net-panel', evidence: 'Peers 40' },
  playback: { api: ['core'], selector: '.pb-session', evidence: 'Winter Atlas', check: playback },
  cache: { api: ['core'], selector: '.ca-main', evidence: '172.0 GiB', check: cache },
  usenet: { api: ['core', 'bridge'], selector: '.un-local', evidence: 'Connection limit · 8', check: usenet },
  trends: { api: ['bridge'], selector: '.tr-total', evidence: 'New jobs', check: trends },
  'movies-tv': { api: ['movies'], selector: '.mv-card', evidence: 'Paper Moons', check: library },
  imports: { api: ['bridge'], selector: '.import-list', evidence: 'Winter Atlas', check: navigation },
  'service-health': { api: ['version', 'core', 'bridge'], selector: '.health-cards section:first-child dd:text-is("2026.12.2")', evidence: 'Recent checks', check: recovery },
};
const shell = ['/', '/app.mjs', '/style.css'];
const assets = id => id === 'service-health' ? [] : ['/' + id + '.css', '/' + id + '.mjs'];
const paths = [...shell, ...Object.keys(routes).flatMap(assets),
  '/api/version', '/api/core', '/api/bridge', '/api/movies', '/api/tv'];

async function loaded(page, id) {
  const { selector, evidence } = routes[id];
  await page.waitForSelector('main[aria-busy=false] ' + selector);
  assert.ok((await page.locator('main').textContent()).includes(evidence), 'missing data for ' + id);
  assert.equal(await page.locator('#views a[aria-current=page]').getAttribute('href'), '#' + id);
  if (id === 'overview') {
    assert.match(await page.locator('.ov-service p').innerText(), /^v2026\.12\.29 · Uptime /);
  }
  if (id === 'service-health') {
    const core = page.locator('.health-cards section').filter({ has: page.getByRole('heading', { name: 'Core' }) });
    assert.equal(await core.locator('dd').first().innerText(), 'v2026.12.29');
  }
}

const click = (page, name) => page.getByRole('button', { name, exact: true }).click();

async function metric(page, label, expected) {
  const pair = page.locator('dl > div').filter({ has: page.getByText(label, { exact: true }) });
  const value = pair.locator('dd');
  assert.ok(await value.isVisible(), 'hidden metric ' + label);
  assert.equal(await value.innerText(), expected);
}

async function playback(page) {
  await click(page, 'Confirmed');
  await metric(page, 'Stalls', '4');
  await metric(page, 'After seek', '1');
  await metric(page, 'Pump position', '2.0 GiB');
  await metric(page, 'Piece frontier', '3.0 GiB');
  assert.equal(await page.locator('circle.pb-offset-1').getAttribute('cx'), '25%');
  await click(page, 'Unconfirmed');
  await metric(page, 'Stalls', '0');
  await metric(page, 'First byte', '—');
  await metric(page, 'Pump position', '—');
  assert.equal(await page.locator('.pb-scale').count(), 0);
  assert.equal(await page.locator('.pb-name h3').innerText(), 'Hidden title');
}

async function cache(page) {
  await metric(page, 'Warm heads', '815');
  await metric(page, 'Warm tails', '743');
  await metric(page, 'Volume use', 'Unobserved');
}

async function usenet(page) {
  await metric(page, 'Releases', '76');
  const rejected = page.locator('.un-measures [value=rejected] strong');
  assert.equal(await rejected.innerText(), '5');
  await click(page, 'Today');
  assert.equal(await rejected.innerText(), '2');
}

async function trends(page) {
  const total = page.locator('.tr-total strong');
  assert.equal(await total.innerText(), '17');
  await click(page, '30 days');
  assert.equal(await total.innerText(), '28');
  await click(page, 'Today');
  assert.equal(await total.innerText(), '12');
  await page.getByRole('button', { name: /Sonarr · Usenet/ }).click();
  assert.equal(await total.innerText(), '5');
  await click(page, 'Rows');
  await page.getByLabel('Recorded event').selectOption('client_failed_rows');
  assert.equal(await total.innerText(), '6');
  await page.getByRole('button', { name: /Radarr · Usenet/ }).click();
  assert.ok(await total.isVisible());
  assert.equal(await total.innerText(), '—');
}

async function library(page, lab) {
  const titles = page.locator('.mv-card h3');
  assert.equal(await titles.count(), 24);
  await click(page, 'Next page');
  assert.deepEqual(await titles.allTextContents(), ['Hidden title']);
  await page.getByRole('searchbox', { name: 'Search titles or episodes' }).fill('Paper');
  assert.deepEqual(await titles.allTextContents(), ['Paper Moons 2025']);
  lab.expect([]);
  await click(page, 'TV');
  await page.locator('.mv-tag').first().waitFor();
  lab.expect(['tv']);
  assert.equal(await titles.count(), 2);
  await page.getByLabel('Warm policy').selectOption('cold');
  assert.deepEqual(await titles.allTextContents(), ['Winter Atlas S01E02']);
  lab.expect([]);
  await click(page, 'Movies');
  await loaded(page, 'movies-tv');
  assert.equal(await titles.count(), 24);
  lab.expect(['movies']);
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

    const polling = ['overview', 'live-network', 'playback', 'cache', 'usenet'].includes(id);
    // Keep timed requests out of the interaction checks, including navigation
    // from Imports to Live network. Advance the clock explicitly below.
    if (polling || id === 'imports') {
      const now = Date.now();
      await page.clock.install({ time: now });
      await page.clock.pauseAt(now + 1000);
    }
    await page.goto(lab.origin + (id === 'overview' ? '/' : '/#' + id));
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
    await routes[id].check?.(page, lab);
    lab.expect([]);
    if (polling) {
      let warmup;
      if (id === 'usenet') {
        warmup = await page.locator('.un-extra').elementHandle();
        await page.locator('.un-extra summary').press('Enter');
      }
      await page.clock.runFor(1999);
      lab.expect([]);
      await Promise.all([
        page.waitForResponse(lab.origin + '/api/core'),
        page.clock.runFor(1),
      ]);
      lab.expect(['core']);
      if (id === 'usenet') {
        await warmup.waitForElementState('hidden');
        await page.locator('.un-extra[open] summary:focus').waitFor();
        assert.equal(await page.locator('.un-measures [value=rejected] strong').innerText(), '2');
      }
    }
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
