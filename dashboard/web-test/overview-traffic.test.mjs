import test from 'node:test';
import assert from 'node:assert/strict';
import { summary, trafficWindow, trafficReading, trafficPath, positionMetric, currentRates } from '../web/overview.mjs';

const base = { version: 'dev', uptime_seconds: 9000, open_sessions: 0,
  memory: { used_bytes: 0, active_bytes: 0, budget_bytes: 100, entries: 0 }, swarm: null };
const latest = [0, 2000, 0, 0, 1250000, 1200000, 50000];
const traffic = { age_ms: 0, interval_ms: 2000, torrent_bps: 0, usenet_bps: 0, delivery_bps: 1250000,
  torrent_delivery_bps: 1250000, usenet_delivery_bps: 0, ram_bps: 1200000, disk_bps: 50000, fetch_bps: 0,
  history: [latest] };
const sample = (patch, elapsed) => summary({ ...base, traffic: { ...traffic, ...patch } }, elapsed).traffic;

test('the overview summary follows the latest interval and clears all rates on expiry', t => {
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const data = sample({ history: [[2000, 1000, 200, 300, 400, 0, 0], latest] });
  assert.deepEqual(currentRates(data), ['10.0 Mbps', '0 bps', '0 bps']);
  t.mock.timers.tick(6000);
  assert.deepEqual(currentRates(data), ['10.0 Mbps', '0 bps', '0 bps']);
  t.mock.timers.tick(1);
  for (const missing of [data, undefined, { state: 'stale' }, { state: 'unavailable' }]) {
    assert.deepEqual(currentRates(missing), ['—', '—', '—']);
  }
});

test('cached delivery is live even with both downloads idle, independent of swarm freshness', t => {
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const result = sample({ raw: 'private' }, 0.125);
  assert.equal(result.state, 'live');
  assert.equal(result.expiresAt, 15876);
  assert.deepEqual(result.rows[0], { start: 2125, end: 125, rates: [1250000, 0, 0] });
  assert.doesNotMatch(JSON.stringify(result), /private/);
  assert.equal(sample({}, 6).state, 'live');
  assert.equal(sample({}, 6.001).state, 'stale');
  assert.equal(sample({}, 6.001).rows, undefined);
  const idle = sample({ delivery_bps: 0, torrent_delivery_bps: 0, ram_bps: 0, disk_bps: 0,
    history: [[0, 2000, 0, 0, 0, 0, 0]] });
  assert.equal(idle.state, 'idle');
  assert.deepEqual(trafficWindow(idle, 300000).average, [0, 0, 0]);
  assert.equal(summary(base).traffic, undefined);
  assert.equal(summary({ ...base, io: {} }).traffic.state, 'unavailable');
});

test('bad traffic stays unavailable without hiding other Core measurements', () => {
  for (const patch of [
    { age_ms: -1 }, { age_ms: 6001 }, { interval_ms: 0 }, { interval_ms: 6001 },
    { fetch_bps: null }, { ram_bps: 0.2 }, { torrent_delivery_bps: 2 ** 53 }, { delivery_bps: 0 },
    { history: [] }, { history: null }, { history: [latest.slice(0, 6)] },
    { history: [[...latest, 'private']] }, { history: [[1999, 1, 0, 0, 0, 0, 0], latest] },
    { history: [[300000, 66000, 0, 0, 0, 0, 0], latest] },
    { history: [[3600000, 60000, 0, 0, 0, 0, 0], latest] },
    { history: [[2000, 3000, 0, 0, -1, 0, 0], latest] },
    { history: [...Array.from({ length: 256 }, (_, i) => [(256 - i) * 2000, 2000, 1, 0, 0, 0, 0]), latest] },
  ]) assert.deepEqual(sample(patch), { state: 'unavailable' });
});

test('range clips intervals, weights observed time, preserves gaps and never invents history', () => {
  const snapshot = sample({ history: [
    [340000, 60000, 30, 0, 0, 0, 0], [299000, 4000, 10, 0, 0, 0, 0],
    [2000, 2000, 0, 15, 0, 0, 0], latest,
  ] });
  const short = trafficWindow(snapshot, 300000);
  assert.equal(short.rows.length, 3);
  assert.equal(short.rows[0].start, 300000);
  assert.deepEqual(short.peak, [1250000, 10, 15]);
  assert.deepEqual(short.average, [500000, 2, 6]);
  assert.equal(short.measured, 5000);
  assert.equal(trafficReading(short.rows, 50000), undefined);
  assert.deepEqual(trafficReading(short.rows, 1000).rates, [1250000, 0, 0]);
  assert.deepEqual(trafficReading(short.rows, 3000).rates, [0, 0, 15]);
  const hour = trafficWindow(snapshot, 3600000);
  assert.equal(hour.rows.length, 4);
  assert.equal(hour.measured, 68000);
  assert.equal(hour.peak[1], 30);
  assert.equal(hour.average[1], 1840000 / 68000);
  for (const path of [trafficPath(short, 0, true), ...[0, 1, 2].map(i => trafficPath(short, i))]) {
    assert.equal(path.match(/M/g).length, 2);
    assert.doesNotMatch(path, /NaN|Infinity/);
  }
  assert.equal(snapshot.rows[1].start, 303000);
});

test('only confirmed Plex observations supply time, file offsets always retain byte units', () => {
  const row = { title: 'Test', source: 'usenet', confirmed: true, first_byte_ms: null,
    ahead_bytes: null, player_offset: 1024, size_bytes: 2048 };
  const metric = patch => positionMetric(summary({ ...base, open_sessions: 1, sessions_visible: true,
    sessions: [{ ...row, ...patch }] }).rows[0]);
  const plex = { position_ms: 61000, duration_ms: 3650000, raw: 'private' };
  assert.deepEqual(metric({ plex }), ['Plex time', '1:01 / 1:00:50']);
  assert.deepEqual(metric({ plex: { position_ms: 0, duration_ms: null } }), ['Plex time', '0:00']);
  for (const bad of [{}, { plex, confirmed: false }, { plex, source: 'unknown' },
    { plex: { ...plex, position_ms: 3650001 } }, { plex: { ...plex, position_ms: 'private' } }]) {
    assert.deepEqual(metric(bad), ['Byte offset', '1.0 KiB']);
  }
});
