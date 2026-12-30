import test from 'node:test';
import assert from 'node:assert/strict';
import { cacheSnapshot, allocationSignals } from '../web/cache.mjs';
import { hitRatio, usenetSnapshot } from '../web/usenet.mjs';

const memory = { used_bytes: 8, active_bytes: 4, budget_bytes: 128, entries: 2 };
const volume = { enabled: true, startup_verified: true, used_bytes: null, limit_bytes: 1200,
  reserved_bytes: 130, refusals: 1 };
const filesystem = { capacity_bytes: 2000, free_bytes: 600, available_bytes: 450, age_seconds: 89 };
const cache = { enabled: true, ready: true, degraded: false, tracked_bytes: 720, limit_bytes: 900,
  heads: 8, tails: 4, evicted_heads: 0, evicted_tails: 0, unverified_drops: 0, write_queue_drops: 0,
  queued: 0, paused: false, warmed: 2, failed: 0, no_room: 0, volume, filesystem };
const usenet = {
  enabled: true, ready: true, degraded: false, connections: 8,
  catalog: { usage_known: true, used_bytes: 20, limit_bytes: 120,
    releases: 2, invalid: 0, locked: 0, unloaded: 0, remnants: 0 },
  window_cache: { enabled: true, ready: true, used_bytes: 50, limit_bytes: 100,
    hits: 60, misses: 40, writes: 4, refusals: 0, evictions: 0, corrupt: 0 },
  window_warmup: { enabled: true, ready: true, inflight: false, paused: false, queued: 0,
    enqueued: 0, dropped: 0, completed: 0, skipped: 0, failed: 0, pauses: 0, canceled: 0,
    fetch_starts: 0, estimated_bytes: 0, fetched_bytes: 0 },
};
const io = {
  torrent_delivery_bytes: 100, ram_bytes: 30, disk_bytes: 20, fetch_bytes: 40, unknown_bytes: 10,
  usenet_bytes: 720, downloaded_articles: 5, usenet_delivery_bytes: 85,
  connected_sockets: 4, active_transfers: 0, usenet_disk_hits: 3, usenet_disk_misses: 1,
  usenet_ram_hits: 0, usenet_ram_misses: 0, usenet_served_bytes: 100, usenet_disk_bytes: 25,
  usenet_ram_bytes: 15, usenet_network_bytes: 30, path: 'private',
};
const traffic = { age_ms: 5000, interval_ms: 2000, usenet_bps: 125000, usenet_delivery_bps: 0,
  torrent_delivery_bps: 52, ram_bps: 25, disk_bps: 10, fetch_bps: 15, history: ['private'] };
const core = { memory, cache, usenet, io, traffic };

test('only a verified, coherent filesystem sample is distinct from the guard and managed quota', () => {
  const snapshot = cacheSnapshot(core, 1000).cache;
  assert.equal(snapshot.volume.used_bytes, null);
  assert.equal(snapshot.tracked_bytes, 720);
  assert.equal(snapshot.filesystem.capacity_bytes, 2000);
  assert.equal(snapshot.filesystem.age_seconds, 90);
  assert.ok(!cacheSnapshot(core, 2000).cache.filesystem);
  for (const patch of [{ available_bytes: 0, free_bytes: 0 }, { free_bytes: 2000, available_bytes: 2000 }]) {
    assert.ok(cacheSnapshot({ memory, cache: { ...cache, filesystem: { ...filesystem, ...patch } } }).cache.filesystem);
  }
  for (const patch of [{ age_seconds: 91 }, { capacity_bytes: 0 }, { available_bytes: 601 },
    { free_bytes: 2001 }, { free_bytes: -1 }, { capacity_bytes: 2 ** 53 }, { available_bytes: '0' }]) {
    const data = cacheSnapshot({ memory, cache: { ...cache, filesystem: { ...filesystem, ...patch } } });
    assert.ok(!data.cache.filesystem);
    assert.equal(data.cache.volume.limit_bytes, 1200);
  }
  for (const patch of [{ enabled: false }, { startup_verified: false }]) {
    assert.ok(!cacheSnapshot({ memory, cache: { ...cache, volume: { ...volume, ...patch } } }).cache.filesystem);
  }
});

test('torrent path attribution persists during a missing cache snapshot, preserving unknown bytes', () => {
  const data = cacheSnapshot({ memory, io, traffic });
  assert.equal(data.io.unknown_bytes, 10);
  assert.equal(data.traffic.fetch_bps, 15);
  assert.equal(data.traffic.torrent_delivery_bps, 52);
  assert.doesNotMatch(JSON.stringify(data), /private|usenet|connected_sockets/);
  const mismatch = cacheSnapshot({ ...core, io: { ...io, fetch_bytes: 401 } });
  assert.ok(!mismatch.io);
  assert.equal(mismatch.cache.tracked_bytes, 720);
});

test('Usenet separates provider, library reads and FUSE, preserving unattributed bytes and baseline sockets', () => {
  const data = usenetSnapshot(core, 1000);
  assert.equal(data.io.unknown_bytes, 30);
  assert.equal(data.io.usenet_delivery_bytes, 85);
  assert.equal(data.io.usenet_served_bytes, 100);
  assert.equal(data.io.usenet_bytes, 720);
  assert.equal(data.traffic.usenet_bps, 125000);
  assert.equal(data.traffic.usenet_delivery_bps, 0);
  assert.equal(data.io.active_transfers, 0);
  assert.equal(data.connections, 8);
  assert.doesNotMatch(JSON.stringify(data), /private|torrent/);
  const baseline = usenetSnapshot({ usenet, io });
  assert.equal(baseline.io.connected_sockets, 4);
  assert.ok(!baseline.traffic);
  const mismatch = usenetSnapshot({ ...core, io: { ...io, usenet_network_bytes: 70 } });
  assert.ok(!mismatch.io);
  assert.equal(mismatch.traffic.usenet_bps, 125000);
  assert.ok(!usenetSnapshot({ ...core, usenet: { ...usenet, ready: false } }).io);
});

test('rates reject stale, missing and malformed observations independently of totals', () => {
  for (const snapshot of [cacheSnapshot, usenetSnapshot]) {
    assert.ok(snapshot(core, 1000).traffic);
    assert.ok(!snapshot(core, 1001).traffic);
    for (const patch of [{ age_ms: -1 }, { age_ms: 6001 }, { interval_ms: 0 }, { interval_ms: 6001 },
      { usenet_bps: 2 ** 53, ram_bps: -1 }]) {
      const result = snapshot({ ...core, traffic: { ...traffic, ...patch } });
      assert.ok(!result.traffic);
      assert.ok(result.io);
    }
    const idle = snapshot({ ...core, traffic: { ...traffic, torrent_delivery_bps: 0,
      ram_bps: 0, disk_bps: 0, fetch_bps: 0, usenet_bps: 0 } });
    assert.ok(idle.traffic);
    assert.ok(!snapshot({ ...core, traffic: undefined }).traffic);
  }
  assert.equal(usenetSnapshot(core, 1001).io.connected_sockets, undefined);
});

test('hit fractions use matching lookups and never turn no observations into a miss', () => {
  assert.equal(hitRatio(3, 1), .75);
  assert.equal(hitRatio(0, 0), null);
  assert.equal(hitRatio(0, 3), 0);
  assert.equal(hitRatio(3, 0), 1);
  assert.equal(hitRatio(Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER), .5);
});

test('playback protection and rolling SSD are read-gated independent numeric summaries', () => {
  const playback_protection = { protected_bytes: 7, additional_bytes: 1, positions: 2,
    protected_evictions: 0, secondary_fills: 2, stops_preserved: 1 };
  const rolling_cache = { enabled: true, ready: true, limit_bytes: 40, file_limit_bytes: 10,
    write_limit_bytes_24h: 160, used_bytes: 33, pending_bytes: 7, written_bytes_24h: 160,
    hit_bytes: 8, misses: 1, saved_bytes: 9, skipped_bytes: 2, errors: 0 };
  const sample = { memory, sessions_visible: true, playback_protection: { ...playback_protection, by_path: 'private' },
    rolling_cache: { ...rolling_cache, path: 'private' } };
  assert.deepEqual(cacheSnapshot(sample), { memory, playback_protection, rolling_cache });
  assert.deepEqual(cacheSnapshot({ ...sample, sessions_visible: false }), { memory });
  const blocked = { ...rolling_cache, writes_blocked: true, written_bytes_24h: 50 };
  const snapshot = cacheSnapshot({ ...sample, rolling_cache: blocked });
  assert.deepEqual(snapshot.rolling_cache, blocked);
  assert.deepEqual(allocationSignals(snapshot), ['Rolling SSD read-only']);
  assert.deepEqual(cacheSnapshot({ ...sample, playback_protection: { ...playback_protection, positions: -1 } }),
    { memory, rolling_cache });
  for (const patch of [{ enabled: false }, { pending_bytes: 8 }, { written_bytes_24h: 161 },
    { writes_blocked: 'private' }, { writes_blocked: true, ready: false }, { writes_blocked: null },
    { file_limit_bytes: 41 }, { hit_bytes: 'private' }, { errors: 2 ** 53 }]) {
    assert.deepEqual(cacheSnapshot({ ...sample, rolling_cache: { ...rolling_cache, ...patch } }),
      { memory, playback_protection });
  }
});
