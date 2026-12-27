import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import {
  views, shortcuts, resolveView, findViews, search, searchShortcut, themePreference, checkVersion, checkServices,
  rememberCheck, healthAnnouncement, healthSummary,
} from '../web/app.mjs';

const sampleViews = [
  { id: 'one', title: 'First view', group: 'Monitor' },
  { id: 'two', title: 'Second view', group: 'Library' },
];

test('the default and unknown fragments resolve to a registered view only', () => {
  assert.equal(resolveView('#two', sampleViews), sampleViews[1]);
  for (const hash of ['', '#', '#constructor', '#two/other', '#%ff']) {
    assert.equal(resolveView(hash, sampleViews), sampleViews[0]);
  }
  assert.equal(resolveView('#service-health').title, 'Service health');
  assert.equal(new Set(views.map(view => view.id)).size, views.length);
  for (const view of views) assert.equal(typeof view.render, 'function');
});

test('find searches only registered titles and groups, ignoring case and whitespace', () => {
  assert.deepEqual(findViews('  vIeW ', sampleViews), sampleViews);
  assert.deepEqual(findViews('library', sampleViews), [sampleViews[1]]);
  assert.deepEqual(findViews('  ', sampleViews), sampleViews);
  assert.deepEqual(findViews('.*', sampleViews), []);
});

test('mobile shortcuts link to registered views and More opens the full menu', async () => {
  const html = await readFile(new URL('../web/index.html', import.meta.url), 'utf8');
  const nav = html.match(/<nav id="shortcuts"[^>]*>([\s\S]*?)<\/nav>/)?.[1] ?? '';
  assert.match(nav, /<button id="open"[^>]*aria-controls="drawer"[^>]*>[\s\S]*More/);
  assert.deepEqual(shortcuts.map(({ id, title }) => [id, title]), [
    ['overview', 'Overview'], ['playback', 'Playback'], ['live-network', 'Network'], ['imports', 'Imports'],
  ]);
  for (const { id, icon } of shortcuts) {
    const original = resolveView('#' + id);
    assert.equal(id, original.id);
    assert.equal(icon, original.icon);
  }
  assert.equal(resolveView('#live-network').title, 'Live network');
});

test('view search accepts Ctrl+K and Cmd+K without stealing other shortcuts', () => {
  assert.equal(searchShortcut({ key: 'k', ctrlKey: true }), true);
  assert.equal(searchShortcut({ key: 'K', metaKey: true }), true);
  for (const event of [{ key: 'k' }, { key: 'j', ctrlKey: true }, { key: 'k', ctrlKey: true, altKey: true },
    { key: 'K', metaKey: true, shiftKey: true }, { key: 'k', metaKey: true, isComposing: true }]) {
    assert.equal(searchShortcut(event), false);
  }
});

test('new viewers start in dark mode and explicit preferences including Auto survive', async () => {
  const html = await readFile(new URL('../web/index.html', import.meta.url), 'utf8');
  assert.match(html, /<html [^>]*data-theme="dark"/);
  for (const name of ['light', 'dark', 'auto']) assert.equal(themePreference(name), name);
  for (const name of [null, 'sepia', 'constructor', undefined]) {
    assert.equal(themePreference(name), 'dark');
  }
});

test('the version check makes a single private, uncached same-origin request', async () => {
  let count = 0;
  const result = await checkVersion(new AbortController().signal, async (path, options) => {
    count++;
    assert.equal(path, '/api/version');
    assert.equal(options.cache, 'no-store');
    assert.equal(options.mode, 'same-origin');
    assert.equal(options.redirect, 'error');
    assert.equal(options.credentials, 'same-origin');
    assert.ok(options.signal instanceof AbortSignal);
    return Response.json({ version: '2026.12.0' });
  });
  assert.equal(count, 1);
  assert.equal(result.version, '2026.12.0');
  assert.equal(result.status, 'Online');
});

test('failures expose fixed labels only and never reuse a successful version', async () => {
  for (const [status, response] of [
    ['Sign-in required', new Response('private', { status: 401 })],
    ['Access denied', new Response('private', { status: 403 })],
    ['Unavailable', new Response('private', { status: 503 })],
    ['Invalid response', new Response('private')],
    ['Invalid response', Response.json({ version: 'private' })],
    ['Invalid response', Response.json({ version: '2026.13.5' })],
    ['Invalid response', Response.json(null)],
    ['Invalid response', Response.json({ version: ['2026.12.0'] })],
    ['Unavailable', new Error('private')],
    ['Timed out', new DOMException('private', 'TimeoutError')],
  ]) {
    const result = await checkVersion(new AbortController().signal, async () => {
      if (response instanceof Error) throw response;
      return response;
    });
    assert.equal(result.status, status);
    assert.equal(result.version, undefined);
    assert.ok(!JSON.stringify(result).includes('private'));
  }
});

test('recent checks stay bounded and ordered with newest first', () => {
  let rows = [];
  for (let n = 0; n < 30; n++) rows = rememberCheck(rows, n);
  assert.deepEqual(rows, [29, 28, 27, 26, 25, 24, 23, 22, 21, 20]);
});

test('overall health prioritizes errors, separates optional sources and waits for pending checks', () => {
  const dashboard = { name: 'Dashboard', status: 'Online', version: '2026.12.3' };
  const core = { ...dashboard, name: 'Core' };
  const bridge = { ...dashboard, name: 'Bridge' };
  const off = { name: 'Bridge', status: 'Not configured' };
  const failure = { name: 'Core', status: 'Unavailable' };
  assert.equal(healthSummary([]).state, 'pending');
  assert.equal(healthSummary([dashboard, core]).state, 'pending');
  assert.equal(healthSummary([dashboard, core, bridge]).title, 'All services online');
  const partial = healthSummary([off, dashboard, core]);
  assert.equal(partial.state, 'online');
  assert.equal(partial.title, 'Configured services online');
  assert.match(partial.detail, /2 online · 1 not configured/);
  assert.deepEqual(partial.failures, []);
  const early = healthSummary([failure]);
  assert.equal(early.state, 'error');
  assert.equal(early.title, '1 service needs attention');
  assert.match(early.detail, /2 pending/);
  assert.deepEqual(healthSummary([off, dashboard, failure]).failures, [failure]);
  assert.equal(healthSummary([dashboard, failure, { name: 'Bridge', status: 'Access denied' }]).title,
    '2 services need attention');
});

test('the shell loads only local assets and works with the restricted CSP', async () => {
  const html = await readFile(new URL('../web/index.html', import.meta.url), 'utf8');
  assert.match(html, /href="\/style.css"/);
  assert.match(html, /src="\/app.mjs"/);
  assert.doesNotMatch(html, /<style\b|\s(?:style|on\w+)\s*=|https?:\/\/|<script(?![^>]+src=)/i);
});

test('one live region survives view replacement and stays separate from the toolbar', async () => {
  const html = await readFile(new URL('../web/index.html', import.meta.url), 'utf8');
  assert.equal(html.match(/role="status"/g)?.length, 1);
  const region = html.match(/<p id="announcement"[^>]+>/)?.[0] ?? '';
  assert.match(region, /class="visually-hidden"/);
  assert.match(region, /role="status"/);
  assert.match(region, /aria-live="polite"/);
  assert.match(region, /aria-atomic="true"/);
  assert.ok(html.indexOf(region) > html.indexOf('</header>'));
  assert.ok(html.indexOf(region) < html.indexOf('<main'));
  assert.match(html, /id="update">Manual refresh</);
});

test('service health announces the result and fixed guidance on failure', async () => {
  const signal = new AbortController().signal;
  const online = await checkVersion(signal, async () => Response.json({ version: '2026.12.0' }));
  assert.equal(healthAnnouncement(online), 'Dashboard online.');
  for (const status of [401, 403, 503]) {
    const failure = await checkVersion(signal, async () => new Response('private', { status }));
    const message = healthAnnouncement(failure);
    assert.ok(message.includes(failure.status));
    assert.doesNotMatch(message, /private|online/i);
    assert.ok(message.length > failure.status.length + 'Dashboard. '.length);
  }
});

test('search stays open for internal focus and closes on Tab away or a pointer exit', () => {
  const field = new EventTarget();
  const input = { closest: () => field, value: 'health' };
  const link = {};
  const results = { hidden: false };
  const toggle = { setAttribute(key, value) { this[key] = value; } };
  field.contains = target => target === input || target === link || target === toggle;
  search(input, results, toggle);
  function leaveFor(relatedTarget) {
    field.dispatchEvent(Object.assign(new Event('focusout'), { relatedTarget }));
  }
  for (const target of [link, input, toggle]) {
    leaveFor(target);
    assert.equal(results.hidden, false);
    assert.equal(input.value, 'health');
  }
  for (const target of [{}, null]) {
    results.hidden = false;
    input.value = 'health';
    leaveFor(target);
    assert.equal(results.hidden, true);
    assert.equal(input.value, '');
    assert.equal(toggle['aria-expanded'], 'false');
  }
});

test('only registered views load, with the right refresh policy', async () => {
  const groups = {
    Monitor: ['overview', 'live-network', 'playback', 'reliability', 'cache', 'usenet', 'trends'],
    Library: ['movies-tv', 'imports'],
    System: ['service-health'],
  };
  assert.deepEqual(views.map(view => view.id), Object.values(groups).flat());
  assert.equal(resolveView('').id, 'overview');
  assert.equal(resolveView('#unknown').id, 'overview');
  const html = await readFile(new URL('../web/index.html', import.meta.url), 'utf8');
  for (const [group, ids] of Object.entries(groups)) {
    assert.deepEqual(findViews(group).map(view => view.id), ids);
    for (const id of ids) {
      const current = resolveView('#' + id);
      const automatic = ['overview', 'live-network', 'playback', 'cache', 'usenet'].includes(id);
      assert.equal(current.refresh, automatic ? 'Core every 2 s' : 'Manual refresh');
      assert.equal(current.group, group);
      if (id === 'service-health') continue;
      const { view } = await import('../web/' + id + '.mjs');
      assert.deepEqual([current.id, current.title, current.group, current.icon],
        [view.id, view.title, view.group, view.icon]);
      assert.equal(html.includes('/' + id + '.'), false);
    }
  }
});

test('service health reports each successful version and failure independently', async () => {
  const seen = [];
  const calls = [];
  const result = await checkServices(new AbortController().signal, data => seen.push(data), async (path, options) => {
    calls.push(path);
    assert.equal(options.cache, 'no-store');
    assert.equal(options.mode, 'same-origin');
    assert.equal(options.redirect, 'error');
    assert.equal(options.credentials, 'same-origin');
    assert.ok(options.signal instanceof AbortSignal);
    if (path === '/api/version') return Response.json({ version: '2026.12.0' });
    if (path === '/api/core') throw new Error('private');
    return Response.json({ version: '2026.12.1', jobs: ['private'] });
  });
  assert.deepEqual(calls, ['/api/version', '/api/core', '/api/bridge']);
  assert.deepEqual(result.map(r => [r.name, r.status, r.version]), [
    ['Dashboard', 'Online', '2026.12.0'], ['Core', 'Unavailable', undefined], ['Bridge', 'Online', '2026.12.1'],
  ]);
  assert.equal(seen.length, 3);
  assert.doesNotMatch(JSON.stringify(seen), /private/);
});

test('optional 404s mean unconfigured, and only Core accepts dev and v-prefixed versions', async () => {
  const signal = new AbortController().signal;
  for (const version of ['dev', 'v2026.12.11', 'v2026.12.1234567890']) {
    const result = await checkServices(signal, () => {}, async () => Response.json({version}));
    assert.deepEqual(result.map(r => r.status), ['Invalid response', 'Online', 'Invalid response']);
  }
  const offline = await checkServices(signal, () => {}, async () => new Response('private', { status: 404 }));
  assert.deepEqual(offline.map(r => r.status), ['Unavailable', 'Not configured', 'Not configured']);
  const malformed = await checkServices(signal, () => {}, async () => Response.json({version: 'private'}));
  assert.ok(malformed.every(r => r.status === 'Invalid response'));
});

test('slow service checks neither block independent results nor update an abandoned view', async () => {
  const controller = new AbortController();
  const seen = [];
  let release;
  const delayed = new Promise(resolve => { release = resolve; });
  const result = checkServices(controller.signal, data => seen.push(data), async path =>
    path === '/api/core' ? delayed : Response.json({version: '2026.12.0'}));
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(seen.map(r => r.name).sort(), ['Bridge', 'Dashboard']);
  controller.abort();
  release(Response.json({version: 'dev'}));
  await result;
  assert.equal(seen.length, 2);
});

test('only the version request asks for aggregate route history', async () => {
  const calls = [];
  const valid = { samples: 2, p95_ms: 0, last_success_unix: 1700000000, history: [{ samples: 2, timeout: 1 }] };
  const routes = {
    core: { ...valid, address: 'private' }, bridge: { ...valid, p95_ms: -1 },
    private: valid, artwork: { samples: 0, p95_ms: null, last_success_unix: null, history: [] },
  };
  const [dashboard, core, bridge] = await checkServices(new AbortController().signal, () => {}, async (path, options) => {
    calls.push([path, options.headers]);
    return Response.json({ version: '2026.12.1', routes });
  });
  assert.deepEqual(calls, [['/api/version', { 'X-Flodni-Health': '1' }], ['/api/core', undefined], ['/api/bridge', undefined]]);
  assert.deepEqual(dashboard.routes, { core: valid, artwork: routes.artwork });
  assert.equal(core.routes, undefined);
  assert.equal(bridge.routes, undefined);
});

test('missing or malformed server history cannot spoil a browser version check', async () => {
  const version = '2026.12.1';
  const base = { samples: 1, p95_ms: 6, last_success_unix: 1700000000, history: [{ samples: 1 }] };
  const check = routes => checkVersion(new AbortController().signal, async () => Response.json({ version, routes }));
  for (const routes of [undefined, null, [], 'private', { private: base }]) {
    assert.deepEqual(await check(routes), { status: 'Online', version });
  }
  assert.deepEqual((await check({})).routes, {});
  for (const patch of [
    { samples: 65 }, { samples: true }, { p95_ms: -1 }, { p95_ms: null }, { p95_ms: 1.1 },
    { last_success_unix: 1e15 }, { last_success_unix: null }, { history: [] },
    { history: Array(9).fill({ samples: 1 }) }, { history: [{ samples: 2 }] },
    { history: [{ samples: 1, timeout: 2 }] }, { history: [{ samples: 1, invalid: 'private' }] },
    { history: [{ samples: 1, private: 1 }] }, { history: [{ samples: 1, busy: 1, timeout: 1 }] },
  ]) {
    const result = await check({ core: { ...base, ...patch }, tv: base });
    assert.deepEqual(result, { status: 'Online', version, routes: { tv: base } });
  }
  assert.deepEqual(await checkVersion(new AbortController().signal, async () => {
    throw new DOMException('private', 'TimeoutError');
  }), { status: 'Timed out' });
});
