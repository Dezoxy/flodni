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
