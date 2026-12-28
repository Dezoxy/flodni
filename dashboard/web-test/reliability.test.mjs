import test from 'node:test';
import assert from 'node:assert/strict';
import { readReliability, reliability, duration, retainedIncidents } from '../web/reliability.mjs';

const version = 'v2028.2.0';
const day = ['2028-02-29', version, 6, 1, 1, 2, 2, 1, 4, 3, 4, 3, 810];
const event = ['2028-02-29T04:02Z', version, 'short', 0, 1, 100];
const first = ['2028-02-29T04:03Z', version, 'failed_start', 2, null, null];
const interrupted = ['2028-02-29T04:03Z', version, 'interrupted', 1, 1, 610];
const recovered = ['2028-02-29T04:04Z', version, 'served', 1, 0, 0];
const snapshot = {
  schema: 1, today: '2028-03-01', degraded: false, truncated: false,
  daily: [['2028-02-01', 'dev', 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0], day, ['2028-03-01', version, 6, 0, 0, 4, 2, 0, 4, 0, 0, 0, 0]],
  incidents: [event, event, first, interrupted, recovered],
};
const parse = patch => reliability({ sessions_visible: true, playback_history: { ...snapshot, ...patch },
  sessions: [{ title: 'private' }] });

test('per-release totals keep outcomes, observed days, stalls and incidents separate', () => {
  const data = parse({ truncated: true, degraded: true });
  assert.equal(data.truncated && data.degraded, true);
  assert.equal(data.days, 3);
  assert.deepEqual(data.releases.map(r => [r.release, r.days]), [[version, 2], ['dev', 1]]);
  assert.deepEqual(data.releases[0], { release: version, days: 2, last: '2028-03-01',
    attempts: 12, failedStart: 1, interrupted: 1, served: 6, short: 4, recovered: 1, eligible: 8,
    stalled: 3, failedReads: 4, stalls: 3, stallMs: 810n });
  assert.equal(data.releases[1].eligible, 0);
  assert.deepEqual(data.incidents, [recovered, interrupted, first, event, event]);
  assert.deepEqual(parse({ daily: [], incidents: [] }).releases, []);
  assert.equal(parse({ truncated: true, daily: [day, [day[0], 'v2028.2.1', ...day.slice(2)]] }).days, 1);
});

test('release aggregation keeps cumulative milliseconds exact', () => {
  const rows = [day, ['2028-03-01', ...day.slice(1)]].map(r => [...r.slice(0, -1), Number.MAX_SAFE_INTEGER]);
  assert.equal(parse({ truncated: true, daily: rows, incidents: [] }).releases[0].stallMs, 18014398509481982n);
  assert.equal(duration(0n), '0 ms');
  assert.equal(duration(800n), '800 ms');
  assert.equal(duration(1500n), '1.5 s');
  assert.equal(duration(75000n), '1 min 15 s');
});

test('missing, restricted and invalid observations never expose sessions or private data', () => {
  assert.match(reliability({}).error, /unavailable/i);
  for (const shown of [false, null, 1, 'true', undefined]) {
    const result = reliability({ sessions_visible: shown, playback_history: snapshot });
    assert.ok(result.error);
    assert.equal(result.releases, undefined);
  }
  for (const invalid of [
    { schema: 2 }, { title: 'private' }, { degraded: 1 }, { truncated: null }, { daily: null },
    { today: '2028-02-30' }, { daily: Array(41).fill(day) }, { incidents: Array(33).fill(event) },
    { daily: [day, day] }, { daily: [...snapshot.daily].reverse() }, { incidents: [first, event] },
    { incidents: [event, event, event] }, { incidents: [null] }, { incidents: {} },
    ...[[0, '2028-01-31'], [0, '2028-03-02'], [1, 'dev-private'], [1, 'v2028.2.01'], [1, 'v2028.13.4'],
      [2, 5], [3, -1], [4, false], [7, 3], [8, 7], [9, 4], [10, 2 ** 32], [11, 1], [12, 2 ** 53]]
      .map(([i, value]) => ({ daily: [day.with(i, value)] })),
    ...[[0, '2028-02-29T24:00Z'], [1, 'dev'], [2, 'private'], [3, 1], [4, 0], [5, null], [5, -1]]
      .map(([i, value]) => ({ incidents: [event.with(i, value)] })),
  ]) {
    const result = parse(invalid);
    assert.match(result.error, /unavailable/i);
    assert.doesNotMatch(JSON.stringify(result), /private/);
  }
});

test('one authenticated same-origin read with no persistence, redirects or retry', async () => {
  const controller = new AbortController();
  let calls = 0;
  const result = await readReliability(controller.signal, async (path, opts) => {
    calls++;
    assert.equal(path, '/api/core');
    assert.equal(opts.credentials, 'same-origin');
    assert.equal(opts.mode, 'same-origin');
    assert.equal(opts.cache, 'no-store');
    assert.equal(opts.redirect, 'error');
    assert.ok(opts.signal instanceof AbortSignal);
    return Response.json({ sessions_visible: true, playback_history: snapshot });
  });
  assert.deepEqual(result, parse());
  assert.equal(calls, 1);
  for (const [status, message] of [[401, /sign in/i], [403, /access denied/i], [404, /disabled/i], [502, /unavailable/i]]) {
    const failure = await readReliability(controller.signal, async () => new Response('private', { status }));
    assert.match(failure.error, message);
    assert.doesNotMatch(failure.error, /private/);
  }
  assert.equal(await readReliability(controller.signal, async () => {
    controller.abort();
    return Response.json({ sessions_visible: true, playback_history: snapshot });
  }), null);
  assert.equal(await readReliability(controller.signal, async () => { calls++; }), null);
  assert.equal(calls, 1);
});

test('missing incidents must leave a possible daily remainder even when clipped', () => {
  const starts = ['2028-02-29', version, 2, 2, 0, 0, 0, 0, 0, 0, 2, 0, 0];
  const stalled = ['2028-02-29', version, 2, 0, 0, 0, 2, 0, 2, 2, 0, 3, 300];
  for (const flags of [{ truncated: true }, { degraded: true }]) {
    assert.ok(parse({ ...flags, daily: [starts], incidents: [first] }).error);
    assert.ok(parse({ ...flags, daily: [stalled], incidents: [event, event] }).error);
    assert.ok(parse({ ...flags, daily: [stalled.with(11, 2)], incidents: [event, event] }).error);
  }
  const once = first.with(3, 1);
  assert.ok(parse({ daily: [starts], incidents: [once] }).error);
  assert.equal(parse({ daily: [starts], incidents: [once], truncated: true }).incidents.length, 1);
  assert.equal(parse({ daily: [starts], incidents: [once, once] }).incidents.length, 2);
});

test('the 30-day map combines daily release rows without consuming counts during incident validation', () => {
  const other = [day[0], 'v2028.2.1', 2, 0, 0, 2, 0, 0, 2, 0, 0, 0, 0];
  const data = parse({ daily: [day, other] });
  assert.equal(data.calendar.length, 30);
  assert.deepEqual(data.calendar[0], { day: '2028-02-01', level: 'gap' });
  assert.deepEqual(data.calendar[29], { day: '2028-03-01', level: 'gap' });
  const leap = data.calendar[28];
  assert.equal(leap.day, day[0]);
  assert.equal(leap.level, 'failure');
  assert.deepEqual(leap.releases, [version, 'v2028.2.1']);
  assert.deepEqual([leap.attempts, leap.served, leap.recovered, leap.stalled, leap.eligible, leap.stallMs],
    [8, 4, 1, 3, 6, 810n]);
  assert.equal(data.totals.failedReads, 4);
  assert.equal(data.totals.interrupted, 1);
  assert.equal(data.totals.failedStart, 1);
  assert.equal(data.days, 1);
});

test('outcome levels come from daily evidence even when retained incidents are missing', () => {
  const row = (...values) => [day[0], version, ...values];
  for (const [level, daily] of [
    ['failure', row(1, 0, 1, 0, 0, 0, 0, 0, 1, 0, 0)],
    ['warning', row(1, 0, 0, 1, 0, 1, 0, 0, 1, 0, 0)],
    ['warning', row(1, 0, 0, 0, 1, 0, 1, 1, 0, 1, 1500)],
    ['short', row(1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0)],
    ['served', row(1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0)],
  ]) {
    const data = parse({ daily: [daily], incidents: [], truncated: true });
    assert.equal(data.calendar[28].level, level);
    assert.equal(data.calendar[28].eligible, daily[8]);
    assert.equal(data.totals.attempts, 1);
    assert.equal(data.incidents.length, 0);
  }
  const empty = parse({ daily: [], incidents: [] });
  assert.equal(empty.calendar.filter(entry => entry.level === 'gap').length, 30);
  assert.equal(empty.totals, null);
  assert.equal(parse({ schema: 2 }).calendar, undefined);
});

test('day and release narrow only retained rows in their original newest-first order', () => {
  const other = 'v2028.2.1';
  const today = snapshot.today;
  const counts = [1, 1, 0, 0, 0, 0, 0, 0, 1, 0, 0];
  const late = [day[0] + 'T23:59Z', other, 'failed_start', 1, null, null];
  const midnight = [today + 'T00:00Z', version, 'failed_start', 1, null, null];
  const data = parse({
    daily: [day, [day[0], other, ...counts], [today, version, ...counts]],
    incidents: [...snapshot.incidents, late, midnight],
  });
  const original = structuredClone(data);
  const old = [recovered, interrupted, first, event, event];
  assert.deepEqual(retainedIncidents(data.incidents, day[0]), [late, ...old]);
  assert.deepEqual(retainedIncidents(data.incidents, day[0], version), old);
  assert.deepEqual(retainedIncidents(data.incidents, today, version), [midnight]);
  assert.deepEqual(retainedIncidents(data.incidents, today, other), []);
  assert.deepEqual(retainedIncidents(data.incidents, '', version), [midnight, ...old]);
  assert.deepEqual(retainedIncidents(data.incidents), [midnight, late, ...old]);
  assert.equal(data.calendar[28].attempts, 7);
  assert.equal(data.calendar[29].attempts, 1);
  assert.deepEqual(data, original);
});

test('missing examples never create rows for gaps, clipped history or an empty window', () => {
  const data = parse({ truncated: true, incidents: [first] });
  assert.equal(data.calendar[28].interrupted, 1);
  assert.deepEqual(retainedIncidents(data.incidents, day[0]), [first]);
  assert.deepEqual(retainedIncidents(data.incidents, '2028-02-28'), []);
  assert.deepEqual(retainedIncidents(data.incidents, data.today), []);
  assert.deepEqual(retainedIncidents(parse({ daily: [], incidents: [] }).incidents), []);
});

test('failure timing follows identical minutes through reversal and filtering without inferring recovery', () => {
  const incidents = [null, null, [0, 99, 'early', null], [15800, 15800, 'playback', null], [200, 200, 'after_seek', 0]];
  const timed = (rows, schema = 1) => reliability({ sessions_visible: true, playback_history: snapshot,
    playback_failure_timing: { schema, incidents: rows } });
  assert.deepEqual(retainedIncidents(timed(incidents).incidents, day[0]).map(r => r[6] ?? null), [...incidents].reverse());
  for (const bad of [timed(incidents.slice(1)), timed(incidents, 2), timed(incidents.with(0, [0, 0, 'early', null])),
    timed(incidents.with(3, [0, 0, 'early', 0])), timed(incidents.with(4, [1, 2, 'early', 0])),
    timed(incidents.with(2, [1, 1, 'private', null])), timed(incidents.with(2, [1, 1, 'playback', null]))]) {
    assert.deepEqual(bad.incidents, parse({}).incidents);
  }
});
