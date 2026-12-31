import test from 'node:test';
import assert from 'node:assert/strict';
import {
  view, playback, positions, visibleRows, formatBytes, watchPlayback,
} from '../web/playback.mjs';

const row = {
  source: 'torrent', title: 'Example S01E02', confirmed: true,
  size_bytes: 1000, bytes_served: 2000, first_byte_ms: 0,
  reads: 4, failed_reads: 1, stalls: 2, stalls_after_seek: 1, max_stall_ms: 245,
  session_age_seconds: 45, ahead_bytes: 100, player_offset: 0, pump_offset: 350,
  frontier_offset: 450, last_read_offset: 300, peers: 8, seeders: null, rate_bps: 125000,
};
const core = {
  open_sessions: 3, sessions_visible: true, swarm: { age_seconds: 4 },
  sessions: [row, { ...row, confirmed: false, first_byte_ms: null }],
};

test('viewer registers one Playback view and counts only shown session rows', () => {
  assert.deepEqual([view.id,view.title,view.group,view.icon], ['playback','Playback','Monitor','playback']);
  assert.equal(typeof view.render, 'function');
  const data = playback(core);
  assert.equal(data.total, 3);
  assert.equal(data.rows.length, 2);
  assert.equal(data.confirmed, 1);
  assert.equal(data.unconfirmed, 1);
  assert.equal(data.partial, true);
  assert.deepEqual(visibleRows(data,'all'), [data.rows[0]]);
  assert.deepEqual(visibleRows(data,'all',true), data.rows);
  assert.deepEqual(visibleRows(data,'confirmed'), [data.rows[0]]);
  assert.deepEqual(visibleRows(data,'unconfirmed'), [data.rows[1]]);
  assert.equal(data.rows[0].first_byte_ms, 0);
  assert.equal(data.rows[1].first_byte_ms, null);
  assert.equal(data.rows[0].stalls_after_seek, 1);
  assert.equal(data.rows[0].failed_reads, 1);
});

test('missing, restricted and empty sessions remain distinct', () => {
  for (const [input,state] of [
    [{ open_sessions: 5 },'older'],
    [{ ...core, sessions_visible: false, sessions: [] },'restricted'],
    [{ ...core, open_sessions: 0, sessions: [] },'empty'],
  ]) {
    const data = playback(input);
    assert.equal(data.state,state);
    assert.equal(data.total,input.open_sessions);
    assert.equal(data.confirmed,state==='empty' ? 0 : null);
    assert.equal(data.unconfirmed,state==='empty' ? 0 : null);
  }
  for (const input of [null, {}, { ...core, open_sessions: -1 }, { ...core, open_sessions: 1 },
    { ...core, sessions_visible: false }, { ...core, sessions: [null] },
    { ...core, sessions: [{...row,confirmed:'no'}] }, { ...core, open_sessions: 65, sessions: Array(65).fill(row) }]) {
    assert.equal(playback(input).state,'invalid');
  }
  assert.equal(playback({ ...core, open_sessions: 65, sessions: Array(64).fill(row) }).partial,true);
});

test('the byte ruler uses absolute measured offsets only, including zero and EOF', () => {
  assert.deepEqual(positions(row), [30,35,45]);
  assert.deepEqual(positions({ ...row, bytes_served: 0, ahead_bytes: null }), [30,35,45]);
  assert.deepEqual(positions({ ...row, player_offset: 75, pump_offset: 0, last_read_offset: null, frontier_offset: 1000 }), [null,0,100]);
  assert.deepEqual(positions({ ...row, pump_offset: -1, last_read_offset: 1001, frontier_offset: '1' }), [null,null,null]);
  assert.deepEqual(positions({ ...row, size_bytes: 0 }), [null,null,null]);
  assert.equal(formatBytes(0), '0 B');
  assert.equal(formatBytes(null), '—');
  assert.equal(formatBytes(1048576), '1.0 MiB');
});

test('a cached lower bound never rounds up to an unconfirmed byte count', () => {
  const almostTwo = 2 * 1024 ** 2 - 1;
  assert.equal(formatBytes(almostTwo), '2.0 MiB');
  assert.equal(formatBytes(almostTwo, true), '1.9 MiB');
  assert.equal(formatBytes(almostTwo + 1, true), '2.0 MiB');
  assert.equal(formatBytes(1023, true), '1023 B');
});

test('the pump label and dot require a valid live torrent cursor, independent of the saved offset', () => {
  const display = session => playback({ ...core, sessions: [session] }).rows[0];
  const saved = { ...row, player_offset: 725 };
  const old = { ...saved };
  delete old.pump_offset;
  for (const session of [old, ...[null, -1, 1001, 3.5, '20'].map(pump_offset => ({ ...saved, pump_offset })),
    { ...saved, source: 'usenet' }, { ...saved, source: 'unknown' }]) {
    const item = display(session);
    assert.equal(formatBytes(item.pump_offset), '—');
    assert.deepEqual(positions(item), [30, null, 45]);
  }
  for (const pump_offset of [0, 350, 1000]) {
    const item = display({ ...saved, pump_offset });
    assert.equal(item.pump_offset, pump_offset);
    assert.deepEqual(positions(item), [30, pump_offset / 10, 45]);
  }
});

test('stale or absent swarm clears network metrics independently of session reads', () => {
  for (const swarm of [null, {}, {age_seconds:46}, {age_seconds:-1}]) {
    const [item] = playback({ ...core, swarm }).rows;
    assert.equal(item.rate_bps,null);
    assert.equal(item.peers,null);
    assert.equal(item.reads,4);
  }
  const [fresh] = playback({ ...core, swarm: { age_seconds: 45 } }).rows;
  assert.equal(fresh.rate_bps, 125000);
  assert.equal(fresh.seeders, null);
});

test('raw identifiers, unexpected labels and unsafe titles never reach the display model', () => {
  for (const title of ['<private>', 'A'.repeat(161), 'Private 10.1.2.3', 'A'.repeat(40),
    'Example [abcdef12]', 'tt1234567','/private/path','private_token', 'abc\u202e', 'secret']) {
    const result = playback({ ...core, sessions: [{ ...row, title, source:'private', id:'private', hash:'private' }] });
    assert.equal(result.rows[0].title,'Hidden title');
    assert.doesNotMatch(JSON.stringify(result),/private/i);
  }
  assert.equal(playback({ ...core, sessions: [{ ...row, title: 'L’été S01E03' }] }).rows[0].title,'L’été S01E03');
});

const flush = () => new Promise(resolve => setImmediate(resolve));

function setup(t) {
  t.mock.timers.enable({ apis: ['Date','setInterval','setTimeout'] });
  const doc = new EventTarget();
  doc.hidden = false;
  const controller = new AbortController();
  t.after(() => controller.abort());
  function hidden(value) {
    doc.hidden = value;
    doc.dispatchEvent(new Event('visibilitychange'));
  }
  return { doc, controller, hidden, tick: ms => t.mock.timers.tick(ms) };
}

test('polling cancels on hide and exit, ignoring late responses and clearing prior measurements', async t => {
  const { doc, controller, hidden, tick } = setup(t);
  const seen = [];
  const calls = [];
  const request = (url, options) => new Promise(resolve => calls.push({url,options,resolve}));
  hidden(true);
  await watchPlayback(controller.signal, data => seen.push(data), doc, request);
  tick(60000);
  assert.equal(calls.length, 0);
  hidden(false);
  assert.equal(calls[0].url, '/api/core');
  const options = calls[0].options;
  assert.equal(options.mode, 'same-origin');
  assert.equal(options.credentials, 'same-origin');
  assert.equal(options.cache, 'no-store');
  assert.equal(options.redirect, 'error');
  calls[0].resolve(Response.json(core));
  await flush();
  assert.equal(seen.at(-1).total, 3);
  tick(1999);
  assert.equal(calls.length, 1);
  tick(1);
  assert.equal(calls.length, 2);
  hidden(true);
  assert.ok(calls[1].options.signal.aborted);
  tick(60000);
  assert.equal(calls.length, 2);
  hidden(false);
  calls[1].resolve(Response.json(core));
  await flush();
  assert.equal(seen.at(-1).state,'loading');
  controller.abort();
  assert.ok(calls[2].options.signal.aborted);
  hidden(true);
  hidden(false);
  tick(60000);
  assert.equal(calls.length, 3);
});

test('rates expire between polls, request errors expose no provider data and checks recover', async t => {
  const { doc, controller, tick } = setup(t);
  const seen = [];
  const replies = [Response.json({ ...core, swarm:{age_seconds:45} }),
    new Response('private',{status:404}), new Response('private',{status:401}),
    new Response('private',{status:502}), new Response('private'), Response.json(core)];
  await watchPlayback(controller.signal, data => seen.push(data), doc, async () => replies.shift());
  assert.equal(seen.at(-1).rows[0].peers,8);
  tick(1000);
  assert.equal(seen.at(-1).rows[0].peers,null);
  assert.equal(seen.at(-1).rows[0].reads,4);
  for (const state of ['unconfigured','login','unavailable','invalid','ready']) {
    tick(2000);
    await flush();
    assert.equal(seen.at(-1).state,state);
    assert.doesNotMatch(JSON.stringify(seen.at(-1)),/private/);
  }
});

test('a slow response can arrive stale without losing session reads', async t => {
  const { doc, controller, tick } = setup(t);
  const seen = [];
  await watchPlayback(controller.signal, data => seen.push(data), doc, async () => {
    tick(3000);
    return Response.json({ ...core, swarm: { age_seconds: 45 } });
  });
  assert.equal(seen.at(-1).fresh, false);
  assert.equal(seen.at(-1).rows[0].rate_bps, null);
  assert.equal(seen.at(-1).rows[0].reads, 4);
});

test('expiry subtracts the full response delay including partial seconds', async t => {
  const { doc, controller, tick } = setup(t);
  const seen = [];
  await watchPlayback(controller.signal, data => seen.push(data), doc, async () => {
    tick(3250);
    return Response.json({ ...core, swarm: { age_seconds: 42 } });
  });
  tick(749);
  assert.equal(seen.at(-1).rows[0].peers, 8);
  tick(1);
  assert.equal(seen.at(-1).rows[0].peers, null);
});
