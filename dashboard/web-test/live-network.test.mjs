import assert from 'node:assert/strict';
import test from 'node:test';
import { view, snapshot, formatRate, peerPaths, watchNetwork } from '../web/live-network.mjs';

const swarm = { age_seconds: 4, active: 3, peers: 32, seeders: 8, rate_bps: 1250000 };
const core = {
  version: '2026.12.0', uptime_seconds: 500, swarm,
  memory: { used_bytes: 64, active_bytes: 12, budget_bytes: 128, entries: 4 },
  open_sessions: 2,
};

test('the shell can register the standalone view', () => {
  assert.deepEqual([view.id, view.icon, view.group, view.title],
    ['live-network', 'live-network', 'Monitor', 'Live network']);
  assert.equal(typeof view.render, 'function');
});

test('one aggregate rate in bytes per second drives the intake only', () => {
  assert.equal(formatRate(1250000), '10.0 Mbps');
  assert.equal(formatRate(1), '8 bps');
  assert.equal(formatRate(0), '0 bps');
  const get = rate_bps => snapshot({ ...core, swarm: { ...swarm, rate_bps } });
  assert.equal(get(0).speed, 0);
  assert.ok(get(1).speed > 0);
  assert.ok(get(1250000).speed > get(1).speed);
  assert.equal(get(0).sessions, 2);
  assert.equal(get(0).used, 64);
});

test('45 seconds is fresh, older or unavailable swarm keeps the other measurements', () => {
  const age = age_seconds => snapshot({ ...core, swarm: { ...swarm, age_seconds } });
  assert.ok(age(45).speed > 0);
  assert.equal(age(46).stale, true);
  for (const data of [age(46), snapshot({ ...core, swarm: null })]) {
    assert.equal(data.speed, 0);
    assert.equal(data.rate, null);
    assert.equal(data.peers, null);
    assert.equal(data.sessions, 2);
    assert.equal(data.used, 64);
  }
  assert.equal(snapshot({ ...core, swarm: { ...swarm, seeders: null } }).seeders, null);
});

test('untrusted numbers cannot animate, inject labels or allocate unbounded SVG paths', () => {
  for (const bad of [-1, undefined, '5', 0.1, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
    for (const key of ['rate_bps', 'age_seconds']) {
      const data = snapshot({ ...core, swarm: { ...swarm, [key]: bad } });
      assert.equal(data.speed, 0);
    }
  }
  const dirty = snapshot({ ...core, private: 'private', open_sessions: '<private>', memory: null });
  assert.doesNotMatch(JSON.stringify(dirty), /private/);
  assert.equal(dirty.sessions, null);
  assert.equal(dirty.used, null);
  assert.equal(peerPaths(0).length, 0);
  assert.equal(peerPaths(null).length, 0);
  assert.equal(peerPaths(5).length, 5);
  assert.equal(peerPaths(9999999).length, 64);
  assert.deepEqual(peerPaths(32), peerPaths(32));
});

test('Usenet requires explicit enablement and never contributes a rate', () => {
  for (const enabled of [false, null, 'true', undefined]) {
    assert.equal(snapshot({ ...core, usenet: { enabled } }).usenet, null);
  }
  const data = snapshot({ ...core, swarm: null,
    usenet: { enabled: true, ready: true, degraded: false, connections: 8, rate_bps: 12345 } });
  assert.equal(data.usenet, 'Ready');
  assert.equal(data.limit, 8);
  assert.equal(snapshot({ ...core, usenet: { enabled: true, ready: true, degraded: true } }).usenet, 'Degraded');
  assert.equal(snapshot({ ...core, usenet: { enabled: true, ready: false } }).usenet, 'Not ready');
  assert.equal(data.speed, 0);
  assert.equal(data.rate, null);
});

function clock(t) {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'] });
  const visibility = new EventTarget();
  visibility.hidden = false;
  const controller = new AbortController();
  t.after(() => controller.abort());
  function hidden(value) {
    visibility.hidden = value;
    visibility.dispatchEvent(new Event('visibilitychange'));
  }
  return { visibility, controller, hidden, tick: ms => t.mock.timers.tick(ms) };
}

const flush = () => new Promise(resolve => setImmediate(resolve));

test('only visible views fetch, stop on cancellation and discard late results', async t => {
  const { visibility, controller, hidden, tick } = clock(t);
  const seen = [];
  const requests = [];
  const pending = [];
  const request = (url, options) => {
    requests.push({url, ...options});
    return new Promise(resolve => pending.push(resolve));
  };
  hidden(true);
  await watchNetwork(controller.signal, data => seen.push(data), visibility, request);
  tick(30000);
  assert.equal(requests.length, 0);
  hidden(false);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/api/core');
  assert.equal(requests[0].mode, 'same-origin');
  assert.equal(requests[0].redirect, 'error');
  assert.equal(requests[0].cache, 'no-store');
  assert.equal(requests[0].credentials, 'same-origin');
  hidden(true);
  assert.ok(requests[0].signal.aborted);
  pending.shift()(Response.json(core));
  await flush();
  assert.equal(seen.length, 0);
  hidden(false);
  pending.shift()(Response.json(core));
  await flush();
  assert.equal(seen.length, 1);
  tick(1999);
  assert.equal(requests.length, 2);
  tick(1);
  assert.equal(requests.length, 3);
  controller.abort();
  assert.ok(requests[2].signal.aborted);
  pending.shift()(Response.json(core));
  await flush();
  tick(60000);
  hidden(true);
  hidden(false);
  assert.equal(requests.length, 3);
  assert.equal(seen.length, 1);
});

test('an aging sample stops moving before the next refresh', async t => {
  const { visibility, controller, tick } = clock(t);
  const seen = [];
  await watchNetwork(controller.signal, data => seen.push(data), visibility,
    async () => Response.json({ ...core, swarm: { ...swarm, age_seconds: 45 } }));
  assert.ok(seen[0].speed > 0);
  tick(1000);
  assert.equal(seen.at(-1).speed, 0);
  assert.equal(seen.at(-1).stale, true);
});

test('a failed poll clears measurements and a later success restores them', async t => {
  const { visibility, controller, tick } = clock(t);
  const seen = [];
  const results = [Response.json(core), new Response('private', { status: 503 }),
    new Response('private'), Response.json(null), Response.json({ ...core, memory: 'private' }),
    new Response('private', { status: 401 }), Response.json(core)];
  await watchNetwork(controller.signal, data => seen.push(data), visibility, async () => results.shift());
  for (let i = 0; i < 5; i++) {
    tick(2000);
    await flush();
    assert.equal(seen.at(-1).speed, 0);
    assert.ok(seen.at(-1).error);
    assert.doesNotMatch(JSON.stringify(seen.at(-1)), /private/);
  }
  tick(2000);
  await flush();
  assert.ok(seen.at(-1).speed > 0);
});

test('resuming a hidden tab clears old measurements until the delayed check finishes', async t => {
  const { visibility, controller, hidden, tick } = clock(t);
  const seen = [];
  let release;
  const delayed = new Promise(resolve => { release = resolve; });
  let requests = 0;
  await watchNetwork(controller.signal, data => seen.push(data), visibility, async () =>
    ++requests === 1 ? Response.json({ ...core, swarm: { ...swarm, age_seconds: 45 } }) : delayed);
  assert.equal(seen.at(-1).rate, swarm.rate_bps);
  hidden(true);
  tick(60000);
  assert.equal(requests, 1);
  hidden(false);
  assert.equal(requests, 2);
  assert.equal(seen.at(-1).rate, null);
  assert.equal(seen.at(-1).peers, null);
  assert.equal(seen.at(-1).sessions, null);
  assert.equal(seen.at(-1).speed, 0);
  release(Response.json(core));
  await flush();
  assert.equal(seen.at(-1).rate, swarm.rate_bps);
});

test('swarm expiry accounts for time in transit and preserves a measured zero', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'] });
  const c = new AbortController();
  t.after(() => c.abort());
  const seen = [];
  await watchNetwork(c.signal, data => seen.push(data), new EventTarget(), async () => {
    t.mock.timers.tick(250);
    return Response.json({ ...core, swarm: { ...swarm, rate_bps: 0, age_seconds: 45 } });
  });
  assert.equal(seen[0].age, 45);
  assert.equal(seen[0].rate, 0);
  t.mock.timers.tick(749);
  assert.equal(seen.at(-1).stale, false);
  t.mock.timers.tick(1);
  assert.equal(seen.at(-1).stale, true);
  assert.equal(seen.at(-1).rate, null);
  assert.equal(seen.at(-1).sessions, 2);
});
