import test from 'node:test';
import assert from 'node:assert/strict';
import * as cache from '../web/cache.mjs';

const memory = { used_bytes: 4096, active_bytes: 512, budget_bytes: 8192, entries: 4 };
const waits = { waiters: 1, acquired_total: 0, cancelled_total: 3, timeout_total: 2,
  wait_ms_total: Number.MAX_SAFE_INTEGER };
const health = {
  age_ms: 10000,
  memory: { readahead_payload_bytes: 1024, readahead_active_bytes: 512, readahead_buffer_bytes: 4096,
    readahead_pool_bytes: 2048, readahead_copy_bytes: 0, readahead_budget_bytes: 8192,
    piece_complete_bytes: 1, piece_partial_bytes: 1, piece_complete_capacity_bytes: 2,
    piece_partial_capacity_bytes: 2, piece_free_bytes: 0, piece_stranded_bytes: 0, piece_budget_bytes: 1,
    piece_pressure: 1, piece_trimmed_bytes_total: 1, warmup_write_bytes: 0,
    demand_loan_bytes: 0, pump_loan_bytes: 1, prefetch_loan_bytes: 1 },
  fetch: { ahead_in_flight: 0, direct_in_flight: 1, subtitle_in_flight: 0, initial_total: 10, retry_total: 1 },
  data_slot: waits, wake_lifecycle: waits,
  history: [[160000, null, null, null, null, null, null], [100000, 60000, 0, null, 0, 1, 0],
    [10000, 90000, 64, 1073741824, 2, 0, 1]],
};
const snapshot = (engine_health, elapsed = 0, sessions_visible = true) =>
  cache.cacheSnapshot({ memory, engine_health, sessions_visible }, elapsed);

test('engine snapshot picks only visible, fresh and safe measurements', () => {
  const unknown = { ...health, url: 'private', fetch: { ...health.fetch, label: 'private' } };
  assert.deepEqual(snapshot(unknown), { memory, engine_health: health });
  assert.deepEqual(snapshot(health, 0, false), { memory });
  assert.deepEqual(cache.cacheSnapshot({ memory, engine_health: health }), { memory });
  assert.equal(snapshot(health, 35000).engine_health.age_ms, 45000);
  assert.deepEqual(snapshot(health, 35001), { memory });
  for (const bad of [null, {}, { ...health, age_ms: -1 }, { ...health, history: null },
    { ...health, memory: { ...health.memory, piece_pressure: 2 } },
    { ...health, data_slot: { ...waits, acquired_total: 0.1 } },
    { ...health, wake_lifecycle: { ...waits, wait_ms_total: 2 ** 53 } },
    { ...health, fetch: { ...health.fetch, retry_total: 'private' } }]) {
    assert.deepEqual(snapshot(bad), { memory });
  }
});

test('rows preserve missing versus measured zero, clip at one hour and reset the first interval', () => {
  const history = [[3599999, null, 1, 0, 0, null, null], [3539999, 60000, 3, null, 2, 1, 0],
    [20000, null, null, null, null, null, null]];
  assert.deepEqual(snapshot({ ...health, history }, 1).engine_health.history, [
    [3540000, null, 3, null, 2, null, null], [20001, null, null, null, null, null, null]]);
  assert.deepEqual(snapshot({ ...health, history: [] }).engine_health.history, []);
  const rows = Array.from({ length: 60 }, (_, i) => [3599999 - 59000 * i, null, 1, null, 1, null, null]);
  assert.deepEqual(snapshot({ ...health, history: rows }).engine_health.history, rows);
  assert.deepEqual(snapshot({ ...health, history: [...rows, ...history.slice(-1)] }), { memory });
  for (const row of [[10000, null, 0, null, 0, null], [10000, null, 0, null, 0, null, null, 'private'],
    [10000, null, null, 0, null, null, null], [10000, null, 0, 0, 0, null, null],
    [10000, null, 65, null, 0, null, null], [10000, null, 1, 1073741825, 1, null, null],
    [10000, null, 1, null, 2, null, null], [10000, null, null, null, 1, null, null],
    [10000, null, 0, null, 0, 0, null], [10000, 90001, 0, null, 0, 0, 0],
    [10000, 1, 1, 0, 1, 1, 1], [10000, 90000, 1, 0, 1, 1, null],
    [10000, 90000, 1, 0, 1, 1, 2 ** 53], [100000, null, 0, null, 0, null, null]]) {
    assert.deepEqual(snapshot({ ...health, history: [health.history[1].map((n, i) =>
      [1, 5, 6].includes(i) ? null : n), row] }), { memory });
  }
});

test('chart positions observations by age, preserves isolated zero and skips missing readings', () => {
  const rows = [[2700000, null, 1, 0, 1, null, null], [2640000, 60000, null, null, null, 2, 1],
    [0, null, 1, 1024, 0, null, null]];
  assert.deepEqual(cache.engineTrace(rows, 3), { max: 1024, points: [[25, 100], [100, 0]] });
  assert.deepEqual(cache.engineTrace(rows, 5), { max: 2, points: [[100 * 960000 / 3600000, 0]] });
  assert.deepEqual(cache.engineTrace(rows.slice(-1), 4), { max: 1, points: [[100, 100]] });
  assert.deepEqual(cache.engineTrace(rows.slice(-1), 6), { max: 1, points: [] });
});

test('mean wait uses all completed outcomes, including cancellations, never live waiters', () => {
  const base = { ...waits, cancelled_total: 0, timeout_total: 0, wait_ms_total: 0 };
  assert.deepEqual(cache.waitSummary(base), { total: 0n, mean: '—' });
  assert.deepEqual(cache.waitSummary({ ...waits, wait_ms_total: 750 }), { total: 5n, mean: '150 ms' });
  assert.deepEqual(cache.waitSummary({ ...base, acquired_total: Number.MAX_SAFE_INTEGER,
    timeout_total: 2, wait_ms_total: 1 }), { total: 9007199254740993n, mean: '<0.1 ms' });
});

test('engine measurements expire at 45 seconds even between polls, preserving RAM', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'] });
  const control = new AbortController();
  t.after(() => control.abort());
  const seen = [];
  const request = async () => Response.json({ memory, sessions_visible: true,
    engine_health: { ...health, age_ms: 44900, history: [] } });
  await cache.watchCache(control.signal, sample => seen.push(sample), new EventTarget(), request);
  t.mock.timers.tick(100);
  assert.equal(seen.at(-1).engine_health.age_ms, 44900);
  t.mock.timers.tick(1);
  assert.deepEqual(seen.at(-1), { memory });
});
