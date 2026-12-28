import test from 'node:test';
import assert from 'node:assert/strict';
import { readShare } from '../web/share.mjs';

const privateValue = 'Personal <screen> /device';
const core = {
  version: 'v2027.1.1', open_sessions: 2, uptime_seconds: 127,
  memory: { used_bytes: 4096, budget_bytes: 1048576 },
  sessions: [{ title: privateValue }], privateValue,
};
const sample = (id, body, status = 200) => readShare(id, new AbortController().signal,
  async () => ({ status, ok: status === 200, json: async () => body }));

test('copy uses fixed labels, integer totals and no strings from the source', async () => {
  const snapshot = await sample('overview', core);
  assert.equal(snapshot.summary,
    'Flodni · Overview\nOpen sessions 2\nUptime (min) 2\nRAM used (MiB) 0\nRAM budget (MiB) 1');
  assert.ok(!JSON.stringify(snapshot).includes(privateValue));
  for (const bad of [false, null, {}, [1], '2', -1, 0.1, Infinity, NaN, 2 ** 53]) {
    assert.equal(await sample('overview', { ...core, open_sessions: bad }), null);
    assert.equal(await sample('overview', { ...core, memory: { ...core.memory, used_bytes: bad } }), null);
  }
  for (const version of [privateValue, ['dev'], null]) {
    assert.equal(await sample('overview', { ...core, version }), null);
  }
  assert.equal(await sample('overview', core, 403), null);
  assert.equal(await sample('overview', core, 502), null);
  assert.equal(await sample('overview', null), null);
});

test('missing evidence, hidden sessions and partial reports never become inferred totals', async () => {
  const sessions = [true, false].map(confirmed => ({
    confirmed, title: privateValue, failed_reads: 1, stalls: 0,
    plex: { user: privateValue, player: privateValue }, shared_history: true,
  }));
  const playback = { ...core, sessions_visible: true, sessions };
  const shared = await sample('playback', playback);
  assert.match(shared.summary, /Confirmed sessions 1/);
  assert.ok(!JSON.stringify(shared).includes(privateValue));
  assert.equal(await sample('playback', { ...playback, sessions_visible: false }), null);
  assert.equal(await sample('playback', { ...playback, sessions: sessions.slice(1) }), null);
  assert.equal(await sample('playback', { ...playback, sessions: [sessions[0], {}] }), null);
  assert.equal(await sample('live-network', { ...core,
    swarm: { active: 3, peers: 8, rate_bps: 100, age_seconds: 46 } }), null);
  assert.equal(await sample('imports', { version: '2027.1.1', total_jobs: '2', jobs: [] }), null);
  assert.equal(await sample('movies-tv', { items: [{ linked: privateValue }], truncated: false }), null);
  for (const id of ['cache', 'usenet', 'trends', 'reliability', 'imports', 'movies-tv']) {
    assert.equal(await sample(id, core), null);
  }
});

test('shared imports use one screened summary with no job fields, pages or timings', async () => {
  const jobs = Array(200).fill({ title: 'Private item', app: 'sonarr', protocol: 'torrent',
    stage: 'staged', reason: 'none', outcome: 'unknown', detail: '', timing: [privateValue] });
  const result = await sample('imports', { version: '2027.1.1', total_jobs: 201, jobs, truncated: true });
  assert.match(result.summary, /Total jobs 201/);
  assert.ok(!JSON.stringify(result).includes(privateValue));
});

test('unregistered and administrative views make no requests, late responses are discarded', async () => {
  const controller = new AbortController();
  const calls = [];
  const request = async (path, options) => {
    calls.push(path);
    assert.equal(options.cache, 'no-store');
    assert.equal(options.credentials, 'same-origin');
    assert.equal(options.mode, 'same-origin');
    assert.equal(options.redirect, 'error');
    return { ok: true, json: async () => { controller.abort(); return core; } };
  };
  for (const id of ['settings', '__proto__', 'constructor', privateValue]) {
    assert.equal(await readShare(id, controller.signal, request), null);
  }
  assert.deepEqual(calls, []);
  assert.equal(await readShare('overview', controller.signal, request), null);
  assert.equal(await readShare('overview', controller.signal, request), null);
  assert.deepEqual(calls, ['/api/core']);
});

test('network totals include request and parsing time, then retain the age at receipt', async t => {
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const network = (age, parseMs) => readShare('live-network', new AbortController().signal, async () => {
    t.mock.timers.tick(650);
    return { ok: true, json: async () => {
      t.mock.timers.tick(parseMs);
      return { ...core, swarm: { active: 3, peers: 8, rate_bps: 1024, age_seconds: age } };
    } };
  });
  assert.equal(await network(45, 350), null);
  const recent = await network(44, 1349);
  assert.deepEqual(recent.rows.at(-1), ['Sample age at receipt (s)', 45]);
  t.mock.timers.tick(60000);
  assert.ok(recent.summary.endsWith('Sample age at receipt (s) 45'));
  assert.ok((await network(3, 349)).summary.endsWith('Sample age at receipt (s) 3'));
});
