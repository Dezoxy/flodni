import test from 'node:test';
import assert from 'node:assert/strict';
import { view, summary, timeline, rateLabel, watch } from '../web/overview.mjs';

const row = { title: 'The Window S01E07', confirmed: true, source: 'torrent',
  first_byte_ms: 0, player_offset: null, ahead_bytes: 0, size_bytes: 5000 };
const core = { version: 'v2026.12.1', uptime_seconds: 90000, open_sessions: 2,
  sessions_visible: true, sessions: [row, { ...row, confirmed: false }],
  memory: { used_bytes: 123, active_bytes: 42, budget_bytes: 0, entries: 2 },
  swarm: { active: 2, peers: 8, seeders: null, rate_bps: 13900000, age_seconds: 45 } };

test('Overview distinguishes open, confirmed, unavailable and truncated observations', () => {
  assert.deepEqual([view.id, view.group, view.title], ['overview', 'Monitor', 'Overview']);
  const data = summary({ ...core, error: 'private', sessions: [{ ...row, token: 'private' }] });
  assert.equal(JSON.stringify(data).includes('private'), false);
  assert.equal(data.total, 2);
  assert.equal(data.rows.length, 1);
  assert.deepEqual(data.rows[0], row);
  assert.equal(summary(core).rows[1].confirmed, false);
  assert.equal(summary({ ...core, sessions_visible: false, sessions: [] }).rows, null);
  const { sessions, sessions_visible, ...old } = core;
  assert.equal(summary(old).rows, null);
  assert.equal(summary({ ...core, open_sessions: 1 }), null);
  assert.equal(summary({ ...core, sessions: [{ ...row, confirmed: 'false' }] }), null);
  assert.equal(summary({ ...core, version: 'private' }), null);
  assert.equal(summary({ ...core, memory: {} }), null);
});

const plex = { state: 'paused', player_label: 'Study', viewer_label: 'River_One', client: 'Plex Web',
  decision: 'directplay', position_ms: 0, duration_ms: 5000, video_codec: 'hevc', audio_codec: 'aac', resolution: '4k' };

test('featured sessions are limited to two confirmed files and leave the full list intact', () => {
  const sessions = [
    { ...row, confirmed: false, plex }, { ...row, source: 'unknown', plex },
    { ...row, source: 'usenet', plex }, { ...row, title: 'Mountain Pass', player_label: 'Projector' }, row,
  ];
  const data = summary({ ...core, sessions, open_sessions: sessions.length });
  assert.equal(data.rows.length, sessions.length);
  assert.deepEqual(data.features.map(f => [f.title, f.source, f.state, f.viewer, f.device]), [
    [row.title, 'usenet', 'paused', 'River_One', 'Study'],
    ['Mountain Pass', 'torrent', null, null, 'Projector'],
  ]);
  const [first, second] = data.features;
  assert.deepEqual([first.position, first.duration, first.decision, first.codec, first.resolution],
    [0, 5000, 'directplay', 'hevc', '4k']);
  assert.equal(second.position, null);
  assert.deepEqual(summary({ ...core, sessions_visible: false, sessions: [] }).features, []);
  assert.deepEqual(summary({ ...core, sessions: sessions.slice(0, 2) }).features, []);
});

test('featured labels and progress are screened independently of listed file offsets', () => {
  const fixture = { ...row, title: '/private', player_label: '/private', player_offset: 4200,
    plex: { ...plex, viewer_label: 'private@example.invalid', player_label: '/private', raw: 'private' } };
  const [feature] = summary({ ...core, sessions: [fixture] }).features;
  assert.equal(feature.title, 'Hidden title');
  assert.equal(feature.viewer, null);
  assert.equal(feature.device, 'Plex Web');
  assert.doesNotMatch(JSON.stringify(feature), /private/);
  const invalid = { ...fixture, plex: { ...plex, position_ms: 5001 } };
  const [bad] = summary({ ...core, sessions: [invalid] }).features;
  assert.equal(bad.position, null);
  assert.equal(bad.duration, null);
});

test('featured FUSE rates preserve measured zero and expire independently of torrent download', () => {
  const activity = { delivery_bps: 0, age_ms: 5500, interval_ms: 2000, average_bps: 20000,
    buffer_seconds: null, ram_bytes: null, disk_bytes: null, fetch_bytes: null };
  const sessions = [{ ...row, activity, rate_bps: 8000000 }, row];
  const data = summary({ ...core, sessions }, 0.5);
  assert.deepEqual(data.features.map(f => f.delivery), [0, null]);
  assert.equal(summary({ ...core, sessions }, 0.501).features[0].delivery, null);
  assert.equal(summary({ ...core, sessions: [{ ...row, activity: { ...activity, delivery_bps: -1 } }] })
    .features[0].delivery, null);
});

test('swarm expires after 45 seconds independently of memory and sessions', () => {
  assert.equal(summary(core).swarm.seeders, null);
  assert.equal(summary(core, 1).swarm, null);
  assert.equal(summary(core, 1).stale, true);
  assert.equal(summary(core, 1).rows.length, 2);
  assert.equal(summary({ ...core, swarm: null }).stale, false);
  assert.equal(summary({ ...core, swarm: null }).swarm, null);
  assert.equal(summary({ ...core, swarm: { ...core.swarm, rate_bps: -1 } }), null);
  assert.equal(rateLabel(13900000), '111.2 Mbps');
  assert.equal(rateLabel(1), '8 bps');
  assert.equal(rateLabel(0), '0 bps');
  assert.equal(rateLabel(null), '—');
});

test('five-minute timeline keeps true zeros, removes duplicates and never joins gaps', () => {
  const update = timeline();
  assert.deepEqual(update(0, null), []);
  const point = (t, age = 0, rate = 0) => update(t, { age, rate, sampledAt: t - age }, t);
  point(10);
  point(25, 15);
  assert.deepEqual(point(26, 1), [[{ at: 10, rate: 0 }, { at: 25, rate: 0 }]]);
  update(30, null);
  point(40);
  assert.equal(point(70).length, 3);
  assert.equal(point(310)[0][0].at, 10);
  assert.deepEqual(update(371, null), [[{ at: 310, rate: 0 }]]);
  assert.deepEqual(update(611, null), []);
});

test('visible polling aborts a pending call and ignores late replies', async () => {
  const visibility = new EventTarget();
  visibility.hidden = true;
  const controller = new AbortController();
  const calls = [], values = [];
  const request = (url, opts) => new Promise(resolve => calls.push({ url, opts, resolve }));
  await watch(controller.signal, data => values.push(data), visibility, request);
  assert.equal(calls.length, 0);
  visibility.hidden = false;
  visibility.dispatchEvent(new Event('visibilitychange'));
  assert.equal(calls[0].url, '/api/core');
  assert.equal(calls[0].opts.redirect, 'error');
  assert.equal(calls[0].opts.cache, 'no-store');
  visibility.hidden = true;
  visibility.dispatchEvent(new Event('visibilitychange'));
  assert.ok(calls[0].opts.signal.aborted);
  visibility.hidden = false;
  visibility.dispatchEvent(new Event('visibilitychange'));
  controller.abort();
  assert.ok(calls[1].opts.signal.aborted);
  calls.forEach(c => c.resolve(Response.json(core)));
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(values.filter(v => v?.rows).length, 0);
});

test('HTTP errors, invalid responses and exceptions use fixed messages', async () => {
  for (const [request, expected] of [
    [async () => new Response('private', { status: 404 }), /disabled/],
    [async () => new Response('private', { status: 502 }), /unavailable/],
    [async () => Response.json({ error: 'private' }), /Invalid/],
    [async () => { throw Error('private'); }, /unavailable/],
  ]) {
    const controller = new AbortController();
    try {
      const result = await watch(controller.signal, (_, message) => message, new EventTarget(), request);
      assert.match(result, expected);
      assert.doesNotMatch(result, /private/);
    } finally { controller.abort(); }
  }
});

test('expiry between polls clears old swarm figures and abort stops the timer', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'] });
  const controller = new AbortController();
  const values = [];
  await watch(controller.signal, data => values.push(data), new EventTarget(), async () => Response.json(core));
  t.mock.timers.tick(999);
  assert.equal(values.length, 1);
  assert.equal(values[0].swarm.peers, 8);
  t.mock.timers.tick(1);
  assert.equal(values[1].swarm, null);
  assert.equal(values[1].stale, true);
  assert.equal(values[1].rows.length, 2);
  controller.abort();
  t.mock.timers.tick(30000);
  assert.equal(values.length, 2);
});

test('unsafe session labels are hidden without losing the observation', () => {
  const titleOf = title => summary({ ...core, sessions: [{ ...row, title }] }).rows[0].title;
  for (const value of ['/private/sample.mkv', 'https://example.invalid/', 'Episode DEADBEEF',
    'Show token', '127 0 0 1', 'é'.repeat(81), '', null]) {
    assert.equal(titleOf(value), 'Hidden title');
  }
  for (const name of ['River’s Edge S02E03', "River's Edge (2024)", 'é'.repeat(80)]) {
    assert.equal(titleOf(name), name);
  }
});

function observe(update, time, uptime_seconds, age_seconds, delay = 0) {
  const snapshot = summary({ ...core, uptime_seconds, swarm: { ...core.swarm, age_seconds } }, delay);
  return update(time, snapshot.swarm, snapshot.uptime);
}

test('varying delivery time and rounding cannot duplicate a Core observation', () => {
  const update = timeline();
  observe(update, 104, 104, 6, 4);
  const once = [[{ at: 94, rate: 13900000 }]];
  assert.deepEqual(observe(update, 115, 115, 17), once);
  assert.deepEqual(observe(update, 119, 119, 20), once);
  assert.deepEqual(observe(update, 122, 122, 25), once);
  assert.equal(observe(update, 129, 129, 1).length, 2);
});

test('restart separates samples even at the same sampler second', () => {
  const update = timeline();
  observe(update, 100, 6, 5);
  const restarted = observe(update, 115, 2, 1);
  assert.equal(restarted.length, 2);
  assert.equal(restarted[1].length, 1);
  assert.equal(observe(update, 130, 17, 1)[1].length, 2);
});

test('a missed Core interval leaves a gap even when request delay masks it', () => {
  const update = timeline();
  observe(update, 100, 100, 0);
  assert.equal(observe(update, 130, 130, 0, 8).length, 2);
  assert.equal(observe(update, 140, 140, 44, 2).flat().length, 2);
  assert.equal(observe(update, 145, 145, 0).length, 3);
});

test('two-second Core checks skip busy ticks and preserve one point per swarm sample', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'] });
  const c = new AbortController();
  t.after(() => c.abort());
  const calls = [];
  const update = timeline();
  let points;
  const first = watch(c.signal, data => {
    points = update(Date.now() / 1000, data.swarm, data.uptime).flat();
  }, new EventTarget(), () => new Promise(resolve => calls.push(resolve)));
  t.mock.timers.tick(4000);
  assert.equal(calls.length, 1);
  calls[0](Response.json({ ...core, swarm: { ...core.swarm, age_seconds: 0 } }));
  await first;
  t.mock.timers.tick(1999);
  assert.equal(calls.length, 1);
  t.mock.timers.tick(1);
  assert.equal(calls.length, 2);
  calls[1](Response.json({ ...core, uptime_seconds: 90006, swarm: { ...core.swarm, age_seconds: 6 } }));
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(points.length, 1);
});

test('Overview subtracts partial seconds in transit from the swarm lifetime', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'] });
  const c = new AbortController();
  t.after(() => c.abort());
  const seen = [];
  await watch(c.signal, data => seen.push(data), new EventTarget(), async () => {
    t.mock.timers.tick(250);
    return Response.json({ ...core, swarm: { ...core.swarm, age_seconds: 45 } });
  });
  assert.equal(seen[0].swarm.age, 45);
  t.mock.timers.tick(749);
  assert.equal(seen.at(-1).stale, false);
  t.mock.timers.tick(1);
  assert.equal(seen.at(-1).stale, true);
  assert.equal(seen.at(-1).swarm, null);
});
