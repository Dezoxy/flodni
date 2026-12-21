import test from 'node:test';
import assert from 'node:assert/strict';
import { snapshot, liveFlow, watchNetwork, keyRates, routeReading } from '../web/live-network.mjs';

const traffic = {
  age_ms: 100, interval_ms: 2000, torrent_bps: 0, usenet_bps: 41,
  delivery_bps: 42, torrent_delivery_bps: 12, usenet_delivery_bps: 30,
  ram_bps: 5, disk_bps: 7, fetch_bps: 0, history: [['private']],
};
const io = { connected_sockets: 5, active_transfers: 0, private: 'private' };
const legacy = {
  swarm: { rate_bps: 1024, age_seconds: 4, peers: 8 },
  open_sessions: 2, memory: { used_bytes: 4096, active_bytes: 256, budget_bytes: 8192, entries: 4 },
  usenet: { enabled: true, ready: true, connections: 8 },
};
const core = { ...legacy, traffic, io };

test('headline rates separate downloads from delivery and respect the optional Usenet branch', () => {
  const rates = (input, elapsed = 0) => keyRates(liveFlow(snapshot(input), elapsed));
  assert.deepEqual(rates(core), [
    ['File delivery', '336 bps'], ['Torrent download', '0 bps'], ['Usenet download', '328 bps'],
  ]);
  assert.deepEqual(rates({ ...core, usenet: { enabled: false } }), [
    ['File delivery', '336 bps'], ['Torrent download', '0 bps'],
  ]);
  assert.deepEqual(rates(core, 5901).map(([, value]) => value), ['—', '—', '—']);
  assert.deepEqual(rates(legacy).map(([, value]) => value), ['—', '8.2 kbps', '—']);
});

test('individual paths use only their own measured bytes and preserve real zeros', () => {
  const data = snapshot(core);
  const flow = liveFlow(data, 0);
  assert.deepEqual(flow.rates, {
    torrent: 0, usenet: 41, delivery: 42, torrentDelivery: 12, usenetDelivery: 30,
    ram: 5, disk: 7, fetch: 0,
  });
  assert.equal(flow.sockets, 5);
  assert.equal(flow.transfers, 0);
  assert.equal(data.limit, 8);
  assert.doesNotMatch(JSON.stringify(data), /private/);
  const noSwarm = liveFlow(snapshot({ ...core, swarm: null }), 0);
  assert.deepEqual(noSwarm.rates, flow.rates);
});

test('active widths add a visible floor to linear shares on separate download and delivery scales', () => {
  const flow = liveFlow(snapshot({ ...core, traffic: { ...traffic, torrent_bps: 100, usenet_bps: 50,
    delivery_bps: 1000, ram_bps: 500, disk_bps: 250, fetch_bps: 1, usenet_delivery_bps: 249 } }), 0);
  assert.equal(routeReading(flow, 'torrent').width, 9);
  assert.equal(routeReading(flow, 'usenet').width, 6);
  assert.equal(routeReading(flow, 'delivery').width, 12);
  assert.deepEqual(routeReading(flow, 'ram'), { width: 7.5, rate: '4.0 kbps', percent: '50%' });
  assert.deepEqual(routeReading(flow, 'disk'), { width: 5.25, rate: '2.0 kbps', percent: '25%' });
  assert.deepEqual(routeReading(flow, 'fetch'), { width: 3.009, rate: '8 bps', percent: '<1%' });
  assert.equal(routeReading(flow, 'usenetDelivery').percent, '25%');
  assert.equal(routeReading({ ...flow, news: false }, 'torrent').width, 12);
});

test('missing rates never inflate known contributions or substitute a different denominator', () => {
  const sample = patch => liveFlow(snapshot({ ...core, traffic: { ...traffic, ...patch } }), 0);
  const partial = sample({ torrent_bps: null, disk_bps: null, fetch_bps: null });
  assert.deepEqual(routeReading(partial, 'usenet'), { width: 3, rate: '328 bps', percent: '—' });
  assert.equal(routeReading(partial, 'ram').percent, '12%');
  assert.equal(routeReading(partial, 'usenetDelivery').percent, '71%');
  assert.equal(routeReading(sample({ delivery_bps: 1000, ram_bps: 999 }), 'ram').percent, '>99%');
  assert.equal(routeReading(sample({ delivery_bps: 1000, ram_bps: 1000 }), 'ram').percent, '100%');
  for (const delivery_bps of [null, 0, 4]) {
    assert.deepEqual(routeReading(sample({ delivery_bps }), 'ram'), { width: 3, rate: '40 bps', percent: '—' });
  }
});

test('idle routes have measured zero rates, while stale, missing and gap samples clear the display', () => {
  const data = snapshot(core);
  assert.deepEqual(routeReading(liveFlow(data, 5900), 'fetch'), { width: 1.8, rate: '0 bps', percent: '0%' });
  const idle = liveFlow(snapshot({ ...core, traffic: { ...traffic, delivery_bps: 0 } }), 0);
  assert.deepEqual(routeReading(idle, 'fetch'), { width: 1.8, rate: '0 bps', percent: '—' });
  for (const flow of [liveFlow(data, 5901), liveFlow(snapshot(legacy), 0, true), liveFlow(snapshot({ ...legacy, io }), 0)]) {
    for (const key of ['torrent', 'usenet', 'delivery', 'ram', 'disk', 'fetch', 'usenetDelivery']) {
      assert.deepEqual(routeReading(flow, key), { width: 1.8, rate: '—', percent: '—' });
    }
  }
});

test('legacy swarm fallback never credits FUSE, cache occupancy, sockets or a configured limit', () => {
  const flow = liveFlow(snapshot(legacy), 0);
  assert.equal(flow.state, 'legacy');
  assert.equal(flow.rates.torrent, 1024);
  for (const key of ['ram', 'disk', 'fetch', 'usenet', 'delivery']) assert.equal(flow.rates[key], null);
  assert.equal(flow.sockets, null);
  assert.equal(flow.transfers, null);
  const missing = liveFlow(snapshot(legacy), 0, true);
  assert.equal(missing.state, 'unavailable');
  assert.equal(missing.rates.torrent, null);
  const gap = liveFlow(snapshot({ ...legacy, io }), 0);
  assert.equal(gap.state, 'unavailable');
  assert.equal(gap.rates.torrent, null);
  assert.equal(gap.sockets, 5);
});

test('traffic and socket freshness expire independently of swarm refresh', () => {
  const data = snapshot(core);
  assert.equal(liveFlow(data, 5900).state, 'fresh');
  const stale = liveFlow(data, 5901);
  assert.equal(stale.state, 'stale');
  assert.ok(Object.values(stale.rates).every(n => n === null));
  assert.equal(stale.sockets, null);
  assert.equal(stale.transfers, null);
  assert.equal(liveFlow(snapshot({ ...legacy, io }), 6001).sockets, null);
  assert.equal(liveFlow(snapshot({ ...core, traffic: { ...traffic, age_ms: 6001 } }), 0).state, 'stale');
});

test('malformed telemetry and unrecognized fields cannot add animated routes or text', () => {
  for (const value of [-1, 0.1, 'private', NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
    const data = snapshot({ ...core, io: { connected_sockets: value, active_transfers: value },
      traffic: { ...traffic, fetch_bps: value } });
    const flow = liveFlow(data, 0);
    assert.equal(flow.rates.fetch, null);
    assert.equal(flow.sockets, null);
    assert.equal(flow.transfers, null);
    assert.doesNotMatch(JSON.stringify(data), /private/);
  }
  for (const patch of [{ interval_ms: 0 }, { interval_ms: 6001 }, { age_ms: -1 }, { age_ms: null }]) {
    const flow = liveFlow(snapshot({ ...core, traffic: { ...traffic, ...patch } }), 0);
    assert.equal(flow.state, 'unavailable');
    assert.ok(Object.values(flow.rates).every(n => n === null));
  }
});

test('a delayed response spends its freshness budget in transit', async t => {
  t.mock.timers.enable({ apis: ['Date', 'setInterval', 'setTimeout'] });
  const controller = new AbortController();
  t.after(() => controller.abort());
  let result;
  await watchNetwork(controller.signal, data => { result = data; }, new EventTarget(), async () => {
    t.mock.timers.tick(5901);
    return Response.json(core);
  });
  assert.equal(liveFlow(result).state, 'stale');
});
