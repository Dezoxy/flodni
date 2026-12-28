import test from 'node:test';
import assert from 'node:assert/strict';
import * as shell from '../web/app.mjs';
import { watchUsenet } from '../web/usenet.mjs';
import { artworkStore } from '../web/overview.mjs';

const flush = () => new Promise(resolve => setImmediate(resolve));

function setup(t) {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'], now: 10000 });
  const visibility = new EventTarget();
  const controller = new AbortController();
  const { signal } = controller;
  t.after(() => controller.abort());
  const updates = shell.liveUpdates(signal, () => {});
  function hide(hidden) {
    visibility.hidden = hidden;
    visibility.dispatchEvent(new Event('visibilitychange'));
  }
  return { signal, controller, visibility, updates, hide };
}

test('pause cancels pending reads and every deadline, even after hide and show', async t => {
  const { signal, visibility, updates, hide } = setup(t);
  const calls = [], displayed = [];
  const first = shell.watchVisible(signal, visibility, {
    updates,
    read: child => new Promise(resolve => calls.push({ child, resolve })),
    receive(data, expire) {
      displayed.push(data);
      expire(() => displayed.push('expired'), 5000);
      updates.after(() => displayed.push('local'), 3000);
    },
    pause: () => displayed.push('hidden'),
  });
  calls[0].resolve('first');
  await first;
  t.mock.timers.tick(2000);
  updates.pause();
  assert.ok(calls[1].child.aborted);
  calls[1].resolve('late');
  hide(true);
  hide(false);
  t.mock.timers.tick(60000);
  await flush();
  assert.equal(updates.now(), 12000);
  assert.equal(updates.receivedAt, 10000);
  assert.deepEqual(displayed, ['first']);
  assert.equal(calls.length, 2);

  const manual = updates.once();
  updates.once();
  assert.equal(calls.length, 3);
  assert.ok(updates.busy);
  calls[2].resolve('manual');
  await manual;
  t.mock.timers.tick(60000);
  assert.equal(updates.receivedAt, 72000);
  assert.ok(updates.paused);
  assert.deepEqual(displayed, ['first', 'manual']);
  updates.resume();
  assert.equal(calls.length, 4);
  calls[3].resolve('resumed');
  await flush();
  assert.deepEqual(displayed, ['first', 'manual', 'resumed']);
  t.mock.timers.tick(2000);
  assert.equal(calls.length, 5);
  t.mock.timers.tick(1000);
  assert.equal(displayed.at(-1), 'local');
});

test('missing samples, canceled manual reads and navigation never get a new timestamp', async t => {
  const { signal, visibility, updates, controller } = setup(t);
  const calls = [], shown = [];
  shell.watchVisible(signal, visibility, {
    updates,
    read: child => new Promise(resolve => calls.push({ child, resolve })),
    receive(data) { shown.push(data); },
  });
  updates.pause();
  assert.equal(updates.receivedAt, null);
  const once = updates.once();
  calls[1].resolve({ error: 'unavailable' });
  await once;
  assert.equal(updates.receivedAt, null);
  updates.once();
  updates.resume();
  assert.ok(calls[2].child.aborted);
  updates.pause();
  assert.ok(calls[3].child.aborted);
  updates.once();
  controller.abort();
  assert.ok(calls[4].child.aborted);
  for (const call of calls) call.resolve('late');
  await flush();
  t.mock.timers.tick(4000);
  assert.deepEqual(shown, [{ error: 'unavailable' }]);
  assert.equal(calls.length, 5);
});

test('Usenet updates both sources once and resumes automatic Core checks only', async t => {
  const { signal, visibility, updates, hide } = setup(t);
  const calls = [], shown = [];
  const request = (path, { signal }) => new Promise(resolve => calls.push({ path, signal, resolve }));
  const finish = i => calls[i].resolve(new Response(null, { status: 404 }));
  const paths = () => calls.map(c => c.path.split('/').at(-1));
  watchUsenet(signal, () => shown.push('core'), () => shown.push('bridge'), visibility, request, updates);
  finish(0);
  await flush();
  updates.pause();
  assert.ok(calls[1].signal.aborted);
  finish(1);
  const once = updates.once();
  finish(2);
  await flush();
  assert.ok(updates.busy);
  updates.once();
  finish(3);
  await once;
  hide(true);
  hide(false);
  t.mock.timers.tick(10000);
  assert.deepEqual(paths(), ['core', 'bridge', 'core', 'bridge']);
  assert.deepEqual(shown, ['core', 'core', 'bridge']);
  assert.equal(updates.receivedAt, null);
  updates.resume();
  assert.deepEqual(paths().slice(4), ['core']);
});

test('pausing artwork retains decoded pictures and rejects a late response without retry', async () => {
  let finish, pending, changes = 0, calls = 0;
  const jpeg = () => new Response('jpeg', { headers: { 'Content-Type': 'image/jpeg' } });
  const store = artworkStore(() => changes++, (_, { signal }) => {
    if (++calls === 1) return jpeg();
    pending = signal;
    return new Promise(resolve => { finish = resolve; });
  });
  store.update(['one', 'two']);
  await flush();
  store.pause();
  assert.ok(pending.aborted);
  finish(jpeg());
  await flush();
  assert.equal(changes, 1);
  assert.ok(store.url('one'));
  assert.equal(store.url('two'), undefined);
  store.update(['one', 'two'], true);
  assert.equal(calls, 2);
  store.update([]);
});

test('hiding during a manual update cancels it without reloading on return', async t => {
  const { signal, visibility, updates, hide } = setup(t);
  const calls = [], displayed = [];
  shell.watchVisible(signal, visibility, {
    updates,
    read: child => new Promise(resolve => calls.push({ child, resolve })),
    receive: data => displayed.push(data),
    pause: () => displayed.push('hidden'),
  });
  calls[0].resolve('first');
  await flush();
  updates.pause();
  const manual = updates.once();
  hide(true);
  assert.ok(calls[1].child.aborted);
  calls[1].resolve('late');
  await manual;
  hide(false);
  t.mock.timers.tick(10000);
  assert.deepEqual(displayed, ['first']);
  assert.equal(calls.length, 2);
  assert.ok(updates.paused);
  assert.ok(!updates.busy);
});

test('pausing before the first result shows an empty state and keeps a later failure', async t => {
  const { signal, visibility, updates, hide } = setup(t);
  const calls = [], displayed = [];
  shell.watchVisible(signal, visibility, {
    updates,
    read: child => new Promise(resolve => calls.push({ child, resolve })),
    receive: data => displayed.push(data.error),
    pause: () => displayed.push(updates.paused ? 'no sample' : 'hidden'),
  });
  updates.pause();
  assert.ok(calls[0].child.aborted);
  assert.deepEqual(displayed, ['no sample']);
  const retry = updates.once();
  hide(true);
  assert.ok(calls[1].child.aborted);
  for (const call of calls) call.resolve({ error: 'late' });
  await retry;
  hide(false);
  assert.deepEqual(displayed, ['no sample']);
  updates.resume();
  calls[2].resolve({ error: 'access denied' });
  await flush();
  updates.pause();
  assert.deepEqual(displayed, ['no sample', 'access denied']);
  assert.equal(updates.receivedAt, null);
});

function counters(uptime = 200, bytes = 100) {
  return {
    version: 'v2026.12.29', uptime_seconds: uptime,
    traffic: { age_ms: 100, interval_ms: 2000 },
    io: { torrent_bytes: bytes, usenet_bytes: 0, torrent_delivery_bytes: 1000, usenet_delivery_bytes: 10,
      active_transfers: 5, private: 'omit this' },
    sessions: [{ title: 'omit this' }],
  };
}

test('baseline keeps only measured totals, with the observation time and request bounds', () => {
  const core = counters();
  const snapshot = shell.trafficSample(core, 10000, 10200);
  assert.deepEqual(snapshot, { version: core.version, uptime: 200, started: 10000, received: 10200,
    at: 10100, totals: [100, 0, 1000, 10] });
  for (const change of [
    { version: 'not a release' }, { version: ['dev'] }, { uptime_seconds: null }, { uptime_seconds: -1 },
    { traffic: undefined }, { traffic: { age_ms: 5900, interval_ms: 1000 } },
    { traffic: { age_ms: 0, interval_ms: 0 } }, { io: undefined },
    ...[null, -1, 0.1, '1', 2 ** 53].map(torrent_bytes => ({ io: { ...core.io, torrent_bytes } })),
  ]) assert.equal(shell.trafficSample({ ...core, ...change }, 10000, 10200), null);
  assert.equal(shell.trafficSample(core, 10200, 10000), null);
});

test('compare actual samples, retain measured zero and replace or clear locally', () => {
  const compare = shell.trafficComparison();
  compare.pin();
  assert.equal(compare.baseline, null);
  const first = shell.trafficSample(counters(), 10000, 10100);
  compare.observe(first);
  compare.pin();
  assert.equal(compare.baseline, first);
  assert.equal(compare.changes, null);
  const repeated = counters();
  repeated.traffic.age_ms += 300;
  compare.observe(shell.trafficSample(repeated, 10300, 10400));
  assert.equal(compare.changes, null);
  compare.observe(shell.trafficSample(counters(202, 180), 12000, 12200));
  assert.deepEqual(compare.changes, [80, 0, 0, 0]);
  compare.pin();
  assert.equal(compare.baseline.at, 12100);
  assert.equal(compare.changes, null);
  compare.observe(shell.trafficSample(counters(262, 200), 72000, 72200));
  assert.deepEqual(compare.changes, [20, 0, 0, 0]);
  compare.clear();
  assert.equal(compare.baseline, null);
  assert.equal(compare.changes, null);
});

test('a same-version restart, a reset above baseline and a missing poll all break continuity until repinned', () => {
  for (const [core, time, reason] of [
    [counters(3, 500), 14000, 'restart'],
    [counters(203, 500), 300000, 'restart'],
    [counters(206, 500), 14000, 'clock'],
    [{ ...counters(204, 500), version: 'dev' }, 14000, 'version'],
    [counters(204, 120), 14000, 'reset'],
    [counters(204, 500), 11000, 'clock'],
    [null, 14000, 'gap'],
  ]) {
    const compare = shell.trafficComparison();
    compare.observe(shell.trafficSample(counters(), 10000, 10000));
    compare.pin();
    compare.observe(shell.trafficSample(counters(202, 200), 12000, 12000));
    compare.observe(core ? shell.trafficSample(core, time, time) : null);
    assert.equal(compare.reason, reason);
    assert.equal(compare.changes, null);
    compare.observe(shell.trafficSample(counters(500, 700), 310000, 310000));
    assert.equal(compare.reason, reason);
    assert.equal(compare.changes, null);
    compare.pin();
    assert.equal(compare.reason, null);
    compare.observe(shell.trafficSample(counters(502, 800), 312000, 312000));
    assert.deepEqual(compare.changes, [100, 0, 0, 0]);
  }
});

test('only committed Core polls update the baseline comparison, including paused single checks', async t => {
  const { signal, visibility, hide } = setup(t);
  const compare = shell.trafficComparison();
  const updates = shell.liveUpdates(signal, () => {}, compare);
  const calls = [];
  shell.watchVisible(signal, visibility, {
    updates, receive() {},
    read: (child, capture) => new Promise(resolve => calls.push(core => { capture(core); resolve(core); })),
  });
  calls[0](counters());
  await flush();
  compare.pin();
  t.mock.timers.tick(2000);
  updates.pause();
  calls[1](counters(1));
  await flush();
  assert.equal(compare.reason, null);
  t.mock.timers.tick(60000);
  const manual = updates.once();
  calls[2](counters(262, 900));
  await manual;
  assert.ok(updates.paused);
  assert.deepEqual(compare.changes, [800, 0, 0, 0]);
  assert.equal(calls.length, 3);
  hide(true);
  hide(false);
  assert.deepEqual(compare.changes, [800, 0, 0, 0]);
  const failed = updates.once();
  calls[3]({ error: 'failed' });
  await failed;
  assert.equal(compare.current, null);
  assert.equal(compare.reason, 'gap');
  assert.equal(compare.changes, null);
});

test('pausing a refresh before it receives Core cannot reuse the previous view sample', t => {
  const { signal } = setup(t);
  const comparison = shell.trafficComparison();
  comparison.observe(shell.trafficSample(counters(), 10000, 10000));
  comparison.pin();
  comparison.observe(shell.trafficSample(counters(202, 180), 12000, 12000));
  assert.deepEqual(comparison.changes, [80, 0, 0, 0]);
  const refreshed = shell.liveUpdates(signal, () => {}, comparison);
  assert.equal(comparison.current, null);
  assert.equal(comparison.changes, null);
  assert.equal(comparison.reason, null);
  refreshed.pause();
  assert.equal(comparison.current, null);
  assert.equal(comparison.reason, 'gap');
  assert.equal(comparison.changes, null);
  comparison.clear();
  comparison.pin();
  assert.equal(comparison.baseline, null);
});

test('a completed refresh checks continuity against the last committed sample', t => {
  const { signal } = setup(t);
  const comparison = shell.trafficComparison();
  comparison.observe(shell.trafficSample(counters(), 10000, 10000));
  comparison.pin();
  comparison.observe(shell.trafficSample(counters(202, 180), 12000, 12000));
  const refresh = shell.liveUpdates(signal, () => {}, comparison);
  refresh.sample(true, shell.trafficSample(counters(204, 200), 14000, 14000));
  assert.deepEqual(comparison.changes, [100, 0, 0, 0]);
  const next = shell.liveUpdates(signal, () => {}, comparison);
  next.sample(true, shell.trafficSample(counters(206, 190), 16000, 16000));
  assert.equal(comparison.reason, 'reset');
  assert.equal(comparison.changes, null);
});
