import test from 'node:test';
import assert from 'node:assert/strict';
import { playback, visibleRows, watchPlayback } from '../web/playback.mjs';
import { snapshot, readerReading } from '../web/live-network.mjs';

const GiB = 1024 ** 3;
const plex = { state: 'playing', client: 'Plex Web', position_ms: 1000, duration_ms: 3000,
  decision: 'directplay', video_codec: 'hevc', audio_codec: 'aac', resolution: '1080' };
const activity = { age_ms: 100, interval_ms: 2000, average_bps: 1024 ** 2, delivery_bps: 500000,
  ram_bytes: null, disk_bytes: null, fetch_bytes: null, buffer_seconds: 1024 };
const torrent = { source: 'torrent', confirmed: true, size_bytes: 4 * GiB, last_read_offset: 10,
  last_read_end: GiB, ahead_bytes: GiB, pump_offset: 4 * GiB, activity, plex };
const event = age_ms => ({ age_ms, duration_ms: 1000, after_seek: false });
const core = (...sessions) => ({ sessions, open_sessions: sessions.length, sessions_visible: true });

function labels(patch, elapsed = 0) {
  const sample = core({ ...torrent, ...patch });
  const row = playback(sample, elapsed).rows[0];
  const reader = snapshot(sample, elapsed).readers[0];
  return [row.coverageText ?? '—', readerReading(reader).coverageText];
}

test('coverage stops at the first hole, EOF or the 1 GiB scan limit in both views', t => {
  t.mock.timers.enable({ apis: ['Date'] });
  const check = (patch, text, elapsed) => assert.deepEqual(labels(patch, elapsed), [text, text]);
  check({}, '≥ 17m 4s');
  check({ size_bytes: 2 * GiB }, '≈ 17m 4s');
  check({ size_bytes: 2 * GiB + 1 }, '≥ 17m 4s');
  check({ activity: { ...activity, average_bps: 2 * GiB, buffer_seconds: 0 } }, '≥ 500 ms');
  check({ plex: undefined }, '≥ 17m 4s');
  check({ ahead_bytes: 0, activity: { ...activity, buffer_seconds: 0 } }, '0 s');
  check({ ahead_bytes: 1, activity: { ...activity, buffer_seconds: 0 } }, '< 1 s');
  const hole = { ahead_bytes: 17300000, activity: { ...activity, average_bps: 1000000, buffer_seconds: 17 } };
  check(hole, '≈ 17s');
  check({ ...hole, pump_offset: 0 }, '≈ 17s');
  const quiet = { ...activity, delivery_bps: 0, buffer_seconds: null };
  check({ activity: quiet }, '≥ 17m 4s', 5900);
  check({ activity: quiet }, '—', 5901);
  for (const patch of [
    { plex: { ...plex, state: 'paused' } }, { plex: { ...plex, state: 'invalid' } },
    { size_bytes: 2 * GiB - 1 }, { last_read_end: null }, { last_read_end: 9 },
    { frontier_offset: GiB - 1 }, { frontier_offset: 2 * GiB + 1 },
    { last_read_end: 4 * GiB, ahead_bytes: 0, activity: { ...activity, buffer_seconds: 0 } },
    { ahead_bytes: GiB + 1 }, { activity: null }, { activity: { ...quiet, average_bps: 0 } },
    { activity: { ...quiet, average_bps: -1 } }, { source: 'usenet' }, { ahead_bytes: null },
  ]) check(patch, '—');
});

test('both views age slow reads from request start and reject malformed history', t => {
  t.mock.timers.enable({ apis: ['Date'] });
  for (const [recent_stalls, elapsed, want] of [
    [[event(29750)], 250, 'Slow read'], [[event(29750)], 251, null],
    [[event(20), event(10)], 0, null], [[event(20), null], 0, null],
  ]) {
    const sample = core({ ...torrent, recent_stalls });
    assert.equal(playback(sample, elapsed).rows[0].warning ?? null, want);
    assert.equal(readerReading(snapshot(sample, elapsed).readers[0]).warning, want);
  }
});

test('Playback expires individual warnings and swarm data independently through a pending poll', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout', 'setInterval'] });
  const controller = new AbortController();
  t.after(() => controller.abort());
  const seen = [];
  const sample = core({ ...torrent, recent_stalls: [event(29000)] },
    { ...torrent, confirmed: false, recent_stalls: [event(27000)] },
    { ...torrent, failed_reads: 1, recent_stalls: [event(29000)] },
    { ...torrent, recent_stalls: [event(20000)] });
  sample.swarm = { age_seconds: 44 };
  let requests = 0;
  await watchPlayback(controller.signal, data => seen.push(data), new EventTarget(), async () =>
    ++requests === 1 ? Response.json(sample) : new Promise(() => {}));
  function check(ms, count, unconfirmed, fresh) {
    t.mock.timers.tick(ms);
    const data = seen.at(-1);
    assert.equal(data.attention, count);
    assert.equal(data.unconfirmedAttention, unconfirmed);
    assert.equal(data.fresh, fresh);
    assert.equal(visibleRows(data, 'attention').length, count);
    assert.equal(data.rows[2].warning, 'Failed read');
    assert.deepEqual(data.rows[0].recent_stalls, [event(29000)]);
  }
  check(1000, 4, 1, true);
  check(1, 3, 1, true);
  check(999, 3, 1, false);
  check(1000, 3, 1, false);
  check(1, 2, 0, false);
  const updates = seen.length;
  controller.abort();
  t.mock.timers.tick(10000);
  assert.equal(seen.length, updates);
  assert.equal(requests, 2);
});
