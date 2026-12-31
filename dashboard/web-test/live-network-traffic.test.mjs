import test from 'node:test';
import assert from 'node:assert/strict';
import { snapshot, liveFlow, watchNetwork, keyRates, routeReading, verifiedReading } from '../web/live-network.mjs';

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
const latest = [100, 2000, 0, 41, 42, 5, 7];
const routes = [100, 2000, 12, 30, 0, 0, 60, 11, 20, 40, 30, 5, 28, 15, 8, 6, 1];
function extended(patch = {}, elapsed = 0) {
  const history = [[4100, 2000, 1, 2, 45, 5, 7], [2100, 2000, 2, 3, 10, 0, 0], latest];
  const route_history = [[4100, 2000, 15, 30, 1, 2, ...routes.slice(6)], null, routes];
  return liveFlow(snapshot({ ...core, traffic: { ...traffic, history, route_history, ...patch } }), elapsed);
}

const diskRoutes = { warmup_bps: 2, rolling_bps: 5, rolling_write_bps: 20 };

test('live disk paths share FUSE delivery while verified SSD saves share the cache work scale', () => {
  const flow = extended({ disk_routes: { ...diskRoutes, private: 'private' } }, 5900);
  assert.equal(flow.rates.disk, 7);
  assert.deepEqual(routeReading(flow, 'warmup'), { width: 3 + 9 * (2 / 42), rate: '16 bps', percent: '5%' });
  assert.deepEqual(routeReading(flow, 'rolling'), { width: 3 + 9 * (5 / 42), rate: '40 bps', percent: '12%' });
  assert.deepEqual(routeReading(flow, 'rollingWrite'), { width: 4.8, rate: '160 bps', percent: '20%' });
  assert.equal(routeReading(flow, 'warmupWrite').width, 4.8);
  assert.equal(routeReading(flow, 'ramFill').percent, '60%');
  assert.deepEqual(flow.history, extended().history);
  assert.doesNotMatch(JSON.stringify(flow), /private/);
  assert.deepEqual(extended({ disk_routes: diskRoutes }, 5901), extended({}, 5901));
});

test('split disk rates survive a history gap, independent rounding and idle intervals', () => {
  const sample = patch => liveFlow(snapshot({ ...core, open_sessions: 0, usenet: { enabled: false },
    traffic: { ...traffic, disk_routes: diskRoutes, ...patch } }), 0);
  const rounded = sample({ disk_bps: 8 });
  assert.equal(rounded.news, false);
  assert.deepEqual(rounded.history, []);
  assert.equal(rounded.rates.warmup, 2);
  assert.equal(rounded.rates.rolling, 5);
  assert.deepEqual(routeReading(rounded, 'rollingWrite'), { width: 3, rate: '160 bps', percent: '—' });
  const idle = sample({ delivery_bps: 0, disk_bps: 0,
    disk_routes: { warmup_bps: 0, rolling_bps: 0, rolling_write_bps: 0 } });
  for (const key of ['warmup', 'rolling', 'rollingWrite']) {
    assert.deepEqual(routeReading(idle, key), { width: 1.8, rate: '0 bps', percent: '—' });
  }
});

test('missing, malformed or inconsistent live disk routes leave aggregate disk and history intact', () => {
  const fallback = extended();
  for (const disk_routes of [null, [], {}, { ...diskRoutes, rolling_bps: 6 }, { ...diskRoutes, warmup_bps: 0 }]) {
    assert.deepEqual(extended({ disk_routes }), fallback);
  }
  for (const field of Object.keys(diskRoutes)) {
    for (const value of [undefined, null, -1, 0.1, 'private', 2 ** 53]) {
      assert.deepEqual(extended({ disk_routes: { ...diskRoutes, [field]: value } }), fallback);
    }
  }
  const zeros = { warmup_bps: 0, rolling_bps: 0, rolling_write_bps: 0 };
  assert.deepEqual(extended({ disk_bps: null, disk_routes: zeros }), extended({ disk_bps: null }));
});

test('aligned route samples keep current cache work, engine demand and successful delivery separate', () => {
  const flow = extended({}, 5900);
  assert.deepEqual(flow.rates, {
    ...liveFlow(snapshot(core), 0).rates, torrentUnknown: 0, ramFill: 60, ramEviction: 11,
    warmupWrite: 20, demand: 40, verified: 30, unobserved: 5, readAhead: 28,
    usenetRam: 15, usenetDisk: 8, usenetNetwork: 6, usenetUnknown: 1,
  });
  assert.deepEqual(routeReading(flow, 'ramFill'), { width: 9.75, rate: '480 bps', percent: '75%' });
  assert.deepEqual(routeReading(flow, 'warmupWrite'), { width: 5.25, rate: '160 bps', percent: '25%' });
  assert.equal(verifiedReading(flow.rates), '240 bps · 75%');
  assert.equal(verifiedReading({ demand: 0, verified: 0, unobserved: 0 }), '0 bps · —');
  assert.equal(verifiedReading({ demand: 10, verified: 0, unobserved: 10 }), '0 bps · —');
  assert.equal(verifiedReading({ demand: 10, verified: 0, unobserved: 9 }), '0 bps · 0%');
});

test('historical windows retain attribution gaps, explicit unknown sources and independent rounding', () => {
  const { history } = extended();
  assert.equal(history.length, 3);
  assert.equal(history[0].rates.torrentUnknown, 2);
  assert.deepEqual(routeReading(history[0], 'torrentUnknown'), { width: 3.4, rate: '16 bps', percent: '4%' });
  assert.equal(history[0].rates.fetch, 1);
  assert.deepEqual(history[1], { age: 2100, interval: 2000,
    rates: { torrent: 2, usenet: 3, delivery: 10, ram: 0, disk: 0 } });
  assert.equal(history[2].rates.fetch, 0);
  const rounded = [100, 2000, 12, 29, 0, 0, ...routes.slice(6, 13), 15, 8, 3, 0];
  const flow = extended({ history: [[100, 2000, 0, 41, 42, 2, 7]], ram_bps: 2,
    usenet_delivery_bps: 29, route_history: [rounded] });
  assert.equal(flow.rates.usenetUnknown, 0);
  assert.equal(flow.rates.torrentUnknown, 0);
});

test('route history accepts 256 bounded intervals and rejects an extra row', () => {
  const history = Array.from({ length: 256 }, (_, i) => latest.with(0, 100 + (255 - i) * 2000));
  const route_history = history.map(([age]) => routes.with(0, age));
  assert.equal(extended({ history, route_history }).history.length, 256);
  history.unshift(latest.with(0, 3599999).with(1, 65999));
  route_history.unshift(null);
  assert.equal(extended({ history, route_history }).history.length, 0);
  assert.equal(extended({ history: [history[0], latest], route_history: [null, routes] }).history.length, 2);
});

test('invalid optional rows clear only route metrics and never reuse older samples', () => {
  const change = (i, n) => routes.with(i, n);
  const invalid = [null, [], [...routes, 0], routes.slice(1), change(0, 99), change(1, 1999),
    change(6, 'private'), change(7, -1), change(8, null), change(9, 2 ** 53), change(10, 36),
    change(11, 11), change(12, 0.1), change(13, 16), change(14, 4), change(5, 1),
    change(2, 13), change(3, 28), change(4, 1)];
  for (const row of invalid) {
    const flow = extended({ history: [latest], route_history: [row] });
    assert.deepEqual(flow.history, []);
    assert.deepEqual(flow.rates, liveFlow(snapshot(core), 0).rates);
    assert.doesNotMatch(JSON.stringify(flow), /private/);
  }
  for (const patch of [{ route_history: undefined }, { route_history: [] }, { route_history: [routes] },
    { torrent_delivery_bps: 13 }, { usenet_delivery_bps: 29 }, { fetch_bps: 1 },
    { history: [latest], route_history: [routes, routes] },
    { history: [latest.with(2, 1)], route_history: [routes] },
    { history: [latest.with(0, 2099), latest], route_history: [null, routes] },
    { history: [latest.with(0, 3600000), latest], route_history: [null, routes] },
    { history: [latest.with(0, 2100).with(1, 66000), latest], route_history: [null, routes] }]) {
    assert.deepEqual(extended(patch).history, []);
  }
  for (const flow of [extended({}, 5901), liveFlow(snapshot(core), 0), liveFlow(snapshot(legacy), 0)]) {
    assert.deepEqual(flow.history, []);
    assert.equal(routeReading(flow, 'ramFill').rate, '—');
    assert.equal(routeReading(flow, 'warmupWrite').rate, '—');
  }
});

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
