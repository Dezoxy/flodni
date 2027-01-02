const assert = require('node:assert/strict');
const { execFileSync, spawn } = require('node:child_process');
const { randomBytes } = require('node:crypto');
const { once } = require('node:events');
const fs = require('node:fs');
const http = require('node:http');
const https = require('node:https');
const os = require('node:os');
const path = require('node:path');
const { setTimeout: delay } = require('node:timers/promises');

const host = '127.0.0.1';
const marker = 'nonexportcanary';
const hash = 'ab1234cd' + '0'.repeat(24) + 'ef4321ba';
const MiB = 1024 ** 2, GiB = 1024 ** 3;
const session = {
  source: 'torrent', confirmed: true, title: 'Winter Atlas S01E02', size_bytes: 8 * GiB,
  bytes_served: 2 * GiB, reads: 8212, failed_reads: 1, stalls: 4, stalls_after_seek: 1,
  max_stall_ms: 115, first_byte_ms: 79, session_age_seconds: 974, last_read_offset: 2047 * MiB,
  player_offset: 2 * GiB, pump_offset: 4 * GiB, ahead_bytes: GiB, frontier_offset: 3 * GiB,
  peers: 32, seeders: 6, rate_bps: 7280000, internal: marker,
};
const history = {
  schema: 1, today: '2027-01-02', degraded: false, truncated: false,
  daily: [
    ['2026-12-04', 'dev', 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0],
    ['2026-12-20', 'v2026.12.29', 10, 0, 1, 7, 2, 0, 5, 1, 1, 1, 1600],
    ['2026-12-31', 'v2026.12.29', 6, 0, 0, 6, 0, 0, 6, 0, 0, 0, 0],
    ['2027-01-02', 'v2027.1.1', 8, 1, 0, 6, 1, 1, 7, 2, 2, 2, 3000],
  ],
  incidents: [
    ['2026-12-20T05:30Z', 'v2026.12.29', 'interrupted', 1, 1, 1600],
    ['2027-01-02T03:01Z', 'v2027.1.1', 'served', 0, 1, 1500],
    ['2027-01-02T03:01Z', 'v2027.1.1', 'served', 0, 1, 1500],
    ['2027-01-02T03:22Z', 'v2027.1.1', 'failed_start', 1, null, null],
    ['2027-01-02T04:14Z', 'v2027.1.1', 'served', 1, 0, 0],
  ],
};
const core = {
  playback_history: history,
  playback_failure_timing: { schema: 1, incidents: [
    [18000, 18000, 'playback', null], null, null, [0, 0, 'early', null], [22000, 22000, 'after_seek', 0],
  ] },
  version: 'core-v2026.12.29', uptime_seconds: 8412, open_sessions: 2, sessions_visible: true,
  sessions: [session, { ...session, confirmed: false, title: '/' + marker, first_byte_ms: null,
    player_offset: null, pump_offset: undefined, frontier_offset: null, ahead_bytes: null, last_read_offset: null,
    bytes_served: 0, reads: 0, failed_reads: 0, stalls: 0, stalls_after_seek: 0, max_stall_ms: 0,
    session_age_seconds: 1, peers: 8, rate_bps: 0, seeders: null }],
  memory: { used_bytes: 1812 * MiB, budget_bytes: 4 * GiB, active_bytes: 920 * MiB, entries: 123 },
  swarm: { active: 2, peers: 40, seeders: null, rate_bps: session.rate_bps, age_seconds: 3 },
  cache: {
    enabled: true, ready: true, degraded: false, tracked_bytes: 172 * GiB, limit_bytes: 256 * GiB,
    heads: 815, tails: 743, evicted_heads: 42, evicted_tails: 21, unverified_drops: 1,
    write_queue_drops: 3, queued: 2, paused: true, warmed: 48, failed: 1, no_room: 2,
    volume: { enabled: true, startup_verified: true, used_bytes: null, limit_bytes: 360 * GiB,
      reserved_bytes: 128 * MiB, refusals: 0 }, private: marker,
  },
  usenet: {
    enabled: true, ready: true, degraded: false, connections: 8, private: marker,
    catalog: { usage_known: true, used_bytes: 53 * MiB, limit_bytes: 128 * MiB, releases: 76,
      invalid: 0, locked: 0, unloaded: 0, remnants: 0 },
    window_cache: { enabled: true, ready: true, used_bytes: 720 * MiB, limit_bytes: GiB,
      hits: 4195, misses: 211, writes: 327, refusals: 1, evictions: 99, corrupt: 0 },
    window_warmup: { enabled: true, ready: true, inflight: true, queued: 2, paused: true,
      enqueued: 37, dropped: 1, completed: 29, skipped: 3, failed: 1, pauses: 2, canceled: 1,
      fetch_starts: 181, estimated_bytes: 780 * MiB, fetched_bytes: 743 * MiB },
  },
};

// Match each base window, leaving a gap in attribution four seconds back.
function routeHistory(history, fetch, unknown) {
  return history.map(([age, interval, torrent, , total, ram, disk], index) => {
    const back = history.length - 1 - index;
    if (back === 2) return null;
    const other = total - ram - disk;
    const engine = back ? Math.floor(other / 4) : fetch;
    const unattributed = back ? Math.floor(other / 20) : unknown;
    const news = other - engine - unattributed;
    return [age, interval, total - news, news, engine, unattributed,
      Math.floor(torrent * 1.5), 250000, 500000, 1000000, 750000, 125000, 1750000,
      Math.floor(news / 2), Math.floor(news / 4), Math.floor(news / 5), Math.floor(news / 20)];
  });
}

// Exercise Core's optional groups through the same authenticated source and
// Go projection as the older summary. Extra fields must stop at the proxy.
function engineSample(mode) {
  const wait = { waiters: 2, acquired_total: 11, cancelled_total: 3, timeout_total: 1, wait_ms_total: 750 };
  const history = [
    [3400000, null, 2, 384 * MiB, 0, null, null],
    [3340000, 60000, 2, 0, 1, 2, 1],
    [3280000, 60000, null, null, null, 0, 1],
    [130000, null, 0, null, 0, null, null],
    [70000, 60000, 3, GiB, 0, 0, 0],
    [10000, 60000, 3, 32 * MiB, 1, 3, 2],
  ];
  return {
    age_ms: mode === 'stale' ? 45001 : 5000,
    memory: { readahead_payload_bytes: 1812 * MiB, readahead_active_bytes: 920 * MiB,
      readahead_buffer_bytes: 2 * GiB, readahead_pool_bytes: 128 * MiB, readahead_copy_bytes: 2 * MiB,
      readahead_budget_bytes: 4 * GiB, piece_complete_bytes: 768 * MiB, piece_partial_bytes: 60 * MiB,
      piece_complete_capacity_bytes: 768 * MiB, piece_partial_capacity_bytes: 256 * MiB,
      piece_free_bytes: 16 * MiB, piece_stranded_bytes: 20 * MiB, piece_budget_bytes: GiB,
      piece_pressure: 1, piece_trimmed_bytes_total: 65 * MiB, warmup_write_bytes: 8 * MiB,
      demand_loan_bytes: 8 * MiB, pump_loan_bytes: 16 * MiB, prefetch_loan_bytes: MiB, private: marker },
    fetch: { ahead_in_flight: 2, direct_in_flight: 1, subtitle_in_flight: 0,
      initial_total: Number.MAX_SAFE_INTEGER, retry_total: mode === 'invalid' ? marker : 31 },
    data_slot: wait, wake_lifecycle: { ...wait, waiters: 0, wait_ms_total: Number.MAX_SAFE_INTEGER },
    history: mode === 'empty' ? [] : mode === 'single' ? [[10000, null, 1, 0, 1, null, null]] : history,
  };
}

function telemetryCore({ active, age, delivering = true, routes = false, engineHealth, advance = 0, downloaded = 0,
  diskRoutes, ruler }) {
  const torrent = active ? 1500000 : 0, usenet = active ? 750000 : 0;
  const ram = delivering ? 2000000 : 0, disk = delivering ? 1000000 : 0;
  const fetch = routes && delivering ? 500000 : 0, unknown = routes && delivering && active ? 250000 : 0;
  const torrentDelivery = ram + disk + fetch + unknown;
  const usenetDelivery = delivering ? 1000000 : 0, delivery = torrentDelivery + usenetDelivery;
  const history = [];
  for (let i = 54; i >= 0; i--) {
    history.push([age + 300000 + i * 60000, 60000, 1200000, 500000, 2000000, 1000000, 500000]);
  }
  // Two-second detail, with a genuine gap and an interval of cache hits.
  for (let i = 149; i > 0; i--) {
    if (i >= 106 && i <= 113) continue;
    history.push([age + i * 2000, 2000, i < 10 ? 0 : Math.round(1550000 + 1350000 * Math.cos(i / 6)),
      i < 16 ? 0 : Math.round(500000 + 450000 * Math.sin(i / 9)),
      Math.round(4000000 + 750000 * Math.sin(i / 7) + 160000 * Math.sin(i / 1.5)), 2000000, 1000000]);
  }
  history.push([age, 2000, torrent, usenet, delivery, ram, disk]);
  const activity = { age_ms: age, interval_ms: 2000, delivery_bps: 3000000, average_bps: 4 * MiB,
    buffer_seconds: 256, ram_bytes: GiB, disk_bytes: 768 * MiB, fetch_bytes: 256 * MiB, private: marker };
  const plex = { position_ms: 745000, duration_ms: 4425000, state: 'playing', decision: 'directplay',
    player_label: 'Living room TV', client: 'Plex for Android (TV)', video_codec: 'hevc',
    audio_codec: 'eac3', resolution: '4k', private: marker };
  const sample = {
    ...core, uptime_seconds: core.uptime_seconds + advance,
    engine_health: engineSample(engineHealth),
    playback_protection: { protected_bytes: 256 * MiB, additional_bytes: 1556 * MiB, positions: 2,
      protected_evictions: 1, secondary_fills: 4, stops_preserved: 2, by_path: marker },
    rolling_cache: { enabled: true, ready: true, writes_blocked: true, limit_bytes: 4 * GiB, file_limit_bytes: GiB,
      write_limit_bytes_24h: 16 * GiB, used_bytes: 512 * MiB, pending_bytes: 4 * MiB, written_bytes_24h: GiB,
      hit_bytes: 64 * MiB, misses: 4, saved_bytes: GiB, skipped_bytes: 32 * MiB, errors: 1, path: marker },
    traffic: { age_ms: age, interval_ms: 2000, torrent_bps: torrent, usenet_bps: usenet,
      delivery_bps: delivery, torrent_delivery_bps: torrentDelivery, usenet_delivery_bps: usenetDelivery,
      ram_bps: ram, disk_bps: disk, fetch_bps: fetch, history, private: marker,
      route_history: routes ? routeHistory(history, fetch, unknown) : undefined },
    io: { torrent_bytes: 8 * GiB + downloaded * MiB, usenet_bytes: GiB, torrent_delivery_bytes: 6 * GiB,
      usenet_delivery_bytes: GiB, ram_bytes: 3 * GiB, disk_bytes: 2 * GiB, fetch_bytes: GiB,
      unknown_bytes: 0, downloaded_articles: 980, connected_sockets: 5, active_transfers: active ? 2 : 0,
      usenet_disk_hits: 90, usenet_disk_misses: 10, usenet_ram_hits: 75, usenet_ram_misses: 25,
      usenet_served_bytes: GiB, usenet_disk_bytes: 512 * MiB, usenet_ram_bytes: 256 * MiB,
      usenet_network_bytes: 128 * MiB, private: marker },
    integrity: engineHealth === 'invalid' ? undefined : { failures: 3, repeats: 2, failures_after_completion: 1, completions_after_failure: 1,
      file_spans: 6, unmapped: 0, fuse_read_overlaps: 1, incomplete_scans: 2, pump_invalidations: 4,
      ram_chunks_dropped: 11, private: marker },
    warmup_outcomes: engineHealth === 'invalid' ? undefined : { timeouts: 1, wake_errors: 2, lost: 3, write_failed: 4, index_mismatch: 5, no_room: 2,
      dropped_queue_full: 7, retries_scheduled: 4, retries_started: 3, retries_exhausted: 0, private: marker },
    cache: { ...core.cache, filesystem: { capacity_bytes: 512 * GiB, available_bytes: 120 * GiB,
      free_bytes: 128 * GiB, age_seconds: 8, private: marker } },
    sessions: [
      { ...session, last_read_end: 2 * GiB, max_stall_ms: 1825, player_label: plex.player_label,
        plex, activity, recent_stalls: [
          { age_ms: 7500, duration_ms: 1825, after_seek: true, private: marker },
          { age_ms: 36000, duration_ms: 1200, after_seek: false },
        ] },
      { ...core.sessions[1], title: 'Paper Moons 2025', source: 'usenet', first_byte_ms: 88,
        bytes_served: 32 * MiB, reads: 32, peers: null, rate_bps: null,
        activity: { ...activity, delivery_bps: 1000000, average_bps: 1000000, buffer_seconds: null,
          ram_bytes: null, disk_bytes: null, fetch_bytes: null },
        plex: { ...plex, player_label: marker } },
    ],
  };
  const [movie, episode] = sample.sessions;
  if (diskRoutes || ruler) {
    Object.assign(movie, { failed_reads: 0, stalls: 0, stalls_after_seek: 0, max_stall_ms: 0, recent_stalls: [] });
  }
  if (diskRoutes) {
    sample.traffic.disk_routes = { warmup_bps: 250000, rolling_bps: diskRoutes === 'invalid' ? 0 : 750000,
      rolling_write_bps: 1500000, path: marker };
    sample.rolling_cache.writes_blocked = false;
    movie.activity.delivery_bps = torrentDelivery;
    episode.confirmed = true;
    episode.plex.player_label = 'Study';
  }
  if (ruler) {
    const start = 1332 * MiB;
    Object.assign(movie, { size_bytes: 1536 * MiB, last_read_offset: start, last_read_end: start + 128 * 1024,
      player_offset: null, pump_offset: undefined, frontier_offset: null, ahead_bytes: null, cached_ahead_bytes: 32 * MiB });
    movie.activity.buffer_seconds = null;
    sample.playback_window = { schema: 1, plex_age_ms: 1000, sessions: [[null, null, null, 4], null] };
  }
  return sample;
}

// Keep playback confirmation, Plex state and read trouble independent.
// Core omits the coverage estimate during a quiet interval, even with a recent average.
function concurrentCore({ delivery = 3000000, expiring }) {
  const [torrent, usenet] = telemetryCore({ active: true, age: 0 }).sessions;
  const clean = { ...session, failed_reads: 0, stalls: 0, stalls_after_seek: 0, max_stall_ms: 0 };
  const sessions = [
    { ...torrent, failed_reads: 0, activity: { ...torrent.activity, delivery_bps: delivery,
      buffer_seconds: delivery ? torrent.activity.buffer_seconds : null } },
    { ...usenet, confirmed: true, session_age_seconds: 321, activity: { ...usenet.activity, delivery_bps: 0 },
      plex: { ...torrent.plex, player_label: 'Study', client: 'Plex Web', state: 'paused',
        decision: 'transcode', position_ms: 312000, duration_ms: 5430000 } },
    { ...clean, title: 'Northern Lights', player_label: 'Projector', failed_reads: 2, first_byte_ms: 0 },
    { ...clean, title: 'The Cartographer and the Observatory at the Far Edge of the Archipelago S02E03',
      plex: { ...torrent.plex, player_label: 'Upstairs television', client: 'Plex for Apple TV',
        position_ms: 1910000, duration_ms: 2520000 }, activity: { ...torrent.activity, delivery_bps: 1250000 } },
    { ...usenet, title: 'High Tide', confirmed: true, session_age_seconds: 76,
      plex: { ...torrent.plex, player_label: 'Tablet', client: 'Plex for iOS', position_ms: 71000 } },
    { ...clean, title: 'Glass River', confirmed: false, stalls: 1, max_stall_ms: 1200,
      recent_stalls: [{ age_ms: 36000, duration_ms: 1200, after_seek: false }] },
    { ...core.sessions[1], source: 'usenet', peers: null, rate_bps: null, session_age_seconds: 4,
      reads: 1, failed_reads: 1 },
    { ...core.sessions[1], source: 'usenet', peers: null, rate_bps: null },
  ];
  if (expiring) {
    sessions[0].recent_stalls[0].age_ms = 29000;
    sessions[5].recent_stalls[0].age_ms = 29500;
  }
  return { ...core, open_sessions: sessions.length, sessions };
}

// One profile on two devices, a missing match, an expired sample and
// measured zero. The remaining sessions fill out the visible row limit.
function readerGroup({ count, reverse, duplicate, ramOnly, expiring, advance = 0, multiple }) {
  const [torrent, paused, unmatched] = concurrentCore({}).sessions;
  const sessions = Array.from({ length: count }, (_, i) => {
    if (i === 1) return {
      ...paused, plex: { ...paused.plex, viewer_label: 'River' },
      activity: { ...paused.activity, delivery_bps: 1000000 },
    };
    if (i === 2) return { ...unmatched, player_label: undefined };
    return {
      ...torrent, title: 'Winter Atlas Episode ' + (i + 1),
      plex: { ...torrent.plex, viewer_label: i ? 'Viewer ' + (i + 1) : 'River',
        player_label: i ? 'Tablet ' + (i + 1) : 'Living room TV' },
      activity: { ...torrent.activity, age_ms: i === 3 ? 6001 : 0,
        delivery_bps: i === 4 ? 0 : 3000000, buffer_seconds: i === 4 ? null : 256 },
    };
  });
  for (const session of sessions) session.session_age_seconds += advance;
  if (multiple) {
    const file = { ...torrent, title: 'Paper Moons', plex: undefined, player_label: undefined };
    if (multiple === 'matched' || multiple === 'playing') {
      file.file_playback = { ...paused.plex, player_label: 'Tablet', viewer_label: 'Meadow',
        state: multiple === 'playing' ? 'playing' : 'paused', stream: [2, 3, 0, 1.25, false] };
      if (multiple === 'playing') file.activity = { ...torrent.activity, age_ms: 5500 };
      else Object.assign(file, { pump_offset: undefined, frontier_offset: null, ahead_bytes: null,
        cached_ahead_bytes: 32 * MiB, activity: { ...torrent.activity, buffer_seconds: null } });
    } else file.player_label = 'Old device';
    return { ...core, open_sessions: 2, sessions: [sessions[0], file],
      playback_window: { schema: 1, plex_age_ms: 1000, sessions: [[0, 1500, null, 0], [null, null, null, 2]] } };
  }
  if (expiring) sessions[0].recent_stalls[0].age_ms = 29000;
  if (duplicate) sessions[1] = sessions[0];
  if (reverse) sessions.reverse();
  if (ramOnly) {
    const rate = 1512500;
    const traffic = { age_ms: 0, interval_ms: 2000, torrent_bps: 0, usenet_bps: 0,
      delivery_bps: rate, torrent_delivery_bps: rate, usenet_delivery_bps: 0,
      ram_bps: rate, disk_bps: 0, fetch_bps: 0, history: [[0, 2000, 0, 0, rate, rate, 0]] };
    return { ...core, traffic, open_sessions: count, sessions: sessions.map((s, i) => ({
      ...s, activity: { ...paused.activity, delivery_bps: i === (reverse ? count - 1 : 0) ? rate : 0, buffer_seconds: null },
    })) };
  }
  return { ...core, uptime_seconds: core.uptime_seconds + advance, open_sessions: count, sessions };
}

// Two viewers share a torrent but have different file delivery rates.
// Send the same swarm sample twice so adding the rates would double it.
function viewerCore({ hidden, unmatched }) {
  const snapshot = telemetryCore({ active: true, age: 0 });
  const [torrent, usenet] = snapshot.sessions;
  const shared = (title, name, delivery) => ({
    ...torrent, title, rate_bps: 1500000,
    activity: { ...torrent.activity, age_ms: 4500, delivery_bps: delivery },
    plex: { ...torrent.plex, viewer_label: name, torrent_shared: true },
  });
  const sessions = [
    shared(torrent.title, 'Éva_2', 2000000),
    shared('Winter Atlas S01E03', '界'.repeat(21) + 'A', 1000000),
    { ...usenet, confirmed: true, activity: { ...usenet.activity, age_ms: 4500 },
      plex: { ...torrent.plex, viewer_label: 'Guest', torrent_shared: true } },
    { ...torrent, title: 'Private profile', activity: undefined, rate_bps: null,
      plex: { ...torrent.plex, viewer_label: marker + '@example.invalid', torrent_shared: true } },
    { ...usenet, activity: undefined, plex: { ...torrent.plex, viewer_label: marker } },
  ];
  if (unmatched) for (const session of sessions) session.plex = undefined;
  return { ...snapshot, swarm: { ...snapshot.swarm, age_seconds: 45, rate_bps: 1500000 },
    open_sessions: sessions.length, sessions_visible: !hidden, sessions: hidden ? [] : sessions };
}

const jobs = [
  { app: 'sonarr', protocol: 'usenet', title: 'Winter Atlas S01E02', stage: 'failed',
    reason: 'rejected', detail: 'archive_header.checksum', outcome: 'unknown', private: marker },
  { app: 'radarr', protocol: 'torrent', title: 'Paper Moons 2025', stage: 'staged',
    reason: 'none', detail: '', outcome: 'imported' },
  { app: 'radarr', protocol: 'torrent', title: 'Northern Lights', stage: 'staged',
    reason: 'none', detail: '', outcome: 'unknown' },
  { app: 'sonarr', protocol: 'usenet', title: 'Summer Harbour S03E05', stage: 'in_progress',
    reason: 'none', detail: '', outcome: 'unknown' },
  { app: 'sonarr', protocol: 'usenet', title: '/' + marker, stage: 'on_hold',
    reason: 'temporary', detail: '', outcome: 'unknown' },
];
const today = '2027-01-02';
const bridge = { version: '2026.12.1', total_jobs: jobs.length, truncated: false, jobs,
  submissions: { today, rows: [
    { day: today, app: 'sonarr', protocol: 'usenet', counts: {
      accepted: 5, pending: 0, imported: 3, failed: 2, mixed: 0, partial: 0, unknown: 0 } },
    { day: today, app: 'radarr', protocol: 'torrent', counts: {
      accepted: 7, pending: 1, imported: 3, failed: 2, mixed: 0, partial: 0, unknown: 1 } },
    { day: '2026-12-27', app: 'sonarr', protocol: 'usenet', counts: {
      accepted: 5, pending: 0, imported: 1, failed: 2, mixed: 1, partial: 1, unknown: 0 } },
  ] },
  history: { status: 'ok', today, rows: [
    { day: today, app: 'sonarr', protocol: 'usenet', counts: { jobs: 5, rejected: 2, client_failed_rows: 6, staged: 4, client_imported_jobs: 1 } },
    { day: today, app: 'radarr', protocol: 'torrent', counts: { jobs: 7, staged: 5, client_imported_jobs: 3 } },
    { day: '2027-01-01', app: 'sonarr', protocol: 'usenet', counts: { client_imported_jobs: 6 } },
    { day: '2026-12-31', app: 'radarr', protocol: 'torrent', counts: { staged: 8, client_imported_jobs: 5 } },
    { day: '2026-12-29', app: 'sonarr', protocol: 'usenet', counts: { staged: 3, client_imported_jobs: 2 } },
    { day: '2026-12-28', app: 'radarr', protocol: 'torrent', counts: { staged: 7, client_imported_jobs: 2 } },
    { day: '2026-12-27', app: 'sonarr', protocol: 'usenet', counts: { jobs: 5, rejected: 3, staged: 4 } },
    { day: '2026-12-26', app: 'sonarr', protocol: 'usenet', counts: { jobs: 11 } },
  ] },
};

function journalSnapshot() {
  // Bridge keeps the legacy unknown stage on the wire for older viewers.
  const hold = { ...jobs[1], title: 'Moonlit Cove', stage: 'unknown', reason: 'unknown',
    outcome: 'unknown', readiness_hold: true };
  const current = jobs.with(2, { ...jobs[2], app: 'sonarr', outcome: 'partial', age_seconds: 0,
    import_evidence: { targets: 3, imported: 1, failed: 0, ignored: 2 } });
  current[1] = { ...current[1], timing_ms: { admission: 34, staging: 1234, confirmation: 37000 },
    import_evidence: { targets: 1, imported: 1, failed: 0, ignored: 0 } };
  current[2].timing_ms = { admission: 0, staging: 57 };
  current[3] = { ...current[3], age_seconds: 70, timing_ms: { admission: 120, staging: 70000 } };
  current.push({ ...current[2], title: 'Winter Atlas S02', outcome: 'mixed', age_seconds: 90000,
    import_evidence: { targets: 4, imported: 2, failed: 1, ignored: 1 } });
  current.push({ ...jobs[2], title: 'Paper Lanterns', queue_reason: 'import_blocked',
    timing_ms: { admission: 4, staging: 2000, waiting: 62000 },
    import_evidence: { targets: 1, imported: 0, failed: 0, ignored: 0 }, statusMessages: [marker] },
  { ...jobs[3], title: 'Winter Atlas S03', stage: 'staged', queue_reason: 'import_pending',
    import_evidence: { targets: 4, imported: 0, failed: 0, ignored: 0 } });
  const groups = current.map(({ app, protocol, stage, reason, outcome }) => ({
    app, protocol, stage, reason: stage === 'on_hold' ? reason : 'none', outcome,
    count: outcome === 'imported' ? 192 : 1, private: marker,
  }));
  groups.push({ app: 'radarr', protocol: 'torrent', stage: 'on_hold', reason: 'readiness', outcome: 'unknown', count: 32 });
  return { ...bridge, total_jobs: 231, truncated: true, jobs: [...current, hold, ...Array(191).fill(jobs[1])],
    usenet_admission: { status: 'ok', today, days: 30, samples: 2, window: 256,
      wait_p95_ms: 50, wait_p99_ms: 50, probe_p95_ms: 550, probe_p99_ms: 550,
      counts: { new_jobs: 45, retries: 5, deduplicated_posts: 2, refused_retries: 3, refusals: 8,
        admission_unavailable: 0, invalid_upload: 1, upload_busy: 1, slots_busy: 6, admission_rejected: 1,
        article_missing: 3, core_busy: 2, core_timeout: 0, core_failure: 0, core_malformed: 0, core_storage: 0,
        provider_timeout: 4, provider_other: 1, staging_failure: 2, bridge_storage: 1, journal_failure: 0,
        worker_failure: 0, transport_failure: 0 } },
    usenet_activity: { slots_active: 1, slots_peak: 2, slots_limit: 2, wait_ms: 50, wait_count: 2,
      probe_ms: 750, probe_count: 2, retries: 1, refusals: 1, admission_unavailable: 0, invalid_upload: 0,
      upload_busy: 0, slots_busy: 1, admission_rejected: 0, article_missing: 0, core_busy: 0, core_timeout: 0,
      core_failure: 0, core_malformed: 0, core_storage: 0, provider_timeout: 1, provider_other: 0,
      staging_failure: 1, bridge_storage: 1, journal_failure: 0, worker_failure: 0, transport_failure: 0 },
    removals: { torrent_before_staging: 3, usenet_before_staging: 0 },
    mounted_activity: { pending: 2, delayed: 1, limit: 8, delay_seconds: 60, refused: 0, followup_skipped: 0,
      first_attempts: 5, first_sampled: 2, first_busy: 1, first_timeout: 0, first_unavailable: 1, first_mismatch: 0,
      followup_attempts: 1, followup_sampled: 0, followup_busy: 0, followup_timeout: 0,
      followup_unavailable: 0, followup_mismatch: 0 },
    mounted_details: { first_playback_guard: 0, first_missing_header: 1, first_helper_failure: 0, first_discarded: 0,
      followup_playback_guard: 0, followup_missing_header: 0, followup_helper_failure: 0, followup_discarded: 1 },
    status: { sampled_at: 1798859045, usenet: 'enabled', history_checks: true, groups, private: marker } };
}

function stub(name, fields) {
  return { path: '/' + marker + '/' + name, size: 2 * GiB, hash, file_index: 1, linked: true, warm_policy: 'normal', ...fields };
}
const movies = [
  stub('Paper_Moons_2025_2160p_DV_5.1_REMUX_ef4321ba.mkv',
    { windows: 'complete', readability: 'warmed', read_age: 'older' }),
  ...Array.from({ length: 23 }, (_, i) => stub('Island_' + (i + 1) + '_1080p_ef4321ba.mkv')),
  stub(marker + '.mkv', { windows: marker, readability: marker, read_age: marker }),
];
const tv = [
  stub('Winter_Atlas_S01E02_ab1234cd.mkv', { season: 1, episode: 2, warm_policy: 'cold',
    file_index: 2, windows: 'partial', readability: 'failed', read_age: 'under_day' }),
  stub('Winter_Atlas_S01E03_ab1234cd.mkv', { season: 1, episode: 3, linked: false,
    file_index: 3, windows: 'size_mismatch', readability: 'warmed' }),
];

async function listen(server) {
  server.listen(0, host);
  await once(server, 'listening');
  return server.address().port;
}

const responses = { core, bridge, movies, tv };

const config = {
  warmup_dir: '/cache/core',
  read_ahead_budget_mb: 256, master_concurrency_limit: 20, streaming_threshold_kb: 128,
  physical_source_path: '', fuse_mount_path: '', hide_embedded_subtitles: true,
  persist_subtitle_plans: false, prepare_subtitle_plans_on_add: false, gostorm_url: '',
  metrics_port: 9080, log_level: 'INFO', warm_catchup_evict_never_played: true, disk_warmup_quota_gb: 15,
  plex: { url: 'https://example.com', token: '', library_id: 0, tv_library_id: 2 },
  plex_token_source: 'file', api_token: '', dynamic_cache_quota: true, auth_tokens_file: '',
};
const engine = {
  CacheSize: 128 * MiB + 8, ReaderReadAHead: 75, UseDisk: true, TorrentsSavePath: '/cache',
  DownloadRateLimit: 50, UploadRateLimit: 0, ConnectionsLimit: 20, PeersListenPort: 0,
  TorrentDisconnectTimeout: 40, RetrackersMode: 0, ResponsiveMode: true, AdaptiveShield: true,
  EnableIPv6: false, DisableDHT: true, DisablePEX: false, DisableTCP: false,
  DisableUTP: true, DisableUpload: true, ForceEncrypt: true, EnableDebug: false,
};

const assertion = identity => 'synthetic.' + identity + '.signature';

async function administration(req, res, lab) {
  const admin = lab.admin;
  const route = req.url.slice('/api/dashboard/admin/'.length);
  const post = req.method === 'POST';
  const signed = req.headers['cf-access-jwt-assertion'];
  assert.equal(signed, assertion(admin.identity));
  for (const header of ['authorization', 'cookie', 'referer', 'x-forwarded-for']) {
    assert.ok(!(header in req.headers));
  }
  assert.ok(post ? ['engine', 'config', 'restart'].includes(route)
    : req.method === 'GET' && ['access', 'config'].includes(route));
  res.setHeader('Set-Cookie', marker);
  res.setHeader('Content-Type', 'application/json');
  if (post) {
    assert.equal(req.headers.origin, 'https://' + req.headers.host);
    assert.equal(req.headers['sec-fetch-site'], 'same-origin');
    assert.equal(req.headers['content-type'], 'application/json');
  }
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const data = post ? JSON.parse(Buffer.concat(chunks)) : null;
  admin.calls.push(route === 'engine' ? 'engine:' + data.action : route);
  if (signed !== assertion('approved')) return res.writeHead(403).end(marker);
  if (route === 'access') return res.writeHead(204).end();
  if (route === 'restart') {
    admin.restarting = true;
    admin.startQuota = admin.config.disk_warmup_quota_gb;
    admin.startPreparation = admin.config.prepare_subtitle_plans_on_add;
    return res.end('{"ok":true}');
  }
  if (route === 'config') {
    if (!post && admin.restarting) {
      // The retiring process refuses recovery probes until a fresh Core serves.
      admin.restarting = false;
      return res.writeHead(503).end(marker);
    }
    if (!post) {
      if (admin.legacy || req.headers['x-flodni-settings'] !== 'compare') return res.end(JSON.stringify(admin.config));
      const comparison = {
        fields: {
          read_ahead_budget_mb: { saved: 128, saved_source: 'file', running: 256, source: 'env' },
          master_concurrency_limit: { saved: 20, saved_source: 'file', running: 20, source: 'file' },
          prepare_subtitle_plans_on_add: { saved: admin.config.prepare_subtitle_plans_on_add, saved_source: 'file',
            running: admin.startPreparation ?? true, source: 'file' },
          disk_warmup_quota_gb: { saved: admin.config.disk_warmup_quota_gb, saved_source: 'file',
            running: admin.startQuota ?? 15, source: 'file' },
        }, gostorm_url_env: false, plex_url_env: true,
      };
      return res.end(JSON.stringify({ ...admin.config, effective_settings: comparison }));
    }
    assert.ok(!('effective_settings' in data));
    if (admin.refuseConfig) return res.writeHead(400).end(marker);
    assert.ok(!('plex_token_source' in data));
    admin.config = { ...data, plex_token_source: 'file' };
    return res.end();
  }
  if (data.action === 'get') return res.end(JSON.stringify(admin.engine));
  assert.equal(data.action, 'set');
  admin.forced.push(data.force === true);
  if (admin.conflict && data.force !== true) return res.writeHead(409).end(marker);
  admin.engine = data.sets;
  res.end();
}

function source(name, token, lab) {
  return http.createServer((req, res) => {
    if (lab.admin && name === 'core' && req.url.startsWith('/api/dashboard/admin/')) {
      administration(req, res, lab).catch(() => {
        lab.errors.push('unexpected Core administration request');
        res.writeHead(500).end();
      });
      return;
    }
    let route = req.url === '/api/dashboard/v1' ? name : null;
    if (name === 'bridge' && lab.journal && req.url === '/api/dashboard/v1/imports') route = 'bridge/imports';
    if (name === 'core' && req.url === '/api/library/list?type=movies') route = 'movies';
    if (name === 'core' && req.url === '/api/library/list?type=tv') route = 'tv';
    if (name === 'core' && req.url === '/api/dashboard/artwork' && lab.artwork &&
        lab.artwork.keys.includes(req.headers['x-flodni-artwork'])) route = 'artwork';
    if (!route || req.method !== 'GET' || req.headers.authorization !== 'Bearer ' + token ||
        ['cookie', 'origin', 'referer', 'x-forwarded-for', 'sec-fetch-site', 'cf-access-jwt-assertion', 'x-flodni-health'].some(h => h in req.headers)) {
      lab.errors.push('unexpected upstream request');
      res.writeHead(403).end();
      return;
    }
    lab.sources.push(route);
    if (route === 'artwork') {
      res.writeHead(200, { 'Content-Type': 'image/jpeg' });
      res.end(lab.artwork.jpeg);
      return;
    }
    const failed = name === 'core' && lab.failCore;
    res.writeHead(failed ? 503 : 200, { 'Content-Type': 'application/json', 'Set-Cookie': marker });
    let data = responses[route];
    if (lab.libraryChanges === 'changed' && route === 'movies') {
      data = movies.map(record => ({ ...record }));
      data[0].linked = data[4].linked = false;
      data[0].windows = 'partial';
      data.push({ ...movies[1], linked: false });
      data[2].linked = false;
      data[2].size++;
      data[3].linked = null;
    }
    if (lab.libraryChanges === 'changed' && route === 'tv') {
      data = [{ ...tv[0], linked: false, windows: 'complete' }, { ...tv[1], linked: null, windows: 'complete' }];
    }
    if (lab.libraryChanges === 'partial' && route === 'movies') {
      const hidden = { path: '', hash: '', size: 1, linked: null };
      data = movies.concat(Array(50001 - movies.length).fill(hidden));
    }
    if (route === 'bridge' && lab.journal) data = journalSnapshot();
    if (route === 'bridge/imports') {
      const batch = 'ab'.repeat(16);
      const page = req.headers['x-flodni-page'];
      if (!['0', '1'].includes(page) || req.headers['x-flodni-batch'] !== (page === '1' ? batch : undefined)) {
        lab.errors.push('unexpected backlog request');
      }
      const snapshot = journalSnapshot();
      const hold = snapshot.jobs.find(row => row.readiness_hold);
      data = { ...snapshot, page: Number(page), schema: 1, batch };
      if (page === '1') data.jobs = [...Array(30).fill(hold), { ...hold, title: 'Little Lighthouse', age_seconds: 190000, timing_ms: { admission: 6 } }];
    }
    if (lab.journal && (route === 'bridge' || route === 'bridge/imports')) {
      const first = (data.page || 0) * 200;
      data.jobs = data.jobs.map((job, i) => ({ ...job, attempt: (first + i + 1).toString(16).padStart(32, '0') }));
    }
    if (route === 'bridge' && lab.importChanges) {
      const current = [1, 2].map(n => ({ ...jobs[2], title: 'Winter Atlas', attempt: String(n).repeat(32) }));
      if (lab.importChanges !== 'initial') {
        current[0].outcome = 'imported';
        if (lab.importChanges === 'retry') current[0].attempt = '3'.repeat(32);
        current.reverse();
      }
      if (lab.importChanges === 'empty') current.length = 0;
      data = { ...bridge, total_jobs: current.length, jobs: current };
    }
    if (route === 'bridge' && lab.invalidBridgeVersion) data = { ...journalSnapshot(), version: 'unsupported' };
    if (route === 'bridge' && lab.emptyProbes) {
      data = { ...data, history: undefined,
        usenet_admission: { ...data.usenet_admission, status: 'degraded', counts: {}, samples: 0,
          wait_p95_ms: null, wait_p99_ms: null, probe_p95_ms: null, probe_p99_ms: null },
        usenet_activity: { ...data.usenet_activity,
          wait_ms: 0, wait_count: 0, probe_ms: 0, probe_count: 0,
          provider_timeout: 0, retries: Number.MAX_SAFE_INTEGER } };
    }
    if (route === 'core' && lab.bodyEvidence) {
      const idle = { samples: 0, verified: 0, missing: 0, timeout: 0, canceled: 0, invalid: 0, unconfirmed: 0,
        latest: 'none', age_seconds: null, verified_age_seconds: null };
      const recent = { samples: 64, verified: 58, missing: 2, timeout: 1, canceled: 2, invalid: 0, unconfirmed: 1,
        latest: 'missing', age_seconds: 0, verified_age_seconds: 19 };
      const fixture = { idle, recent, old: { ...recent, age_seconds: 300, verified_age_seconds: 3600 },
        malformed: { ...recent, latest: marker } };
      data = { ...core, usenet_body: fixture[lab.bodyEvidence] };
    }
    if (route === 'core' && lab.maintenance) {
      const report = { age_seconds: 7200, mode: 'apply', status: 'ok', stats: {
        grace_days: 14, quota_bytes: 2 * GiB, growth_bytes_per_day: 4 * MiB, days_to_quota: 128,
        active: { count: 6900, bytes: 1536 * MiB }, referenced: { count: 6500, bytes: 1456 * MiB },
        unlinked: { count: 400, bytes: 80 * MiB }, eligible: { count: 100, bytes: 20 * MiB },
        quarantined: { count: 75, bytes: 15 * MiB }, moved: { count: 50, bytes: 10 * MiB },
        restored: { count: 0, bytes: 0 },
      } };
      const states = { current: report, stale: { ...report, age_seconds: 150000 },
        malformed: { ...report, mode: marker }, deferred: { age_seconds: 7200, mode: 'apply', status: 'deferred' },
        failed: { age_seconds: 120, mode: 'restore', status: 'failed' } };
      data = { ...data, usenet: { ...core.usenet, retirement: states[lab.maintenance],
        catalog: { ...core.usenet.catalog, limit_bytes: 2 * GiB, used_bytes: 1536 * MiB, releases: 6900 } } };
    }
    if (route === 'core' && lab.reliability) {
      const fixture = {
        missing: { playback_history: undefined },
        hidden: { sessions_visible: false, sessions: [] },
        unsupported: { playback_history: { ...history, schema: 2 } },
        limited: { playback_history: { ...history, degraded: true, truncated: true } },
        empty: { playback_history: { ...history, daily: [], incidents: [] } },
      };
      data = { ...core, ...fixture[lab.reliability] };
    }
    if (route === 'core' && lab.telemetry) data = telemetryCore(lab.telemetry);
    if (route === 'core' && lab.concurrent) {
      data = concurrentCore(lab.concurrent);
      const [movie, episode] = data.sessions;
      if (lab.concurrent.delivery !== 2000000) {
        data.sessions[2].plex = { ...movie.plex, state: 'unknown', player_label: 'Projector' };
        // A shared session can still have a valid file-level coverage estimate.
        data.sessions[5].activity = movie.activity;
        data.sessions[5].last_read_end = movie.last_read_end;
        const glass = lab.concurrent.ambiguous ? [null, null, null, 2] : [100, null, null, 4];
        const plexAge = lab.concurrent.shared ? 9000 : lab.concurrent.expiring ? 8700 : 1000;
        data.playback_window = { schema: 1, plex_age_ms: plexAge, sessions: [
          [0, 8100, 2500, lab.concurrent.shared ? 4 : 0], [60000, 500, null, 0], [2100, 4500, 0, 1], null,
          null, glass, [null, null, null, 2], [null, null, null, 2],
        ] };
      }
      movie.plex.decision = 'transcode';
      if (lab.concurrent.delivery !== 2000000) {
        movie.plex.stream = lab.concurrent.delivery === 0 ? [2, 3, 0, 0, true] : [2, 3, 0, 1.25, false];
      }
      episode.plex.stream = [3, 2, 4, null, null];
      data.sessions[3].plex.stream = [marker, 2, 4, 1, true];
    }
    if (route === 'core' && lab.viewers) data = lab.viewers.count ? readerGroup(lab.viewers) : viewerCore(lab.viewers);
    if (route === 'core' && lab.artwork) {
      data = readerGroup({ count: 2 });
      data.sessions.forEach((s, i) => { s.plex.artwork_key = lab.artwork.keys[i]; });
    }
    res.end(JSON.stringify(failed ? { error: marker } : data));
  });
}

// Preserve the HTTPS Host and browser origin headers on the loopback hop.
function proxy(tls, port, lab) {
  return https.createServer(tls, (req, res) => {
    const headers = { ...req.headers };
    delete headers['cf-access-jwt-assertion'];
    if (lab.legacyHealth && req.url === '/api/version') delete headers['x-flodni-health'];
    if (lab.admin?.identity) headers['cf-access-jwt-assertion'] = assertion(lab.admin.identity);
    const hop = http.request({ host, port, path: req.url, method: req.method, headers }, upstream => {
      const chunks = [];
      upstream.on('data', chunk => chunks.push(chunk));
      upstream.on('end', () => {
        const body = Buffer.concat(chunks);
        const headers = upstream.headers;
        const csp = headers['content-security-policy'] || '';
        const rules = ["default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'",
          "frame-ancestors 'none'", "base-uri 'none'", "form-action 'none'"];
        if (!lab.safe(body.toString()) || !lab.safe(JSON.stringify(headers))) lab.errors.push('private response marker');
        if (headers['cache-control'] !== 'no-store' || headers['set-cookie'] ||
            headers['x-content-type-options'] !== 'nosniff' || csp.includes('unsafe-') ||
            !rules.every(rule => csp.split('; ').includes(rule))) lab.errors.push('missing response policy');
        if (upstream.statusCode !== 401) lab.traffic.push({ path: req.url, status: upstream.statusCode });
        res.writeHead(upstream.statusCode, headers).end(body);
      });
    });
    hop.on('error', () => res.writeHead(503).end());
    req.pipe(hop);
  });
}

async function withDashboard(binary, run, { admin = false } = {}) {
  const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'dashboard-check-'));
  const servers = [];
  let child;
  try {
    const password = randomBytes(32).toString('hex');
    const basic = 'Basic ' + Buffer.from('viewer:' + password).toString('base64');
    const sensitive = [marker, hash, hash.slice(0, 8), hash.slice(-8), password, basic.slice('Basic '.length)];
    const lab = {
      errors: [], sources: [], traffic: [], failCore: false,
      safe: text => sensitive.every(value => !text.includes(value)),
      expect(api, extra = []) {
        assert.deepEqual(this.errors, []);
        const expected = [...extra, ...api.map(s => '/api/' + s)];
        assert.deepEqual(this.traffic.map(r => r.path).sort(), expected.sort(), 'unexpected viewer traffic');
        assert.deepEqual(this.sources.slice().sort(), api.filter(s => s !== 'version').sort(), 'unexpected source traffic');
        for (const { path, status } of this.traffic) {
          const failed = (this.failCore && path === '/api/core') || (this.invalidBridgeVersion && path === '/api/bridge');
          assert.equal(status, failed ? 502 : 200);
        }
        this.traffic.length = this.sources.length = 0;
      },
    };
    function file(name, value) {
      const filename = path.join(temp, name);
      fs.writeFileSync(filename, value, { mode: 0o600, flag: 'wx' });
      return filename;
    }
    execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-keyout', 'key', '-out', 'cert',
      '-days', '1', '-nodes', '-subj', '/CN=localhost', '-addext', 'subjectAltName=IP:127.0.0.1'],
    { cwd: temp, stdio: 'ignore' });
    const tls = { key: fs.readFileSync(path.join(temp, 'key')), cert: fs.readFileSync(path.join(temp, 'cert')) };
    const env = { DASHBOARD_PASSWORD_FILE: file('viewer', password) };
    for (const name of ['core', 'bridge']) {
      const token = (name === 'core' ? 'fl_' : '') + randomBytes(32).toString('base64url');
      sensitive.push(token);
      const server = source(name, token, lab);
      servers.push(server);
      const prefix = 'DASHBOARD_' + name.toUpperCase();
      env[prefix + '_URL'] = 'http://' + host + ':' + await listen(server);
      env[prefix + '_TOKEN_FILE'] = file(name, token);
    }
    const reserve = http.createServer();
    const port = await listen(reserve);
    await new Promise(resolve => reserve.close(resolve));
    env.DASHBOARD_LISTEN = host + ':' + port;
    const server = proxy(tls, port, lab);
    servers.push(server);
    lab.origin = 'https://' + host + ':' + await listen(server);
    if (admin) {
      env.DASHBOARD_ADMIN_ORIGIN = lab.origin;
      env.DASHBOARD_ADMIN_ASSERTION_HEADER = 'Cf-Access-Jwt-Assertion';
      sensitive.push(assertion('approved'), assertion('denied'));
      lab.admin = { identity: null, calls: [], forced: [], config, engine };
    }
    // Never inherit a developer's Dashboard configuration or credentials.
    child = spawn(path.resolve(binary), [], { env, cwd: temp, stdio: 'ignore' });
    await once(child, 'spawn');
    lab.credentials = { origin: lab.origin, username: 'viewer', password };
    const check = (route, headers = {}) => new Promise((resolve, reject) => {
      https.get(lab.origin + route, { ca: tls.cert, headers }, res => {
        res.resume();
        res.on('end', () => resolve(res.statusCode));
      }).on('error', reject);
    });
    lab.checkBoundary = async paths => {
      for (let i = 0; await check('/healthz') !== 200; i++) {
        assert.ok(i < 80 && child.exitCode === null, 'Dashboard failed to start');
        await delay(50);
      }
      for (const route of paths) assert.equal(await check(route), 401, 'unauthenticated asset or API');
      assert.equal(await check('/', { authorization: basic, 'Sec-Fetch-Site': 'cross-site' }), 403);
      assert.equal(await check('/api/core?extra', { authorization: basic }), 404);
      assert.equal(lab.sources.length, 0, 'source called before navigation');
      lab.traffic.length = 0;
    };
    await run(lab);
    lab.expect([]);
  } finally {
    if (child?.pid && child.exitCode === null && child.signalCode === null) {
      const stopped = once(child, 'exit');
      child.kill('SIGTERM');
      await stopped;
    }
    for (const server of servers) {
      server.closeAllConnections();
      await new Promise(resolve => server.close(resolve));
    }
    fs.rmSync(temp, { recursive: true, force: true });
  }
}

module.exports = { withDashboard };
