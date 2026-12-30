import test from 'node:test';
import assert from 'node:assert/strict';
import { view, cacheSnapshot, fraction, gaugeReading, loadCache, watchCache } from '../web/cache.mjs';

const memory = { used_bytes: 4096, active_bytes: 512, budget_bytes: 8192, entries: 4 };
const volume = { enabled: true, startup_verified: true, used_bytes: null, limit_bytes: 65536,
  reserved_bytes: 1024, refusals: 0 };
const cache = { enabled: true, ready: true, degraded: false, tracked_bytes: 0, limit_bytes: 16384,
  heads: 4, tails: 2, evicted_heads: 3, evicted_tails: 1, unverified_drops: 7, write_queue_drops: 6,
  queued: 1, paused: true, warmed: 8, failed: 2, no_room: 5, volume };

test('Cache separates RAM, disk tracking and unobserved volume use', () => {
  assert.deepEqual([view.id,view.title,view.group,view.icon], ['cache','Cache','Monitor','cache']);
  const result = cacheSnapshot({ memory, cache: { ...cache, detail: 'private' } });
  assert.deepEqual(result, { memory, cache });
  assert.equal(result.cache.volume.used_bytes, null);
  assert.equal(result.cache.tracked_bytes, 0);
  assert.deepEqual(cacheSnapshot({ memory }), { memory });
  const disabled = { ...cache, enabled: false, ready: false, tracked_bytes: null };
  assert.deepEqual(cacheSnapshot({ memory, cache: disabled }), { memory, cache: disabled });
});

test('missing or unsafe fields cannot become cache figures', () => {
  for (const bad of [null, {}, { memory: { ...memory, active_bytes: -1 } },
    { memory, cache: null }, { memory, cache: { ...cache, heads: 'private' } },
    { memory, cache: { ...cache, failed: 0.1 } }, { memory, cache: { ...cache, paused: 1 } },
    { memory, cache: { ...cache, volume: { ...volume, used_bytes: undefined } } },
    { memory, cache: { ...cache, tracked_bytes: 2 ** 53 } }]) {
    assert.equal(cacheSnapshot(bad), null);
  }
});

test('an unknown size or missing denominator has no ratio, overage remains visible', () => {
  assert.equal(fraction(null, 10), null);
  assert.equal(fraction(4, 0), null);
  assert.equal(fraction(0, 10), 0);
  assert.equal(fraction(10, 10), 1);
  assert.equal(fraction(11, 10), 1.1);
});

test('cache bars preserve exact byte totals, distinguish missing data and cap only the bar', () => {
  const measured = gaugeReading(1025, 2048);
  assert.equal(measured.exact, (1025).toLocaleString() + ' of ' + (2048).toLocaleString() + ' bytes');
  assert.equal(measured.value, 1025 / 2048);
  assert.equal(measured.percent, '50%');
  assert.deepEqual(gaugeReading(0, 0), { value: null, percent: '—', exact: '0 bytes' });
  assert.deepEqual(gaugeReading(null, 1024), { value: null, percent: '—', exact: '' });
  assert.equal(gaugeReading(0, 100).percent, '0%');
  assert.equal(gaugeReading(1, 200).percent, '<1%');
  assert.equal(gaugeReading(100, 100).percent, '100%');
  assert.equal(gaugeReading(1001, 1000).percent, '>100%');
  assert.deepEqual(gaugeReading(110, 100), { value: 1, percent: '110%', exact: '110 of 100 bytes' });
  assert.equal(gaugeReading(1000, 100).percent, '>999%');
});

test('one bounded same-origin fetch, cancellation discards late results', async () => {
  const c = new AbortController();
  const calls = [];
  const request = async (path, options) => {
    calls.push({ path, options });
    return Response.json({ memory, cache });
  };
  assert.deepEqual(await loadCache(c.signal, request), { memory, cache });
  assert.equal(calls.length, 1);
  const [{path, options}] = calls;
  assert.equal(path, '/api/core');
  assert.equal(options.credentials, 'same-origin');
  assert.equal(options.mode, 'same-origin');
  assert.equal(options.redirect, 'error');
  assert.equal(options.cache, 'no-store');
  assert.equal(await loadCache(c.signal, async () => {
    c.abort();
    return Response.json({ memory, cache });
  }), undefined);
  assert.ok(options.signal.aborted);
  assert.equal(await loadCache(c.signal, request), undefined);
  assert.equal(calls.length, 1);
});

test('failures expose a fixed explanation and no raw data', async () => {
  for (const [response, pattern] of [
    [new Response('private', { status: 401 }), /sign in/i],
    [new Response('private', { status: 403 }), /access denied/i],
    [new Response('private', { status: 404 }), /configure/i],
    [new Response('private', { status: 502 }), /unavailable/i],
    [Response.json({ memory: 'private' }), /invalid/i], [new Response('private'), /invalid/i],
    [new Error('private'), /unavailable/i], [new DOMException('private','TimeoutError'), /timed out/i],
  ]) {
    const result = await loadCache(new AbortController().signal, async () => {
      if (response instanceof Error) throw response;
      return response;
    });
    assert.match(result.error, pattern);
    assert.doesNotMatch(result.error, /private/);
  }
});

test('Cache defers hidden entry, skips busy ticks and drops cancelled replies', async t => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  const c = new AbortController();
  t.after(() => c.abort());
  const page = new EventTarget();
  function hide(hidden) {
    page.hidden = hidden;
    page.dispatchEvent(new Event('visibilitychange'));
  }
  const calls = [], seen = [];
  const request = (url, opts) => new Promise(resolve => calls.push({ url, opts, resolve }));
  hide(true);
  await watchCache(c.signal, data => seen.push(data), page, request);
  t.mock.timers.tick(10000);
  assert.equal(calls.length, 0);
  hide(false);
  assert.equal(calls[0].url, '/api/core');
  t.mock.timers.tick(4000);
  assert.equal(calls.length, 1);
  calls[0].resolve(Response.json({ memory, cache }));
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(seen.at(-1), { memory, cache });
  t.mock.timers.tick(1999);
  assert.equal(calls.length, 1);
  t.mock.timers.tick(1);
  hide(true);
  assert.ok(calls[1].opts.signal.aborted);
  calls[1].resolve(Response.json({ memory, cache: { ...cache, heads: 99 } }));
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(seen.at(-1)?.cache, undefined);
  hide(false);
  c.abort();
  assert.ok(calls[2].opts.signal.aborted);
  t.mock.timers.tick(10000);
  assert.equal(calls.length, 3);
});

const integrity = { failures: 3, repeats: 2, failures_after_completion: 1, completions_after_failure: 1,
  file_spans: 6, unmapped: 0, fuse_read_overlaps: 1, incomplete_scans: 2, pump_invalidations: 4, ram_chunks_dropped: 11 };
const warmup_outcomes = { timeouts: 1, wake_errors: 2, lost: 3, write_failed: 4, index_mismatch: 5, no_room: 6,
  dropped_queue_full: 7, retries_scheduled: 4, retries_started: 3, retries_exhausted: 2 };
const evidence = { memory, sessions_visible: true, integrity, warmup_outcomes };

test('only visible, screened integrity and warmup evidence reaches Cache independently', () => {
  const snapshot = cacheSnapshot({ ...evidence, integrity: { ...integrity, hash: 'private' },
    warmup_outcomes: { ...warmup_outcomes, path: 'private' } });
  assert.deepEqual(snapshot, { memory, integrity, warmup_outcomes });
  assert.deepEqual(cacheSnapshot({ ...evidence, sessions_visible: false }), { memory });
  assert.deepEqual(cacheSnapshot({ ...evidence, sessions_visible: undefined }), { memory });
  assert.deepEqual(cacheSnapshot({ ...evidence, integrity: undefined }), { memory, warmup_outcomes });
  assert.deepEqual(cacheSnapshot({ ...evidence, warmup_outcomes: undefined }), { memory, integrity });
  for (const bad of [null, undefined, 'private', true, -1, 0.1, 2 ** 53]) {
    assert.deepEqual(cacheSnapshot({ ...evidence, integrity: { ...integrity, incomplete_scans: bad } }),
      { memory, warmup_outcomes });
    assert.deepEqual(cacheSnapshot({ ...evidence, warmup_outcomes: { ...warmup_outcomes, retries_started: bad } }),
      { memory, integrity });
  }
});

test('one piece can cross several file spans and repeated signals need no new reader', () => {
  const zero = obj => Object.fromEntries(Object.keys(obj).map(key => [key, 0]));
  const crossed = { ...zero(integrity), failures: 1, file_spans: 2, pump_invalidations: 4,
    incomplete_scans: 1, completions_after_failure: 1, ram_chunks_dropped: Number.MAX_SAFE_INTEGER };
  const quiet = zero(warmup_outcomes);
  assert.deepEqual(cacheSnapshot({ ...evidence, integrity: crossed, warmup_outcomes: quiet }),
    { memory, integrity: crossed, warmup_outcomes: quiet });
  assert.deepEqual(cacheSnapshot({ ...evidence, integrity: zero(integrity) }).integrity, zero(integrity));
});

test('allocation pressure separates capacity, guard readiness and sampled piece pressure', async () => {
  const { allocationSignals } = await import('../web/cache.mjs');
  const current = { ...cache, paused: false, tracked_bytes: cache.limit_bytes - 1 };
  assert.deepEqual(allocationSignals({ memory, cache: current }), []);
  assert.deepEqual(allocationSignals({ memory: { ...memory, budget_bytes: 0 }, cache: { ...current, tracked_bytes: null } }), []);
  const pressured = { ...current, paused: true, tracked_bytes: cache.limit_bytes, volume: { ...volume, startup_verified: false } };
  const result = allocationSignals({ memory: { ...memory, used_bytes: memory.budget_bytes }, cache: pressured,
    engine_health: { memory: { piece_budget_bytes: 1024, piece_pressure: 1 } } });
  assert.deepEqual(result, ['RAM at budget', 'Warmup at quota', 'Volume guard unverified', 'Warmup paused', 'Piece pressure after trim']);
  assert.deepEqual(allocationSignals({ memory, cache: { ...current, filesystem: { available_bytes: 0 } } }),
    ['No filesystem space available']);
  assert.deepEqual(allocationSignals({ memory, cache: { ...current, ready: false, paused: true } }), ['Warmup cache unavailable']);
});
