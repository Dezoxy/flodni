const assert = require('node:assert/strict');
const { chromium, webkit } = require('playwright-core');
const { withDashboard } = require('./server.cjs');

const routes = {
  overview: { api: ['core'], selector: '.ov-session', evidence: '2 open · 1 confirmed', check: screeningRoom },
  'live-network': { api: ['core'], selector: '.net-panel', evidence: 'Peers 40' },
  playback: { api: ['core'], selector: '.pb-session', evidence: 'Winter Atlas', check: playback },
  reliability: { api: ['core'], selector: '.rel-releases', evidence: 'Confirmed torrent plays', check: reliability },
  cache: { api: ['core'], selector: '.ca-main', evidence: '172.0 GiB', check: cache },
  usenet: { api: ['core', 'bridge'], selector: '.un-local', evidence: 'Connection limit · 8', check: usenet },
  trends: { api: ['bridge'], selector: '.tr-total', evidence: 'New jobs', check: trends },
  'movies-tv': { api: ['movies'], selector: '.mv-card', evidence: 'Paper Moons', check: library },
  imports: { api: ['bridge'], selector: '.import-list', evidence: 'Winter Atlas', check: navigation },
  'service-health': { api: ['version', 'core', 'bridge'], selector: '.health-cards section:first-child dd:text-is("2027.1.1")', evidence: 'Recent checks', check: recovery },
};
const shell = ['/', '/app.mjs', '/style.css'];
const assets = id => id === 'service-health' ? [] : ['/' + id + '.css', '/' + id + '.mjs'];
const paths = [...shell, '/share.mjs', ...Object.keys(routes).flatMap(assets),
  '/api/version', '/api/core', '/api/bridge', '/api/bridge/imports', '/api/movies', '/api/tv', '/api/artwork'];

async function loaded(page, id) {
  const { selector, evidence } = routes[id];
  await page.waitForSelector('main[aria-busy=false] ' + selector);
  assert.ok((await page.locator('main').textContent()).includes(evidence), 'missing data for ' + id);
  assert.equal(await page.locator('#views a[aria-current=page]').getAttribute('href'), '#' + id);
  if (id === 'overview') {
    assert.equal(await page.locator('.ov-open dd').innerText(), '2');
    await verticalOrder(page, ['.ov-grid-panels', '.ov-session', '.ov-resources']);
    assert.match(await page.locator('.ov-service p').innerText(), /^v2026\.12\.29 · Uptime /);
  }
  if (id === 'live-network') {
    await verticalOrder(page, ['.net-rates', '.net-graph', '.net-metrics']);
    assert.ok(await page.locator('details#net-details:not([open])').isVisible());
  }
  if (id === 'service-health') {
    for (const [name, version] of [['Core', 'v2026.12.29'], ['Bridge', '2026.12.1']]) {
      const card = page.locator('.health-cards section').filter({ has: page.getByRole('heading', { name }) });
      assert.equal(await card.locator('dd').first().innerText(), version);
    }
  }
}

const click = (page, name) => page.getByRole('button', { name, exact: true }).click();

async function verticalOrder(page, selectors) {
  let bottom = -Infinity;
  for (const selector of selectors) {
    const box = await page.locator(selector).first().boundingBox();
    assert.ok(box && box.y >= bottom, 'misplaced ' + selector);
    bottom = box.y + box.height;
  }
}

async function disclose(page, selector) {
  const details = page.locator('details' + selector);
  assert.equal(await details.getAttribute('open'), null);
  await details.locator(':scope > summary').press('Enter');
  assert.ok(await details.evaluate(node => node.open));
}

async function metric(page, label, expected, scope = page) {
  const pair = scope.locator('dl > div').filter({ has: page.getByText(label, { exact: true }) });
  const value = pair.locator('dd');
  assert.ok(await value.isVisible(), 'hidden metric ' + label);
  assert.equal(await value.innerText(), expected);
}

async function screeningRoom(page, lab) {
  const cards = page.locator('.ov-feature');
  const rates = cards.locator('.ov-feature-rate');
  const playback = page.locator('main a[href="#playback"]');
  assert.equal(await page.locator('#title').textContent(), 'Screening Room');
  assert.equal(await cards.count(), 1);
  assert.match(await cards.textContent(), /Confirmed/);
  assert.equal(await rates.innerText(), 'FUSE —');
  assert.match(await cards.innerText(), /First byte 79 ms/);
  assert.match(await cards.innerText(), /1.0 GiB ahead/);
  assert.ok(await cards.locator('.ov-landscape').isVisible());
  assert.deepEqual(await page.locator('.ov-fallback .ov-flow-rate strong').allTextContents(), ['—', '58.2', '—']);
  assert.match(await page.locator('.ov-fallback').innerText(), /One sample/);
  assert.equal(await cards.locator('progress').count(), 0);
  assert.equal(await page.locator('.ov-session').count(), 2);
  await playback.focus();
  lab.viewers = { count: 5 };
  await poll(page, lab);
  await cards.nth(1).waitFor();
  assert.equal(await cards.count(), 2);
  assert.equal(await cards.locator('img, picture, video, canvas').count(), 0);
  assert.equal(await page.locator('.ov-session').count(), 5);
  assert.deepEqual(await rates.allTextContents(), ['FUSE 24.0 Mbps', 'FUSE 8.0 Mbps']);
  const [first, second] = await cards.allTextContents();
  for (const text of ['Now playing', 'Winter Atlas Episode 1', 'River', 'Living room TV']) assert.ok(first.includes(text));
  for (const text of ['Paused', 'Paper Moons 2025', 'River', 'Study']) assert.ok(second.includes(text));
  assert.deepEqual(await cards.locator('progress').evaluateAll(nodes => nodes.map(n => [n.value, n.max])),
    [[745000, 4425000], [312000, 5430000]]);
  assert.ok(await playback.evaluate(link => link === document.activeElement));
  await multipleOpens(page, lab, 'overview');

  // The next sample includes a wide viewer name. It must wrap without
  // hiding the per-file rate or triggering an artwork request.
  lab.viewers = {};
  await poll(page, lab);
  await cards.first().filter({ hasText: 'Éva_2' }).waitFor();
  for (const width of [1440, 768, 390, 320]) {
    await page.setViewportSize({ width, height: 844 });
    const [left, right] = await cards.evaluateAll(nodes => nodes.map(node => {
      const { left, top, bottom, right } = node.getBoundingClientRect();
      return { left, top, bottom, right, fits: node.clientWidth > 0 && node.scrollWidth <= node.clientWidth };
    }));
    assert.ok(left.fits && right.fits && right.right <= width, 'featured sessions overflow at ' + width);
    if (width === 1440) assert.ok(right.left > left.right, 'wide overview needs two columns');
    else assert.ok(right.top > left.bottom, 'narrow overview needs stacked sessions');
    assert.ok(await rates.last().isVisible());
  }
  await page.clock.runFor(1501);
  assert.deepEqual(await rates.allTextContents(), ['FUSE —', 'FUSE —']);
  assert.match(await cards.first().innerText(), /Éva_2/);
  lab.expect([]);
  lab.viewers = { hidden: true };
  await page.clock.runFor(499);
  await cards.first().waitFor({ state: 'detached' });
  assert.equal(await page.locator('.ov-session').count(), 0);
  assert.ok(await page.locator('main a[href="#playback"]:focus').isVisible());
  assert.ok(!(await page.content()).includes('Éva_2'));
  lab.expect(['core']);
  lab.viewers = null;
  await artwork(page, lab);
  await poll(page, lab);
  await cards.first().waitFor();
  await loaded(page, 'overview');
  await inspection(page, lab);
}

async function inspection(page, lab) {
  const health = page.locator('.ov-health');
  assert.equal(await health.getByText('Not checked', { exact: true }).count(), 2);
  await health.getByRole('link', { name: /Check now/ }).press('Enter');
  await loaded(page, 'service-health');
  lab.expect(['version', 'core', 'bridge']);
  await page.locator('#shortcuts a[href="#overview"]').tap();
  await loaded(page, 'overview');
  lab.expect(['core']);
  assert.match(await health.innerText(), /Last check/);
  assert.match(await page.locator('.ov-feature').innerText(), /1 failed read/);
  lab.viewers = { count: 2, duplicate: true };
  await poll(page, lab);
  const fallback = page.locator('.ov-feature .ov-inspect').last();
  await fallback.focus();
  assert.equal(await fallback.getAttribute('aria-label'), 'Choose a file in Playback');
  const previous = await fallback.elementHandle();
  await poll(page, lab);
  await previous.waitForElementState('hidden');
  assert.ok(await fallback.evaluate(button => button === document.activeElement));
  lab.viewers.duplicate = false;
  await poll(page, lab);
  await page.locator('main a[href="#playback"]:focus').waitFor();
  const inspect = page.locator('.ov-feature .ov-inspect').first();
  await inspect.focus();
  lab.viewers.advance = 2;
  await poll(page, lab);
  await page.locator('.ov-inspect:focus').waitFor();
  lab.viewers.reverse = true;
  await inspect.press('Enter');
  await page.locator('main[aria-busy=false] .pb-toggle[aria-expanded=true]:focus').waitFor();
  lab.expect(['core']);
  assert.equal(new URL(page.url()).hash, '#playback');
  assert.ok(!await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]).includes('Winter Atlas')));
  const selected = page.locator('.pb-session:has(.pb-toggle[aria-expanded=true])');
  assert.match(await selected.innerText(), /Winter Atlas Episode 1/);
  const timeline = selected.locator('.pb-history');
  assert.match(await timeline.innerText(), /First byte/);
  assert.match(await timeline.innerText(), /seek/);
  assert.ok(await timeline.evaluate(el => el.getBoundingClientRect().top < innerHeight));
  lab.viewers.reverse = false;
  lab.viewers.advance = 4;
  await poll(page, lab);
  await page.locator('.pb-session:first-of-type .pb-toggle:focus').waitFor();
  assert.match(await selected.innerText(), /Winter Atlas Episode 1/);
  lab.viewers.duplicate = true;
  lab.viewers.advance = 6;
  await poll(page, lab);
  await page.locator('.pb-match-note:not([hidden])').waitFor();
  assert.equal(await selected.count(), 0);
  assert.ok(await page.locator('.pb-filters [value=all]:focus').isVisible());

  // A poll losing the same match must not steal focus from outside the table.
  lab.viewers.duplicate = false;
  await page.locator('#shortcuts a[href="#overview"]').tap();
  await inspect.waitFor();
  lab.expect(['core']);
  await inspect.press('Enter');
  await page.locator('main[aria-busy=false] .pb-toggle[aria-expanded=true]:focus').waitFor();
  lab.expect(['core']);
  await page.locator('#refresh').focus();
  lab.viewers.duplicate = true;
  lab.viewers.advance = 8;
  await poll(page, lab);
  await page.locator('.pb-match-note:not([hidden])').waitFor();
  assert.ok(await page.locator('#refresh:focus').isVisible());
  lab.viewers = null;
  await page.locator('#shortcuts a[href="#overview"]').tap();
  await loaded(page, 'overview');
  lab.expect(['core']);
}

async function artworkJPEG(page) {
  return Buffer.from(await page.evaluate(() => {
    const canvas = document.createElement('canvas');
    canvas.width = 16;
    canvas.height = 9;
    const context = canvas.getContext('2d');
    context.fillStyle = 'white';
    context.fillRect(0, 0, canvas.width, canvas.height);
    return canvas.toDataURL('image/jpeg').split(',')[1];
  }), 'base64');
}

async function artwork(page, lab) {
  const key = 'abcd'.repeat(8);
  lab.artwork = { keys: [key, key], jpeg: await artworkJPEG(page) };
  const images = page.locator('.ov-feature img');
  await page.clock.runFor(2000);
  await images.nth(1).waitFor();
  await images.evaluateAll(nodes => Promise.all(nodes.map(img => img.decode())));
  lab.expect(['core', 'artwork']);
  const first = await images.first().elementHandle();
  const url = await first.getAttribute('src');
  assert.ok(url.startsWith('blob:'));
  assert.ok(await page.locator('.ov-landscape').first().isHidden());
  assert.equal(await images.last().getAttribute('src'), url);
  assert.ok(!(await page.content()).includes(key));
  assert.ok(!await page.evaluate(k => JSON.stringify([localStorage, sessionStorage]).includes(k), key));
  await poll(page, lab);
  assert.ok(await first.evaluate(image => image.isConnected));
  for (const width of [1440, 320]) {
    await page.setViewportSize({ width, height: 844 });
    // Measure the local backing alone over white. A gradient at one point
    // in the artwork cannot guarantee contrast after a resize or line wrap.
    const ratios = await page.locator('.ov-feature-state, .ov-inspect svg').evaluateAll(nodes => {
      const ctx = document.createElement('canvas').getContext('2d', { willReadFrequently: true });
      function light(color) {
        ctx.fillStyle = color;
        ctx.fillRect(0, 0, 1, 1);
        const [r, g, b] = Array.from(ctx.getImageData(0, 0, 1, 1).data, byte => {
          const v = byte / 255;
          return v <= .04045 ? v / 12.92 : ((v + .055) / 1.055) ** 2.4;
        });
        return .2126 * r + .7152 * g + .0722 * b + .05;
      }
      return nodes.map(node => {
        const style = getComputedStyle(node);
        light('white');
        const background = light(style.backgroundColor);
        const arrow = node.matches('svg');
        const ink = light(arrow ? style.stroke : style.color);
        return { ratio: Math.max(ink / background, background / ink), minimum: arrow ? 3 : 4.5 };
      });
    });
    assert.equal(ratios.length, 4);
    for (const { ratio, minimum } of ratios) {
      assert.ok(ratio >= minimum, 'artwork contrast ' + ratio + ' at ' + width);
    }
    const picture = await images.first().boundingBox();
    const title = await page.locator('.ov-feature h3').first().boundingBox();
    const card = await page.locator('.ov-feature').first().boundingBox();
    assert.ok(picture.width >= card.width - 3 && picture.height >= card.height - 3);
    assert.ok(picture.x < title.x && picture.y < title.y && picture.y + picture.height > title.y + title.height);
    const second = await images.last().boundingBox();
    assert.ok(width === 1440 ? second.x > picture.x + picture.width : second.y > picture.y + picture.height);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  }
  await click(page, 'Pause updates');
  await page.clock.runFor(60000);
  assert.equal(await images.last().getAttribute('src'), url);
  await click(page, 'Hide artwork');
  assert.equal(await images.count(), 0);
  await click(page, 'Show artwork');
  assert.equal(await images.first().getAttribute('src'), url);
  lab.expect([]);
  await click(page, 'Resume');
  await page.locator('#workspace:not([data-frozen])').waitFor();
  lab.expect(['core']);
  await click(page, 'Hide artwork');
  assert.equal(await images.count(), 0);
  assert.equal(await page.locator('.ov-feature').count(), 2);
  await poll(page, lab);
  const control = page.locator('.ov-art-toggle');
  const hidden = async () => {
    await page.waitForSelector('main[aria-busy=false] .ov-art-toggle');
    assert.equal(await control.textContent(), 'Show artwork');
    assert.equal(await images.count(), 0);
    lab.expect(['core']);
  };
  const original = await control.elementHandle();
  await page.locator('#refresh').click();
  await original.waitForElementState('hidden');
  await hidden();
  await page.locator('main a[href="#playback"]').click();
  await loaded(page, 'playback');
  lab.expect(['core'], assets('playback'));
  await page.locator('#shortcuts a[href="#overview"]').tap();
  await hidden();
  await click(page, 'Show artwork');
  await images.nth(1).waitFor();
  lab.expect(['artwork']);
  const restored = await images.first().getAttribute('src');
  assert.notEqual(restored, url);
  lab.artwork.keys = ['ef01'.repeat(8)];
  await page.clock.runFor(2000);
  await images.nth(1).waitFor({ state: 'detached' });
  await images.first().waitFor();
  lab.expect(['core', 'artwork']);
  assert.notEqual(await images.first().getAttribute('src'), restored);
  lab.artwork = null;
}

async function playback(page) {
  await click(page, 'Confirmed');
  await page.locator('.pb-toggle').click();
  await metric(page, 'Stalls', '4');
  await metric(page, 'After seek', '1');
  await metric(page, 'Pump position', '4.0 GiB');
  await metric(page, 'Piece frontier', '3.0 GiB');
  await metric(page, 'Available ahead', '1.0 GiB');
  await metric(page, 'First byte', '79 ms');
  await metric(page, 'Served', '2.0 GiB');
  await metric(page, 'Reads', await page.evaluate(() => (8212).toLocaleString()));
  await metric(page, 'Failed reads', '1');
  await metric(page, 'Longest stall', '115 ms');
  assert.equal(await page.locator('circle.pb-offset-1').getAttribute('cx'), '50%');
  await click(page, 'Unconfirmed');
  await page.locator('.pb-toggle').click();
  await metric(page, 'Stalls', '0');
  await metric(page, 'First byte', '—');
  await metric(page, 'Pump position', '—');
  assert.equal(await page.locator('.pb-scale').count(), 0);
  assert.equal(await page.locator('.pb-name h3').innerText(), 'Hidden title');
  await disclose(page, '.pb-key');
}

async function playbackRuler(page, lab) {
  lab.telemetry.ruler = true;
  await poll(page, lab);
  await page.locator('.pb-toggle[aria-expanded=false]').click();
  const ruler = page.locator('.pb-offsets');
  await ruler.locator('.pb-availability').filter({ hasText: 'Piece map unavailable' }).waitFor();
  assert.match(await page.locator('.pb-window').innerText(), /Shared history/);
  assert.equal(await ruler.locator('.pb-legend .pb-read').innerText(), 'Last read 128.0 KiB');
  assert.equal(await ruler.locator('.pb-legend .pb-cached').innerText(), 'Cached ahead · at least 32.0 MiB');
  await metric(page, 'Last read start', '1.3 GiB · 86.7%', ruler);
  await metric(page, 'Cached ahead', 'At least 32.0 MiB', ruler);
  await metric(page, 'Piece frontier', '—', ruler);
  await metric(page, 'Pump position', '—', ruler);
  assert.equal(await ruler.locator('.pb-scale .pb-verified, .pb-scale circle:not(.pb-offset-0)').count(), 0);
  for (const width of [1440, 390, 320]) {
    await page.setViewportSize({ width, height: 844 });
    const visible = await ruler.locator('.pb-scale').evaluate(scale => {
      const marker = scale.querySelector('.pb-read-marker');
      const read = scale.querySelector('rect.pb-read').getBoundingClientRect();
      const cached = scale.querySelector('rect.pb-cached').getBoundingClientRect();
      const box = marker.getBoundingClientRect();
      return read.width > 0 && read.width < 1 && cached.width > 1 && Math.abs(cached.left - read.right) < 1 &&
        Math.abs(box.left - read.left) < 1 && box.height > 20 && parseFloat(getComputedStyle(marker).strokeWidth) >= 3 &&
        document.documentElement.scrollWidth <= innerWidth;
    });
    assert.ok(visible, 'subpixel read marker at ' + width);
  }
  await page.setViewportSize({ width: 1440, height: 940 });
  delete lab.telemetry.ruler;
}

async function concurrentPlayback(page, lab) {
  const rows = page.locator('.pb-session');
  const compact = rows.locator('.pb-compact');
  const expanded = rows.locator('.pb-details:visible');
  const winter = rows.filter({ hasText: 'Winter Atlas' });
  const toggle = winter.getByRole('button', { name: /Details.*Winter Atlas/ });
  const details = winter.locator('.pb-details');
  const group = page.locator('.pb-unconfirmed-group .pb-unconfirmed-toggle');
  const summary = page.locator('.pb-summary .metrics');
  assert.deepEqual(await summary.locator('dt').allTextContents(), ['Open sessions', 'Playing', 'Paused', 'Attention']);
  assert.deepEqual(await summary.locator('dd').allTextContents(), ['8', '3', '1', '3']);
  assert.deepEqual(await page.locator('.pb-group').allTextContents(), ['Confirmed · 5', 'Unconfirmed · 3']);
  const table = page.getByRole('table', { name: 'Open files' });
  assert.ok(await table.getByRole('columnheader', { name: 'Avg. delivery', exact: true }).isVisible());
  assert.equal(await compact.count(), 5);
  assert.equal(await group.getAttribute('aria-expanded'), 'false');
  assert.match(await group.innerText(), /Unconfirmed · 3/);
  assert.equal(await group.locator('.pb-warning').innerText(), '1 read warning');
  const stripes = await rows.evaluateAll(nodes => nodes.map(node => getComputedStyle(node).backgroundColor));
  assert.notEqual(stripes[0], stripes[1]);
  assert.equal(stripes[0], stripes[2]);
  assert.equal(await expanded.count(), 0);
  assert.equal(await compact.first().evaluate(node => getComputedStyle(node).display), 'table-row');
  assert.equal(await winter.locator('.pb-state').innerText(), 'Playing');
  assert.equal(await winter.locator('.pb-rate').innerText(), '33.6 Mbps');
  assert.equal(await winter.locator('.pb-coverage').innerText(), '≥ 4m 16s');
  assert.equal(await winter.locator('.pb-time').innerText(), '0:12:25 / 1:13:45');
  assert.equal(await rows.filter({ hasText: 'Paper Moons' }).locator('.pb-state').innerText(), 'Paused');
  await group.press('Enter');
  assert.equal(await rows.count(), 8);
  await click(page, 'Confirmed');
  assert.equal(await rows.count(), 5);
  await click(page, 'Unconfirmed');
  assert.equal(await rows.count(), 3);
  assert.equal(await group.count(), 0);
  await click(page, 'Attention');
  assert.equal(await group.count(), 0);
  assert.deepEqual((await rows.locator('.pb-name h3').allTextContents()).sort(),
    ['Hidden title', 'Northern Lights', 'Winter Atlas S01E02']);
  assert.deepEqual((await rows.locator('.pb-warning').allTextContents()).sort(), ['Failed read', 'Failed read', 'Slow read']);
  assert.deepEqual(await summary.locator('dd').allTextContents(), ['8', '3', '1', '3']);
  await click(page, 'All');
  assert.equal(await group.getAttribute('aria-expanded'), 'true');
  await group.press('Space');
  assert.equal(await rows.count(), 5);
  await click(page, 'Show all details');
  assert.equal(await expanded.count(), 8);
  await metric(page, 'First byte', '0 ms', rows.filter({ hasText: 'Northern Lights' }));
  const northern = rows.filter({ hasText: 'Northern Lights' });
  assert.equal(await northern.locator('.pb-state').innerText(), 'Buffering');
  assert.deepEqual(await northern.locator('.pb-window li strong').allTextContents(), [
    'Read offset jump', 'Oldest pending read began', 'Plex reported buffering', 'Terminal read failure', '1.0 GiB available ahead',
  ]);
  assert.match(await details.locator('.pb-window').innerText(), /Plex reported playing/);
  assert.match(await details.locator('.pb-window').innerText(), /Slow read/);
  assert.doesNotMatch(await details.locator('.pb-window').innerText(), /reported buffering/);
  const paper = rows.filter({ hasText: 'Paper Moons' }).locator('.pb-window');
  assert.match(await paper.innerText(), /Plex reported paused/);
  assert.match(await paper.innerText(), /≥60 s prior/);
  assert.equal(await rows.locator('.pb-window').filter({ hasText: 'Multiple opens' }).count(), 2);
  const glass = rows.filter({ hasText: 'Glass River' });
  assert.match(await glass.locator('.pb-window').innerText(), /Shared history/);
  assert.equal(await glass.locator('.pb-coverage').innerText(), '≥ 4m 16s');
  assert.equal(await glass.locator('.pb-current-coverage').count(), 0);
  assert.equal(await details.locator('.pb-current-coverage').count(), 1);
  assert.match(await details.locator('.pb-window').innerText(), /Terminal read failure/);
  assert.match(await details.locator('.pb-history-summary').innerText(), /0 swarm read failures since open/);
  assert.match(await details.locator('.pb-window').innerText(), /checked read can fail/);
  const conversion = page.locator('.pb-conversion');
  const decisions = details.locator('.pb-conversion dd');
  assert.equal(await conversion.count(), 2);
  assert.deepEqual(await details.locator('.pb-conversion dt').allTextContents(),
    ['Video', 'Audio', 'Subtitles', 'Speed', 'Throttled']);
  assert.deepEqual(await decisions.allTextContents(), ['Copy', 'Transcode', '—', '1.25×', 'No']);
  assert.deepEqual(await rows.filter({ hasText: 'Paper Moons' }).locator('.pb-conversion dd').allTextContents(),
    ['Transcode', 'Copy', 'Burned in', '—', '—']);
  assert.ok(lab.safe(await page.content()));
  await page.getByText('Dark', { exact: true }).click();
  for (const width of [1440, 320, 390]) {
    await page.setViewportSize({ width, height: 700 });
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= width,
      'expanded playback overflow at ' + width);
    assert.ok(await rows.locator('.pb-window').evaluateAll(nodes => nodes.length === 8 &&
      nodes.every(node => node.scrollWidth <= node.clientWidth)));
    assert.ok(await conversion.evaluateAll(nodes => nodes.every(node =>
      node.scrollWidth <= node.clientWidth && node.scrollHeight <= node.clientHeight)));
    if (width < 400) {
      assert.equal(await compact.first().evaluate(node => getComputedStyle(node).display), 'grid');
      const gap = await rows.evaluateAll(nodes =>
        nodes[1].getBoundingClientRect().top - nodes[0].getBoundingClientRect().bottom);
      assert.ok(gap > 0, 'mobile streams touch');
    }
  }
  await click(page, 'Hide all details');
  assert.equal(await group.getAttribute('aria-expanded'), 'true');
  assert.equal(await expanded.count(), 0);
  await toggle.press('Enter');
  assert.equal(await toggle.getAttribute('aria-expanded'), 'true');
  assert.ok(await details.isVisible());
  await metric(page, 'Delivery', '24.0 Mbps', details);
  await metric(page, 'Est. coverage', '≥ 4m 16s', details);
  const position = await toggle.evaluate(node => {
    node.scrollIntoView({ block: 'center' });
    return window.scrollY;
  });
  assert.ok(position > 0);
  for (const [delivery, latest] of [[0, '0 bps'], [2000000, '16.0 Mbps']]) {
    // The compact rate stays steady. Wait for the previous row to be replaced.
    const previous = await winter.elementHandle();
    lab.concurrent = { delivery };
    await poll(page, lab);
    await previous.waitForElementState('hidden');
    assert.equal(await winter.locator('.pb-rate').innerText(), '33.6 Mbps');
    assert.equal(await winter.locator('.pb-coverage').innerText(), '≥ 4m 16s');
    await metric(page, 'Delivery', latest, details);
    assert.deepEqual(await decisions.allTextContents(), delivery ? [] : ['Copy', 'Transcode', '—', '0×', 'Yes']);
    await metric(page, 'Est. coverage', '≥ 4m 16s', details);
  }
  assert.equal(await group.getAttribute('aria-expanded'), 'true');
  assert.equal(await northern.locator('.pb-state').innerText(), 'Confirmed');
  assert.match(await details.locator('.pb-window').innerText(), /unavailable/);
  assert.equal(await page.evaluate(() => window.scrollY), position, 'expanded playback scroll after refresh');
  assert.ok(await toggle.evaluate(node => node === document.activeElement));
  assert.equal(await toggle.getAttribute('aria-expanded'), 'true');
  assert.equal(await expanded.count(), 1);
  await page.keyboard.press('Space');
  assert.ok(await details.isHidden());

  // Two indistinguishable Usenet handles share expansion. Keyboard focus
  // should stay on the same button within the group across a refresh.
  const hidden = rows.filter({ hasText: 'Hidden title' });
  const second = hidden.getByRole('button', { name: /Details for 2 matching files/ }).nth(1);
  await second.press('Enter');
  assert.equal(await hidden.locator('.pb-details:visible').count(), 2);
  const previous = await second.elementHandle();
  await poll(page, lab);
  await previous.waitForElementState('hidden');
  assert.ok(await second.evaluate(node => node === document.activeElement));
  assert.equal(await hidden.locator('.pb-details:visible').count(), 2);
  await page.keyboard.press('Space');
  assert.equal(await expanded.count(), 0);

  // Two different deadlines before the next refresh, including a hidden warning.
  lab.concurrent = { expiring: true };
  await poll(page, lab);
  const attention = summary.locator('dd').last();
  await attention.filter({ hasText: /^4$/ }).waitFor();
  await group.press('Enter');
  assert.equal(await group.locator('.pb-warning').innerText(), '2 read warnings');
  await toggle.press('Enter');
  assert.match(await details.innerText(), /pump can pass gaps/);
  const captured = await details.locator('.pb-stalls').innerText();
  await page.clock.runFor(500);
  assert.equal(await attention.innerText(), '4');
  await page.clock.runFor(1);
  assert.equal(await attention.innerText(), '3');
  assert.equal(await group.locator('.pb-warning').innerText(), '1 read warning');
  assert.ok(await toggle.evaluate(node => node === document.activeElement));
  assert.equal(await details.locator('.pb-stalls').innerText(), captured);
  await click(page, 'Attention');
  assert.equal(await rows.count(), 3);
  assert.ok(await details.isVisible());
  await toggle.focus();
  await page.clock.runFor(499);
  assert.equal(await winter.locator('.pb-warning').innerText(), 'Slow read');
  await page.clock.runFor(1);
  assert.equal(await attention.innerText(), '2');
  assert.deepEqual(await rows.locator('.pb-warning').allTextContents(), ['Failed read', 'Failed read']);
  assert.ok(await page.locator('.pb-filters button[value=attention]:focus').isVisible());
  await click(page, 'All');
  assert.ok(await details.isVisible());
  assert.equal(await details.locator('.pb-stalls').innerText(), captured);
  await page.clock.runFor(300);
  assert.match(await details.locator('.pb-window').innerText(), /expired/);
  assert.equal(await northern.locator('.pb-state').innerText(), 'Confirmed');
  lab.concurrent = { ambiguous: true };
  await poll(page, lab);
  await click(page, 'Show all details');
  assert.match(await glass.locator('.pb-window').innerText(), /Multiple opens/);
  assert.equal(await glass.locator('.pb-coverage').innerText(), '≥ 4m 16s');
  assert.equal(await glass.locator('.pb-current-coverage').count(), 0);
  lab.expect([]);

  // The Plex report expires in transit while file activity stays fresh.
  lab.concurrent = { shared: true };
  const held = await holdRefresh(page, lab, 'core');
  await page.clock.runFor(1000);
  await held.continue();
  await loaded(page, 'playback');
  lab.expect(['core']);
  await toggle.press('Enter');
  assert.equal(await winter.locator('.pb-coverage').innerText(), '≥ 4m 16s');
  assert.equal(await details.locator('.pb-current-coverage, .pb-stalls, .pb-observations').count(), 0);
  assert.match(await details.locator('.pb-window').innerText(), /expired/);
}

async function cache(page) {
  assert.ok(await page.locator('.ca-engine-missing').isVisible());
  assert.match(await page.locator('.ca-evidence-missing').innerText(), /unavailable/);
  assert.equal(await page.locator('.ca-investigate').count(), 0);
  const used = page.locator('.ca-gauge progress.ca-used');
  assert.deepEqual(await used.evaluateAll(bars => bars.map(bar => bar.position)), [1812 / 4096, 172 / 256]);
  assert.equal(await page.locator('.ca-gauge progress.ca-active').evaluate(bar => bar.position), 920 / 4096);
  await disclose(page, '.ca-extra');
  await metric(page, 'Warm heads', '815');
  await metric(page, 'Warm tails', '743');
  await metric(page, 'Volume use', 'Unobserved');
}

async function reliability(page, lab) {
  const panel = page.locator('.rel-summary');
  assert.match(await panel.innerText(), /4 of 30 days observed/);
  const coverage = panel.getByRole('group', { name: /Observed UTC dates/ });
  assert.match(await coverage.getAttribute('aria-label'), /2026-12-04, 2026-12-20, 2026-12-31, 2027-01-02/);
  const days = coverage.getByRole('button');
  assert.equal(await days.count(), 30);
  assert.equal(await coverage.locator('[data-level=gap]').count(), 26);
  assert.equal(await coverage.locator('[data-level=failure]').count(), 2);
  assert.match(await panel.locator('.rel-totals').innerText(), /3 of 18/);
  const detail = panel.locator('.rel-day-detail');
  const investigate = detail.getByRole('button', { name: 'Investigate this day' });
  const list = page.locator('.rel-incidents');
  const clear = list.getByRole('button', { name: 'Clear day' });
  assert.ok(await investigate.isVisible());
  await days.last().press('Home');
  assert.match(await detail.innerText(), /2026-12-04/);
  assert.match(await detail.innerText(), /Short only/);
  await days.first().press('ArrowRight');
  assert.match(await detail.innerText(), /No observations/);
  assert.doesNotMatch(await detail.innerText(), /0 attempts/);
  assert.ok(await investigate.isHidden());
  await days.nth(1).press('End');
  assert.match(await detail.innerText(), /2 of 7/);
  assert.equal(await coverage.locator('button[aria-pressed=true]:focus').count(), 1);
  await days.nth(16).click();
  assert.match(await detail.innerText(), /1 interrupted/);
  assert.match(await detail.innerText(), /v2026.12.29/);
  assert.doesNotMatch(await page.locator('main').innerText(), /Winter Atlas/);
  const releases = page.locator('.rel-releases tbody tr');
  assert.equal(await releases.count(), 3);
  assert.match(await releases.first().innerText(), /v2027.1.1/);
  assert.match(await releases.nth(1).innerText(), /1 of 11/);
  assert.match(await releases.last().innerText(), /—/);
  await disclose(page, '.rel-counts');
  const incidents = page.locator('.rel-incidents tbody tr');
  assert.equal(await incidents.count(), 5);
  assert.match(await incidents.first().innerText(), /Recovered/);
  assert.match(await incidents.first().innerText(), /After seek.*22 s/s);
  assert.match(await incidents.first().innerText(), /Recovery 0 ms/);
  assert.match(await incidents.nth(1).innerText(), /Early.*0 ms/s);
  assert.doesNotMatch(await incidents.nth(1).innerText(), /Recovery 0 ms/);
  assert.match(await incidents.nth(1).innerText(), /Failed start/);
  assert.match(await incidents.first().innerText(), /04:14/);
  assert.match(await incidents.first().innerText(), /0 ms/);
  assert.match(await incidents.nth(1).innerText(), /Ineligible/);
  assert.equal(await incidents.filter({ hasText: '03:01' }).count(), 2);
  const filter = page.getByLabel('Incident release');
  await filter.selectOption('v2026.12.29');
  assert.equal(await incidents.count(), 1);
  assert.match(await incidents.first().innerText(), /Interrupted/);
  assert.match(await incidents.first().innerText(), /During playback.*18 s/s);
  const totals = await page.locator('.rel-totals').innerText();
  const comparison = await page.locator('.rel-comparison').innerText();
  await investigate.press('Enter');
  assert.equal(await list.locator('h2:focus').count(), 1);
  assert.match(await list.innerText(), /2026-12-20 UTC/);
  assert.equal(await filter.inputValue(), 'v2026.12.29');
  assert.equal(await incidents.count(), 1);
  await days.nth(16).press('End');
  assert.match(await detail.innerText(), /2027-01-02 UTC · Partial day/);
  assert.match(await list.innerText(), /2026-12-20 UTC/);
  assert.equal(await incidents.count(), 1);
  await investigate.click();
  assert.match(await list.innerText(), /2027-01-02 UTC · Partial day/);
  assert.match(await list.innerText(), /No retained incidents/);
  assert.equal(await incidents.count(), 0);
  await filter.selectOption('');
  assert.equal(await incidents.count(), 4);
  assert.equal(await incidents.filter({ hasText: '03:01' }).count(), 2);
  assert.match(await incidents.first().innerText(), /04:14/);
  await days.nth(1).click();
  assert.ok(await investigate.isHidden());
  assert.equal(await incidents.count(), 4);
  await filter.selectOption('v2026.12.29');
  await clear.press('Enter');
  assert.ok(await filter.evaluate(node => node === document.activeElement));
  assert.equal(await filter.inputValue(), 'v2026.12.29');
  assert.equal(await incidents.count(), 1);
  assert.ok(await clear.isHidden());
  assert.equal(await page.locator('.rel-totals').innerText(), totals);
  assert.equal(await page.locator('.rel-comparison').innerText(), comparison);
  await filter.selectOption('dev');
  assert.equal(await incidents.count(), 0);
  await filter.selectOption('');
  await days.last().click();
  await investigate.click();
  for (const width of [768, 390, 320]) {
    await page.setViewportSize({ width, height: 844 });
    assert.ok(await days.evaluateAll(nodes => nodes.every(node =>
      node.querySelector('b').getBoundingClientRect().bottom <= node.getBoundingClientRect().bottom - 4)),
      'day symbols fit above the selection marker at ' + width);
    assert.ok(await incidents.first().isVisible());
    assert.ok(await clear.isVisible());
    assert.ok(await investigate.evaluate(node => node.scrollWidth <= node.clientWidth));
    assert.ok(await releases.last().isVisible());
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'history overflow at ' + width);
  }
  lab.expect([]);
  for (const [mode, pattern] of [['limited', /in memory/i], ['empty', /no confirmed/i],
    ['hidden', /restricted/i], ['missing', /unavailable/i], ['unsupported', /unavailable/i]]) {
    lab.reliability = mode;
    await page.locator('#refresh').click();
    await page.waitForSelector('main[aria-busy=false] .rel-summary');
    assert.match(await panel.innerText(), pattern);
    assert.ok(await clear.isHidden());
    if (mode === 'limited') {
      assert.match(await panel.innerText(), /truncated/i);
      assert.equal(await incidents.count(), 5);
      await days.first().click();
      await investigate.click();
      assert.match(await list.innerText(), /No retained incidents/);
      assert.match(await list.innerText(), /incomplete/i);
      assert.equal(await incidents.count(), 0);
    } else {
      assert.equal(await releases.count(), 0);
      assert.ok(await investigate.isHidden());
      assert.ok(await list.isHidden());
    }
    lab.expect(['core']);
  }
  lab.reliability = null;
  await page.setViewportSize({ width: 1440, height: 940 });
}

async function usenet(page, lab) {
  const transfers = page.locator('.un-body');
  assert.match(await transfers.innerText(), /Transfer history unavailable/);
  lab.bodyEvidence = 'idle';
  await poll(page, lab);
  await transfers.getByText('No completed transfers').waitFor();
  assert.equal(await transfers.locator('progress').count(), 0);
  lab.bodyEvidence = 'recent';
  await poll(page, lab);
  await transfers.getByText('Missing article', { exact: true }).waitFor();
  await metric(page, 'Verified', '58', transfers);
  await metric(page, 'Missing', '2', transfers);
  await metric(page, 'Invalid', '0', transfers);
  assert.match(await transfers.innerText(), /19 s ago/);
  assert.match(await transfers.innerText(), /0 s ago/);
  await disclose(page, '.un-body-help');
  lab.bodyEvidence = 'old';
  await poll(page, lab);
  await transfers.getByText('Past activity', { exact: true }).waitFor();
  await page.waitForSelector('.un-body-help[open] summary:focus');
  assert.match(await transfers.innerText(), /5 min ago/);
  await page.setViewportSize({ width: 320, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'transfer overflow');
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.bodyEvidence = 'malformed';
  await poll(page, lab);
  await transfers.getByText('Transfer history unavailable').waitFor();
  assert.equal(await transfers.locator('progress').count(), 0);
  assert.ok(lab.safe(await page.content()));
  lab.bodyEvidence = null;
  assert.equal(await page.locator('.un-admission').count(), 0, 'older Bridge omits probe activity');
  assert.equal(await page.locator('.un-measures [value=rejected] strong').innerText(), '5');
  lab.journal = true;
  lab.emptyProbes = true;
  await page.locator('#refresh').click();
  await page.waitForSelector('main[aria-busy=false] .un-admission');
  await metric(page, 'Completed probes', '0');
  assert.match(await page.locator('.un-retained').innerText(), /degraded/);
  assert.match(await page.locator('.un-times').innerText(), /No completed probes/);
  assert.doesNotMatch(await page.locator('.un-admission').innerText(), /Mean wait|Mean probe/);
  assert.match(await page.locator('main').innerText(), /omitted daily history/);
  await page.setViewportSize({ width: 320, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'large admission count overflow');
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.expect(routes.usenet.api);
  lab.emptyProbes = false;
  await page.locator('#refresh').click();
  await page.waitForSelector('main[aria-busy=false] .un-measures');
  lab.expect(routes.usenet.api);
  lab.journal = false;
  await disclose(page, '.un-storage');
  await metric(page, 'Releases', '76');
  const maintenance = page.locator('.un-maintenance');
  assert.match(await maintenance.innerText(), /No maintenance report/);
  lab.maintenance = 'current';
  await poll(page, lab);
  await metric(page, 'Space left', '512.0 MiB');
  await metric(page, 'Eligible', '100 · 20.0 MiB', maintenance);
  await metric(page, 'Estimated time to quota', '128 days', maintenance);
  await metric(page, 'Net growth per day', '+4.0 MiB', maintenance);
  assert.match(await maintenance.innerText(), /14 days/);
  assert.match(await maintenance.innerText(), /2 h ago/);
  assert.equal(await maintenance.locator('a,button,input').count(), 0);
  await page.setViewportSize({ width: 320, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'maintenance overflow');
  await page.setViewportSize({ width: 1440, height: 940 });
  for (const [fixture, text] of [['stale', 'Overdue'], ['deferred', 'Deferred'],
    ['failed', 'Failed'], ['malformed', 'No maintenance report']]) {
    lab.maintenance = fixture;
    await poll(page, lab);
    const detail = await maintenance.innerText();
    assert.ok(detail.includes(text) && !detail.includes('128 days'));
    assert.ok(lab.safe(await page.content()));
  }
  lab.maintenance = null;
  const activity = page.locator('.un-admission');
  await metric(page, 'Job slots', '1 / 2', activity);
  await metric(page, 'Completed probes', '2', activity);
  assert.match(await activity.innerText(), /same completed probes/);
  await metric(page, 'Mean wait', '25 ms', activity);
  await metric(page, 'Mean probe', '375 ms', activity);
  const retained = page.locator('.un-retained');
  await metric(page, 'New jobs', '45', retained);
  await metric(page, 'Refused retries', '3', retained);
  await disclose(page, '.un-retained-causes');
  await metric(page, 'Provider timeout', '4', retained);
  await metric(page, 'Job slots full', '6', retained);
  assert.match(await page.locator('.un-times').innerText(), /2 of 256/);
  await metric(page, 'Wait p95', '50 ms');
  await metric(page, 'Probe p99', '550 ms');
  await disclose(page, '.un-process-causes');
  await metric(page, 'Provider timeout', '1', activity);
  await metric(page, 'Space or quota errors', '1', activity);
  await page.setViewportSize({ width: 320, height: 844 });
  await metric(page, 'Mean probe', '375 ms', activity);
  const cells = activity.locator(':scope > .un-stats > div');
  assert.equal((await cells.nth(0).boundingBox()).y, (await cells.nth(1).boundingBox()).y);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'admission overflow');
  await page.setViewportSize({ width: 1440, height: 940 });
  const rejected = page.locator('.un-measures [value=rejected] strong');
  assert.equal(await rejected.innerText(), '5');
  await click(page, 'Today');
  assert.equal(await rejected.innerText(), '2');
}

async function trends(page) {
  const submitted = page.getByLabel('Submission date in UTC');
  const results = page.locator('.tr-outcomes dd');
  const rate = page.locator('.tr-result');
  assert.deepEqual(await results.allTextContents(), ['17', '1', '7', '6', '1', '1', '1']);
  assert.match(await rate.innerText(), /inconclusive/);
  await submitted.selectOption('2027-01-01');
  assert.match(await rate.innerText(), /No submission records/);
  await submitted.press('Tab');
  assert.ok(!(await submitted.evaluate(el => el === document.activeElement)));
  const days = page.locator('.tr-pair');
  const inspect = page.locator('.tr-inspect');
  assert.equal(await days.count(), 7);
  assert.match(await inspect.innerText(), /2027-01-02/);
  await days.last().press('ArrowLeft');
  assert.match(await inspect.innerText(), /2027-01-01/);
  assert.match(await inspect.innerText(), /Staged · —/);
  assert.match(await inspect.innerText(), /Confirmed · 6/);
  await days.nth(5).press('Home');
  assert.match(await inspect.innerText(), /2026-12-27/);
  const total = page.locator('.tr-total strong');
  const note = page.locator('.tr-main .tr-note');
  assert.match(await note.innerText(), /every target/);
  await disclose(page, '.tr-breakdown');
  await page.locator('.tr-table').waitFor();
  assert.equal(await total.innerText(), '17');
  await click(page, '30 days');
  assert.equal(await total.innerText(), '28');
  assert.match(await rate.innerText(), /Coverage gap/);
  assert.equal(await days.count(), 30);
  await page.setViewportSize({ width: 320, height: 844 });
  await submitted.selectOption('2026-12-27');
  assert.deepEqual(await results.allTextContents(), ['5', '0', '1', '2', '1', '1', '0']);
  const totals = page.locator('.tr-pair-totals dd');
  assert.equal((await totals.first().boundingBox()).y, (await totals.last().boundingBox()).y);
  await days.last().press('Home');
  assert.equal(await days.first().evaluate(el => el === document.activeElement), true);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  await page.setViewportSize({ width: 1440, height: 940 });
  await click(page, 'Today');
  assert.equal(await total.innerText(), '12');
  await page.getByRole('button', { name: /Sonarr · Usenet/ }).click();
  assert.equal(await total.innerText(), '5');
  assert.match(await rate.innerText(), /Imported 3 of 5 recorded jobs · 60%/);
  assert.match(await page.locator('.tr-submissions .muted').innerText(), /both records can miss recent claims/i);
  assert.equal(await days.count(), 1);
  assert.match(await inspect.innerText(), /Staged · 4/);
  assert.match(await inspect.innerText(), /Confirmed · 1/);
  await click(page, 'Stages');
  assert.match(await note.innerText(), /Staging prepares links/);
  await click(page, 'Rows');
  await page.getByLabel('Recorded event').selectOption('client_failed_rows');
  assert.equal(await total.innerText(), '6');
  await page.getByRole('button', { name: /Radarr · Usenet/ }).click();
  assert.ok(await total.isVisible());
  assert.equal(await total.innerText(), '—');
}

async function library(page, lab) {
  const titles = page.locator('.mv-card h3');
  const seasons = page.getByRole('button', { name: 'Seasons', exact: true });
  assert.equal(await seasons.count(), 0);
  assert.equal(await page.locator('.mv-list .mv-card').count(), 24);
  const details = page.getByRole('button', { name: 'File details for Paper Moons 2025' });
  assert.equal(await details.count(), 1);
  const dialog = page.getByRole('dialog', { name: 'Paper Moons 2025' });
  await details.press('Enter');
  await dialog.waitFor();
  assert.match(await dialog.innerText(), /Both windows indexed/);
  assert.match(await dialog.innerText(), /Swarm delivery recorded/);
  assert.match(await dialog.innerText(), /24 hours or older/);
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'hidden' });
  assert.ok(await details.evaluate(node => node === document.activeElement));
  await page.getByText('Dark', { exact: true }).click();
  await click(page, 'Grid');
  assert.equal(await page.locator('.mv-grid .mv-card').count(), 24);
  await details.click();
  for (const width of [1440, 768, 390, 320]) {
    await page.setViewportSize({ width, height: 640 });
    assert.ok(await dialog.evaluate(node => node.scrollWidth <= node.clientWidth));
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= width);
  }
  await click(page, 'Close');
  await page.setViewportSize({ width: 1440, height: 940 });
  const evidence = page.getByLabel('File evidence', { exact: true });
  await evidence.selectOption('older');
  assert.deepEqual(await titles.allTextContents(), ['Paper Moons 2025']);
  await click(page, 'Reset');
  await click(page, 'Next page');
  assert.deepEqual(await titles.allTextContents(), ['Hidden title']);
  await click(page, 'File details for Hidden title');
  assert.match(await page.getByRole('dialog').innerText(), /No record available/);
  await click(page, 'Close');
  await click(page, 'List');
  assert.deepEqual(await page.locator('.mv-list .mv-card h3').allTextContents(), ['Hidden title']);
  await page.getByRole('searchbox', { name: 'Search titles or episodes' }).fill('Paper');
  assert.deepEqual(await titles.allTextContents(), ['Paper Moons 2025']);
  lab.expect([]);
  await click(page, 'TV');
  await page.locator('.mv-tag').first().waitFor();
  lab.expect(['tv']);
  assert.equal(await titles.count(), 2);
  assert.equal(await seasons.count(), 1);
  await seasons.press('Enter');
  assert.equal(await seasons.getAttribute('aria-pressed'), 'true');
  assert.ok(await page.getByRole('heading', { name: 'Winter Atlas' }).isVisible());
  assert.ok(await page.getByText('Season 1', { exact: true }).isVisible());
  const episodes = page.locator('.mv-seasons button');
  assert.equal(await episodes.count(), 2);
  assert.match(await episodes.first().innerText(), /E02[\s\S]*Linked[\s\S]*Partial coverage/);
  assert.match(await episodes.last().innerText(), /E03[\s\S]*Unlinked[\s\S]*Size mismatch/);
  // macOS WebKit includes buttons in sequential navigation with Option+Tab.
  const macWebKit = process.platform === 'darwin' && page.context().browser().browserType().name() === 'webkit';
  await page.keyboard.press(macWebKit ? 'Alt+Tab' : 'Tab');
  assert.ok(await episodes.first().evaluate(node =>
    node.matches(':focus-visible') && getComputedStyle(node).outlineStyle !== 'none'));
  await page.keyboard.press('Enter');
  const episode = page.getByRole('dialog', { name: 'Winter Atlas S01E02' });
  await episode.waitFor();
  assert.match(await episode.innerText(), /Failed attempt recorded/);
  await page.keyboard.press('Escape');
  await episode.waitFor({ state: 'hidden' });
  assert.ok(await episodes.first().evaluate(node => node === document.activeElement));
  for (const theme of ['Dark', 'Light']) {
    await page.setViewportSize({ width: 1440, height: 940 });
    await page.getByText(theme, { exact: true }).click();
    for (const width of [1440, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 680 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= width);
      assert.ok(await seasons.evaluate(node => node.scrollWidth <= node.clientWidth));
      assert.ok(await episodes.evaluateAll(nodes => nodes.every(node =>
        node.scrollWidth <= node.clientWidth && node.scrollHeight <= node.clientHeight)));
    }
  }
  await episodes.last().click();
  assert.match(await page.getByRole('dialog').innerText(), /Size mismatch/);
  await click(page, 'Close');
  await page.setViewportSize({ width: 1440, height: 940 });
  await evidence.selectOption('size_mismatch');
  assert.equal(await episodes.count(), 1);
  assert.match(await episodes.first().innerText(), /E03/);
  await click(page, 'List');
  assert.deepEqual(await titles.allTextContents(), ['Winter Atlas S01E03']);
  await click(page, 'File details for Winter Atlas S01E03');
  const conflict = await page.getByRole('dialog').innerText();
  assert.match(conflict, /Size mismatch/);
  assert.doesNotMatch(conflict, /Swarm delivery recorded/);
  await click(page, 'Close');
  await evidence.selectOption('failed');
  await page.getByLabel('Warm policy').selectOption('cold');
  assert.deepEqual(await titles.allTextContents(), ['Winter Atlas S01E02']);
  await click(page, 'File details for Winter Atlas S01E02');
  const failure = await page.getByRole('dialog').innerText();
  assert.match(failure, /Failed attempt recorded/);
  assert.match(failure, /Last attempt/);
  assert.match(failure, /Under 24 hours/);
  await click(page, 'Close');
  lab.expect([]);
  await click(page, 'Movies');
  await loaded(page, 'movies-tv');
  assert.equal(await titles.count(), 24);
  lab.expect(['movies']);
  await libraryChanges(page, lab);
}

async function libraryChanges(page, lab) {
  const summary = page.locator('.mv-scan');
  const changed = page.getByRole('button', { name: 'Changes only', exact: true });
  const titles = page.locator('.mv-card h3');
  const storage = () => page.evaluate(() => JSON.stringify([localStorage, sessionStorage]));
  const before = await storage();
  assert.equal(await summary.count(), 1);
  assert.match(await summary.innerText(), /No changes detected/);
  lab.libraryChanges = 'changed';
  await click(page, 'Refresh view');
  await loaded(page, 'movies-tv');
  lab.expect(['movies']);
  assert.match(await summary.innerText(), /2 entries changed/);
  assert.match(await summary.innerText(), /21 of 26 links/);
  assert.match(await summary.innerText(), /1 of 26 cache/);
  assert.ok(lab.safe(await page.content()));
  await changed.press('Space');
  assert.equal(await changed.getAttribute('aria-pressed'), 'true');
  assert.deepEqual(await titles.allTextContents(), ['Paper Moons 2025', 'Island 4']);
  await click(page, 'Grid');
  assert.equal(await page.locator('.mv-grid .mv-changes').count(), 2);
  assert.match(await page.locator('.mv-changes').first().innerText(), /Linked → Unlinked/);
  await page.getByLabel('File evidence', { exact: true }).selectOption('partial');
  assert.deepEqual(await titles.allTextContents(), ['Paper Moons 2025']);
  await click(page, 'File details for Paper Moons 2025');
  assert.match(await page.getByRole('dialog').innerText(), /Windows complete → partial/);
  await page.keyboard.press('Escape');
  await click(page, 'Reset');
  assert.equal(await changed.getAttribute('aria-pressed'), 'false');
  assert.equal(await titles.count(), 24);
  lab.expect([]);
  await click(page, 'TV');
  await page.locator('.mv-tag').first().waitFor();
  lab.expect(['tv']);
  assert.match(await summary.innerText(), /1 entry changed/);
  await click(page, 'Seasons');
  const buttons = page.locator('.mv-episode');
  assert.match(await buttons.first().getAttribute('aria-label'), /Windows partial → complete/);
  assert.equal(await buttons.last().locator('.mv-changes').count(), 0);
  await page.getByText('Dark', { exact: true }).click();
  await page.setViewportSize({ width: 320, height: 680 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  assert.ok(await buttons.evaluateAll(nodes => nodes.every(node =>
    node.scrollWidth <= node.clientWidth && node.scrollHeight <= node.clientHeight)));
  await changed.press('Enter');
  assert.equal(await buttons.count(), 1);
  await buttons.first().press('Enter');
  assert.match(await page.getByRole('dialog').innerText(), /Linked → Unlinked/);
  await page.keyboard.press('Escape');
  await page.setViewportSize({ width: 1440, height: 940 });
  await page.getByText('Light', { exact: true }).click();
  assert.equal(await storage(), before);
  lab.expect([]);
  lab.libraryChanges = 'partial';
  await click(page, 'Movies');
  await loaded(page, 'movies-tv');
  lab.expect(['movies']);
  assert.match(await summary.innerText(), /Partial list/);
  assert.equal(await changed.count(), 0);
  lab.libraryChanges = null;
  await click(page, 'Refresh view');
  await loaded(page, 'movies-tv');
  lab.expect(['movies']);
  assert.match(await summary.innerText(), /Previous list was partial/);
  assert.equal(await page.locator('.mv-changes').count(), 0);
  await page.locator('#views a[href="#service-health"]').click();
  await loaded(page, 'service-health');
  lab.expect(routes['service-health'].api);
  await page.locator('#views a[href="#movies-tv"]').click();
  await loaded(page, 'movies-tv');
  lab.expect(['movies']);
  assert.match(await summary.innerText(), /Refresh to compare/);
  await click(page, 'TV');
  await page.locator('.mv-tag').first().waitFor();
  lab.expect(['tv']);
  assert.match(await summary.innerText(), /Refresh to compare/);
}

async function journal(page, lab) {
  const status = page.locator('.import-status');
  assert.equal(await status.count(), 0, 'older Bridge has no full journal snapshot');
  const times = row => row.locator('.import-times dd').allTextContents();
  const rows = page.locator('.import-list tbody tr');
  assert.deepEqual(await times(rows.filter({ hasText: 'Northern Lights' })), ['Unknown', 'Unknown', 'Unknown']);
  const activity = page.locator('.import-evidence');
  assert.equal(await activity.count(), 0, 'older Bridge has no mounted or removal counters');
  const queue = page.getByRole('button', { name: /With queue reasons/ });
  assert.equal(await queue.count(), 0, 'older Bridge lacks client queue reasons');
  const ignored = page.getByRole('button', { name: /With ignored events/ });
  const oldest = page.getByRole('button', { name: 'Oldest first' });
  assert.equal(await ignored.count(), 0, 'older Bridge lacks ignored event evidence');
  assert.equal(await oldest.count(), 0, 'older Bridge lacks job ages');
  lab.journal = true;
  await page.locator('#refresh').click();
  await status.waitFor();
  lab.expect(['bridge']);
  await metric(page, 'Torrent', '3', activity);
  await metric(page, 'Usenet', '0', activity);
  await metric(page, 'First pass', '2 of 4', activity);
  await metric(page, 'Follow-up', 'No results', activity);
  assert.match(await activity.innerText(), /2 of 8 slots occupied.*1 waiting/);
  await disclose(page, '.import-passes');
  assert.match(await activity.innerText(), /Started\s+5\s+1/);
  assert.match(await activity.innerText(), /Discarded\s+0\s+1/);
  assert.match(await activity.innerText(), /Missing verified header\s+1\s+0/);
  assert.match(await activity.innerText(), /Unclassified\s+0\s+0/);
  const totals = () => status.locator('.import-totals dd').allTextContents();
  assert.deepEqual(await totals(), ['231', '1', '196', '33', '1']);
  assert.equal(await status.locator('time').innerText(), '2027-01-02 03:04:05 UTC');
  assert.match(await status.innerText(), /Usenet enabled/);
  assert.match(await status.innerText(), /History checks on/);
  assert.equal(await status.locator('a').getAttribute('href'), '#trends');
  const groups = status.locator('tbody tr');
  await disclose(page, '.import-journal-details');
  await queue.press('Enter');
  await ignored.press('Enter');
  await page.locator('#refresh').click();
  await page.waitForSelector('main[aria-busy=false] .import-count');
  lab.expect(['bridge']);
  assert.ok(await page.locator('.import-journal-details').evaluate(node => node.open));
  assert.equal(await queue.getAttribute('aria-pressed'), 'true');
  assert.equal(await ignored.getAttribute('aria-pressed'), 'true');
  await page.getByRole('button', { name: 'Reset', exact: true }).click();
  assert.ok((await status.boundingBox()).width > (await page.locator('.import-summary').boundingBox()).width * .95);
  assert.equal(await groups.count(), 9);
  const held = groups.filter({ hasText: 'Readiness unconfirmed' });
  assert.equal(await held.locator('td:last-child').textContent(), '32');
  assert.equal(await page.locator('.import-count').innerText(), '200 of 231 jobs loaded');
  const pack = page.locator('.import-list tbody tr').filter({ hasText: 'Northern Lights' });
  assert.match(await pack.innerText(), /Age 0s/);
  assert.match(await page.locator('.import-clock').innerText(), /polling delay/);
  assert.deepEqual(await times(pack), ['0 ms', '57 ms', 'Unknown']);
  assert.deepEqual(await times(rows.filter({ hasText: 'Summer Harbour' })), ['120 ms', '1m 10s so far', 'Not staged']);
  assert.deepEqual(await times(rows.filter({ hasText: 'Paper Moons' }).first()), ['34 ms', '1.2 s', '37 s']);
  assert.match(await pack.innerText(), /1 of 3 episodes imported · 2 unconfirmed · 2 ignored events/);
  const mixed = page.locator('.import-list tbody tr').filter({ hasText: 'Winter Atlas S02' });
  assert.match(await mixed.innerText(), /2 of 4 episodes imported · 1 failed · 1 unconfirmed · 1 ignored event/);
  assert.deepEqual(await mixed.locator('.import-track rect').evaluateAll(rects =>
    rects.map(rect => rect.getAttribute('width'))), ['50%', '25%', '25%']);
  assert.equal(await queue.locator('span').textContent(), '2');
  await queue.press('Enter');
  const waiting = page.locator('.import-list tbody tr');
  assert.equal(await waiting.count(), 2);
  assert.match(await waiting.first().innerText(), /Radarr queue · Import blocked/);
  assert.deepEqual(await times(waiting.first()), ['4 ms', '2 s', 'Waiting 1m 2s']);
  assert.match(await waiting.last().innerText(), /Sonarr queue · Import pending/);
  for (const row of await waiting.all()) assert.match(await row.innerText(), /Unconfirmed/);
  await page.setViewportSize({ width: 320, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  await page.getByRole('button', { name: 'Reset', exact: true }).tap();
  assert.equal(await queue.getAttribute('aria-pressed'), 'false');
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.expect([]);
  assert.equal(await ignored.locator('span').textContent(), '2');
  await ignored.press('Enter');
  assert.equal(await ignored.getAttribute('aria-pressed'), 'true');
  assert.equal(await page.locator('.import-list tbody tr').count(), 2);
  await page.locator('.import-quick button[value=unresolved]').press('Space');
  assert.equal(await page.locator('.import-list tbody tr').count(), 1);
  assert.ok(await pack.isVisible());
  await page.getByRole('button', { name: 'Reset', exact: true }).press('Enter');
  assert.equal(await ignored.getAttribute('aria-pressed'), 'false');
  assert.ok(await page.getByRole('searchbox', { name: 'Search titles' }).evaluate(node => node === document.activeElement));
  await page.setViewportSize({ width: 390, height: 844 });
  await oldest.tap();
  assert.equal(await oldest.getAttribute('aria-pressed'), 'true');
  assert.match(await page.locator('.import-list tbody tr').first().innerText(), /Age 1d/);
  assert.match(await page.locator('.import-list tbody tr').nth(1).innerText(), /Usenet · Age 1m/);
  assert.match(await page.locator('.import-list tbody tr').nth(2).innerText(), /Age 0s/);
  assert.match(await page.locator('.import-list tbody tr').nth(3).innerText(), /Usenet · Age unknown/);
  await page.getByRole('button', { name: 'Reset', exact: true }).tap();
  assert.equal(await oldest.getAttribute('aria-pressed'), 'false');
  await page.locator('.import-quick button[value=held]').click();
  assert.equal(await page.locator('.import-list tbody tr').count(), 2);
  assert.match(await page.locator('.import-list tbody').innerText(), /readiness unconfirmed/i);
  assert.deepEqual(await totals(), ['231', '1', '196', '33', '1']);
  for (const width of [390, 320]) {
    await page.setViewportSize({ width, height: 844 });
    assert.ok(await held.isVisible());
    await metric(page, 'First pass', '2 of 4', activity);
    await metric(page, 'Torrent', '3', activity);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'journal overflow at ' + width);
  }
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.expect([]);
  const all = page.getByRole('button', { name: 'Load all jobs' });
  assert.equal(await all.count(), 1);
  let hold;
  const pending = new Promise(resolve => { hold = resolve; });
  await page.route(lab.origin + '/api/bridge/imports', route => hold(route), { times: 1 });
  await all.press('Enter');
  const interrupted = await pending;
  await click(page, 'Cancel');
  await page.locator('.import-limit').filter({ hasText: 'Load cancelled' }).waitFor();
  await interrupted.fulfill({ json: {} });
  assert.equal(await waiting.count(), 2);
  lab.expect([]);
  await all.press('Enter');
  await page.locator('.import-count').filter({ hasText: '33 matches · 231 jobs' }).waitFor();
  lab.expect(['bridge/imports', 'bridge/imports']);
  assert.deepEqual(await totals(), ['231', '1', '196', '33', '1']);
  assert.equal(await waiting.count(), 33);
  const search = page.getByRole('searchbox', { name: 'Search titles' });
  assert.ok(await search.evaluate(node => node === document.activeElement));
  await search.fill('lighthouse');
  const fullRead = ['bridge/imports', 'bridge/imports'];
  const refresh = async (expected, action = () => page.locator('#refresh').click()) => {
    await action();
    await page.waitForSelector('main[aria-busy=false] .import-list');
    lab.expect(expected);
  };
  for (const width of [320, 1440]) {
    await page.setViewportSize({ width, height: 844 });
    assert.ok(await search.evaluate(node => node === document.activeElement));
    await refresh(fullRead, () => page.keyboard.press(width === 320 ? 'Control+Enter' : 'Meta+Enter'));
    assert.equal(await search.inputValue(), 'lighthouse');
    assert.ok(await search.evaluate(node => node === document.activeElement));
  }
  assert.equal(await page.locator('.import-quick [aria-pressed=true]').getAttribute('value'), 'held');
  assert.equal(await waiting.count(), 1);
  assert.match(await waiting.first().innerText(), /Little Lighthouse/);
  assert.deepEqual(await times(waiting.first()), ['6 ms', 'Held', 'Not staged']);
  assert.ok(!page.url().includes('lighthouse'));
  assert.ok(!await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]).includes('lighthouse')));
  await page.getByRole('button', { name: 'Reset', exact: true }).press('Enter');
  assert.equal(await waiting.count(), 50);
  await page.getByText('Dark', { exact: true }).click();
  await page.setViewportSize({ width: 320, height: 844 });
  const pager = page.locator('.import-pages');
  assert.match(await pager.innerText(), /1–50 of 231 · 181 remaining/);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  const next = pager.getByRole('button', { name: 'Next' });
  for (let i = 0; i < 4; i++) await next.press('Enter');
  assert.equal(await waiting.count(), 31);
  assert.equal(await next.getAttribute('aria-disabled'), 'true');
  await pager.getByRole('button', { name: 'Previous' }).tap();
  assert.match(await pager.innerText(), /151–200 of 231 · 31 remaining/);
  const selected = waiting.nth(10).locator('.import-select');
  const local = page.getByRole('button', { name: 'Refresh jobs' });
  await selected.press('Enter');
  for (const width of [320, 1440]) {
    await page.setViewportSize({ width, height: 844 });
    await selected.focus();
    await selected.evaluate(node => node.scrollIntoView({ block: 'start' }));
    const strip = await page.locator('.import-refresh').boundingBox();
    assert.ok((await selected.boundingBox()).y >= strip.y + strip.height);
    await selected.evaluate(node => node.scrollIntoView({ block: 'center' }));
    const top = (await selected.boundingBox()).y;
    assert.ok((await page.locator('#refresh').boundingBox()).y < 0);
    await refresh(fullRead, () => page.keyboard.press('Control+Enter'));
    assert.ok(await selected.evaluate(node => document.activeElement === node));
    assert.ok(Math.abs((await selected.boundingBox()).y - top) < 3);
    const bar = await local.boundingBox();
    assert.ok(bar && bar.y >= 0 && bar.y + bar.height < top);
    await refresh(fullRead, () => width === 320 ? local.tap() : local.click());
    assert.match(await pager.innerText(), /151–200 of 231 · 31 remaining/);
    assert.equal(await selected.getAttribute('aria-pressed'), 'true');
    assert.ok(Math.abs((await selected.boundingBox()).y - top) < 3);
    assert.equal(await page.locator('.import-select[aria-pressed=true]').count(), 1);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  }
  await page.setViewportSize({ width: 320, height: 844 });
  await oldest.tap();
  assert.match(await waiting.first().innerText(), /Little Lighthouse/);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  lab.expect([]);
  await page.setViewportSize({ width: 1440, height: 940 });
  await page.getByText('Light', { exact: true }).click();
  await refresh(['bridge/imports', 'bridge/imports']);
  assert.equal(await oldest.getAttribute('aria-pressed'), 'true');
  await page.getByRole('button', { name: 'Use sample' }).click();
  await all.waitFor();
  lab.expect(['bridge']);
  for (const expired of [false, true]) {
    await all.press('Enter');
    await page.locator('.import-count').filter({ hasText: /^231 jobs$/ }).waitFor();
    lab.expect(['bridge/imports', 'bridge/imports']);
    await rows.first().locator('.import-select').press('Enter');
    assert.equal(await page.locator('.import-select[aria-pressed=true]').count(), 1);
    let resolve;
    const pending = new Promise(done => { resolve = done; });
    await page.route(lab.origin + '/api/bridge/imports', route => resolve(route), { times: 1 });
    await page.locator('#refresh').click();
    const late = await pending;
    if (expired) {
      lab.expiredRefresh = true;
      await late.fulfill({ status: 409, body: 'private' });
      await page.locator('.import-message').filter({ hasText: /expired/ }).waitFor();
      lab.expiredRefresh = false;
    } else {
      await click(page, 'Cancel');
      await page.locator('.import-message').filter({ hasText: /cancelled/ }).waitFor();
      await late.fulfill({ json: {} });
    }
    assert.equal(await rows.count(), 0);
    lab.expect([]);
    await refresh(['bridge']);
    assert.equal(await page.locator('.import-select[aria-pressed=true], .import-change').count(), 0);
    assert.doesNotMatch(await page.locator('.import-review').innerText(), /matched jobs/);
  }
  lab.journal = false;
  lab.invalidBridgeVersion = true;
  await page.locator('#refresh').click();
  await page.locator('.import-message').filter({ hasText: 'Bridge unavailable' }).waitFor();
  assert.equal(await activity.count(), 0);
  assert.equal(await status.count(), 0);
  lab.expect(['bridge']);
  lab.invalidBridgeVersion = false;
  await page.locator('#refresh').click();
  await page.locator('.import-count').filter({ hasText: /^5 jobs$/ }).waitFor();
  assert.equal(await status.count(), 0);
  assert.equal(await activity.count(), 0);
  lab.expect(['bridge']);
}

async function refreshImports(page, lab) {
  const refresh = async () => {
    await page.locator('#refresh').click();
    await page.waitForSelector('main[aria-busy=false] .import-count');
    lab.expect(['bridge']);
  };
  lab.importChanges = 'initial';
  await refresh();
  const buttons = page.locator('.import-select');
  await buttons.first().press('Enter');
  const query = page.getByRole('searchbox', { name: 'Search titles' });
  await query.fill(' Winter ');
  await page.getByRole('combobox', { name: 'Filter by protocol' }).selectOption('torrent');
  lab.importChanges = 'updated';
  await refresh();
  assert.equal(await query.inputValue(), ' Winter ');
  assert.equal(await page.getByRole('combobox', { name: 'Filter by protocol' }).inputValue(), 'torrent');
  assert.equal(await buttons.last().getAttribute('aria-pressed'), 'true');
  assert.match(await page.locator('.import-change').innerText(), /Unconfirmed/);
  assert.match(await page.locator('.import-review').innerText(), /1 outcome changed/);
  const changes = page.getByRole('button', { name: /Changes only/ });
  assert.equal(await changes.count(), 1);
  await changes.press('Enter');
  assert.equal(await buttons.count(), 1);
  assert.equal(await buttons.first().getAttribute('aria-pressed'), 'true');
  await refresh();
  assert.equal(await changes.count(), 1);
  assert.equal(await changes.getAttribute('aria-pressed'), 'true');
  assert.equal(await changes.locator('span').textContent(), '0');
  assert.equal(await buttons.count(), 0);
  assert.match(await page.locator('.import-review').innerText(), /0 outcomes changed/);
  await changes.press('Enter');
  assert.equal(await buttons.count(), 2);
  lab.expect([]);
  const tag = '1'.repeat(32);
  assert.ok(!await page.evaluate(value => [document.documentElement.outerHTML, location.href,
    JSON.stringify([localStorage, sessionStorage, history.state])].some(text => text.includes(value)), tag));
  await page.setViewportSize({ width: 320, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.importChanges = 'retry';
  await refresh();
  assert.equal(await page.locator('.import-select[aria-pressed=true], .import-change').count(), 0);
  await buttons.first().press('Enter');
  await page.getByRole('button', { name: 'Clear selection' }).press('Enter');
  assert.equal(await page.locator('.import-select[aria-pressed=true]').count(), 0);
  await query.focus();
  let resolve;
  const pending = new Promise(done => { resolve = done; });
  await page.route(lab.origin + '/api/bridge', route => resolve(route), { times: 1 });
  await page.keyboard.press('Control+Enter');
  const held = await pending;
  await page.locator('#find').focus();
  await held.continue();
  await page.waitForSelector('main[aria-busy=false] .import-count');
  assert.ok(await page.locator('#find:focus').isVisible());
  await page.keyboard.press('Escape');
  lab.expect(['bridge']);
  await page.getByRole('button', { name: 'Reset', exact: true }).click();
  lab.importChanges = 'empty';
  await refresh();
  assert.equal(await page.locator('.import-message').textContent(), 'Bridge has no current jobs.');
  assert.ok(await page.getByRole('button', { name: 'Reset', exact: true }).isDisabled());
  lab.importChanges = null;
  await refresh();
}

async function navigation(page, lab) {
  const search = page.getByRole('searchbox', { name: 'Search titles' });
  assert.ok((await page.locator('main').textContent()).includes('Hidden title'));
  assert.match(await page.locator('.import-list tbody').innerText(), /Age unknown/);
  const groups = () => page.locator('.import-list tbody tr').evaluateAll(rows => rows.map(row => row.dataset.group));
  const priority = ['failed', 'held', 'active', 'unresolved', 'imported'];
  assert.deepEqual(await groups(), priority);
  for (const value of priority) {
    await page.locator('.import-quick button[value=' + value + ']').click();
    assert.deepEqual(await groups(), [value]);
  }
  await search.fill('Winter');
  assert.deepEqual(await groups(), []);
  await search.fill('Paper');
  assert.deepEqual(await groups(), ['imported']);
  await page.getByRole('button', { name: 'Reset', exact: true }).click();
  assert.deepEqual(await groups(), priority);
  assert.equal(await page.locator('.import-quick [aria-pressed=true]').getAttribute('value'), 'all');
  lab.expect([]);
  await journal(page, lab);
  await refreshImports(page, lab);

  const sidebar = page.locator('#sidebar');
  const openWidth = (await sidebar.boundingBox()).width;
  await page.locator('#close').click();
  assert.ok(await page.locator('#sidebar[data-collapsed]').isVisible());
  assert.ok((await sidebar.boundingBox()).width < openWidth);
  assert.equal(await page.locator('#views a:visible').count(), Object.keys(routes).length);
  await page.locator('#close').click();
  assert.equal((await sidebar.boundingBox()).width, openWidth);
  await page.keyboard.press('Control+k');
  await page.waitForSelector('#find:focus');
  await page.locator('#find').fill('Live network');
  await page.keyboard.press('ArrowDown');
  await page.keyboard.press('Enter');
  await loaded(page, 'live-network');
  lab.expect(['core'], assets('live-network'));

  const shortcuts = page.locator('#shortcuts');
  await page.setViewportSize({ width: 761, height: 844 });
  assert.ok(await sidebar.isVisible());
  assert.ok(await shortcuts.isHidden());
  await page.setViewportSize({ width: 760, height: 844 });
  await sidebar.waitFor({ state: 'hidden' });
  assert.ok(await shortcuts.isVisible());
  await page.setViewportSize({ width: 390, height: 844 });
  assert.deepEqual(await shortcuts.locator('a:visible').evaluateAll(links => links.map(link => link.hash)),
    ['#overview', '#playback', '#live-network', '#imports']);
  const current = shortcuts.locator('a[aria-current=page]');
  assert.equal(await current.getAttribute('href'), '#live-network');
  async function shortcut(id, extra = []) {
    await shortcuts.locator('a[href="#' + id + '"]').tap();
    await loaded(page, id);
    assert.equal(await current.getAttribute('href'), '#' + id);
    assert.equal(await page.evaluate(() => window.scrollY), 0, 'scroll on navigation to ' + id);
    lab.expect(['core'], extra);
  }
  await shortcut('overview', assets('overview'));
  await shortcut('playback', assets('playback'));
  await page.locator('.pb-toggle').tap();
  // Both modules are already loaded. A fast navigation must reset scroll
  // even when the previous view never shrinks between frames.
  for (const id of ['overview', 'playback']) {
    assert.ok(await page.evaluate(() => {
      window.scrollTo(0, 400);
      return window.scrollY > 0;
    }));
    await shortcut(id);
  }
  await page.setViewportSize({ width: 320, height: 680 });
  await page.locator('#open').tap();
  await page.waitForSelector('#drawer[open]');
  await page.keyboard.press('Meta+k');
  await page.waitForSelector('#drawer', { state: 'hidden' });
  await page.waitForSelector('#find:focus');
  // Typing through the keyboard cannot refocus an input that lost focus
  // when the modal drawer closed.
  await page.keyboard.type('Cache');
  assert.ok(await page.locator('#find:focus').isVisible());
  assert.equal(await page.locator('#find').inputValue(), 'Cache');
  assert.ok(await page.locator('#results a[href="#cache"]').isVisible());
  await page.keyboard.press('Escape');
  await page.locator('#find').waitFor({ state: 'hidden' });
  assert.ok(await page.locator('#results').isHidden());
  await page.locator('#search-toggle').tap();
  await page.waitForSelector('#find:focus');
  await page.locator('#find').fill('Cache');
  // A real tap exercises WebKit's focusout before the link click.
  await page.locator('#results a[href="#cache"]').tap();
  await loaded(page, 'cache');
  await page.locator('#find').waitFor({ state: 'hidden' });
  assert.ok(await page.locator('#open[data-current]').isVisible());
  assert.equal(await current.count(), 0);
  lab.expect(['core'], assets('cache'));
  await page.locator('#open').tap();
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
  const summary = page.locator('.health-summary');
  const online = ['Online', 'Online', 'Online'];
  assert.deepEqual(await status.allTextContents(), online);
  assert.equal(await summary.getAttribute('data-state'), 'online');
  const routesPanel = page.locator('.health-routes');
  assert.equal(await routesPanel.locator('details').count(), 5);
  const core = routesPanel.locator('details').filter({ hasText: 'Core summary' });
  assert.match(await core.locator('summary').innerText(), /\d+ ms/);
  assert.match(await routesPanel.innerText(), /Server timing/);
  assert.match(await routesPanel.innerText(), /Latest 64 attempts per row/);
  const bridge = routesPanel.locator('details').filter({ hasText: 'Bridge summary and import pages' });
  assert.equal(await bridge.count(), 1);
  assert.match(await summary.innerText(), /Browser checks/i);
  await disclose(page, '.health-history');
  assert.equal(await page.locator('.checks tbody tr:visible').count(), 3);
  lab.failCore = true;
  // Sample synchronously before any loopback response can arrive.
  const pending = await page.evaluate(() => {
    document.querySelector('#refresh').click();
    return document.querySelector('.health-summary').dataset.state;
  });
  assert.equal(pending, 'pending');
  await page.waitForSelector('main[aria-busy=false] .health-cards [data-state=error]');
  assert.deepEqual(await status.allTextContents(), ['Online', 'Unavailable', 'Online']);
  assert.equal(await summary.getAttribute('data-state'), 'error');
  assert.match(await summary.innerText(), /Core · Unavailable/);
  lab.expect(routes['service-health'].api);
  lab.failCore = false;
  await page.locator('#refresh').click();
  await loaded(page, 'service-health');
  assert.deepEqual(await status.allTextContents(), online);
  assert.equal(await summary.getAttribute('data-state'), 'online');
  lab.expect(routes['service-health'].api);
  // The next parallel snapshot includes the failure from the previous refresh.
  await core.locator('summary').press('Enter');
  assert.match(await core.innerText(), /Upstream response/);
  await page.setViewportSize({ width: 320, height: 780 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= 320);
  await core.locator('summary').press('Space');
  assert.equal(await core.getAttribute('open'), null);
  await bridge.locator('summary').press('Enter');
  assert.match(await bridge.innerText(), /Each page counts separately/);
  assert.match(await bridge.innerText(), /409.*Upstream response/);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= 320);
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.legacyHealth = true;
  await page.locator('#refresh').click();
  await loaded(page, 'service-health');
  assert.match(await routesPanel.innerText(), /Route history unavailable/);
  assert.equal(await routesPanel.locator('details').count(), 0);
  assert.deepEqual(await status.allTextContents(), online);
  lab.expect(routes['service-health'].api);
  lab.legacyHealth = false;
}

async function poll(page, lab, elapsed = 0) {
  await page.clock.runFor(1999 - elapsed);
  lab.expect([]);
  await Promise.all([page.waitForResponse(lab.origin + '/api/core'), page.clock.runFor(1)]);
  lab.expect(['core']);
}

async function holdRefresh(page, lab, source) {
  // Hold just this source before it reaches the proxy. The other Usenet
  // source must remain usable while the first check is interrupted.
  const path = lab.origin + '/api/' + source;
  let hold;
  const intercepted = new Promise(resolve => { hold = resolve; });
  await page.route(path, route => hold(route), { times: 1 });
  await click(page, 'Refresh view');
  return intercepted;
}

async function pauseBeforeSample(page, lab, id, source = 'core') {
  const pending = await holdRefresh(page, lab, source);
  const other = source === 'core' ? '.un-measures' : '.un-local';
  if (id === 'usenet') await page.locator(other).waitFor();
  await click(page, 'Pause updates');
  await pending.abort();
  const body = await page.locator('main').innerText();
  assert.doesNotMatch(body, /Checking|paused while hidden/);
  assert.match(body, source === 'core' ? /No Core sample/ : /No Bridge sample/);
  if (id === 'usenet') assert.ok(await page.locator(other).isVisible());
  if (source === 'core') {
    assert.equal(await page.locator('#update span').innerText(), 'No Core sample');
    assert.equal(await page.locator('#pin').getAttribute('aria-disabled'), 'true');
  }
  await page.clock.runFor(60000);
  assert.equal(await page.locator('main').innerText(), body);
  lab.expect(routes[id].api.filter(name => name !== source));
  await click(page, 'Resume');
  await page.locator('#workspace:not([data-frozen])').waitFor();
  await loaded(page, id);
  if (source === 'bridge') await page.locator('.un-measures').waitFor();
  lab.expect(source === 'bridge' ? ['core', 'bridge'] : ['core']);
}

async function pauseUpdates(page, lab, id) {
  const button = name => page.getByRole('button', { name, exact: true });
  const update = page.locator('#update');
  const coreTime = page.locator('#update span');
  await page.setViewportSize({ width: 320, height: 680 });
  await button('Pause updates').press('Enter');
  assert.ok(await button('Resume').evaluate(node => node === document.activeElement));
  assert.match(await update.innerText(), /Paused/);
  const time = await coreTime.innerText();
  assert.match(time, /^Core .+:.+:.+/);
  const snapshot = await page.locator('main').innerText();
  await page.clock.runFor(60000);
  assert.equal(await page.locator('main').innerText(), snapshot, 'paused ' + id);
  assert.equal(await coreTime.innerText(), time);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  lab.expect([]);

  await button('Update once').press('Space');
  await page.locator('#workspace[data-paused] main[aria-busy=false]').waitFor();
  assert.ok(await button('Update once').evaluate(node => node === document.activeElement));
  assert.notEqual(await coreTime.innerText(), time);
  lab.expect(routes[id].api);
  const next = await page.locator('main').innerText();
  await page.clock.runFor(60000);
  assert.equal(await page.locator('main').innerText(), next);
  if (id === 'usenet') {
    assert.match(await page.locator('.un-receipt').innerText(), /^Bridge received .+:.+:.+/);
    assert.ok(await page.locator('.un-periods [value="1"][aria-pressed=true]').isVisible());
    assert.ok(await page.locator('.un-storage[open] .un-extra[open]').isVisible());
  }
  if (id === 'cache') {
    const summary = page.locator('.ca-extra[open] > summary');
    await summary.focus();
    const top = await page.evaluate(() => {
      window.scrollTo(0, 300);
      document.getElementById('refresh').click();
      return window.scrollY;
    });
    await page.locator('main[aria-busy=false]').waitFor();
    assert.ok(top > 0);
    assert.equal(await page.evaluate(() => window.scrollY), top);
    assert.ok(await summary.evaluate(node => node === document.activeElement));
    lab.expect(['core']);
  }
  if (id === 'overview') {
    lab.failCore = true;
    await button('Update once').press('Enter');
    await page.locator('main[aria-busy=false] .issue').waitFor();
    assert.equal(await coreTime.innerText(), 'No Core sample');
    lab.expect(['core']);
    lab.failCore = false;
  }
  if (id === 'playback') {
    assert.ok(await page.locator('.pb-key[open]').isVisible());
    assert.ok(await page.locator('.pb-unconfirmed .pb-toggle[aria-expanded=true]').isVisible());
  }
  lab.expect([]);
  await button('Resume').press('Enter');
  await page.locator('#workspace:not([data-frozen]) #pause:focus').waitFor();
  assert.equal(await update.innerText(), 'Core every 2 s');
  assert.ok(await button('Refresh view').isVisible());
  lab.expect(['core']);
  await poll(page, lab);
}

function networkWidths(page) {
  return page.locator('[data-route]').evaluateAll(routes => Object.fromEntries(routes.map(route => {
    const track = route.querySelector('.net-track');
    return [route.dataset.route, parseFloat(getComputedStyle(track).strokeWidth)];
  })));
}

async function networkSources(page) {
  assert.equal(await page.locator('.net-current:visible, .net-history:visible').count(), 0);
  assert.equal(await page.locator('[data-route][data-speed="logical"]').count(), 2);
  const sources = page.locator('.net-contributions');
  assert.deepEqual(await sources.locator('dt').allTextContents(),
    ['RAM cache', 'Disk cache', 'Engine fetch', 'Usenet delivery']);
  assert.deepEqual(await sources.locator('.net-rate').allTextContents(),
    ['16.0 Mbps', '8.0 Mbps', '0 bps', '8.0 Mbps']);
  assert.deepEqual(await sources.locator('.net-share').allTextContents(), ['50%', '25%', '0%', '25%']);
  // Downloads split 12:6. Delivery sources split 16:8:0:8 out of 32 Mbps.
  const widths = await networkWidths(page);
  assert.ok(widths.delivery > widths.torrent && widths.torrent > widths.ram && widths.ram > widths.usenet);
  assert.ok(widths.usenet > widths.disk && widths.disk > widths.fetch);
  assert.equal(widths.disk, widths.usenetDelivery);
  const labels = page.locator('.net-route-label:visible');
  assert.deepEqual(await labels.allTextContents(), ['Engine fetch · 0 bps', 'Usenet delivery · 8.0 Mbps']);
  for (const width of [320, 390]) {
    await page.setViewportSize({ width, height: 844 });
    assert.equal(await labels.count(), 0);
    assert.equal(await sources.locator('dt:visible').count(), 4);
    assert.equal(await sources.locator('.net-rate:visible').count(), 4);
    assert.equal(await sources.locator('.net-share:visible').count(), 4);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'mobile network sources overflow at ' + width);
  }
  await page.setViewportSize({ width: 1440, height: 940 });
}

async function networkRoutes(page, lab) {
  const current = page.locator('.net-current');
  const history = page.locator('details.net-history');
  const select = history.locator('select');
  const reading = (scope, key) => scope.locator('[data-measure="' + key + '"] dd');
  // The previous sample expired 1001 ms into this poll interval.
  lab.telemetry = { active: true, routes: true, age: 0 };
  await page.clock.runFor(999);
  await current.waitFor();
  lab.expect(['core']);
  const widths = await networkWidths(page);
  // Both warmup writes and engine fetches measure 4 Mbps, out of 22 and 38 respectively.
  assert.ok(widths.ramFill > widths.warmupWrite && widths.warmupWrite > widths.fetch);
  const captions = page.locator('.net-work-label:visible .net-value');
  assert.deepEqual(await captions.allTextContents(), ['18.0 Mbps', '4.0 Mbps']);
  const unknown = page.locator('.net-contributions [data-source=torrentUnknown]:visible');
  assert.equal(await unknown.locator('.net-rate').innerText(), '2.0 Mbps');
  assert.equal(await unknown.locator('.net-share').innerText(), '5%');
  for (const [key, value] of Object.entries({
    ramFill: '18.0 Mbps', warmupWrite: '4.0 Mbps', ramEviction: '2.0 Mbps',
    demand: '8.0 Mbps', verified: '6.0 Mbps · 75%', unobserved: '1.0 Mbps', readAhead: '14.0 Mbps',
    torrentUnknown: '2.0 Mbps', usenetRam: '4.0 Mbps', usenetDisk: '2.0 Mbps',
    usenetNetwork: '1.6 Mbps', usenetUnknown: '400.0 kbps',
  })) {
    assert.equal(await reading(current, key).innerText(), value, key);
  }
  await disclose(page, '.net-history');
  assert.equal(await reading(history, 'delivery').innerText(), '38.0 Mbps');
  await select.selectOption({ index: 2 });
  assert.match(await select.locator('option:checked').textContent(), /Attribution unavailable/);
  assert.ok(await reading(history, 'ramFill').isHidden());
  assert.equal(await reading(history, 'delivery').innerText(), '34.9 Mbps');
  await select.selectOption({ index: 1 });
  const selected = await select.locator('option:checked').textContent();
  assert.equal(selected, '2 s ago · 2 s interval');
  assert.equal(await reading(history, 'ramFill').innerText(), '0 bps');
  for (const width of [320, 390]) {
    await page.setViewportSize({ width, height: 844 });
    assert.equal(await captions.count(), 0);
    assert.ok(await select.isVisible());
    assert.ok(await reading(current, 'verified').isVisible());
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'mobile route history overflow at ' + width);
  }
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.telemetry = { active: false, routes: true, age: 5000 };
  await poll(page, lab);
  await reading(current, 'ramFill').filter({ hasText: /^0 bps$/ }).waitFor();
  assert.equal(await reading(current, 'torrentUnknown').innerText(), '0 bps');
  assert.ok(await unknown.isHidden());
  assert.equal(await select.locator('option:checked').textContent(), selected);
  assert.equal(await page.locator('[data-route=ramFill]').getAttribute('data-speed'), '0');
  assert.equal((await networkWidths(page)).warmupWrite, widths.delivery);
  await select.selectOption({ index: 0 });
  assert.equal(await reading(history, 'ramFill').innerText(), '18.0 Mbps');
  await history.locator('summary').press('Enter');
  await disclose(page, '.net-history');
  await reading(history, 'ramFill').filter({ hasText: /^0 bps$/ }).waitFor();
  await page.clock.runFor(1001);
  assert.ok(await current.isHidden());
  assert.ok(await history.isHidden());
  assert.ok(await unknown.isHidden());
  assert.equal(await page.locator('[data-route][data-speed="logical"]').count(), 2);
}

async function networkDiskRoutes(page, lab) {
  // The previous sample expired 1001 ms into this poll interval.
  lab.telemetry = { active: true, routes: true, age: 0, diskRoutes: true };
  await page.clock.runFor(999);
  const rolling = page.locator('.net-rolling');
  await rolling.waitFor();
  lab.expect(['core']);
  assert.ok(await page.locator('.net-disk').isHidden());
  assert.ok(await page.locator('.net-contributions [data-source=disk]').isHidden());
  assert.equal(await page.locator('.net-fuse .net-value').innerText(), '38.0 Mbps');
  for (const [key, name, rate, share] of [
    ['warmup', 'Warmup disk', '2.0 Mbps', '5%'], ['rolling', 'Rolling SSD', '6.0 Mbps', '16%'],
  ]) {
    const node = page.locator('.net-' + key);
    assert.ok(await node.getByText(name, { exact: true }).isVisible());
    assert.equal(await node.locator('.net-value').innerText(), rate);
    const item = page.locator('.net-contributions [data-source=' + key + ']');
    assert.equal(await item.locator('.net-rate').innerText(), rate);
    assert.equal(await item.locator('.net-share').innerText(), share);
  }
  assert.equal(await page.locator('.net-current [data-measure=rollingWrite] dd').innerText(), '12.0 Mbps');
  const widths = await networkWidths(page);
  assert.ok(widths.ramFill > widths.rollingWrite && widths.rollingWrite > widths.warmupWrite);
  assert.ok(widths.ram > widths.rolling && widths.rolling > widths.warmup);
  for (const width of [1440, 390, 320]) {
    await page.setViewportSize({ width, height: 844 });
    const connected = await page.evaluate(() => {
      function joins(route, from, to) {
        const track = document.querySelector('[data-route=' + route + '] .net-track');
        function inside(node, at) {
          const box = document.querySelector('.net-' + node).getBoundingClientRect();
          const p = track.getPointAtLength(at).matrixTransform(track.getScreenCTM());
          return p.x >= box.left && p.x <= box.right && p.y >= box.top && p.y <= box.bottom;
        }
        return inside(from, 0) && inside(to, track.getTotalLength());
      }
      return joins('rollingWrite', 'cache', 'rolling') && joins('rolling', 'rolling', 'fuse') &&
        joins('warmup', 'warmup', 'fuse') && document.documentElement.scrollWidth <= innerWidth;
    });
    assert.ok(connected, 'split disk layout at ' + width);
  }
  await rolling.press('Enter');
  await page.locator('#net-details[open] summary:focus').waitFor();
  assert.match(await page.locator('#net-details').innerText(), /Verified SSD saves from RAM evictions · 12.0 Mbps/);
  await poll(page, lab);
  await page.locator('.net-rolling[aria-pressed=true]').waitFor();
  await page.locator('.net-warmup').press('Space');
  assert.equal(await page.locator('#net-details summary:focus').innerText(), 'Warmup disk details');
  await disclose(page, '.net-history');
  assert.equal(await page.locator('.net-history [data-measure=disk] dd').innerText(), '8.0 Mbps');
  assert.equal(await page.locator('.net-history [data-measure=rollingWrite]').count(), 0);
  await page.setViewportSize({ width: 1440, height: 940 });
  lab.telemetry.diskRoutes = 'invalid';
  await poll(page, lab);
  await page.locator('.net-disk .net-value').filter({ hasText: '8.0 Mbps' }).waitFor();
  assert.ok(await rolling.isHidden());
  assert.ok(await page.locator('.net-current [data-measure=rollingWrite]').isHidden());
}

async function engineHealth(page, lab) {
  const chart = page.locator('.ca-history');
  const investigation = page.locator('.ca-investigate');
  const conditions = page.locator('.ca-conditions');
  assert.match(await conditions.innerText(), /Piece pressure after trim/);
  assert.match(await conditions.innerText(), /Warmup paused/);
  await metric(page, 'Failure events', '3', investigation);
  await metric(page, 'Repeat failures', '2', investigation);
  await metric(page, 'Passed after failure', '1', investigation);
  await metric(page, 'Failed after passing', '1', investigation);
  await metric(page, 'File spans', '6', investigation);
  await metric(page, 'Unmapped', '0', investigation);
  const overlap = investigation.getByRole('button', { name: /Read overlap/ });
  await overlap.press('Enter');
  await metric(page, 'FUSE overlaps', '1', investigation);
  await metric(page, 'Incomplete scans', '2', investigation);
  await metric(page, 'Pump signals', '4', investigation);
  await metric(page, 'RAM chunks dropped', '11', investigation);
  assert.match(await investigation.innerText(), /first cleanup pass/);
  const warmup = investigation.getByRole('button', { name: /Warmup/ });
  await warmup.press('Space');
  await metric(page, 'Retries scheduled', '4', investigation);
  await metric(page, 'Retries started', '3', investigation);
  await metric(page, 'Retries exhausted', '0', investigation);
  await metric(page, 'Write failures', '4', investigation);
  await metric(page, 'Lost windows', '3', investigation);
  assert.ok(lab.safe(await page.content()));
  assert.deepEqual(await chart.locator('.ca-latest').allTextContents(), ['32.0 MiB', '1', '3', '2']);
  assert.match(await chart.innerText(), /3 active readers/);
  assert.equal(await chart.locator('svg').count(), 4);
  assert.equal(await chart.locator('.ca-dots').first().evaluate(path => path.getAttribute('d').split('M').length - 1), 4);
  await disclose(page, '.ca-samples');
  await page.locator('.ca-samples li').last().waitFor();
  assert.equal(await page.locator('.ca-samples li').count(), 6);
  assert.match(await page.locator('.ca-samples li').nth(3).innerText(), /Unobserved/);
  await disclose(page, '.ca-engine');
  await metric(page, 'Initial calls', await page.evaluate(() => Number.MAX_SAFE_INTEGER.toLocaleString()));
  await metric(page, 'Active / budget', '920.0 MiB / 4.0 GiB');
  await metric(page, 'Mean wait', '50 ms', page.locator('.ca-slot'));
  for (const width of [1440, 320]) {
    await page.setViewportSize({ width, height: 844 });
    await verticalOrder(page, ['.ca-main', '.ca-investigate', '.ca-history', '.ca-samples', '.ca-engine', '.ca-extra']);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'engine details overflow at ' + width);
    assert.ok(await chart.locator('svg').evaluateAll(nodes => nodes.every(node =>
      node.clientWidth > 150 && node.clientWidth === nodes[0].clientWidth)));
    const exact = page.locator('.ca-exact').first();
    if (width === 320) {
      assert.ok(await exact.isHidden());
      await page.getByRole('button', { name: 'Exact bytes' }).press('Enter');
      assert.ok(await exact.isVisible());
    } else assert.ok(await exact.isVisible());
  }
  await page.setViewportSize({ width: 1440, height: 940 });
  await page.locator('#refresh').click();
  await loaded(page, 'cache');
  lab.expect(['core']);
  assert.ok(await page.locator('.ca-engine[open]').isVisible());
  assert.ok(await page.locator('.ca-extra[open]').isVisible());
  await page.locator('.ca-samples li').last().waitFor();
  assert.equal(await warmup.getAttribute('aria-pressed'), 'true');
  await page.locator('.ca-engine summary').focus();
  const previous = await chart.elementHandle();
  await poll(page, lab);
  await previous.waitForElementState('hidden');
  await page.waitForSelector('.ca-engine[open] > summary:focus');
  assert.ok(await page.locator('.ca-samples[open]').isVisible());
  assert.ok(await page.locator('.ca-extra[open]').isVisible());
  await overlap.press('Enter');
  for (const mode of ['single', 'empty', 'stale', 'invalid']) {
    lab.telemetry.engineHealth = mode;
    const old = await page.locator('.ca-main').elementHandle();
    await poll(page, lab);
    await old.waitForElementState('hidden');
    if (mode === 'invalid') {
      assert.ok(await page.locator('.ca-evidence-missing').isVisible());
      assert.ok(await page.locator('#refresh:focus').isVisible());
    } else {
      assert.equal(await overlap.getAttribute('aria-pressed'), 'true');
      assert.ok(await overlap.evaluate(el => el === document.activeElement));
      await metric(page, 'FUSE overlaps', '1', investigation);
    }
    if (mode === 'single') {
      assert.match(await chart.innerText(), /One sample/);
      assert.deepEqual(await chart.locator('.ca-latest').allTextContents(), ['0 B', '1', '—', '—']);
    } else if (mode === 'empty') {
      assert.match(await chart.innerText(), /No samples/);
      assert.equal(await chart.locator('svg').count(), 0);
    } else {
      assert.ok(await page.locator('.ca-engine-missing').isVisible());
      assert.equal(await chart.count(), 0);
      assert.doesNotMatch(await conditions.innerText(), /Piece pressure/);
    }
    assert.ok(await page.locator('.ca-filesystem').isVisible());
    assert.ok(lab.safe(await page.content()));
  }
  delete lab.telemetry.engineHealth;
}

async function snapshotChecks(page, lab) {
  const panel = page.getByRole('region', { name: 'Core traffic comparison' });
  const button = name => page.getByRole('button', { name, exact: true });
  const values = () => panel.locator('dd strong').allTextContents();
  const storage = () => page.evaluate(() => JSON.stringify([localStorage, sessionStorage]));
  const before = await storage();
  const original = lab.telemetry;
  await button('Pin baseline').press('Enter');
  assert.match(await panel.innerText(), /Waiting for a later sample/);
  const first = await panel.locator('time').first().getAttribute('datetime');
  lab.expect([]);
  lab.telemetry = { ...original, advance: 2, downloaded: 8 };
  await poll(page, lab);
  await panel.getByText('+8.0 MiB', { exact: true }).waitFor();
  assert.ok(await button('Replace baseline').evaluate(node => node === document.activeElement));
  assert.deepEqual(await values(), ['+8.0 MiB', '0 B', '0 B', '0 B']);
  await page.getByText('Dark', { exact: true }).click();
  await page.setViewportSize({ width: 320, height: 680 });
  await button('Pause updates').press('Space');
  async function once(seconds, advance, downloaded) {
    await page.clock.runFor(seconds * 1000);
    lab.expect([]);
    lab.telemetry = { ...original, advance, downloaded };
    await button('Update once').press('Enter');
    await page.locator('#workspace[data-paused] main[aria-busy=false]').waitFor();
    lab.expect(['core']);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  }
  await once(60, 62, 16);
  assert.deepEqual(await values(), ['+16.0 MiB', '0 B', '0 B', '0 B']);
  assert.match(await panel.locator('dd').first().innerText(), /8 → 8.016 GiB/);
  assert.equal(await panel.locator('time').first().getAttribute('datetime'), first);
  assert.notEqual(await panel.locator('time').last().getAttribute('datetime'), first);
  await once(2, 64, 10);
  assert.match(await panel.innerText(), /Counter reset/);
  assert.deepEqual(await values(), []);
  await button('Replace baseline').press('Enter');
  assert.match(await panel.innerText(), /Waiting for a later sample/);
  await once(2, -8408, 24);
  assert.match(await panel.innerText(), /Core restart/);
  assert.deepEqual(await values(), []);
  await button('Replace baseline').press('Space');
  lab.failCore = true;
  await button('Update once').press('Enter');
  await page.locator('main[aria-busy=false] .issue').waitFor();
  lab.expect(['core']);
  lab.failCore = false;
  assert.match(await panel.innerText(), /Current unavailable/);
  assert.match(await panel.innerText(), /Gap in Core samples/);
  assert.equal(await button('Replace baseline').getAttribute('aria-disabled'), 'true');
  await once(2, 68, 32);
  assert.match(await panel.innerText(), /Gap in Core samples/);
  assert.deepEqual(await values(), []);
  await button('Clear baseline').press('Enter');
  assert.ok(await panel.isHidden());
  assert.ok(await button('Pin baseline').evaluate(node => node === document.activeElement));
  await page.setViewportSize({ width: 1440, height: 940 });
  await page.getByText('Light', { exact: true }).click();
  assert.equal(await storage(), before);
  lab.expect([]);
  lab.telemetry = original;
  await click(page, 'Resume');
  await page.locator('#workspace:not([data-frozen])').waitFor();
  lab.expect(['core']);

  // A refresh replaces the displayed view before the new Core check finishes.
  await button('Pin baseline').press('Enter');
  lab.telemetry = { ...original, advance: 2, downloaded: 8 };
  await poll(page, lab);
  await panel.getByText('+8.0 MiB', { exact: true }).waitFor();
  const pending = await holdRefresh(page, lab, 'core');
  assert.match(await panel.innerText(), /Current unavailable/);
  assert.deepEqual(await values(), []);
  await click(page, 'Pause updates');
  await pending.abort();
  assert.equal(await page.locator('#update span').innerText(), 'No Core sample');
  assert.match(await panel.innerText(), /Current unavailable/);
  assert.deepEqual(await values(), []);
  await button('Clear baseline').press('Enter');
  assert.equal(await button('Pin baseline').getAttribute('aria-disabled'), 'true');
  await button('Pin baseline').press('Space');
  assert.ok(await panel.isHidden());
  lab.expect([]);
  lab.telemetry = original;
  await click(page, 'Resume');
  await loaded(page, 'overview');
  lab.expect(['core']);

  // Clearing during a pending refresh must not re-enable the old sample.
  await button('Pin baseline').press('Enter');
  const held = await holdRefresh(page, lab, 'core');
  await button('Clear baseline').press('Enter');
  assert.equal(await button('Pin baseline').getAttribute('aria-disabled'), 'true');
  await held.continue();
  await loaded(page, 'overview');
  assert.equal(await button('Pin baseline').getAttribute('aria-disabled'), 'false');
  lab.expect(['core']);
}

async function telemetry(page, lab) {
  const values = selector => page.locator(selector).allTextContents();
  async function navigate(id) {
    await page.locator('#views a[href="#' + id + '"]').click();
    await loaded(page, id);
    assert.equal(await page.locator('a[href="#settings"]').count(), 0);
    lab.expect(routes[id].api, assets(id));
    assert.equal(await page.locator('#pin').getAttribute('aria-disabled'), 'false');
    assert.ok(await page.locator('#comparison').isHidden());
    assert.ok(lab.safe(await page.content()), 'private DOM marker');
    await page.setViewportSize({ width: 320, height: 844 });
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'mobile overflow in ' + id);
    await page.setViewportSize({ width: 1440, height: 940 });
  }

  await snapshotChecks(page, lab);
  const plot = page.locator('.ov-history');
  const rates = '.ov-summary .ov-flow-rate strong';
  assert.ok(await plot.isVisible());
  assert.equal(await plot.getAttribute('aria-valuemax'), '300000');
  assert.deepEqual(await values(rates), ['32.0', '0', '0']);
  assert.match(await plot.getAttribute('aria-valuetext'), /File delivery 32\.0 Mbps, Torrent 0 bps, Usenet 0 bps/);
  assert.equal(await plot.locator('.ov-trace').count(), 3);
  assert.equal((await plot.locator('.ov-series-0').getAttribute('d')).split('M').length, 3);
  await metric(page, 'Plex time', '12:25 / 1:13:45');
  await page.setViewportSize({ width: 320, height: 844 });
  await click(page, '1 h');
  assert.equal(await plot.getAttribute('aria-valuemax'), '3600000');
  await plot.press('Home');
  assert.match(await plot.getAttribute('aria-valuetext'), /File delivery 16\.0 Mbps/);
  assert.deepEqual(await values(rates), ['32.0', '0', '0']);
  await plot.press('Escape');
  await click(page, 'Pause updates');
  await page.clock.runFor(60000);
  await click(page, '5 min');
  assert.deepEqual(await values(rates), ['32.0', '0', '0']);
  await click(page, '1 h');
  lab.expect([]);
  await click(page, 'Resume');
  await page.locator('#workspace:not([data-frozen])').waitFor();
  await plot.focus();
  lab.expect(['core']);
  lab.telemetry = { active: true, age: 5000 };
  await poll(page, lab);
  await page.locator('.ov-series-1 .ov-flow-rate strong').filter({ hasText: '12.0' }).waitFor();
  assert.deepEqual(await values(rates), ['32.0', '12.0', '6.0']);
  assert.equal(await plot.getAttribute('aria-valuemax'), '3600000');
  assert.ok(await plot.evaluate(node => node === document.activeElement));
  await page.clock.runFor(1001);
  assert.match(await page.locator('.ov-missing').innerText(), /Stale traffic/);
  assert.deepEqual(await values(rates), ['—', '—', '—']);
  assert.ok(await plot.isHidden());
  lab.expect([]);
  lab.telemetry = { active: true, age: 0 };
  await page.clock.runFor(999);
  await plot.waitFor();
  lab.expect(['core']);
  assert.equal(await plot.getAttribute('aria-valuemax'), '3600000');

  await click(page, '5 min');
  assert.equal(await plot.getAttribute('aria-valuemax'), '300000');
  await page.setViewportSize({ width: 1440, height: 940 });
  await page.locator('.ov-feature .ov-inspect').click();
  await loaded(page, 'playback');
  lab.expect(['core'], assets('playback'));
  assert.equal(await page.evaluate(() => window.scrollY), 0);
  assert.ok(await page.locator('.pb-toggle[aria-expanded=true]:focus').isVisible());
  assert.match(await page.locator('.pb-history').innerText(), /Estimated coverage ≥ 4m 16s/);
  await page.locator('.pb-toggle').click();
  await page.setViewportSize({ width: 320, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  assert.equal(await page.locator('a[href="#settings"]').count(), 0);
  assert.ok(lab.safe(await page.content()), 'private DOM marker');
  await page.setViewportSize({ width: 1440, height: 940 });
  await click(page, 'Confirmed');
  assert.equal(await page.locator('.pb-player').innerText(), 'Living room TV');
  assert.equal(await page.locator('.pb-client').innerText(), 'Plex for Android (TV)');
  assert.equal(await page.locator('.pb-stream').innerText(), '4K · Direct Play');
  assert.equal(await page.locator('.pb-time').innerText(), '0:12:25 / 1:13:45');
  assert.ok(await page.locator('.pb-timeline .pb-playing').isVisible());
  await page.locator('.pb-toggle').click();
  assert.equal(await page.locator('.pb-codecs').innerText(), 'HEVC · EAC3');
  await metric(page, 'Delivery', '24.0 Mbps');
  await metric(page, 'Est. coverage', '≥ 4m 16s');
  await metric(page, 'RAM', '1.0 GiB');
  await metric(page, 'Disk', '768.0 MiB');
  await metric(page, 'Fetch', '256.0 MiB');
  await metric(page, 'Recent average', '33.6 Mbps');
  assert.equal(await page.locator('.pb-events li').count(), 2);
  assert.equal(await page.locator('.pb-legend .pb-read').innerText(), 'Last read 1.0 MiB');
  assert.equal(await page.locator('.pb-scale .pb-verified').getAttribute('width'), '12.5%');
  assert.match(await page.locator('.pb-events .pb-seek').innerText(), /seek/);
  await playbackRuler(page, lab);
  await click(page, 'Pause updates');
  await page.clock.runFor(60000);
  await click(page, 'Unconfirmed');
  await page.locator('.pb-toggle').click();
  await metric(page, 'Delivery', '8.0 Mbps');
  assert.equal(await page.locator('.pb-client, .pb-stream, .pb-time, .pb-timeline, .pb-codecs, .pb-sources').count(), 0);

  lab.expect([]);
  await click(page, 'Pin baseline');
  assert.ok(await page.locator('#comparison').isVisible());
  await navigate('cache');
  assert.ok(await page.locator('#comparison').isHidden());
  assert.equal(await page.locator('#pause').innerText(), 'Pause updates');
  assert.equal(await page.locator('.ca-filesystem .ca-legend strong').innerText(), '120.0 GiB');
  await disclose(page, '.ca-extra');
  await metric(page, 'Volume use', '384.0 GiB');
  await metric(page, 'Protected', '256.0 MiB', page.locator('.ca-main'));
  await metric(page, 'Additional', '1.5 GiB', page.locator('.ca-main'));
  await metric(page, 'Positions', '2', page.locator('.ca-main'));
  await metric(page, 'Saved now', '512.0 MiB', page.locator('.ca-main'));
  await metric(page, 'Rolling SSD reused', '64.0 MiB', page.locator('.ca-extra'));
  await metric(page, 'Store errors', '1', page.locator('.ca-extra'));
  assert.ok(await page.locator('.ca-main').getByText('Read-only', { exact: true }).isVisible());
  assert.match(await page.locator('.ca-conditions').innerText(), /Rolling SSD read-only/);
  assert.deepEqual(await values('.ca-delivery .ca-ram dd'), ['3.0 GiB', '16.0 Mbps']);
  assert.deepEqual(await values('.ca-delivery .ca-disk dd'), ['2.0 GiB', '8.0 Mbps']);

  await engineHealth(page, lab);
  await navigate('usenet');
  assert.deepEqual(await values('.un-provider dd:not(.muted)'), ['6.0 Mbps', '8.0 Mbps', '5', '2', '980']);
  await disclose(page, '.un-library');
  assert.deepEqual(await values('.un-lookup .un-caption strong'), ['90.0% hits', '75.0% hits']);
  await metric(page, 'Unattributed', '128.0 MiB');
  await click(page, 'Pause updates');
  await page.clock.runFor(60000);
  assert.deepEqual(await values('.un-provider dd:not(.muted)'), ['6.0 Mbps', '8.0 Mbps', '5', '2', '980']);
  lab.expect([]);
  await click(page, 'Resume');
  await page.locator('#workspace:not([data-frozen])').waitFor();
  lab.expect(['core']);
  await page.locator('.un-library summary').focus();
  const library = await page.locator('.un-library').elementHandle();
  const providerSample = lab.telemetry;
  lab.telemetry = { ...providerSample, age: 5000 };
  await poll(page, lab);
  await library.waitForElementState('hidden');
  await page.waitForSelector('.un-library[open] > summary:focus');
  await page.clock.runFor(1000);
  assert.match(await page.locator('.un-signal').innerText(), /Receiving payload/);
  await page.clock.runFor(1);
  assert.deepEqual(await values('.un-provider dd:not(.muted)'), ['—', '—', '—', '—', '980']);
  assert.match(await page.locator('.un-signal').innerText(), /Rates unavailable/);
  assert.ok(await page.locator('.un-library[open] > summary:focus').isVisible());
  lab.expect([]);
  lab.telemetry = providerSample;

  await navigate('live-network');
  assert.deepEqual(await values('.net-rates dt'), ['File delivery', 'Torrent download', 'Usenet download']);
  assert.deepEqual(await values('.net-rates dd'), ['32.0 Mbps', '12.0 Mbps', '6.0 Mbps']);
  assert.equal(await page.locator('.net-engine .net-value').innerText(), '12.0 Mbps');
  assert.equal(await page.locator('.net-usenet .net-value').innerText(), '6.0 Mbps');
  assert.equal(await page.locator('.net-fuse .net-value').innerText(), '32.0 Mbps');
  await metric(page, 'Active transfers', '2');
  await networkSources(page);
  await page.locator('.net-readers').click();
  assert.ok(await page.locator('#net-details[open]').isVisible());
  assert.match(await page.locator('#net-details').innerText(), /Living room TV/);
  lab.telemetry = { active: false, age: 0 };
  await poll(page, lab);
  await page.locator('.net-engine .net-value').filter({ hasText: /^0 bps$/ }).waitFor();
  assert.deepEqual(await values('.net-rates dd'), ['32.0 Mbps', '0 bps', '0 bps']);
  assert.ok(await page.locator('#net-details[open]').isVisible());
  for (const key of ['torrent', 'usenet']) {
    assert.equal(await page.locator('[data-route="' + key + '"]').getAttribute('data-speed'), '0');
  }
  assert.match(await page.locator('[data-route="delivery"]').getAttribute('data-speed'), /^[1-5]$/);
  lab.telemetry = { active: false, delivering: false, age: 5000 };
  await poll(page, lab);
  await page.locator('.net-fuse .net-value').filter({ hasText: /^0 bps$/ }).waitFor();
  assert.deepEqual(await values('.net-contributions .net-rate'), Array(4).fill('0 bps'));
  assert.deepEqual(await values('.net-contributions .net-share'), Array(4).fill('—'));
  assert.equal(await page.locator('[data-route][data-speed="0"]').count(), 7);
  assert.equal(new Set(Object.values(await networkWidths(page))).size, 1);
  assert.match(await page.locator('.net-route-label[data-source=usenetDelivery]').innerText(), /0 bps/);
  await page.clock.runFor(1001);
  assert.equal(await page.locator('.net-freshness').innerText(), 'Traffic stale');
  assert.deepEqual(await values('.net-contributions .net-rate'), Array(4).fill('—'));
  assert.deepEqual(await values('.net-contributions .net-share'), Array(4).fill('—'));
  assert.equal(await page.locator('[data-route][data-speed="unknown"]').count(), 7);
  await networkRoutes(page, lab);
  await networkDiskRoutes(page, lab);
  assert.ok(lab.safe(await page.content()), 'private DOM marker');
}

async function ramDelivery(page, lab) {
  for (const count of [1, 2, 3, 64]) {
    const activeLast = count === 3;
    lab.viewers = { count, ramOnly: true, reverse: activeLast };
    await poll(page, lab);
    await page.locator('.net-readers').getByText(count + ' open', { exact: true }).waitFor();
    for (const width of count === 64 ? [1032, 1105, 1440, 1920, 320] : [1440, 320]) {
      await page.setViewportSize({ width, height: 844 });
      const widths = await networkWidths(page);
      assert.equal(widths.ram, 12);
      assert.equal(widths.ram, widths.delivery);
      const selector = width === 320 ? '.net-mobile-branch' : '.net-branches';
      const tracks = page.locator(selector + ' .net-edge:not(.net-trunk) .net-track');
      const sizes = await tracks.evaluateAll(nodes => nodes.map(n => parseFloat(getComputedStyle(n).strokeWidth)));
      assert.deepEqual(sizes.sort((a, b) => b - a), [widths.ram, ...Array(count - 1).fill(widths.disk)]);
      // SVG siblings paint in document order. Idle strokes must stay underneath.
      assert.equal(await page.locator('[data-route=ram], [data-route=disk], [data-route=fetch], [data-route=usenetDelivery]').last()
        .getAttribute('data-route'), 'ram');
      if (width === 320) {
        assert.equal(await page.locator('.net-elbow .net-track').evaluate(n =>
          parseFloat(getComputedStyle(n).strokeWidth)), widths.ram);
        const label = await page.locator('.net-cache .net-caption').boundingBox();
        assert.ok(label.y + label.height < (await page.locator('.net-cache').boundingBox()).y);
        if (activeLast) {
          assert.deepEqual(await page.locator('.net-reader .net-value').allTextContents(), ['0 bps', '0 bps', '12.1 Mbps']);
          const segments = page.locator('.net-reader:not(:last-child) .net-trunk .net-track');
          assert.deepEqual(await segments.evaluateAll(nodes => nodes.map(n => parseFloat(getComputedStyle(n).strokeWidth))),
            [widths.ram, widths.ram]);
        }
      } else {
        assert.ok(await page.locator('[data-route=delivery]').isHidden());
        assert.match(await page.locator('.net-branches .net-edge').last().getAttribute('data-speed'), /^[1-5]$/);
        assert.ok(await tracks.evaluateAll(nodes => {
          const fuse = document.querySelector('.net-fuse').getBoundingClientRect();
          return nodes.every(node => {
            const point = node.getPointAtLength(0).matrixTransform(node.getScreenCTM());
            return point.x >= fuse.left && point.x <= fuse.right && point.y >= fuse.top && point.y <= fuse.bottom;
          });
        }), 'reader branches start under FUSE');
        if (count === 64) {
          // The top reader rises fastest. At the lower edge of the caption
          // its stroke must already clear the right edge, in screen pixels.
          const clearance = await tracks.last().evaluate(track => {
            const box = document.querySelector('.net-fuse .net-caption').getBoundingClientRect();
            const radius = parseFloat(getComputedStyle(track).strokeWidth) / 2;
            const matrix = track.getScreenCTM();
            const at = distance => track.getPointAtLength(distance).matrixTransform(matrix);
            let low = 0, high = track.getTotalLength();
            for (let i = 0; i < 20; i++) {
              const mid = (low + high) / 2;
              if (at(mid).y > box.bottom + radius) low = mid;
              else high = mid;
            }
            return at(high).x - box.right - radius;
          });
          assert.ok(clearance > 0, 'FUSE caption clearance at ' + width + ' px: ' + clearance);
        }
      }
    }
  }
}

async function readerGroups(page, lab) {
  await ramDelivery(page, lab);
  const buttons = page.locator('.net-reader button');
  for (const count of [1, 2, 5, 10, 20, 64]) {
    lab.viewers = { count };
    await poll(page, lab);
    await page.locator('.net-readers').getByText(count + ' open', { exact: true }).waitFor();
    assert.equal(await buttons.count(), count);
    assert.equal(await page.locator('.net-other').count(), 0);
    for (const width of [1440, 320]) {
      await page.setViewportSize({ width, height: 844 });
      // Polls preserve scroll. After resizing, measure from the top once
      // the sidebar has switched to the requested layout.
      await page.waitForFunction(width => innerWidth === width &&
        document.getElementById('sidebar').hidden === (width === 320), width, { polling: 20 });
      await page.evaluate(() => window.scrollTo(0, 0));
      const layout = await buttons.evaluateAll(nodes => {
        if (scrollY !== 0) return false;
        let bottom = Math.max(0, document.querySelector('.net-reader-list').getBoundingClientRect().top);
        const circles = nodes.every(node => {
          const icon = node.querySelector('.net-reader-icon').getBoundingClientRect();
          const caption = node.querySelector('.net-reader-caption').getBoundingClientRect();
          const clear = Math.min(icon.top, caption.top) >= bottom && icon.left >= 0 &&
            icon.width >= 40 && icon.right <= caption.left && caption.width > 0 && caption.right <= innerWidth;
          bottom = Math.max(icon.bottom, caption.bottom);
          return clear;
        });
        return circles && document.documentElement.scrollWidth <= innerWidth;
      });
      assert.ok(layout, count + ' readers at ' + width + ' px');
      const edges = page.locator(width === 320 ? '.net-mobile-branch:visible' : '.net-branches:visible .net-edge');
      assert.equal(await edges.count(), count);
    }
    lab.expect([]);
  }
  const first = buttons.first();
  assert.deepEqual((await buttons.locator('strong').allTextContents()).slice(0, 3), ['River', 'River', 'Reader 3']);
  assert.deepEqual((await buttons.locator('.net-value').allTextContents()).slice(0, 5),
    ['24.0 Mbps', '8.0 Mbps', '—', '—', '0 bps']);
  assert.match(await buttons.nth(2).innerText(), /Unknown device/);
  assert.match(await buttons.nth(1).innerText(), /Paused/);
  assert.equal(await page.locator('.net-reader').nth(1).locator('.net-edge:not(.net-trunk) .net-flow').isVisible(), false);
  await first.tap();
  const details = page.locator('#net-details[open]');
  assert.match(await details.innerText(), /River · Living room TV/);
  const focus = details.locator('.net-focus');
  assert.match(await focus.innerText(), /Torrent[\s\S]*FUSE[\s\S]*Selected file/);
  assert.match(await focus.innerText(), /1825 ms after a seek/);
  await buttons.nth(1).tap();
  assert.match(await focus.innerText(), /Usenet[\s\S]*FUSE[\s\S]*Selected file/);
  assert.doesNotMatch(await details.innerText(), /RAM this session|1825 ms/);
  await first.tap();
  await first.focus();
  lab.viewers.reverse = true;
  lab.viewers.advance = 2;
  await poll(page, lab);
  await buttons.last().getByText('Living room TV', { exact: true }).waitFor();
  assert.equal(await page.locator('.net-reader:last-child button:focus[aria-pressed=true]').count(), 1);
  assert.match(await details.innerText(), /River · Living room TV/);
  lab.viewers.duplicate = true;
  lab.viewers.advance = 4;
  await poll(page, lab);
  await page.locator('.net-readers:focus[aria-pressed=true]').waitFor();
  assert.ok(await focus.isHidden());
  assert.equal(await buttons.count(), 64);
  assert.doesNotMatch(await details.innerText(), /River · Living room TV/);
  assert.ok(lab.safe(await page.content()), 'private DOM marker');

  lab.viewers = { count: 1, expiring: true };
  await poll(page, lab);
  await page.locator('.net-readers').getByText('1 open', { exact: true }).waitFor();
  await first.tap();
  await metric(page, 'Est. coverage', '≥ 4m 16s', details);
  assert.match(await details.innerText(), /pump can pass gaps/);
  await page.clock.runFor(1000);
  assert.match(await first.innerText(), /Slow read/);
  assert.match(await details.innerText(), /Slow read/);
  await page.clock.runFor(1);
  assert.doesNotMatch(await first.innerText(), /Slow read/);
  assert.doesNotMatch(await details.innerText(), /Slow read|1825 ms/);
  assert.equal(await first.getAttribute('aria-pressed'), 'true');
  lab.expect([]);
}

async function multipleOpens(page, lab, id) {
  const playback = id === 'playback', network = id === 'live-network';
  lab.viewers = { count: 2, multiple: 'matched' };
  await poll(page, lab);
  const rows = page.locator(playback ? '.pb-compact' : network ? '.net-reader button' : '.ov-feature');
  const file = rows.last();
  await file.getByText('Meadow', { exact: true }).waitFor();
  assert.equal(await rows.count(), 2);
  assert.match(await rows.first().innerText(), /River/);
  assert.match(await rows.first().innerText(), /Mbps/);
  const text = await file.innerText();
  for (const word of ['Tablet', 'Paused', 'Multiple opens']) assert.ok(text.includes(word), text);
  assert.doesNotMatch(text, /bps|Reader 2|slow read/i);
  if (playback) {
    await metric(page, 'Playing', '1', page.locator('.pb-summary'));
    await metric(page, 'Paused', '1', page.locator('.pb-summary'));
    await file.locator('.pb-toggle').press('Enter');
    const details = page.locator('.pb-session').last();
    assert.match(text, /0:05:12.*1:30:30/);
    assert.match(await details.locator('.pb-conversion').innerText(), /1.25×/);
    assert.match(await details.innerText(), /Combined file reads.*This file is open more than once.*Slow file read/s);
    await metric(page, 'Delivery', '24.0 Mbps', details);
    const ruler = details.locator('.pb-offsets');
    assert.ok(await ruler.isVisible(), 'combined file positions');
    assert.equal(await ruler.locator('.pb-legend strong').innerText(), 'File positions · Combined reads');
    await metric(page, 'Last read start', '2.0 GiB · 25.0%', ruler);
    await metric(page, 'Cached ahead', 'At least 32.0 MiB', ruler);
    await metric(page, 'Pump position', '—', ruler);
    await metric(page, 'Piece frontier', '—', ruler);
    assert.equal(await ruler.locator('.pb-scale circle').count(), 1);
    assert.ok(await ruler.locator('rect.pb-cached').isVisible());
    assert.equal(await details.locator('.pb-history').count(), 0);
    assert.equal(await file.locator('.pb-coverage').innerText(), '—');
    assert.doesNotMatch(await details.innerText(), /File coverage/);

    lab.viewers.multiple = 'playing';
    await poll(page, lab);
    await file.getByText('Playing', { exact: true }).waitFor();
    assert.equal(await file.locator('.pb-rate').innerText(), '—');
    assert.match(await file.locator('.pb-coverage').innerText(), /File coverage\s+≥ 4m 16s/);
    await metric(page, 'File coverage', '≥ 4m 16s', details);
    assert.match(await details.locator('.pb-delivery').innerText(), /last combined read.*scans.*player’s buffer/is);
    assert.equal(await details.locator('.pb-history').count(), 0);
    assert.doesNotMatch(await details.innerText(), /First byte|After seek|Longest stall/);
    await metric(page, 'Pump position', '4.0 GiB', ruler);
    await metric(page, 'Piece frontier', '3.0 GiB', ruler);
    await metric(page, 'Available ahead', '1.0 GiB', ruler);
    assert.equal(await ruler.locator('.pb-read-marker').getAttribute('x1'), '24.98779296875%');
    assert.equal(await ruler.locator('circle.pb-offset-1').getAttribute('cx'), '50%');
    assert.equal(await ruler.locator('circle.pb-offset-2').getAttribute('cx'), '37.5%');
    assert.equal(await ruler.locator('rect.pb-verified').getAttribute('width'), '12.5%');
    assert.equal(await ruler.locator('rect.pb-cached').count(), 0);
  } else if (network) {
    assert.deepEqual(await page.locator('.net-viewer-name').allTextContents(), ['River', 'Meadow']);
    const viewer = page.locator('.net-viewer').last();
    assert.match(await viewer.innerText(), /Paused.*Multiple opens/s);
    assert.doesNotMatch(await viewer.innerText(), /bps|slow read/i);
    assert.equal(await viewer.locator('.net-viewer-rate').count(), 0);
    await file.press('Enter');
    const details = page.locator('#net-details');
    assert.match(await details.innerText(), /5:12.*1:30:30/);
    assert.match(await details.innerText(), /Transcode/);
    await metric(page, 'Combined file reads', '24.0 Mbps', details);
    assert.match(await details.innerText(), /Slow file read/);
    assert.doesNotMatch(await details.innerText(), /seek|coverage/i);
    await file.focus();
  } else {
    assert.match(text, /5:12.*1:30:30/);
    assert.match(text, /Transcode/);
    const listed = page.locator('.ov-session').last();
    assert.match(await listed.innerText(), /Combined file reads.*Plex time.*5:12.*1:30:30/s);
    assert.doesNotMatch(await listed.innerText(), /First byte|Ahead/);
    await file.locator('.ov-inspect').focus();
  }
  for (const width of [1440, 320]) {
    await page.setViewportSize({ width, height: 844 });
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), id + ' at ' + width);
    assert.ok(await file.getByText('Meadow', { exact: true }).isVisible());
  }
  if (playback) {
    await page.clock.runFor(500);
    await metric(page, 'File coverage', '≥ 4m 16s', page.locator('.pb-session').last());
    await page.clock.runFor(1);
    assert.equal(await file.locator('.pb-coverage').innerText(), '—');
    assert.equal(await page.locator('.pb-session').last().locator('.pb-delivery').count(), 0);
  }
  lab.viewers.multiple = 'ambiguous';
  await poll(page, lab, playback ? 501 : 0);
  await file.getByText('Meadow', { exact: true }).waitFor({ state: 'detached' });
  assert.doesNotMatch(await page.locator('main').textContent(), /Meadow|Tablet|Old device/);
  if (network) await page.locator('.net-readers:focus[aria-pressed=true]').waitFor();
  if (playback) await page.locator('.pb-filters button:focus').waitFor();
  if (id === 'overview') await page.locator('main a[href="#playback"]:focus').waitFor();
}

async function viewerRates(page, lab, id) {
  const playback = id === 'playback';
  const names = page.locator(playback ? '.pb-viewer' : '.net-viewer-name');
  const rows = page.locator(playback ? '.pb-session' : '.net-viewer');
  const first = rows.filter({ hasText: 'Éva_2' });
  const second = rows.filter({ hasText: '界' });
  const guest = rows.filter({ hasText: 'Guest' });
  const expected = ['Éva_2', '界'.repeat(21) + 'A', 'Guest'].sort();
  assert.deepEqual((await names.allTextContents()).sort(), expected);
  if (playback) await click(page, 'Show all details');
  for (const [row, title, speed] of [
    [first, 'Winter Atlas S01E02', '16.0 Mbps'],
    [second, 'Winter Atlas S01E03', '8.0 Mbps'],
    [guest, 'Paper Moons 2025', '8.0 Mbps'],
  ]) {
    assert.equal(await row.locator(playback ? '.pb-name h3' : '.net-viewer-title').innerText(), title);
    const shared = row.locator(playback ? '.pb-shared' : '.net-viewer-shared');
    if (row === guest) assert.equal(await shared.count(), 0);
    else assert.equal(await shared.innerText(), 'Shared torrent');
    if (playback) {
      await metric(page, 'Delivery', speed, row);
      assert.match(await row.locator('.pb-activity-age').innerText(), /4500 ms$/);
      if (row === guest) assert.equal(await row.locator('.pb-swarm').count(), 0);
      else {
        assert.match(await row.locator('.pb-swarm').innerText(), /12[.]0 Mbps/);
        assert.match(await row.locator('.pb-swarm-age').innerText(), /45 s$/);
      }
    } else {
      assert.deepEqual(await row.locator('.net-viewer-rate').allTextContents(),
        [row === guest ? '—' : '12.0 Mbps', speed]);
      assert.deepEqual(await row.locator('.net-viewer-age').allTextContents(),
        row === guest ? ['4500 ms'] : ['45 s', '4500 ms']);
    }
  }
  if (!playback) {
    assert.equal(await page.locator('.net-engine .net-value').innerText(), '12.0 Mbps');
    const pulse = page.locator('.net-branches .net-flow:visible').first();
    assert.equal(await pulse.evaluate(el => getComputedStyle(el).animationName), 'none');
    await page.emulateMedia({ reducedMotion: 'no-preference' });
    assert.equal(await pulse.evaluate(el => getComputedStyle(el).animationName), 'net-intake');
    await page.locator('.net-motion').click();
    assert.equal(await pulse.evaluate(el => getComputedStyle(el).animationPlayState), 'paused');
    await page.locator('.net-motion').click();
    assert.equal(await pulse.evaluate(el => getComputedStyle(el).animationPlayState), 'running');
    await click(page, 'Pause updates');
    assert.equal(await pulse.evaluate(el => getComputedStyle(el).animationPlayState), 'paused');
    await page.clock.runFor(60000);
    await page.locator('.net-reader button').filter({ hasText: 'Éva_2' }).press('Enter');
    assert.match(await page.locator('#net-details').innerText(), /16.0 Mbps/);
    lab.expect([]);
    await click(page, 'Resume');
    await page.locator('#workspace:not([data-frozen])').waitFor();
    lab.expect(['core']);
    await page.emulateMedia({ reducedMotion: 'reduce' });
    const reader = page.locator('.net-reader button').filter({ hasText: 'Éva_2' });
    await reader.press('Enter');
    assert.equal(await reader.getAttribute('aria-pressed'), 'true');
    assert.ok(await page.locator('#net-details[open] summary:focus').isVisible());
    const details = await page.locator('#net-details').innerText();
    for (const text of ['Éva_2', 'Living room TV', '16.0 Mbps', '33.6 Mbps', '768.0 MiB', 'Failed read']) {
      assert.ok(details.includes(text), text);
    }
    await page.locator('.net-other button').focus();
  }
  for (const width of [320, 390]) {
    await page.setViewportSize({ width, height: 844 });
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'mobile viewer overflow in ' + id);
    assert.ok(await names.evaluateAll(nodes => nodes.length === 3 && nodes.every(node =>
      node.clientWidth > 0 && node.scrollWidth <= node.clientWidth)), 'clipped viewer names in ' + id);
  }

  // The swarm ages out half a second before delivery. Neither timer
  // removes an independently matched Plex name.
  await page.clock.runFor(1000);
  if (playback) {
    assert.match(await first.locator('.pb-swarm').innerText(), /Torrent download —/);
    await metric(page, 'Delivery', '16.0 Mbps', first);
  } else {
    assert.deepEqual(await first.locator('.net-viewer-rate').allTextContents(), ['—', '16.0 Mbps']);
    assert.equal(await page.locator('.net-other button:focus').count(), 1);
  }
  await page.clock.runFor(501);
  if (playback) {
    assert.equal(await first.locator('.pb-rate').innerText(), '—');
    assert.equal(await first.locator('.pb-delivery').count(), 0);
  } else {
    assert.deepEqual(await rows.locator('.net-viewer-rate').allTextContents(), Array(6).fill('—'));
    assert.equal(await rows.locator('.net-viewer-age').count(), 0);
    assert.equal(await page.locator('.net-reader [aria-pressed=true] .net-value').innerText(), '—');
    assert.equal(await page.locator('.net-mobile-branch .net-edge:not([data-speed=unknown])').count(), 0);
    assert.doesNotMatch(await page.locator('#net-details').innerText(), /Mbps|768.0 MiB/);
  }
  assert.deepEqual((await names.allTextContents()).sort(), expected);
  lab.expect([]);

  // A fresh response without a Plex match must remove the old profile.
  lab.viewers = { unmatched: true };
  await page.clock.runFor(499);
  await names.first().waitFor({ state: 'detached' });
  if (!playback) assert.equal(await page.locator('.net-readers').getAttribute('aria-pressed'), 'true');
  lab.expect(['core']);
  lab.viewers = {};
  await poll(page, lab);
  await names.first().waitFor();
  if (!playback) await page.locator('.net-readers').focus();
  lab.viewers = { hidden: true };
  await poll(page, lab);
  await names.first().waitFor({ state: 'detached' });
  assert.ok(!(await page.content()).includes('Éva_2'), 'hidden profile retained');
  if (playback) await multipleOpens(page, lab, id);
  if (!playback) {
    assert.ok(await page.locator('.net-viewers').isHidden());
    assert.equal(await page.locator('.net-map .net-readers:focus').count(), 1);
    lab.viewers = {};
    await poll(page, lab);
    await names.first().waitFor();
    assert.equal(await page.locator('.panel-head .net-readers:focus').count(), 1);
    await multipleOpens(page, lab, id);
    await readerGroups(page, lab);
  }
}

const adminReads = ['/api/admin/access', '/api/admin/config'];
const adminWrites = ['/api/admin/config', '/api/admin/engine', '/api/admin/restart'];

async function settings(page, lab) {
  const link = page.locator('#views a[href="#settings"]');
  const config = page.locator('#flodni-form button[type=submit]');
  const engine = page.locator('#gostorm-form button[type=submit]');
  const search = page.locator('#setting-search');
  const field = name => page.locator('[name="' + name + '"]');
  const admin = lab.admin;
  // A deep link must resolve to the viewer when the assertion is missing
  // or Core rejects it. Only the second request may even reach Core.
  for (const identity of [null, 'denied']) {
    admin.identity = identity;
    if (identity) await page.reload();
    else await page.goto(lab.origin + '/#settings');
    await loaded(page, 'overview');
    assert.equal(await link.count(), 0);
    assert.equal(await config.count(), 0);
    assert.deepEqual(admin.calls, identity ? ['access'] : []);
    assert.deepEqual(lab.traffic.filter(r => r.path.startsWith('/api/admin/')),
      [{ path: '/api/admin/access', status: 403 }]);
    assert.deepEqual(lab.sources, ['core']);
    lab.traffic.length = lab.sources.length = admin.calls.length = 0;
  }
  admin.identity = 'approved';
  admin.config = { ...admin.config, plex_token_source: 'env' };
  await page.reload();
  await page.waitForSelector('#gostorm-form button[type=submit]:enabled');
  await page.waitForSelector('#flodni-form button[type=submit]:enabled');
  assert.equal(await link.getAttribute('aria-current'), 'page');
  assert.deepEqual(admin.calls.slice().sort(), ['access', 'config', 'engine:get']);
  assert.equal(await field('plex_token').inputValue(), '');
  assert.equal(await field('disk_warmup_quota_gb').inputValue(), '15');
  assert.equal(await field('disableDHT').isChecked(), false);
  assert.match(await page.locator('#readahead-metric').innerText(), /96 MB .*256 MB/);

  const effective = page.locator('#flodni-effective');
  const budget = page.locator('#setting-read_ahead_budget_mb-effective');
  const quota = page.locator('#setting-disk_warmup_quota_gb-effective');
  assert.equal(await budget.count(), 1);
  assert.match(await effective.innerText(), /2 environment overrides/);
  assert.match(await page.locator('#flodni-caution').innerText(), /environment.*file/);
  assert.match(await budget.innerText(), /Saved 128 MB .*Running 256 MB/);
  assert.match(await budget.innerText(), /Environment override/);
  assert.match(await field('read_ahead_budget_mb').getAttribute('aria-describedby'), /-effective/);
  assert.ok(!/fixture-marker|example\./.test(await effective.innerHTML()));
  const coreDraft = page.locator('#flodni-preview');
  const engineDraft = page.locator('#gostorm-preview');
  const beforeEdits = admin.calls.length;
  const prepare = field('prepare_subtitle_plans_on_add');
  const preparation = page.locator('#setting-prepare_subtitle_plans_on_add-effective');
  assert.match(await preparation.innerText(), /Saved Off .*Startup On .*Switch Off/);
  assert.doesNotMatch(await effective.innerText(), /pending restart/);
  await prepare.check();
  assert.match(await coreDraft.locator('li').innerText(), /On reload/);
  await prepare.uncheck();
  assert.match(await coreDraft.innerText(), /No changes/);
  assert.match(await engineDraft.innerText(), /No changes/);
  await field('disk_warmup_quota_gb').fill('26');
  await field('disableDHT').check();
  await field('plex_url').fill('https://example.org');
  const plexWarning = page.locator('#setting-plex_url-warning');
  assert.match(await plexWarning.innerText(), /environment token/);
  assert.match(await coreDraft.innerText(), /Check the form/);
  assert.equal(await coreDraft.locator('li').count(), 0);
  await field('plex_token').fill('fixture-marker');
  assert.equal(await coreDraft.locator('li').count(), 3);
  assert.match(await coreDraft.innerText(), /environment.*file/);
  assert.match(await quota.innerText(), /Saved 15 GB .*Startup 15 GB/);
  assert.match(await coreDraft.locator('.settings-notes .settings-warning').filter({ hasText: 'changed destination' }).innerText(),
    /changed destination.*next active poll.*before.*restart/);
  assert.ok(!/fixture-marker|example\./.test(await plexWarning.innerHTML()));
  assert.ok(!/fixture-marker|example\./.test(await coreDraft.innerHTML()));
  assert.match(await engineDraft.innerText(), /drops active torrents/);
  await page.locator('#gostorm-review').press('Enter');
  assert.ok(await engineDraft.evaluate(node => node === document.activeElement));
  await engineDraft.getByRole('button', { name: /Enable DHT/ }).press('Enter');
  assert.ok(await field('disableDHT').evaluate(node => node === document.activeElement));
  await search.fill('network PeersListenPort');
  assert.equal(await page.locator('#search-results button').count(), 1);
  await search.press('Enter');
  await page.waitForSelector('[name=peersListenPort]:focus');
  const destination = field('gostorm_url');
  await destination.fill('https://example.org');
  assert.match(await coreDraft.innerText(), /Check the form/);
  await config.click();
  assert.equal(await destination.getAttribute('aria-invalid'), 'true');
  assert.equal(admin.calls.length, beforeEdits);
  await destination.fill('http://127.0.0.1:8091/fixture-marker');
  await field('master_concurrency_limit').fill('31');
  assert.match(await coreDraft.innerText(), /health check.*fail.*before.*restart/i);
  assert.match(await coreDraft.innerText(), /aggressive cache.*priority/i);
  assert.equal(await coreDraft.locator('.settings-notes .settings-warning').count(), 3);
  assert.ok(!/fixture-marker|example\.|127\./.test(await coreDraft.innerHTML()));
  for (const theme of ['Light', 'Dark']) {
    await page.setViewportSize({ width: 1440, height: 844 });
    await page.getByText(theme, { exact: true }).click();
    for (const width of [1440, 390, 320]) {
      await page.setViewportSize({ width, height: 844 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= width,
        'settings overflow at ' + width);
      for (const draft of [coreDraft, engineDraft, effective, budget, quota]) {
        assert.ok(await draft.evaluate(node => node.scrollWidth <= node.clientWidth));
      }
    }
  }
  await page.locator('#flodni-review').tap();
  assert.ok(await coreDraft.evaluate(node => node === document.activeElement));
  await destination.fill('');
  await field('master_concurrency_limit').fill(String(admin.config.master_concurrency_limit));
  await field('plex_url').fill(admin.config.plex.url);
  await field('plex_token').fill('');
  assert.equal(await plexWarning.textContent(), '');
  await field('disk_warmup_quota_gb').fill('15');
  await field('disableDHT').uncheck();
  assert.match(await coreDraft.innerText(), /No changes/);
  assert.match(await engineDraft.innerText(), /No changes/);
  assert.equal(admin.calls.length, beforeEdits);
  await page.locator('[data-mode=simple]').click();
  assert.ok(await field('peersListenPort').isHidden());
  await search.fill('ssd quota');
  await page.locator('#search-results button').click();
  admin.refuseConfig = true;
  await field('disk_warmup_quota_gb').fill('36');
  await field('plex_token').fill('synthetic-replacement');
  await config.click();
  await page.locator('#flodni-status', { hasText: 'Save refused (HTTP 400)' }).waitFor();
  assert.ok(await config.isEnabled());
  assert.equal(await field('disk_warmup_quota_gb').inputValue(), '36');
  assert.equal(await field('plex_token').inputValue(), '');
  assert.equal(admin.config.disk_warmup_quota_gb, 15);
  assert.equal(await coreDraft.locator('li').count(), 1);
  admin.refuseConfig = false;
  await field('disk_warmup_quota_gb').fill('37');
  await config.click();
  await page.locator('#flodni-status', { hasText: 'Config saved. Restart Core for startup settings.' }).waitFor();
  assert.equal(admin.config.disk_warmup_quota_gb, 37);
  assert.equal(admin.config.plex.token, '');
  assert.equal(admin.config.dynamic_cache_quota, true);

  const prompts = [];
  let consent = false;
  page.on('dialog', async dialog => {
    prompts.push(dialog.message());
    if (consent) await dialog.accept();
    else await dialog.dismiss();
  });
  await page.waitForSelector('#flodni-form button[type=submit]:enabled');
  assert.match(await coreDraft.innerText(), /No changes/);
  assert.match(await quota.innerText(), /Saved 37 GB .*Startup 15 GB/);
  assert.match(await effective.innerText(), /1 pending restart/);
  await field('enableIPv6').check();
  await engine.click();
  await page.locator('#gostorm-status', { hasText: 'Apply cancelled.' }).waitFor();
  assert.match(prompts.shift(), /EnableIPv6/);
  assert.deepEqual(admin.forced, []);
  assert.equal(await engineDraft.locator('li').count(), 1);
  await field('enableIPv6').uncheck();
  const warmupPath = field('torrentsSavePath');
  for (const blank of ['', '   ']) {
    await warmupPath.fill(blank);
    assert.match(await engineDraft.innerText(), /Check the form/);
    await engine.click();
    assert.equal(await warmupPath.getAttribute('aria-invalid'), 'true');
    assert.deepEqual(admin.forced, []);
  }
  await field('useDisk').uncheck();
  assert.ok(await warmupPath.evaluate(input => input.validity.valid));
  assert.equal(await warmupPath.getAttribute('aria-invalid'), null);
  await field('useDisk').check();
  await warmupPath.fill(admin.engine.TorrentsSavePath);
  await field('responsiveMode').uncheck();
  assert.ok(await field('adaptiveShield').isDisabled());
  assert.equal(await engineDraft.locator('li').count(), 2);
  await engine.click();
  await page.locator('#gostorm-status', { hasText: /^Engine settings saved\.$/ }).waitFor();
  assert.equal(admin.engine.AdaptiveShield, false);
  assert.equal(admin.engine.CacheSize, 128 * 1048576 + 8);
  assert.deepEqual(prompts, []);
  await page.waitForSelector('#gostorm-form button[type=submit]:enabled');
  assert.match(await engineDraft.innerText(), /No changes/);
  admin.conflict = true;
  await field('useDisk').uncheck();
  assert.match(await engineDraft.innerText(), /takes precedence/);
  await engine.click();
  await page.locator('#gostorm-status', { hasText: 'Apply cancelled.' }).waitFor();
  assert.match(prompts.shift(), /active playback/);
  assert.deepEqual(admin.forced, [false, false]);
  assert.equal(admin.engine.UseDisk, true);
  consent = true;
  await engine.click();
  await page.locator('#gostorm-status', { hasText: /Engine settings saved\. Restart Core.*warmup_dir/ }).waitFor();
  assert.match(prompts.shift(), /active playback/);
  assert.deepEqual(admin.forced, [false, false, false, true]);
  assert.equal(admin.engine.UseDisk, false);
  await field('enableIPv6').check();
  await engine.click();
  await page.locator('#gostorm-status', { hasText: /^Engine settings saved\.$/ }).waitFor();
  assert.match(prompts.shift(), /EnableIPv6/);
  assert.deepEqual(admin.forced, [false, false, false, true, true]);
  assert.equal(admin.engine.EnableIPv6, true);

  const restart = page.locator('#btn-restart');
  await page.waitForSelector('#btn-restart:enabled');
  // Dashboard sanitizes Core's 503 into a 502. Retry only the config read.
  const beforeRestart = lab.traffic.length;
  await Promise.all([
    page.waitForResponse(r => r.url() === lab.origin + '/api/admin/config' && r.status() === 502),
    restart.click(),
  ]);
  assert.ok(await restart.isDisabled());
  assert.equal(await page.locator('#restart-status').innerText(), 'Restarting Core…');
  await page.locator('#restart-status', { hasText: 'Core is back online.' }).waitFor();
  assert.deepEqual(lab.traffic.slice(beforeRestart, beforeRestart + 3), [
    { path: '/api/admin/restart', status: 200 },
    { path: '/api/admin/config', status: 502 },
    { path: '/api/admin/config', status: 200 },
  ]);
  assert.match(prompts.shift(), /Restart Core/);
  assert.deepEqual(prompts, []);
  assert.equal(admin.calls.filter(call => call === 'restart').length, 1);
  assert.ok(lab.safe(await page.content()), 'private DOM marker');
  await page.waitForSelector('#btn-restart:enabled');
  assert.match(await quota.innerText(), /Saved 37 GB .*Startup 37 GB/);
  assert.doesNotMatch(await effective.innerText(), /pending restart/);
  assert.match(await preparation.innerText(), /Startup Off .*Switch Off/);
  await prepare.check();
  assert.match(await coreDraft.locator('li').innerText(), /Restart Core/);
  await prepare.uncheck();
  admin.legacy = true;
  await page.reload();
  await page.waitForSelector('#flodni-form button[type=submit]:enabled');
  assert.match(await effective.innerText(), /Running values unavailable/);
  assert.equal(await budget.textContent(), '');
  assert.equal(await quota.textContent(), '');
  admin.identity = 'denied';
  await field('disk_warmup_quota_gb').fill('50');
  await config.click();
  await page.locator('main').getByText(/Settings access denied/).waitFor();
  assert.equal(admin.config.disk_warmup_quota_gb, 37);
  assert.equal(await link.count(), 0);
  assert.equal(await page.locator('main form').count(), 0);
  assert.equal(await effective.count(), 0);
  assert.ok(lab.safe(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))));
  assert.deepEqual(lab.traffic.filter(r => r.status >= 400).map(r => r.status), [400, 409, 409, 502, 403]);
  assert.deepEqual(lab.sources, []);
  lab.traffic.length = 0;
  lab.expect([]);
}

async function sharing(page, lab) {
  const overview = 'Flodni · Overview\nOpen sessions 2\nUptime (min) 140\nRAM used (MiB) 1812\nRAM budget (MiB) 4096';
  const exit = page.locator('#exit-share');
  const share = page.locator('#share');
  async function safe(id) {
    await page.waitForSelector('#views a[href="#share/' + id + '"][aria-current=page]', { state: 'attached' });
    await page.waitForSelector('main[aria-busy=false] .share-summary');
    assert.equal(new URL(page.url()).hash, '#share/' + id);
    assert.ok(await exit.isVisible());
    assert.match(await page.title(), /Screen sharing/);
    assert.match(await page.locator('.viewer').textContent(), /Screen sharing on/);
    const safeDOM = await page.evaluate(() => {
      const values = [...document.querySelectorAll('input, textarea')].map(node => node.value);
      return !window.leak && !window.privateText([document.documentElement.outerHTML, ...values,
        JSON.stringify(history.state), location.hash].join(' ')) &&
        !document.querySelector('img, form, [href*="settings"], [data-admin], #comparison dd, #find') &&
        document.documentElement.scrollWidth <= innerWidth;
    });
    assert.ok(safeDOM, 'unsafe or overflowing view ' + id);
    assert.doesNotMatch(await page.locator('body').ariaSnapshot(), /Atlas|Moons|Lighthouse|Admin access|Settings/);
  }
  await page.addInitScript(admin => {
    window.privateText = text => /Winter Atlas|Paper Moons|Lighthouse|Living room|Personal device|Admin access|#settings|blob:/i.test(text);
    window.copies = [];
    window.revoked = [];
    const revoke = URL.revokeObjectURL;
    URL.revokeObjectURL = url => { window.revoked.push(url); revoke.call(URL, url); };
    Object.defineProperty(navigator, 'clipboard', { value: {
      writeText: async value => {
        if (window.deny) throw Error();
        window.copies.push(value);
      },
    } });
    if (!admin) Object.defineProperty(window, 'sessionStorage', { get() { throw Error(); } });
    new MutationObserver(records => {
      if (!location.hash.startsWith('#share') || window.allowExit) return;
      for (const record of records) for (const node of record.addedNodes) {
        if (window.privateText(node.outerHTML || node.textContent)) window.leak = true;
      }
    }).observe(document, { subtree: true, childList: true });
  }, !!lab.admin);
  if (lab.admin) {
    lab.admin.calls.length = 0;
    lab.admin.identity = 'approved';
  }
  await page.goto(lab.origin + '/#share/settings');
  await safe('overview');
  lab.expect(['core'], [...shell, '/share.mjs']);
  assert.deepEqual(await page.evaluate(() => window.copies), []);
  const copy = page.getByRole('button', { name: 'Copy summary' });
  await copy.press('Enter');
  assert.deepEqual(await page.evaluate(() => window.copies), [overview]);
  await page.evaluate(() => { window.deny = true; });
  await copy.click();
  await page.waitForSelector('.share-summary pre:focus');
  assert.equal(await page.locator('.share-summary pre').textContent(), overview);
  await page.setViewportSize({ width: 320, height: 640 });
  await page.locator('#open').tap();
  await page.locator('input[value=light] + span').tap();
  await page.locator('#close').tap();
  await safe('overview');
  page.once('dialog', dialog => dialog.dismiss());
  await exit.press('Enter');
  await safe('overview');
  if (lab.admin) {
    // A different document exited sharing while this one was suspended.
    // Back must protect the tab again before Forward can restore that page.
    const flag = await page.evaluate(() => {
      dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }));
      sessionStorage.setItem('flodni-dashboard-sharing', '0');
      dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
      return sessionStorage.getItem('flodni-dashboard-sharing');
    });
    assert.equal(flag, '1');
    await safe('overview');
    assert.deepEqual(lab.admin.calls, []);
    lab.expect(['core']);
    await page.evaluate(() => { window.allowExit = true; });
    page.once('dialog', dialog => dialog.accept());
    await exit.click();
    await loaded(page, 'overview');
    await page.setViewportSize({ width: 1280, height: 850 });
    await page.locator('#views a[href="#settings"]').click();
    await page.waitForSelector('#flodni-form button[type=submit]:enabled');
    await page.waitForSelector('#gostorm-form button[type=submit]:enabled');
    await page.locator('#setting-search').fill('Personal device');
    page.once('dialog', dialog => dialog.dismiss());
    await share.click();
    assert.equal(await page.locator('#setting-search').inputValue(), 'Personal device');
    page.once('dialog', dialog => dialog.accept());
    await page.evaluate(() => { window.allowExit = false; });
    await share.click();
    await safe('overview');
    assert.deepEqual(lab.admin.calls.slice().sort(), ['access', 'config', 'engine:get']);
    assert.deepEqual(lab.sources, ['core', 'core']);
    assert.deepEqual(lab.errors, []);
    lab.traffic.length = lab.sources.length = 0;
    await page.evaluate(() => { location.hash = 'settings'; });
    await page.waitForURL(/#share\/overview$/);
    await safe('overview');
    lab.expect(['core']);
    await page.reload();
    await safe('overview');
    lab.expect(['core'], [...shell, '/share.mjs']);
    await page.evaluate(() => { window.allowExit = true; });
    page.once('dialog', dialog => dialog.accept());
    await exit.click();
    await loaded(page, 'overview');
    let hold;
    const pending = new Promise(resolve => { hold = resolve; });
    await page.route(lab.origin + '/api/admin/config', route => hold(route), { times: 1 });
    await page.locator('#views a[href="#settings"]').click();
    const late = await pending;
    await page.waitForSelector('#gostorm-form');
    assert.match(await page.locator('main').innerText(), /Screen sharing discards unsaved edits/);
    await page.evaluate(() => { window.allowExit = false; location.hash = 'share'; });
    await safe('overview');
    await late.fulfill({ json: { ...lab.admin.config, plex_url: 'Personal device' } });
    await safe('overview');
    assert.ok(!lab.traffic.some(r => r.status >= 400));
    assert.deepEqual(lab.sources, ['core', 'core']);
    lab.traffic.length = lab.sources.length = 0;

    // Restore a previously private document when the tab flag could not
    // have been saved by the intervening page. Reads work at full quota.
    await page.evaluate(() => { window.allowExit = true; });
    page.once('dialog', dialog => dialog.accept());
    await exit.click();
    await loaded(page, 'overview');
    await page.locator('#views a[href="#settings"]').waitFor();
    assert.deepEqual(lab.sources, ['core']);
    lab.traffic.length = lab.sources.length = lab.admin.calls.length = 0;
    // With a reliable private marker, ordinary back/forward still works.
    await page.evaluate(() => {
      dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }));
      dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
    });
    await loaded(page, 'overview');
    await page.locator('#views a[href="#settings"]').waitFor();
    assert.deepEqual(lab.sources, ['core']);
    assert.deepEqual(lab.admin.calls, ['access']);
    lab.traffic.length = lab.sources.length = lab.admin.calls.length = 0;
    const protectedOnRestore = await page.evaluate(() => {
      dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }));
      Object.defineProperty(window, 'sessionStorage', { value: {
        getItem() { return null; },
        setItem() { throw new DOMException('Full', 'QuotaExceededError'); },
        removeItem() {},
      } });
      window.allowExit = false;
      dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
      return !document.querySelector('#sharing').hidden;
    });
    assert.ok(protectedOnRestore, 'restore must fail closed at full quota');
    await safe('overview');
    assert.deepEqual(lab.admin.calls, []);
    lab.expect(['core']);
    return;
  }
  lab.viewers = { count: 2, duplicate: true };
  await page.locator('#shortcuts a[href="#share/playback"]').tap();
  await safe('playback');
  lab.expect(['core']);
  lab.viewers = null;
  await page.goBack();
  await safe('overview');
  lab.expect(['core']);
  await page.goForward();
  await safe('playback');
  lab.expect(['core']);
  await page.reload();
  await safe('playback');
  lab.expect(['core'], [...shell, '/share.mjs']);
  await page.setViewportSize({ width: 1280, height: 850 });
  for (const id of Object.keys(routes).filter(id => id !== 'playback')) {
    await page.locator('#views a[href="#share/' + id + '"]').click();
    await safe(id);
    assert.ok(await copy.isVisible(), 'expected totals on ' + id);
    const readers = ['imports', 'reliability', 'movies-tv', 'trends'].includes(id) ? ['/' + id + '.mjs'] : [];
    lab.expect(id === 'usenet' ? ['core'] : routes[id].api, readers);
    if (id === 'movies-tv') {
      await page.getByRole('button', { name: 'Show TV totals' }).click();
      await page.locator('.share-summary h2').filter({ hasText: 'TV scan' }).waitFor();
      await safe(id);
      lab.expect(['tv']);
      const refreshTV = async () => {
        await page.locator('#refresh').click();
        await safe(id);
        lab.expect(['tv']);
        assert.match(await page.locator('.share-summary h2').innerText(), /TV scan/);
        assert.ok(await page.getByRole('button', { name: 'Show movie totals' }).isVisible());
      };
      await refreshTV();
      await page.route(lab.origin + '/api/tv', route => route.fulfill({
        json: { items: [{ title: 'Personal device' }], truncated: false },
      }), { times: 1 });
      await page.locator('#refresh').click();
      await safe(id);
      lab.expect([]);
      assert.match(await page.locator('.share-summary').innerText(), /Totals unavailable/);
      assert.equal(await copy.count(), 0);
      assert.ok(await page.getByRole('button', { name: 'Show movie totals' }).isVisible());
      await refreshTV();
    }
  }
  await page.evaluate(() => { window.allowExit = true; });
  page.once('dialog', dialog => dialog.accept());
  await exit.click();
  await loaded(page, 'service-health');
  lab.expect(routes['service-health'].api);
  lab.journal = true;
  await page.locator('#views a[href="#imports"]').click();
  const imports = lab.origin + '/api/bridge/imports';
  const last = page.waitForResponse(response => response.url() === imports &&
    response.request().headers()['x-flodni-page'] === '1');
  await page.getByRole('button', { name: 'Load all jobs' }).click();
  await page.locator('.import-count').filter({ hasText: '231 jobs' }).waitFor();
  const finalPage = await (await last).json();
  const search = page.getByRole('searchbox', { name: 'Search titles' });
  await search.fill('lighthouse');
  await page.getByText('Little Lighthouse', { exact: false }).first().waitFor();
  await page.locator('.import-select').press('Enter');
  assert.match(await page.locator('.import-review').innerText(), /Selected Little Lighthouse/);
  lab.expect(['bridge', 'bridge/imports', 'bridge/imports'], ['/imports.css']);

  // Delay the last page of a full refresh until the private view is gone.
  let sendPage;
  const waiting = new Promise(resolve => { sendPage = resolve; });
  await page.route(imports, route => route.request().headers()['x-flodni-page'] === '1'
    ? sendPage(route) : route.continue(), { times: 2 });
  await page.locator('#refresh').click();
  const delayed = await waiting;
  await page.evaluate(() => { window.allowExit = false; });
  await share.press('Enter');
  await safe('imports');
  await delayed.fulfill({ json: finalPage });
  await safe('imports');
  lab.expect(['bridge/imports', 'bridge']);
  assert.ok(await exit.evaluate(node => document.activeElement === node));
  await page.evaluate(() => { window.allowExit = true; });
  page.once('dialog', dialog => dialog.accept());
  await exit.click();
  await page.waitForSelector('.import-list');
  lab.expect(['bridge']);
  assert.equal(await search.inputValue(), '');
  assert.equal(await page.locator('.import-select[aria-pressed=true], .import-change').count(), 0);
  assert.equal(await page.locator('.import-count').innerText(), '200 of 231 jobs loaded');
  lab.journal = false;

  // Entry while a paused view still owns artwork must release its blob.
  const key = 'abcd'.repeat(8);
  lab.artwork = { keys: [key, key], jpeg: await artworkJPEG(page) };
  await page.locator('#views a[href="#overview"]').click();
  await page.waitForSelector('.ov-feature img');
  await page.locator('#pause').click();
  const image = await page.locator('.ov-feature img').first().getAttribute('src');
  assert.ok(image.startsWith('blob:'));
  lab.expect(['core', 'artwork'], assets('overview'));
  lab.artwork = null;
  await page.evaluate(() => { window.allowExit = false; });
  await share.click();
  await safe('overview');
  assert.equal(await page.evaluate(url => window.revoked.includes(url), image), true);
  assert.equal(await page.locator('#pause').isVisible(), false);
  lab.expect(['core']);

  // A slow private response must not paint over the shared sample. Let the
  // response finish even if the request has been cancelled by the browser.
  let hold;
  const pending = new Promise(resolve => { hold = resolve; });
  await page.route(lab.origin + '/api/core', route => hold(route), { times: 1 });
  page.once('dialog', dialog => dialog.accept());
  await exit.click();
  const old = await pending;
  await share.click();
  await safe('overview');
  await old.fulfill({ json: { version: 'dev', sessions: [{ title: 'Personal device' }] } });
  await safe('overview');
  lab.expect(['core']);
  await page.evaluate(() => {
    dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }));
    dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
  });
  await safe('overview');
  lab.expect(['core']);
  lab.failCore = true;
  await page.locator('#refresh').click();
  await page.locator('main').getByText('Totals unavailable.', { exact: false }).waitFor();
  await safe('overview');
  assert.equal(await copy.count(), 0);
  lab.expect(['core']);
  lab.failCore = false;

  await page.locator('#views a[href="#share/movies-tv"]').click();
  await safe('movies-tv');
  lab.expect(['movies']);
  assert.match(await page.locator('.share-summary h2').innerText(), /Movie scan/);
  await page.getByRole('button', { name: 'Show TV totals' }).click();
  await page.locator('.share-summary h2').filter({ hasText: 'TV scan' }).waitFor();
  await safe('movies-tv');
  lab.expect(['tv']);
  const leaveForLibrary = async () => {
    await page.evaluate(() => { window.allowExit = true; });
    page.once('dialog', dialog => dialog.accept());
    await exit.click();
    await loaded(page, 'movies-tv');
  };
  await leaveForLibrary();
  lab.expect(['movies'], ['/movies-tv.css']);
  await page.evaluate(() => { window.allowExit = false; });
  await share.click();
  await safe('movies-tv');
  lab.expect(['movies']);
  lab.libraryChanges = 'changed';
  await leaveForLibrary();
  lab.expect(['movies']);
  assert.match(await page.locator('.mv-scan').innerText(), /Refresh to compare/);
  lab.libraryChanges = null;

  // A restored document can enter sharing after the original signal
  // has already been aborted during page suspension.
  await page.evaluate(() => {
    dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }));
    window.allowExit = false;
    dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
  });
  await safe('movies-tv');
  lab.expect(['movies']);
  await leaveForLibrary();
  lab.expect(['movies']);
  assert.match(await page.locator('.mv-scan').innerText(), /Refresh to compare/);
}

async function visit(browser, lab, id) {
  const mobilePoll = Boolean(lab.viewers) || (!lab.telemetry && ['overview', 'playback', 'cache'].includes(id));
  const context = await browser.newContext({
    httpCredentials: lab.credentials, ignoreHTTPSErrors: true, serviceWorkers: 'block',
    isMobile: mobilePoll || id === 'sharing' || id === 'imports' || id === 'settings',
    hasTouch: mobilePoll || id === 'sharing' || id === 'imports' || id === 'settings',
    viewport: { width: 1440, height: 940 }, colorScheme: 'light', reducedMotion: 'reduce',
  });
  const errors = [];
  try {
    await context.route('**/*', route => {
      const request = route.request();
      const url = new URL(request.url());
      // WebKit also intercepts local object URLs, which never reach the proxy.
      if (url.protocol === 'blob:' && url.origin === lab.origin && request.resourceType() === 'image') {
        return route.continue();
      }
      const allowed = request.method() === 'GET'
        ? paths.includes(url.pathname) || (lab.admin && [...assets('settings'), ...adminReads].includes(url.pathname))
        : lab.admin && request.method() === 'POST' && adminWrites.includes(url.pathname);
      if (url.origin === lab.origin && !url.search && allowed) {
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
      if (lab.expiredRefresh && message.location().url === lab.origin + '/api/bridge/imports' &&
          /^Failed to load resource: .*409/.test(message.text())) return;
      if (lab.invalidBridgeVersion && message.location().url === lab.origin + '/api/bridge' &&
          /^Failed to load resource: .*502/.test(message.text())) return;
      if (lab.failCore && message.location().url === lab.origin + '/api/core' &&
          /^Failed to load resource: .*502/.test(message.text())) return;
      if (lab.admin && message.location().url.startsWith(lab.origin + '/api/admin/') &&
          /^Failed to load resource: .*(400|403|409|502)/.test(message.text())) return;
      errors.push('browser console error');
    });

    if (id === 'sharing') {
      await sharing(page, lab);
      assert.deepEqual(errors, []);
      console.log('screen sharing passed');
      return;
    }
    if (id === 'settings') {
      await settings(page, lab);
      assert.deepEqual(errors, []);
      console.log('settings passed');
      return;
    }
    const polling = ['overview', 'live-network', 'playback', 'cache', 'usenet'].includes(id);
    // Keep timed requests out of the interaction checks, including navigation
    // from Imports to Live network. Advance the clock explicitly below.
    if (polling || id === 'imports') {
      const now = Date.now();
      await page.clock.install({ time: now });
      await page.clock.pauseAt(now + 1000);
    }
    const savedTheme = lab.telemetry ? 'auto' : lab.concurrent ? 'light' : null;
    if (savedTheme) await page.addInitScript(theme => localStorage.setItem('flodni-dashboard-theme', theme), savedTheme);
    await page.goto(lab.origin + (id === 'overview' ? '/' : '/#' + id));
    await loaded(page, id);
    assert.equal(await page.locator('a[href="#settings"]').count(), 0);
    lab.expect(routes[id].api, [...shell, ...assets(id)]);
    assert.equal(await page.locator('#pause').isVisible(), polling);
    assert.equal(await page.locator('#pin').isVisible(), polling);
    assert.ok(lab.safe(await page.content()), 'private DOM marker');
    assert.equal(await page.locator('html').getAttribute('data-theme'), savedTheme ?? 'dark');
    assert.equal(await page.locator('input[name=theme]:checked').inputValue(), savedTheme ?? 'dark');
    if (savedTheme === 'auto') {
      for (const colorScheme of ['light', 'dark', 'light']) {
        await page.emulateMedia({ colorScheme });
        assert.equal(await page.locator('html').evaluate(node => getComputedStyle(node).colorScheme), colorScheme);
      }
    }
    await page.getByText('Dark', { exact: true }).click();
    assert.equal(await page.locator('html').getAttribute('data-theme'), 'dark');
    for (const width of [1440, 390, 320]) {
      await page.setViewportSize({ width, height: 844 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= width,
        'horizontal overflow at ' + width);
    }
    await page.setViewportSize({ width: 1440, height: 940 });
    await page.getByText('Light', { exact: true }).click();
    assert.equal(await page.locator('html').getAttribute('data-theme'), 'light');
    lab.expect([]);
    if (lab.viewers) await viewerRates(page, lab, id);
    else if (lab.telemetry) await telemetry(page, lab);
    else if (lab.concurrent) await concurrentPlayback(page, lab);
    else await routes[id].check?.(page, lab);
    lab.expect([]);
    if (polling && !lab.telemetry && !lab.concurrent && !lab.viewers) {
      let previous, position;
      if (mobilePoll) {
        await page.setViewportSize({ width: 390, height: 700 });
        previous = await page.locator(routes[id].selector).first().elementHandle();
        position = await page.evaluate(() => {
          window.scrollTo(0, 400);
          return window.scrollY;
        });
        assert.ok(position > 0, 'expected a scrollable ' + id);
      }
      let warmup;
      if (id === 'usenet') {
        warmup = await page.locator('.un-extra').elementHandle();
        await page.locator('.un-extra summary').press('Enter');
      }
      await poll(page, lab);
      if (mobilePoll) {
        await previous.waitForElementState('hidden');
        assert.equal(await page.evaluate(() => window.scrollY), position, 'mobile scroll after polling ' + id);
      }
      if (id === 'usenet') {
        await warmup.waitForElementState('hidden');
        await page.locator('.un-extra[open] summary:focus').waitFor();
        assert.ok(await page.locator('.un-storage[open]').isVisible());
        assert.equal(await page.locator('.un-measures [value=rejected] strong').innerText(), '2');
      }
      if (id === 'cache') await page.waitForSelector('.ca-extra[open] > summary:focus');
      await pauseUpdates(page, lab, id);
      await pauseBeforeSample(page, lab, id);
      if (id === 'usenet') await pauseBeforeSample(page, lab, id, 'bridge');
    }
    assert.ok(lab.safe(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))));
  } finally {
    await context.close();
  }
  assert.deepEqual(errors, []);
  lab.expect([]);
  console.log(lab.viewers ? id + ' viewers' : lab.concurrent ? 'concurrent playback' : lab.telemetry ? 'telemetry' : id, 'passed');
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
        for (const id of ['playback', 'live-network']) {
          lab.viewers = {};
          await visit(browser, lab, id);
          lab.viewers = null;
        }
        lab.concurrent = {};
        await visit(browser, lab, 'playback');
        lab.concurrent = null;
        lab.telemetry = { active: false, age: 0 };
        await visit(browser, lab, 'overview');
        lab.telemetry = null;
        await visit(browser, lab, 'sharing');
        await withDashboard(binary, async admin => {
          await admin.checkBoundary([...assets('settings'), ...adminReads, ...adminWrites]);
          await visit(browser, admin, 'settings');
          await visit(browser, admin, 'sharing');
        }, { admin: true });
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
