import test from 'node:test';
import assert from 'node:assert/strict';
import { playback, watchPlayback, matchSession, timelineEvents } from '../web/playback.mjs';
import { summary, positionMetric, featureFocus } from '../web/overview.mjs';
import { readShare } from '../web/share.mjs';
import { snapshot, watchNetwork, readerMatch, readerReading, readerReadings } from '../web/live-network.mjs';

const session = { source: 'torrent', confirmed: true, player_label: 'Living room TV' };
const core = {
  open_sessions: 1, sessions_visible: true, sessions: [session],
  memory: { used_bytes: 64, active_bytes: 12, budget_bytes: 128, entries: 4 },
};

const plex = {
  position_ms: null, duration_ms: null, state: 'playing', decision: 'directplay', client: 'Plex Web',
  video_codec: 'h264', audio_codec: 'aac', resolution: '1080', viewer_label: 'River_One', torrent_shared: true,
};
const activity = {
  age_ms: 5500, interval_ms: 2000, delivery_bps: 125000, average_bps: 250000,
  buffer_seconds: null, ram_bytes: null, disk_bytes: null, fetch_bytes: null,
};
const matched = { ...session, title: 'Winter Atlas', rate_bps: 500000, plex, activity };
const sample = { ...core, sessions: [matched], swarm: { age_seconds: 45, rate_bps: 999999 } };

const file = { ...plex, state: 'paused', viewer_label: 'Meadow', player_label: 'Tablet',
  position_ms: 65000, duration_ms: 181000, video_decision: 'copy', subtitle_decision: 'burn' };
const combined = {
  confirmed: true, source: 'torrent', title: 'Paper Moons', session_age_seconds: 12, size_bytes: 2000000,
  first_byte_ms: 8, player_offset: 1, last_read_offset: 0, last_read_end: 1, ahead_bytes: 500000,
  activity: { ...activity, buffer_seconds: 2 }, stalls: 1, failed_reads: 0,
  recent_stalls: [{ age_ms: 40, duration_ms: 1000, after_seek: true }],
  file_playback: file, timeline: { ambiguous: true, buffering: false, plex_age_ms: null,
    pending_ms: null, failure_age_ms: null, seek_age_ms: null },
};
const input = (...sessions) => ({ ...core, version: 'dev', uptime_seconds: 100, swarm: null,
  open_sessions: sessions.length, sessions });

test('one paused viewer on a file with multiple opens stays separate from a playing reader', async () => {
  const single = { ...combined, title: 'Winter Atlas', plex, file_playback: undefined, timeline: undefined };
  const sample = input(single, combined);
  const data = playback(sample);
  assert.deepEqual([data.confirmed, data.playing, data.paused], [2, 1, 1]);
  const row = data.rows[1];
  assert.deepEqual(row.file_playback, file);
  assert.equal(row.plex, undefined);
  assert.equal(row.coverageSeconds, null);
  assert.equal(row.activity.delivery_bps, 125000);
  assert.equal(row.excludeHistory, true);
  assert.deepEqual(timelineEvents(row), []);
  const overview = summary(sample);
  const card = overview.features[1];
  assert.deepEqual([card.viewer, card.device, card.state, card.position, card.delivery, card.artwork],
    ['Meadow', 'Tablet', 'paused', 65000, null, null]);
  assert.deepEqual([card.firstByte, card.ahead, card.slowUntil, card.failed], [null, null, null, null]);
  assert.deepEqual(positionMetric(overview.rows[1]), ['Plex time', '1:05 / 3:01']);
  const network = snapshot(sample);
  assert.deepEqual(network.viewers.map(v => v.name), ['River_One', 'Meadow']);
  const viewer = network.viewers[1];
  assert.deepEqual([viewer.combined, viewer.device, viewer.state], [true, 'Tablet', 'paused']);
  for (const key of ['activity', 'delivery', 'torrent', 'slowUntil', 'failed']) assert.ok(!(key in viewer));
  const reader = network.readers[1];
  assert.equal(reader.file_playback.viewer_label, 'Meadow');
  assert.equal(reader.name, null);
  assert.equal(readerReading(reader).coverage, null);
  assert.equal(readerReading(reader).delivery, 125000);
  assert.doesNotMatch(readerReading(reader).evidence.join(' '), /seek/);
  assert.match(readerReading(reader).evidence.join(' '), /Slow file read/);
  const branch = readerReadings(network, 250000)[1];
  assert.equal(branch.delivery, null);
  assert.equal(branch.warning, null);
  for (const id of ['overview', 'playback', 'live-network']) {
    const shared = await readShare(id, new AbortController().signal, async () =>
      Response.json({ ...sample, swarm: { active: 1, peers: 1, age_seconds: 0, rate_bps: 0 } }));
    assert.ok(shared);
    assert.doesNotMatch(JSON.stringify(shared), /River|Meadow|Tablet|Moons/);
  }
});

test('ambiguous opens never restore a webhook device when the file match disappears', () => {
  const stale = { ...combined, player_label: 'Old device', file_playback: undefined };
  const views = sample => [summary(sample), playback(sample), snapshot(sample)];
  for (const view of views(input(stale))) assert.doesNotMatch(JSON.stringify(view), /Old device/);
  for (const view of views(input({ ...stale, timeline: undefined }))) assert.match(JSON.stringify(view), /Old device/);
});

test('file labels and progress fail closed on conflicts or malformed evidence', () => {
  for (const patch of [
    { source: 'usenet' }, { source: 'unknown' }, { confirmed: false }, { plex },
    { file_playback: { ...file, state: 'bad' } }, { file_playback: { ...file, duration_ms: 1 } },
    { timeline: { ...combined.timeline, ambiguous: false } }, { timeline: { ...combined.timeline, seek_age_ms: 5 } },
  ]) {
    const sample = input({ ...combined, ...patch });
    const views = [playback(sample), summary(sample), snapshot(sample)];
    assert.doesNotMatch(JSON.stringify(views), /Meadow|Tablet|River_One/);
    assert.equal(views[1].features[0]?.position ?? null, null);
  }
  const hidden = input({ ...combined, timeline: undefined, file_playback: { ...file,
    viewer_label: 'hidden@example.invalid', player_label: '/private', artwork_key: 'a'.repeat(32) } });
  assert.doesNotMatch(JSON.stringify([playback(hidden), summary(hidden), snapshot(hidden)]), /hidden@|private|a{32}/);
  assert.equal(playback(hidden).paused, 1);
  assert.equal(playback(hidden).rows[0].excludeHistory, true);
  assert.equal(snapshot(hidden).viewers.length, 0);
});

test('Playback estimates combined file coverage only for a valid playing match and fresh reads', () => {
  const playing = { ...combined, file_playback: { ...file, state: 'playing' } };
  const row = (patch, elapsed = 0) => playback(input({ ...playing, ...patch }), elapsed).rows[0];
  const active = row({}, 500);
  assert.equal(active.coverageText, '≈ 2s');
  assert.equal(active.plex, undefined);
  assert.deepEqual(timelineEvents(active), []);
  assert.equal(readerReading(snapshot(input(playing)).readers[0]).coverage, null);
  const quiet = { ...activity, delivery_bps: 0 };
  assert.equal(row({ activity: quiet }, 500).coverageText, '≈ 2s');
  assert.equal(row({ activity: quiet }, 501).coverageText, undefined);
  for (const patch of [
    { file_playback: { ...file, state: 'unknown' } }, { file_playback: null }, { plex },
    { timeline: { ...combined.timeline, ambiguous: false } }, { confirmed: false },
    { activity }, { activity: null }, { activity: { ...quiet, average_bps: 0 } },
    { activity: quiet, ahead_bytes: null, frontier_offset: null, cached_ahead_bytes: 500000 },
    { frontier_offset: 500002 }, { size_bytes: 500000 }, { last_read_end: null },
  ]) assert.equal(row(patch).coverageText ?? '—', '—');
});

test('a playing file match without a viewer label keeps device and state while file delivery expires', () => {
  const sample = input({ ...combined, player_label: 'Old device',
    file_playback: { ...file, state: 'playing', viewer_label: undefined } });
  const playbackData = playback(sample, 501);
  assert.equal(playbackData.playing, 1);
  assert.equal(playbackData.rows[0].player_label, undefined);
  assert.equal(playbackData.rows[0].activity, undefined);
  const card = summary(sample).features[0];
  assert.deepEqual([card.viewer, card.device, card.state], [null, 'Tablet', 'playing']);
  const network = snapshot(sample);
  const [reader] = network.readers;
  assert.equal(readerReading(reader, reader.deliveryUntil).delivery, null);
  assert.equal(readerReading(reader, reader.deliveryUntil).state, 'Playing');
  assert.deepEqual(network.viewers, []);
  assert.deepEqual(network.players, []);
});

test('selection follows a file match only while its scope and viewer stay the same', () => {
  const first = input(combined);
  const card = summary(first).features[0];
  const initial = snapshot(first).readers;
  assert.ok(matchSession(card.target, playback(first)));
  assert.ok(readerMatch(initial[0], initial, snapshot(first).readers));
  for (const patch of [{ file_playback: undefined }, { file_playback: { ...file, viewer_label: 'New' } },
    { file_playback: undefined, plex: file, timeline: undefined }]) {
    const next = input({ ...combined, ...patch });
    assert.equal(matchSession(card.target, playback(next)), null);
    assert.equal(featureFocus(card, 0, summary(next).features), -1);
    assert.equal(readerMatch(initial[0], initial, snapshot(next).readers), null);
  }
});

test('reader selection requires an unambiguous display match across refreshes', () => {
  const one = snapshot({ ...sample, uptime_seconds: 100,
    sessions: [{ ...matched, size_bytes: 555, session_age_seconds: 12 }] }).readers[0];
  const next = { ...one, delivery: 0, state: 'paused' };
  const other = { ...one, name: 'Another' };
  assert.equal(readerMatch(one, [one, other], [other, next]), next);
  assert.equal(readerMatch(one, [one, next], [next]), null);
  assert.equal(readerMatch(one, [one], [next, { ...next }]), null);
  assert.equal(readerMatch(one, [one, next], [one, next]), one);
  for (const patch of [{ name: null }, { title: 'Different' }, { device: null },
    { source: 'usenet' }, { size: 44 }]) {
    assert.equal(readerMatch(one, [one], [{ ...one, ...patch }]), null);
  }
  assert.equal(readerMatch(one, [one], []), null);
});

test('promoted anonymous readers cannot inherit focus from indistinguishable confirmed files', () => {
  const anonymous = { source: 'torrent', confirmed: true, title: 'Winter Atlas', size_bytes: 555 };
  const probe = { ...anonymous, confirmed: false };
  const read = (rows, advance) => snapshot({ ...core, uptime_seconds: 100 + advance, open_sessions: rows.length,
    sessions: rows.map(row => ({ session_age_seconds: 12 + advance, ...row })) }, advance ? 0 : 2000).readers;
  function follow(before, after) {
    const previous = read(before, 0), current = read(after, 2);
    assert.equal(previous.length, 1);
    assert.equal(current.length, 1);
    return readerMatch(previous[0], previous, current);
  }
  for (const duplicate of [[anonymous, probe], [probe, anonymous], [probe, anonymous, probe]]) {
    assert.equal(follow(duplicate, [anonymous]), null);
    assert.equal(follow([anonymous], duplicate), null);
    assert.equal(follow(duplicate, duplicate), null);
  }
  assert.ok(follow([anonymous, { ...probe, size_bytes: 556 }], [anonymous]));
});

test('a reader selection cannot follow an incomplete sample or detectable same-label reopen', () => {
  const read = (core = {}, row = {}, delay = 0) => snapshot({
    ...sample, uptime_seconds: 100, sessions: [{ ...matched, size_bytes: 555, session_age_seconds: 12, ...row }],
    ...core,
  }, delay).readers[0];
  const first = read({}, {}, 2000);
  const next = read({ uptime_seconds: 102 }, { session_age_seconds: 14 });
  const match = (a, b) => readerMatch(a, [a], [b]);
  assert.equal(match(first, next), next);
  for (const bad of [read({ uptime_seconds: 99 }), read({}, { session_age_seconds: 0 }),
    read({ uptime_seconds: 102 }, { session_age_seconds: 12 })]) {
    assert.equal(match(first, bad), null);
  }
  for (const bad of [read({ uptime_seconds: null }),
    read({}, { session_age_seconds: undefined }), read({ open_sessions: 2 }),
    read({}, { title: 'Hidden title' }), read({}, { size_bytes: null }), read({}, {}, 6001)]) {
    assert.equal(match(first, bad), null);
    assert.equal(match(bad, { ...bad }), null);
    // Expiring a rate within the same sample does not change the selected row.
    assert.equal(match(bad, bad), bad);
  }
});

test('reader evidence separates local coverage, current reads and recent trouble', () => {
  const read = ({ ahead_bytes = 0, ...patch } = {}) => snapshot({ ...sample, sessions: [{
    ...matched, size_bytes: 555, last_read_offset: 1, last_read_end: 7, ahead_bytes, failed_reads: 1,
    activity: { ...activity, delivery_bps: 0 },
    recent_stalls: [{ age_ms: 29900, duration_ms: 1500, after_seek: true }],
    ...patch,
  }] }).readers[0];
  const reader = read();
  const evidence = (row, now = 0) => readerReading(row, now).evidence.join(' ');
  assert.match(evidence(reader), /1 failed read since open/);
  assert.match(evidence(reader), /1500 ms after a seek/);
  assert.match(evidence(reader), /No contiguous bytes ahead/);
  assert.match(evidence(reader), /No bytes delivered/);
  assert.doesNotMatch(evidence(read({ ahead_bytes: 1 })), /No contiguous/);
  assert.doesNotMatch(evidence(read({ source: 'usenet' })), /No contiguous/);
  assert.doesNotMatch(evidence(reader, reader.slowUntil), /1500 ms/);
  const stale = evidence(reader, reader.deliveryUntil);
  assert.match(stale, /No fresh delivery sample/);
  assert.doesNotMatch(stale, /No contiguous|No bytes delivered/);
  assert.match(stale, /1 failed read since open/);
});

test('reader widths and details distinguish stale, paused, zero and measured reads', () => {
  const row = { ...matched, size_bytes: 1000000, last_read_offset: 0, last_read_end: 250000, ahead_bytes: 500000, failed_reads: 0, stalls: 1,
    recent_stalls: [{ age_ms: 29900, duration_ms: 1500, after_seek: false }],
    activity: { ...activity, delivery_bps: 0, ram_bytes: 999, disk_bytes: 888, fetch_bytes: 777 } };
  const read = patch => snapshot({ ...sample, sessions: [{ ...row, ...patch }] }, 100).readers[0];
  const reader = read({});
  const fresh = readerReading(reader, reader.deliveryUntil - 1);
  assert.equal(fresh.delivery, 0);
  assert.equal(fresh.coverage, 2);
  assert.equal(fresh.activity.ram_bytes, 999);
  assert.equal(fresh.state, 'Playing');
  assert.equal(readerReading(reader, reader.slowUntil - 1).warning, 'Slow read');
  assert.equal(readerReading(reader, reader.slowUntil).warning, null);
  const stale = readerReading(reader, reader.deliveryUntil);
  assert.equal(stale.delivery, null);
  assert.equal(stale.activity, null);
  assert.equal(stale.coverage, null);
  assert.equal(stale.width, fresh.width);
  assert.equal(readerReading(read({ failed_reads: 1 })).warning, 'Failed read');
  assert.equal(readerReading(read({ plex: undefined })).state, 'Unknown');
  const paused = read({ plex: { ...plex, state: 'paused' }, activity });
  assert.equal(readerReading(paused).state, 'Paused');
  assert.equal(readerReading(paused).delivery, activity.delivery_bps);
  const widths = [125, 125000, 12500000, Number.MAX_SAFE_INTEGER].map(delivery_bps =>
    readerReading(read({ activity: { ...activity, delivery_bps } })).width);
  assert.ok(widths[0] > fresh.width && widths[1] > widths[0] && widths[2] > widths[1] && widths[3] <= 12);
});

test('reader widths use file delivery shares only when fresh measurements account for the total', () => {
  const data = (rates, open_sessions = rates.length) => snapshot({ ...sample, open_sessions,
    sessions: rates.map(delivery_bps => ({ ...matched, activity: delivery_bps === null ? null :
      { ...activity, delivery_bps } })) });
  const widths = (group, total, now = 0) => readerReadings(group, total, now).map(r => r.width);
  assert.deepEqual(widths(data([125000, 0]), 125000), [12, 1.8]);
  assert.deepEqual(widths(data([125000, 375000]), 500000), [5.25, 9.75]);
  const single = data([125000]);
  const absolute = readerReading(single.readers[0], 0).width;
  for (const total of [null, 0, 120000, 130000]) assert.deepEqual(widths(single, total), [absolute]);
  for (const rate of [123750, 124999, 125001, 126250]) assert.deepEqual(widths(data([rate]), 125000), [12]);
  for (const rate of [123749, 126251]) {
    const group = data([rate]);
    assert.deepEqual(widths(group, 125000), [readerReading(group.readers[0], 0).width]);
  }
  const rows = readerReadings(data([125000, 0, 375000]), 500001, 0);
  assert.deepEqual(rows.map(r => r.width), [5.25, 1.8, 9.75]);
  assert.deepEqual(rows.map(r => r.downstream.delivery), [375000, 375000, 0]);
  assert.deepEqual(rows.map(r => r.downstream.width), [9.75, 9.75, 1.8]);
  assert.equal(readerReadings(data([125000, null]), 125000, 0)[0].downstream, undefined);
  assert.deepEqual(widths(data([125000, null]), 125000), [absolute, 1.8]);
  assert.deepEqual(widths(data([125000], 2), 125000), [absolute]);
  assert.deepEqual(widths(single, 125000, single.readers[0].deliveryUntil), [1.8]);
});

test('reader branches use confirmed file delivery even with duplicate or absent names', () => {
  const sessions = [
    { ...matched, plex: { ...plex, player_label: 'iPad' } },
    { ...matched, activity: { ...activity, delivery_bps: 0 } },
    { ...matched, plex: undefined },
    { ...matched, source: 'usenet', plex: { ...plex, viewer_label: undefined } },
    { ...matched, source: 'usenet', plex: undefined, activity: null },
    { ...matched, confirmed: false }, { ...matched, source: 'unknown' },
  ];
  const data = snapshot({ ...sample, open_sessions: 9, sessions }, 500);
  assert.deepEqual(data.readers.map(r => [r.name, r.device, r.delivery]), [
    ['River_One', 'iPad', 125000], ['River_One', 'Living room TV', 0],
    [null, 'Living room TV', 125000], [null, 'Plex Web', 125000], [null, null, null],
  ]);
  assert.equal(data.sessions - data.readers.length, 4);
  assert.equal(snapshot(sample, 501).readers[0].delivery, null);
});

test('reader branches respect visibility, bounded counts and safe device labels', () => {
  for (const patch of [{ sessions_visible: false }, { open_sessions: 0 }, { open_sessions: -1 },
    { sessions: null }, { open_sessions: 65, sessions: Array(65).fill(matched) }]) {
    assert.deepEqual(snapshot({ ...sample, ...patch }).readers, []);
  }
  const unsafe = { ...matched, player_label: 'private/token', plex: {
    ...plex, player_label: 'private/token', viewer_label: 'private/token', client: 'unknown',
  } };
  const data = snapshot({ ...sample, open_sessions: 66, sessions: Array(64).fill(unsafe) });
  assert.equal(data.readers.length, 64);
  assert.ok(data.readers.every(r => r.device === null && r.name === null));
  assert.ok(!JSON.stringify(data).includes('private/token'));
});

test('only screened viewer labels from visible, confirmed Plex matches reach either view', () => {
  function check(input, expected) {
    assert.equal(playback(input).rows[0]?.plex?.viewer_label, expected);
    assert.deepEqual(snapshot(input).viewers.map(row => row.name), expected ? [expected] : []);
  }
  const short = 'fl_' + 'X_-3'.repeat(10) + 'yz';
  for (const viewer_label of [short, 'L’été (2)', 'River_One', '清水', 'é'.repeat(32)]) {
    check({ ...sample, sessions: [{ ...matched, plex: { ...plex, viewer_label } }] }, viewer_label);
  }
  for (const viewer_label of [short + 'A', 'Room' + short + 'ATV',
    undefined, null, false, 1, {}, '', ' ', '___', '123', ' River', 'River ',
    'River\n', 'x'.repeat(24), 'é'.repeat(32) + 'x', 'name@example.invalid', 'user.name', 'TV\u202e',
    'user/host', 'private_token', 'longpasskey', 'MyPassword', 'API_KEY', 'deadbeef', 'TV_192_0_2_1']) {
    const input = { ...sample, sessions: [{ ...matched, plex: { ...plex, viewer_label } }] };
    check(input, undefined);
    assert.equal(playback(input).rows[0].plex.torrent_shared, undefined);
    assert.equal(playback(input).rows[0].plex.state, 'playing');
  }
  for (const patch of [{ confirmed: false }, { source: 'unknown' }, { plex: undefined },
    { plex: { ...plex, state: 'invalid' } }, { plex: { ...plex, duration_ms: 0 } }]) {
    check({ ...sample, sessions: [{ ...matched, ...patch }] }, undefined);
  }
  for (const patch of [{ sessions_visible: false }, { open_sessions: 0 },
    { open_sessions: 65, sessions: Array(65).fill(matched) }]) check({ ...sample, ...patch }, undefined);
});

test('duplicate Plex names stay separate with whole torrent rates and individual latest FUSE delivery', () => {
  const input = { ...sample, open_sessions: 3, sessions: [
    matched, { ...matched, activity: { ...activity, delivery_bps: 0 } }, { ...matched, source: 'usenet' },
  ] };
  const rows = snapshot(input).viewers;
  assert.deepEqual(rows.map(row => [row.name, row.torrent, row.shared, row.delivery]), [
    ['River_One', 500000, true, 125000], ['River_One', 500000, true, 0], ['River_One', null, false, 125000],
  ]);
  assert.deepEqual(playback(input).rows.map(row => row.plex.torrent_shared), [true, true, undefined]);
  const malformed = { ...sample, sessions: [{ ...matched, title: '/private/path',
    plex: { ...plex, torrent_shared: 'true' }, activity: { ...activity, interval_ms: 0 } }] };
  assert.equal(snapshot(malformed).viewers[0].title, 'Hidden title');
  assert.equal(snapshot(malformed).viewers[0].shared, false);
  assert.equal(snapshot(malformed).viewers[0].delivery, null);
});

test('viewer sample ages include request time and expire independently of the Plex label', () => {
  const fresh = snapshot(sample, 500);
  assert.equal(fresh.age, 45);
  assert.equal(fresh.viewers[0].deliveryAge, 6000);
  assert.equal(fresh.viewers[0].delivery, 125000);
  assert.equal(playback(sample, 500).rows[0].activityAge, 6000);
  assert.equal(snapshot(sample, 501).viewers[0].delivery, null);
  assert.equal(snapshot(sample, 999).viewers[0].torrent, 500000);
  const slow = { ...sample, sessions: [{ ...matched, activity: { ...activity, age_ms: 0 } }] };
  const viewer = snapshot(slow, 1000).viewers[0];
  assert.equal(viewer.torrent, null);
  assert.equal(viewer.delivery, 125000);
  assert.equal(viewer.name, 'River_One');
  assert.equal(playback(slow, 1000).rows[0].rate_bps, null);
});

test('both views accept only safe player labels on visible, confirmed torrent sessions', () => {
  for (const player_label of ['L’été (2)', 'é'.repeat(32), 'Living room TV']) {
    const data = { ...core, sessions: [{ ...session, player_label }] };
    assert.equal(playback(data).rows[0].player_label, player_label);
    assert.deepEqual(snapshot(data).players, [player_label]);
  }
  for (const player_label of [undefined, null, false, 1, {}, ['TV'], '', ' ', 'TV\n', 'é'.repeat(32) + 'x',
    'https://example.invalid', 'host.local', '/private/path', '192 0 2 1', '127.0.0.1', '2001:db8::1',
    'prefixdeadbeefsuffix', 'Bearer value', 'API-key', 'tt1234567', '123456789', 'x'.repeat(24),
    'TV [1]', 'TV\u202e', 'secret', 'password', 'paſſword', 'tracker', 'magnet']) {
    const data = { ...core, sessions: [{ ...session, player_label }] };
    assert.equal('player_label' in playback(data).rows[0], false);
    assert.deepEqual(snapshot(data).players, []);
  }
  for (const patch of [{ confirmed: false }, { confirmed: 'yes' }, { source: 'usenet' }, { source: 'unknown' }]) {
    const data = { ...core, sessions: [{ ...session, ...patch }] };
    assert.ok(!playback(data).rows[0]?.player_label);
    assert.deepEqual(snapshot(data).players, []);
  }
  for (const patch of [{ sessions_visible: false }, { sessions_visible: 'true' }, { open_sessions: 0 },
    { open_sessions: 65, sessions: Array(65).fill(session) }, { sessions: null }]) {
    const data = { ...core, ...patch };
    assert.equal(playback(data).rows.length, 0);
    assert.deepEqual(snapshot(data).players, []);
  }
});

test('Readers lists distinct labels without changing the open session count', () => {
  const result = snapshot({ ...core, open_sessions: 4, sessions: [
    session, session, { ...session, player_label: 'Kitchen' },
    { ...session, confirmed: false, player_label: 'Unconfirmed' },
  ] });
  assert.deepEqual(result.players, ['Living room TV', 'Kitchen']);
  assert.equal(result.sessions, 4);
});

for (const watch of [watchPlayback, watchNetwork]) {
  test(watch.name + ' replaces player labels on each sample, failure and hide without extra requests', async t => {
    t.mock.timers.enable({ apis: ['setInterval', 'setTimeout'] });
    const visibility = new EventTarget();
    const controller = new AbortController();
    t.after(() => controller.abort());
    const unlabeled = { ...session, player_label: undefined };
    const samples = [Response.json(sample), Response.json({ ...core, sessions: [unlabeled] }),
      Response.json(sample), new Response(null, { status: 502 }), Response.json(sample)];
    let latest, calls = 0;
    await watch(controller.signal, data => { latest = data; }, visibility, async () => samples[calls++]);
    const labeled = () => JSON.stringify(latest).includes(session.player_label);
    assert.ok(labeled());
    assert.ok(JSON.stringify(latest).includes(plex.viewer_label));
    for (const expected of [false, true, false, true]) {
      t.mock.timers.tick(2000);
      await new Promise(resolve => setImmediate(resolve));
      assert.equal(labeled(), expected);
      assert.equal(JSON.stringify(latest).includes(plex.viewer_label), expected);
    }
    visibility.hidden = true;
    visibility.dispatchEvent(new Event('visibilitychange'));
    assert.equal(labeled(), false);
    assert.equal(JSON.stringify(latest).includes(plex.viewer_label), false);
    controller.abort();
    t.mock.timers.tick(30000);
    assert.equal(calls, 5);
  });
}
