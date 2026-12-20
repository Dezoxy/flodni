import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import {
  views, resolveView, findViews, search, themePreference, checkVersion, rememberCheck, healthAnnouncement,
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

test('theme preferences default to the system appearance', () => {
  for (const name of ['light', 'dark', 'auto']) assert.equal(themePreference(name), name);
  for (const name of [null, 'sepia', 'constructor', undefined]) {
    assert.equal(themePreference(name), 'auto');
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
  field.contains = target => target === input || target === link;
  search(input, results);
  function leaveFor(relatedTarget) {
    field.dispatchEvent(Object.assign(new Event('focusout'), { relatedTarget }));
  }
  for (const target of [link, input]) {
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
  }
});
