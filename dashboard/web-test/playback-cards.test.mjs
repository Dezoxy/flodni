import test from 'node:test';
import assert from 'node:assert/strict';
import { bufferSegments, playback, visibleRows, detailGroups } from '../web/playback.mjs';

const activity = {
  age_ms: 100, interval_ms: 2000, delivery_bps: 20, average_bps: 10,
  buffer_seconds: 3, ram_bytes: 0, disk_bytes: 80, fetch_bytes: 20,
};
const plex = {
  position_ms: 0, duration_ms: 3600000, state: 'paused', decision: 'directplay',
  client: 'Plex for Android (TV)', video_codec: 'hevc', audio_codec: 'eac3', resolution: '4k',
  player_label: 'Living room TV',
};
const event = { age_ms: 0, duration_ms: 1000, after_seek: true };
const recent_stalls = [event, { ...event, age_ms: 4500, after_seek: false }];
function row(patch = {}, elapsed = 0) {
  const session = {
    title: 'Winter Atlas', source: 'torrent', confirmed: true, size_bytes: 1000, ahead_bytes: 39,
    activity, plex, recent_stalls, ...patch,
  };
  return playback({ open_sessions: 1, sessions_visible: true, sessions: [session] }, elapsed).rows[0];
}

test('summary counts only reported Plex states in the sample, independently of confirmation and filters', () => {
  const sessions = [
    { source: 'torrent', confirmed: true, plex },
    { source: 'usenet', confirmed: true, plex: { ...plex, state: 'playing' } },
    { source: 'torrent', confirmed: true, plex: { ...plex, state: 'unknown' } },
    { source: 'torrent', confirmed: true, player_label: 'Office' },
    { source: 'torrent', confirmed: false, plex },
  ];
  const data = playback({ open_sessions: 75, sessions_visible: true, sessions });
  assert.equal(visibleRows(data, 'unconfirmed').length, 1);
  assert.deepEqual([data.total, data.confirmed, data.unconfirmed, data.playing, data.paused, data.attention],
    [75, 4, 1, 1, 1, 0]);
  for (const hidden of [{ open_sessions: 1 }, { open_sessions: 1, sessions_visible: false, sessions: [] }]) {
    const result = playback(hidden);
    assert.deepEqual([result.playing, result.paused, result.attention], [null, null, null]);
  }
});

test('attention counts each row once for failed reads or slow reads in the last 30 seconds at sampling', () => {
  const sessions = [
    { failed_reads: 1 }, { recent_stalls: [{ ...event, age_ms: 30000 }], confirmed: false },
    { failed_reads: 2, recent_stalls }, { failed_reads: 0, recent_stalls: [{ ...event, age_ms: 30001 }] },
    { stalls: 5, recent_stalls: [{ ...event, duration_ms: 999 }] }, { failed_reads: '2' },
    { activity: { ...activity, delivery_bps: 0, buffer_seconds: null } },
  ].map(patch => ({ confirmed: true, source: 'torrent', ...patch }));
  const data = playback({ open_sessions: sessions.length, sessions_visible: true, sessions });
  assert.equal(data.attention, 3);
  assert.deepEqual(visibleRows(data, 'attention'), [data.rows[0], data.rows[2], data.rows[1]]);
  assert.equal(visibleRows(data, 'all', true).length, sessions.length);
});

test('All starts with confirmed files and counts warnings in its collapsed group without hiding filter matches', () => {
  const sessions = [
    { confirmed: false, failed_reads: 3, recent_stalls },
    { confirmed: true, failed_reads: 1 },
    { confirmed: false, recent_stalls: [{ ...event, age_ms: 30001 }] },
    { confirmed: true },
    { confirmed: false, recent_stalls },
  ];
  const data = playback({ open_sessions: 9, sessions_visible: true, sessions });
  const [a, b, c, d, e] = data.rows;
  assert.deepEqual([data.unconfirmed, data.unconfirmedAttention], [3, 2]);
  assert.deepEqual(visibleRows(data, 'all'), [b, d]);
  assert.deepEqual(visibleRows(data, 'all', true), [b, d, a, c, e]);
  assert.deepEqual(visibleRows(data, 'confirmed', true), [b, d]);
  assert.deepEqual(visibleRows(data, 'unconfirmed'), [a, c, e]);
  assert.deepEqual(visibleRows(data, 'attention'), [b, a, e]);
  assert.deepEqual(data.rows, [a, b, c, d, e]);
});

test('expanded details follow screened labels across reordering but never transfer to a different or ambiguous row', () => {
  const first = row();
  const next = row({ activity: undefined, plex: { ...plex, state: 'playing', position_ms: 1000 } });
  const other = row({ title: 'Spring Atlas' });
  const previous = detailGroups([first, other]);
  const groups = rows => Array.from(detailGroups(rows, previous).values());
  previous.values().next().value.expanded = true;
  assert.deepEqual(groups([other, next]).map(group => group.expanded), [false, true]);
  for (const patch of [{ title: 'Spring Atlas' }, { source: 'usenet' }, { size_bytes: 500 },
    { plex: { ...plex, player_label: 'Office' } }]) {
    assert.equal(groups([row(patch)])[0].expanded, false);
  }
  const duplicates = detailGroups([first, next], previous);
  assert.equal(duplicates.size, 1);
  const group = duplicates.values().next().value;
  assert.equal(group.expanded, false);
  group.expanded = true;
  assert.equal(detailGroups([next, first], duplicates).values().next().value.expanded, true);
  assert.equal(detailGroups([first], duplicates).values().next().value.expanded, false);
  assert.equal(detailGroups([], previous).size, 0);
});

test('optional delivery, Plex and stall groups are independent and strip unknown properties', () => {
  const rich = row({
    activity: { ...activity, url: 'private' }, plex: { ...plex, ip: 'private' },
    recent_stalls: recent_stalls.map(item => ({ ...item, id: 'private' })),
  });
  assert.deepEqual(rich.activity, activity);
  assert.deepEqual(rich.plex, plex);
  assert.deepEqual(rich.recent_stalls, recent_stalls);
  assert.doesNotMatch(JSON.stringify(rich), /private/);
  const old = row({ activity: undefined, plex: undefined, recent_stalls: undefined });
  assert.equal(old.title, 'Winter Atlas');
  for (const key of ['activity', 'plex', 'recent_stalls']) assert.ok(!old[key]);
});

test('delivery expires with request latency and preserves zero and unknown separately', () => {
  assert.deepEqual(row({}, 5900).activity, activity);
  const stale = row({}, 5901);
  assert.ok(!stale.activity);
  assert.deepEqual(stale.recent_stalls, recent_stalls);
  assert.deepEqual(stale.plex, plex);
  const idle = { ...activity, delivery_bps: 0, average_bps: 0, buffer_seconds: null,
    ram_bytes: null, disk_bytes: null, fetch_bytes: null };
  assert.deepEqual(row({ source: 'usenet', activity: idle }).activity, idle);
  assert.equal(row({ ahead_bytes: 0, activity: { ...activity, buffer_seconds: 0 } }).activity.buffer_seconds, 0);
  assert.ok(!row({ source: 'usenet' }).activity);
  assert.ok(!row({ ahead_bytes: null }).activity);
  for (const bad of [{ age_ms: -1 }, { age_ms: 6001 }, { interval_ms: 0 }, { interval_ms: 6001 },
    { delivery_bps: 0 }, { average_bps: 0 }, { buffer_seconds: 4 }, { disk_bytes: null },
    { ram_bytes: '0' }, { fetch_bytes: 2 ** 53 }]) {
    assert.ok(!row({ activity: { ...activity, ...bad } }).activity);
  }
});

const active = (patch, elapsed) => row({ plex: { ...plex, state: 'playing' },
  last_read_offset: 1, last_read_end: 10, ...patch }, elapsed);

test('torrent coverage uses the recent average between reads without changing the sample', () => {
  const quiet = { ...activity, delivery_bps: 0, buffer_seconds: null };
  const current = active({ activity: quiet }, 5900);
  assert.deepEqual(current.activity, quiet);
  assert.equal(current.coverageSeconds, 3);
  assert.equal(active().coverageSeconds, 3);
  for (const ahead_bytes of [0, 9]) {
    assert.equal(active({ ahead_bytes, activity: quiet }).coverageSeconds, 0);
  }
  assert.equal(active({ activity: quiet }, 5901).coverageSeconds, undefined);
  assert.ok(!active({ activity: { ...quiet, buffer_seconds: 3 } }).activity);
});

test('coverage stays unknown without a torrent, known bytes ahead or a positive average', () => {
  const quiet = { ...activity, delivery_bps: 0, buffer_seconds: null,
    ram_bytes: null, disk_bytes: null, fetch_bytes: null };
  for (const patch of [{ source: 'usenet' }, { source: 'unknown' }, { ahead_bytes: null },
    { activity: { ...quiet, average_bps: 0 } }, { activity: { ...activity, buffer_seconds: null } }]) {
    assert.equal(active({ activity: quiet, ...patch }).coverageSeconds, null);
  }
});

test('only confirmed, known sources accept screened Plex details and valid clock readings', () => {
  assert.deepEqual(row({ source: 'usenet' }).plex, plex);
  for (const patch of [{ confirmed: false }, { source: 'unknown' }]) assert.ok(!row(patch).plex);
  for (const key of ['client','state','decision','audio_codec','video_codec','resolution']) {
    assert.ok(!row({ plex: { ...plex, [key]: 'private' } }).plex);
  }
  for (const patch of [{ position_ms: 3600001 }, { duration_ms: 0 }, { position_ms: -1 },
    { duration_ms: '1000' }, { position_ms: 2 ** 53 }]) {
    assert.ok(!row({ plex: { ...plex, ...patch } }).plex);
  }
  const unknown = { ...plex, position_ms: null, duration_ms: null, decision: 'unknown' };
  assert.deepEqual(row({ plex: unknown }).plex, unknown);
  for (const player_label of ['/private/path', 'deadbeef', 'TV\n', 'x'.repeat(65)]) {
    const screened = row({ plex: { ...plex, player_label } });
    assert.ok(!screened.plex.player_label);
    assert.equal(screened.plex.client, plex.client);
  }
});

test('recent stalls require bounded newest-first measurements with explicit seek attribution', () => {
  assert.equal(row({ recent_stalls: Array(8).fill(event) }).recent_stalls.length, 8);
  for (const bad of [null, [null], Array(9).fill(event), recent_stalls.toReversed(),
    [{ ...event, duration_ms: 999 }], [{ ...event, age_ms: -1 }], [{ ...event, after_seek: 1 }]]) {
    const result = row({ recent_stalls: bad });
    assert.ok(!result.recent_stalls);
    assert.equal(result.activity.average_bps, 10);
  }
});

test('file segments require a measured read end and distinguish verified from additional ahead', () => {
  const offsets = { last_read_offset: 100, last_read_end: 200, frontier_offset: 220 };
  const expected = [
    { kind: 'read', start: 100, end: 200 },
    { kind: 'verified', start: 200, end: 220 },
    { kind: 'ahead', start: 220, end: 239 },
  ];
  assert.deepEqual(bufferSegments(row(offsets)), expected);
  for (const last_read_end of [undefined, null, -1, 99, 1001, '200']) {
    assert.deepEqual(bufferSegments(row({ ...offsets, last_read_end })), []);
  }
  assert.deepEqual(bufferSegments(row({ ...offsets, last_read_offset: null })), []);
  assert.deepEqual(bufferSegments(row({ ...offsets, frontier_offset: null })), [
    expected[0], { kind: 'ahead', start: 200, end: 239 },
  ]);
  assert.deepEqual(bufferSegments(row({ ...offsets, ahead_bytes: null })), expected.slice(0, 2));
  for (const patch of [{ ahead_bytes: 801 }, { frontier_offset: 199 }, { frontier_offset: 240 }]) {
    assert.deepEqual(bufferSegments(row({ ...offsets, ...patch })), [expected[0]]);
  }
  assert.deepEqual(bufferSegments(row({ ...offsets, last_read_end: 1000, frontier_offset: 1000, ahead_bytes: 0 })),
    [{ kind: 'read', start: 100, end: 1000 }]);
});

test('a contiguous RAM and SSD lower bound belongs to the file, never the player timeline or coverage', async () => {
  const { timelineEvents, positions } = await import('../web/playback.mjs');
  const start = 1300 * 1024 ** 2, end = start + 128 * 1024;
  const cached = 32 * 1024 ** 2;
  const session = row({
    size_bytes: 1536 * 1024 ** 2, last_read_offset: start, last_read_end: end, player_offset: 1,
    ahead_bytes: null, frontier_offset: null, cached_ahead_bytes: cached,
    activity: { ...activity, delivery_bps: 0, buffer_seconds: null }, plex: { ...plex, state: 'playing' },
    timeline: { pending_ms: null, seek_age_ms: null, failure_age_ms: null,
      plex_age_ms: 500, buffering: false, ambiguous: false, shared_history: true },
  });
  assert.deepEqual(bufferSegments(session), [
    { kind: 'read', start, end }, { kind: 'cached', start: end, end: end + cached },
  ]);
  assert.deepEqual(positions(session), [1300 / 1536 * 100, null, null]);
  assert.equal(session.ahead_bytes, null);
  assert.equal(session.coverageSeconds, null);
  assert.deepEqual(timelineEvents(session).map(e => e.label), ['Plex reported playing']);
});

test('cached ahead requires a positive bounded torrent read and explicit unknown full measurements', () => {
  const limit = 1024 ** 3;
  const sample = patch => row({ last_read_offset: 0, last_read_end: 200, ahead_bytes: null,
    frontier_offset: null, cached_ahead_bytes: 800, ...patch });
  assert.equal(sample().cached_ahead_bytes, 800);
  assert.equal(sample({ cached_ahead_bytes: 1 }).cached_ahead_bytes, 1);
  assert.equal(sample({ size_bytes: 2 * limit, cached_ahead_bytes: limit }).cached_ahead_bytes, limit);
  for (const patch of [{ source: 'usenet' }, { source: 'other' }, { last_read_offset: 200 }, { last_read_offset: 201 },
    { last_read_offset: null }, { last_read_end: undefined }, { last_read_end: 1001 }, { size_bytes: null },
    { size_bytes: 2 * limit, cached_ahead_bytes: limit + 1 }, { frontier_offset: 200 }, { ahead_bytes: 0 },
    { ahead_bytes: 'unknown' }, { frontier_offset: undefined }, { ahead_bytes: undefined },
    ...[undefined, null, 0, -1, 0.1, '1', 801, 2 ** 53].map(cached_ahead_bytes => ({ cached_ahead_bytes }))]) {
    const result = sample(patch);
    assert.equal(result.cached_ahead_bytes, undefined);
    assert.ok(!bufferSegments(result).some(segment => segment.kind === 'cached'));
  }
});

test('handoff follows a unique row after reordering and drops stale or conflicting matches', async t => {
  const { summary } = await import('../web/overview.mjs');
  const { matchSession } = await import('../web/playback.mjs');
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const first = { title: 'Winter Atlas', confirmed: true, source: 'torrent', first_byte_ms: 0,
    player_offset: null, ahead_bytes: 0, size_bytes: 5000, session_age_seconds: 24, plex };
  const other = { ...first, title: 'Moon' };
  const core = { version: 'dev', uptime_seconds: 300, open_sessions: 2, sessions_visible: true,
    sessions: [first, other], memory: { used_bytes: 12, active_bytes: 4, budget_bytes: 50, entries: 2 }, swarm: null };
  const target = summary(core).features[0].target;
  const next = playback({ ...core, sessions: [other, { ...first, reads: 800, rate_bps: 0,
    plex: { ...plex, video_decision: 'transcode', speed: 0, throttled: false } }] });
  assert.equal(matchSession(target, next), next.rows[1]);
  for (const patch of [{ confirmed: false }, { source: 'usenet' }, { size_bytes: 0 }, { session_age_seconds: 1 },
    { plex: { ...plex, player_label: 'Office' } }, { plex: { ...plex, viewer_label: 'River' } }]) {
    assert.equal(matchSession(target, playback({ ...core, sessions: [{ ...first, ...patch }, other] })), null);
  }
  assert.equal(matchSession(target, playback({ ...core, sessions: [first, first] })), null);
  assert.equal(matchSession(target, playback({ ...core, sessions: [first] })), null);
  t.mock.timers.tick(6001);
  assert.equal(matchSession(target, next), null);
});

test('a same-file open at age zero cannot survive a Core restart or missing uptime', async () => {
  const { summary } = await import('../web/overview.mjs');
  const { matchSession } = await import('../web/playback.mjs');
  const first = { title: 'Winter Atlas', confirmed: true, source: 'torrent', first_byte_ms: 0,
    player_offset: null, ahead_bytes: 0, size_bytes: 5000, session_age_seconds: 0, plex };
  const core = { version: 'dev', uptime_seconds: 7200, open_sessions: 1, sessions_visible: true,
    sessions: [first], memory: { used_bytes: 12, active_bytes: 4, budget_bytes: 50, entries: 2 }, swarm: null };
  const target = summary(core).features[0].target;
  assert.ok(matchSession(target, playback(core)));
  for (const uptime_seconds of [1, 7199, undefined, -1, null]) {
    assert.equal(matchSession(target, playback({ ...core, uptime_seconds })), null);
  }
});

test('file age must advance with Core uptime within one second of rounding', async t => {
  const { continuesSession } = await import('../web/app.mjs');
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const start = { key: 'sample', age: 0, uptime: 100, sampledAt: Date.now(), receivedAt: Date.now() };
  t.mock.timers.tick(4000);
  const follows = (age, uptime) => continuesSession(start, { ...start, age, uptime, sampledAt: Date.now(), receivedAt: Date.now() });
  assert.equal(follows(0, 104), false);
  assert.equal(follows(2, 104), false);
  assert.equal(follows(3, 104), true);
  assert.equal(follows(4, 104), true);
  assert.equal(follows(5, 104), true);
  assert.equal(follows(5, 103), false);
});

test('two quick snapshots cannot retain a newly reopened file when both clocks repeat', async t => {
  const { summary, featureFocus } = await import('../web/overview.mjs');
  const { matchSession } = await import('../web/playback.mjs');
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const session = { title: 'Winter Atlas', confirmed: true, source: 'torrent', first_byte_ms: 0,
    player_offset: null, ahead_bytes: 0, size_bytes: 5000, session_age_seconds: 0, plex };
  const core = { version: 'dev', uptime_seconds: 1, open_sessions: 1, sessions_visible: true,
    sessions: [session], memory: { used_bytes: 12, active_bytes: 4, budget_bytes: 50, entries: 2 }, swarm: null };
  const [before] = summary(core, .02).features;
  t.mock.timers.tick(4000);
  assert.equal(matchSession(before.target, playback(core, 20)), null);
  assert.equal(featureFocus(before, 0, summary(core, .02).features), -1);
  // A slow second request may have sampled immediately after the first.
  assert.ok(matchSession(before.target, playback(core, 3900)));
  const progressed = { ...core, uptime_seconds: 5, sessions: [{ ...session, session_age_seconds: 4 }] };
  assert.ok(matchSession(before.target, playback(progressed, 20)));
  assert.equal(featureFocus(before, 0, summary(progressed, .02).features), 0);
});

test('only the gap outside the two requests imposes a minimum clock advance', async t => {
  const { continuesSession } = await import('../web/app.mjs');
  t.mock.timers.enable({ apis: ['Date'], now: 10000 });
  const previous = { key: 'sample', age: 0, uptime: 1, sampledAt: 5000, receivedAt: 8500 };
  const follows = (sampledAt, age, uptime) => continuesSession(previous,
    { key: 'sample', age, uptime, sampledAt, receivedAt: Date.now() });
  assert.equal(follows(8500, 0, 1), true);
  assert.equal(follows(9500, 0, 1), true);
  assert.equal(follows(9501, 0, 1), false);
  assert.equal(follows(9501, 1, 1), false);
  assert.equal(follows(9501, 0, 2), false);
  assert.equal(follows(9501, 1, 2), true);
  assert.equal(follows(9501, 5, 6), true);
  assert.equal(follows(9501, 7, 8), false);
});

test('Plex stream decisions use only reported fields on a confirmed match', () => {
  const conversion = { video_decision: 'copy', audio_decision: 'transcode',
    subtitle_decision: 'burn', speed: 1.25, throttled: false };
  const full = { ...plex, decision: 'transcode', ...conversion };
  assert.deepEqual(row({ plex: { ...full, track: 'private' } }).plex, full);
  const paused = { ...full, speed: 0, throttled: true };
  assert.deepEqual(row({ source: 'usenet', plex: paused }).plex, paused);
  assert.deepEqual(row({ plex }).plex, plex);
  for (const patch of [{ confirmed: false }, { source: 'unknown' }]) {
    assert.equal(row({ ...patch, plex: full }).plex, undefined);
  }
  for (const invalid of [null, 1, 'true', [], {}, 'private', 'burn']) {
    assert.deepEqual(row({ plex: { ...plex, video_decision: invalid, audio_decision: invalid,
      subtitle_decision: [invalid], throttled: invalid, speed: '1' } }).plex, plex);
  }
  for (const speed of [null, NaN, Infinity, -1, 1001, {}, true]) {
    assert.deepEqual(row({ plex: { ...plex, speed, throttled: false } }).plex, { ...plex, throttled: false });
  }
});

test('different conversions stay on their own rows and never identify a viewer', () => {
  const first = { source: 'torrent', confirmed: true, title: 'Winter Atlas', size_bytes: 1000,
    plex: { ...plex, viewer_label: 'River', video_decision: 'copy', speed: 1000 } };
  const second = { ...first, plex: { ...plex, viewer_label: 'North', video_decision: 'transcode', throttled: true } };
  const sessions = [first, second];
  const rows = playback({ open_sessions: 2, sessions_visible: true, sessions }).rows;
  assert.equal(detailGroups(rows).size, 1);
  assert.deepEqual(rows.map(row => row.plex), [first.plex, second.plex]);
  assert.equal(playback({ open_sessions: 2, sessions_visible: false, sessions: [] }).rows.length, 0);
});

test('one refresh orders player reports against read evidence without inferring buffering or carrying it forward', async () => {
  const { timelineEvents } = await import('../web/playback.mjs');
  const timeline = { pending_ms: 2100, seek_age_ms: 8000, failure_age_ms: 0,
    plex_age_ms: 1000, buffering: true, ambiguous: false };
  const sample = row({ timeline, failed_reads: 1, plex: { ...plex, state: 'unknown' } });
  const events = timelineEvents(sample);
  assert.deepEqual(events.map(e => e.age), [8000, 4500, 2100, 1000, 0, 0, 0]);
  assert.match(events[3].label, /Plex.*buffering/);
  assert.match(events[6].label, /available ahead/);
  assert.doesNotMatch(JSON.stringify(timelineEvents(row())), /buffering/i);
  assert.equal(row({ timeline: { ...timeline, pending_ms: -1 } }).timeline, undefined);
  assert.equal(row({ timeline, confirmed: false }).timeline, undefined);
  assert.equal(row({ timeline }).timeline, undefined);
  const local = { ...timeline, buffering: false, plex_age_ms: null, failure_age_ms: null };
  assert.equal(row({ timeline: local, source: 'usenet', plex: undefined }).timeline.pending_ms, 2100);
  assert.equal(row({ timeline: local, source: 'unknown' }).timeline, undefined);
  assert.equal(row({ timeline: local }, 6001).timeline, undefined);
});

test('ambiguous and shared histories never attribute previous read events to the player', async () => {
  const { timelineEvents } = await import('../web/playback.mjs');
  const timeline = { pending_ms: null, seek_age_ms: null, failure_age_ms: null,
    plex_age_ms: null, buffering: false, ambiguous: true };
  const duplicate = row({ timeline, plex: undefined });
  assert.equal(duplicate.timeline.ambiguous, true);
  assert.deepEqual(timelineEvents(duplicate), []);
  assert.equal(row({ timeline: { ...timeline, pending_ms: 0 }, plex: undefined }).timeline, undefined);
  const shared = { ...timeline, ambiguous: false, shared_history: true, pending_ms: 60000, plex_age_ms: 9000 };
  assert.deepEqual(timelineEvents(row({ timeline: shared }, 999)).map(event => event.label),
    ['Oldest pending read began', 'Plex reported paused']);
  assert.equal(row({ timeline: shared }, 1000).timeline, undefined);
  assert.equal(row({ timeline: shared, source: 'usenet' }).timeline, undefined);
});

test('a checked torrent read can fail without a swarm failure, while Usenet requires a failed demand', async () => {
  const { timelineEvents } = await import('../web/playback.mjs');
  const timeline = { pending_ms: null, seek_age_ms: null, failure_age_ms: 0,
    plex_age_ms: null, buffering: false, ambiguous: false };
  const sample = { timeline, failed_reads: 0, plex: undefined };
  assert.equal(timelineEvents(row(sample)).find(e => e.kind === 'failure')?.age, 0);
  assert.equal(row(sample).warning, 'Slow read');
  assert.equal(row({ ...sample, source: 'usenet' }).timeline, undefined);
  assert.equal(row({ ...sample, source: 'usenet', failed_reads: 1 }).timeline.failure_age_ms, 0);
});

test('valid exclusions outlive stale player and local timing without preserving live values', async () => {
  const { timelineEvents } = await import('../web/playback.mjs');
  const timeline = { pending_ms: 10, seek_age_ms: null, failure_age_ms: null,
    plex_age_ms: 9000, buffering: false, ambiguous: false, shared_history: true };
  const shared = { timeline, plex: { ...plex, state: 'playing' }, last_read_offset: 1, last_read_end: 10 };
  const expired = row(shared, 1000);
  assert.equal(expired.coverageSeconds, 3);
  assert.equal(expired.timeline, undefined);
  assert.equal(expired.excludeHistory, true);
  assert.deepEqual(timelineEvents(expired), []);
  const ambiguous = { ...timeline, pending_ms: null, shared_history: undefined, ambiguous: true, plex_age_ms: null };
  const delayed = row({ timeline: ambiguous, plex: undefined }, 6001);
  assert.equal(delayed.excludeHistory, true);
  assert.equal(delayed.timeline, undefined);
  assert.equal(delayed.activity, undefined);
  for (const invalid of [{ pending_ms: -1 }, { shared_history: 1 }, { plex_age_ms: 10000 }, { ambiguous: true }]) {
    const bad = row({ ...shared, timeline: { ...timeline, ...invalid } }, 1000);
    assert.equal(bad.excludeHistory, undefined);
    assert.equal(bad.timeline, undefined);
  }
  assert.equal(row().excludeHistory, undefined);
});
