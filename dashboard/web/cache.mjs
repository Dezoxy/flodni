import { watchVisible } from './app.mjs';

export const view = { id: 'cache', title: 'Cache', group: 'Monitor', icon: 'cache', render };

const count = n => Number.isSafeInteger(n) && n >= 0;
const flag = b => typeof b === 'boolean';
const memoryFields = ['used_bytes', 'active_bytes', 'budget_bytes', 'entries'];
const diskFields = ['limit_bytes', 'heads', 'tails', 'evicted_heads', 'evicted_tails',
  'unverified_drops', 'write_queue_drops', 'queued', 'warmed', 'failed', 'no_room'];
const rollingFields = ['limit_bytes', 'file_limit_bytes', 'write_limit_bytes_24h', 'used_bytes',
  'pending_bytes', 'written_bytes_24h', 'hit_bytes', 'misses', 'saved_bytes', 'skipped_bytes', 'errors'];
const evidenceFields = {
  playback_protection: ['protected_bytes', 'additional_bytes', 'positions', 'protected_evictions',
    'secondary_fills', 'stops_preserved'],
  integrity: ['failures', 'repeats', 'failures_after_completion', 'completions_after_failure', 'file_spans',
    'unmapped', 'fuse_read_overlaps', 'incomplete_scans', 'pump_invalidations', 'ram_chunks_dropped'],
  warmup_outcomes: ['timeouts', 'wake_errors', 'lost', 'write_failed', 'index_mismatch', 'no_room',
    'dropped_queue_full', 'retries_scheduled', 'retries_started', 'retries_exhausted'],
};
const volumeFields = ['limit_bytes', 'reserved_bytes', 'refusals'];
const pick = (obj, keys) => Object.fromEntries(keys.map(key => [key, obj[key]]));

function readDelivery(result, { io, traffic }, elapsedMs) {
  const sources = ['torrent_delivery_bytes', 'ram_bytes', 'disk_bytes', 'fetch_bytes', 'unknown_bytes'];
  if (sources.every(key => count(io?.[key])) &&
      io.ram_bytes + io.disk_bytes + io.fetch_bytes + io.unknown_bytes === io.torrent_delivery_bytes) {
    result.io = pick(io, sources);
  }
  // Core rounds the rates independently. Never infer a fourth rate by subtraction.
  const rates = ['age_ms', 'interval_ms', 'torrent_delivery_bps', 'ram_bps', 'disk_bps', 'fetch_bps'];
  if (rates.every(key => count(traffic?.[key])) && traffic.age_ms + elapsedMs <= 6000 &&
      traffic.interval_ms > 0 && traffic.interval_ms <= 6000) {
    result.traffic = pick(traffic, rates);
  }
}

const waitFields = ['waiters', 'acquired_total', 'cancelled_total', 'timeout_total', 'wait_ms_total'];
const engineFields = {
  memory: ['readahead_payload_bytes', 'readahead_active_bytes', 'readahead_buffer_bytes',
    'readahead_pool_bytes', 'readahead_copy_bytes', 'readahead_budget_bytes',
    'piece_complete_bytes', 'piece_partial_bytes', 'piece_complete_capacity_bytes',
    'piece_partial_capacity_bytes', 'piece_free_bytes', 'piece_stranded_bytes', 'piece_budget_bytes',
    'piece_pressure', 'piece_trimmed_bytes_total', 'warmup_write_bytes', 'demand_loan_bytes',
    'pump_loan_bytes', 'prefetch_loan_bytes'],
  fetch: ['ahead_in_flight', 'direct_in_flight', 'subtitle_in_flight', 'initial_total', 'retry_total'],
  data_slot: waitFields, wake_lifecycle: waitFields,
};
const hour = 3600000;

function readEngine(result, { engine_health: source, sessions_visible }, elapsedMs) {
  if (sessions_visible !== true || !count(source?.age_ms) || source.age_ms + elapsedMs > 45000 ||
      !Array.isArray(source.history) || source.history.length > 60) return;
  const sample = { age_ms: source.age_ms + elapsedMs, history: [] };
  for (const [group, fields] of Object.entries(engineFields)) {
    if (!fields.every(key => count(source[group]?.[key]))) return;
    sample[group] = pick(source[group], fields);
  }
  if (sample.memory.piece_pressure > 1) return;
  let previous = hour;
  for (const row of source.history) {
    if (!Array.isArray(row) || row.length !== 7 || !row.every(n => n === null || count(n))) return;
    const [age, interval, readers, ahead, gaps, attempts, published] = row;
    if (age === null || age < source.age_ms || age >= previous ||
        (readers === null) !== (gaps === null) || readers > 64 || gaps > readers ||
        (ahead !== null && (!readers || ahead > 1024 ** 3)) ||
        (interval === null) !== (attempts === null) || (interval === null) !== (published === null)) return;
    const span = previous - age;
    if (interval !== null && (previous === hour || interval < 1 || span > 90000 ||
        span < interval || span > interval + 1)) return;
    previous = age;
    const at = age + elapsedMs;
    if (at >= hour) continue;
    // The predecessor can age out in transit. Discard its interval as Core would.
    sample.history.push(sample.history.length ? [at, ...row.slice(1)] : [at, null, readers, ahead, gaps, null, null]);
  }
  result.engine_health = sample;
}

// Independent zero-based scales. Plot only observations, never a line
// through an unknown reading or an interrupted sampling interval.
export function engineTrace(rows, column) {
  const values = rows.filter(row => row[column] !== null);
  const max = Math.max(1, ...values.map(row => row[column]));
  return { max, points: values.map(row => [100 * (hour - row[0]) / hour, 100 * (1 - row[column] / max)]) };
}

export function cacheSnapshot(core, elapsedMs = 0) {
  const memory = core?.memory;
  if (!memoryFields.every(key => count(memory?.[key]))) return null;
  const result = { memory: pick(memory, memoryFields) };
  readDelivery(result, core, elapsedMs);
  readEngine(result, core, elapsedMs);
  if (core.sessions_visible === true) {
    const r = core.rolling_cache;
    if (flag(r?.enabled) && flag(r.ready) && (!r.ready || r.enabled) && rollingFields.every(key => count(r[key])) &&
        (r.writes_blocked === undefined || (flag(r.writes_blocked) && (!r.writes_blocked || r.ready))) &&
        r.file_limit_bytes > 0 && r.file_limit_bytes <= r.limit_bytes && r.write_limit_bytes_24h > 0 &&
        r.used_bytes + r.pending_bytes <= r.limit_bytes && r.written_bytes_24h <= r.write_limit_bytes_24h) {
      result.rolling_cache = pick(r, ['enabled', 'ready', ...rollingFields]);
      if (flag(r.writes_blocked)) result.rolling_cache.writes_blocked = r.writes_blocked;
    }
    for (const [group, keys] of Object.entries(evidenceFields)) {
      if (keys.every(key => count(core[group]?.[key]))) result[group] = pick(core[group], keys);
    }
  }
  const disk = core.cache;
  if (disk === undefined) return result;
  const volume = disk?.volume;
  if (!disk || !volume || !diskFields.every(key => count(disk[key])) ||
      !volumeFields.every(key => count(volume[key])) ||
      ![disk.enabled, disk.ready, disk.degraded, disk.paused, volume.enabled, volume.startup_verified].every(flag) ||
      ![disk.tracked_bytes, volume.used_bytes].every(n => n === null || count(n))) return null;
  result.cache = {
    ...pick(disk, [...diskFields, 'enabled', 'ready', 'degraded', 'paused', 'tracked_bytes']),
    volume: pick(volume, [...volumeFields, 'enabled', 'startup_verified', 'used_bytes']),
  };
  const fs = disk.filesystem;
  const fields = ['capacity_bytes', 'available_bytes', 'free_bytes', 'age_seconds'];
  if (volume.enabled && volume.startup_verified && fields.every(key => count(fs?.[key])) &&
      fs.capacity_bytes > 0 && fs.available_bytes <= fs.free_bytes && fs.free_bytes <= fs.capacity_bytes) {
    const age_seconds = fs.age_seconds + Math.floor(elapsedMs / 1000);
    if (age_seconds <= 90) result.cache.filesystem = { ...pick(fs, fields), age_seconds };
  }
  return result;
}

const invalid = 'Invalid Core response. Check the Dashboard and Core versions.';
const unavailable = 'Core unavailable. Check the connection and refresh.';

export async function loadCache(signal, request = fetch, capture) {
  if (signal.aborted) return;
  const started = Date.now();
  try {
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (signal.aborted) return;
    if (response.status === 401) return { error: 'Reload and sign in as viewer.' };
    if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
    if (response.status === 404) return { error: 'Configure the Core connection to see cache usage.' };
    if (!response.ok) return { error: unavailable };
    const core = await response.json();
    capture?.(core);
    if (!signal.aborted) return cacheSnapshot(core, Math.max(0, Date.now() - started)) ?? { error: invalid };
  } catch (error) {
    if (signal.aborted) return;
    if (error.name === 'TimeoutError') return { error: 'Core timed out. Refresh to try again.' };
    return { error: error.name === 'SyntaxError' ? invalid : unavailable };
  }
}

export function fraction(used, limit) {
  return used === null || !limit ? null : used / limit;
}

function bytes(n) {
  if (n === null) return 'Unobserved';
  if (n < 1024) return n + ' B';
  const unit = Math.floor(Math.log2(n) / 10);
  return (n / 1024 ** unit).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

function el(tag, cls, text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

function panel(title, label, state) {
  const section = el('section', 'panel ca-panel');
  const head = el('div', 'panel-head');
  head.append(el('h2', '', title));
  if (label) {
    const status = el('span', state ? 'state' : 'muted', label);
    if (state) status.dataset.state = state;
    head.append(status);
  }
  section.append(head);
  return section;
}

function stats(rows) {
  const list = el('dl', 'ca-stats');
  for (const [label, value] of rows) {
    const pair = el('div', '');
    pair.append(el('dt', '', label), el('dd', '', value.toLocaleString()));
    list.append(pair);
  }
  return list;
}

export function gaugeReading(used, limit) {
  const ratio = fraction(used, limit);
  const exact = used === null ? '' : used.toLocaleString() + (limit ? ' of ' + limit.toLocaleString() : '') + ' bytes';
  if (ratio === null) return { value: null, percent: '—', exact };
  let percent = ratio > 9.99 ? '>999%' : Math.round(ratio * 100) + '%';
  if (ratio > 0 && ratio < 0.01) percent = '<1%';
  if (ratio > 1 && ratio < 1.01) percent = '>100%';
  return { value: Math.min(1, ratio), percent, exact };
}

function gauge(label, used, limit, unit, cls = 'ca-used') {
  const { value, percent, exact } = gaugeReading(used, limit);
  const body = el('div', 'ca-gauge');
  const legend = el('div', 'ca-legend');
  legend.append(el('span', 'muted', label), el('strong', '', bytes(used)),
    el('span', 'muted', limit ? 'of ' + bytes(limit) + ' ' + unit : 'No limit reported'));
  const readout = el('div', 'ca-readout');
  if (value !== null) {
    const bar = el('progress', cls);
    bar.max = 1;
    bar.value = value;
    bar.setAttribute('aria-hidden', 'true');
    readout.append(bar);
  }
  if (exact) readout.append(el('span', 'ca-exact', exact));
  const warning = unit === 'capacity' ? used === 0 : limit && used >= limit;
  body.append(legend, readout, el('span', warning ? 'ca-percent ca-warning' : 'ca-percent', percent));
  return body;
}

// Process totals describe past events. Raise current conditions only from
// directly observed gauges or flags, without arbitrary warning thresholds.
export function allocationSignals({ memory, cache, engine_health, rolling_cache }) {
  const conditions = [];
  if (memory.budget_bytes && memory.used_bytes >= memory.budget_bytes) conditions.push('RAM at budget');
  if (cache?.enabled && !cache.ready) conditions.push('Warmup cache unavailable');
  if (cache?.ready && cache.limit_bytes && cache.tracked_bytes >= cache.limit_bytes) conditions.push('Warmup at quota');
  if (cache?.volume.enabled && !cache.volume.startup_verified) conditions.push('Volume guard unverified');
  if (cache?.filesystem?.available_bytes === 0) conditions.push('No filesystem space available');
  if (cache?.ready && cache.paused) conditions.push('Warmup paused');
  if (rolling_cache?.enabled && !rolling_cache.ready) conditions.push('Rolling SSD unavailable');
  if (rolling_cache?.writes_blocked) conditions.push('Rolling SSD read-only');
  if (rolling_cache?.ready && rolling_cache.written_bytes_24h >= rolling_cache.write_limit_bytes_24h) {
    conditions.push('Rolling SSD write limit reached');
  }
  const pieces = engine_health?.memory;
  if (pieces?.piece_budget_bytes && pieces.piece_pressure) conditions.push('Piece pressure after trim');
  return conditions;
}

function ramPanel(m, protection) {
  const ram = panel('Read-ahead RAM', 'Entries · ' + m.entries.toLocaleString());
  ram.append(gauge('In use', m.used_bytes, m.budget_bytes, 'budget'),
    gauge('Active', m.active_bytes, m.budget_bytes, 'budget', 'ca-active'),
    el('p', 'ca-note', 'Active buffers were accessed in the last two minutes.'));
  if (protection) {
    ram.append(highlights([['Protected', bytes(protection.protected_bytes)],
      ['Additional', bytes(protection.additional_bytes)], ['Positions', protection.positions]]),
      el('p', 'ca-note', 'Protected RAM covers consecutive unread bytes at active playback positions. Overlaps count once.'));
  }
  return ram;
}

function rollingPanel(r) {
  const title = !r.enabled ? 'Disabled' : !r.ready ? 'Unavailable' : r.writes_blocked ? 'Read-only' : 'Ready';
  const section = panel('Rolling SSD', title, !r.enabled ? 'off' : title === 'Ready' ? 'online' : 'error');
  if (r.ready) {
    section.append(gauge('Saved and pending', r.used_bytes + r.pending_bytes, r.limit_bytes, 'quota'),
      gauge('Writes charged · 24 h', r.written_bytes_24h, r.write_limit_bytes_24h, 'limit', 'ca-active'),
      highlights([['Saved now', bytes(r.used_bytes)], ['Pending', bytes(r.pending_bytes)], ['Per file', bytes(r.file_limit_bytes)]]),
      el('p', 'ca-note', r.writes_blocked ?
        'Core could not update the write history. Saved ranges remain readable. Check the ledger before restarting Core.' :
        'Only verified unread bytes displaced from RAM qualify. The write limit survives restarts.'));
  } else {
    section.append(stats([['Shared limit', bytes(r.limit_bytes)], ['Per active file', bytes(r.file_limit_bytes)],
      ['Write limit · 24 h', bytes(r.write_limit_bytes_24h)]]),
      el('p', 'ca-empty', r.enabled ? 'Core could not open the rolling store. Playback continues without it.' :
      'Saving unread RAM evictions to SSD is turned off.'));
  }
  return section;
}

function playbackCounters(p, r) {
  const section = panel('Playback cache', 'Since Core started');
  const rows = [];
  if (p) rows.push(['Protected chunks evicted', p.protected_evictions], ['Secondary position fills', p.secondary_fills],
    ['Stops that kept another viewer playing', p.stops_preserved]);
  if (r?.ready) rows.push(['Rolling SSD reused', bytes(r.hit_bytes)], ['Read misses', r.misses],
    ['Bytes saved', bytes(r.saved_bytes)], ['Bytes skipped', bytes(r.skipped_bytes)], ['Store errors', r.errors]);
  section.append(stats(rows));
  return section;
}

function diskPanel(c) {
  const label = !c.enabled ? 'Disabled' : c.degraded ? 'Degraded' : c.ready ? 'Ready' : 'Unavailable';
  const disk = panel('Warmup cache', label, !c.enabled ? 'off' : label === 'Ready' ? 'online' : 'error');
  if (c.ready) {
    disk.append(gauge('Tracked', c.tracked_bytes, c.limit_bytes, 'quota'),
      highlights([['Heads ready', c.heads], ['Full tails', c.tails], ['Queued', c.queued]]),
      el('p', 'ca-note', 'Tracked space is estimated. Warmup ' + (c.paused ? 'paused.' : 'not paused.')));
  } else {
    disk.append(el('p', 'ca-empty', c.enabled ?
      'Warmup cache unavailable. Check Core storage settings.' : 'Warmup caching is disabled in Core.'));
  }
  if (c.volume.enabled && !c.volume.startup_verified) {
    disk.append(el('p', 'ca-note ca-warning', 'Volume guard unverified at startup.'));
  }
  return disk;
}

function filesystemPanel(fs) {
  const panelFS = panel('Filesystem', 'Age at refresh · ' + fs.age_seconds + ' s');
  panelFS.classList.add('ca-filesystem');
  panelFS.append(gauge('Available', fs.available_bytes, fs.capacity_bytes, 'capacity'),
    highlights([['Free incl. reserved', bytes(fs.free_bytes)], ['In use', bytes(fs.capacity_bytes - fs.free_bytes)]]),
    el('p', 'ca-note', 'Space available to an unprivileged user on the entire filesystem.'));
  return panelFS;
}

function highlights(rows) {
  const block = stats(rows);
  block.className = 'ca-highlights';
  return block;
}

const inspections = [
  ['checks', 'Piece checks', 'M12 2l8 3v6c0 5-4 9-8 11-4-2-8-6-8-11V5zM8 12l3 3 5-6'],
  ['overlap', 'Read overlap', 'M2 12h5l3-9 4 18 3-9h5'],
  ['warmup', 'Warmup', 'M13 2L4 14h7l-1 8 10-13h-8z'],
];

// View preferences only. No sample values survive a refresh.
let inspection, showBytes = false;

function inspector({ integrity: pieces, warmup_outcomes: warm }) {
  if (!pieces && !warm) {
    return el('p', 'panel ca-empty ca-evidence-missing',
      'Piece checks, read overlap and warmup outcomes unavailable. Check Core support and read access.');
  }
  const section = panel('Integrity & warmup', 'Since Core started');
  section.classList.add('ca-investigate');
  const body = el('div', 'ca-comparison');
  const controls = el('div', 'ca-controls');
  controls.setAttribute('role', 'group');
  controls.setAttribute('aria-label', 'Inspect process counters');
  const detail = el('div', 'ca-detail');
  detail.id = 'ca-detail';
  const hints = {
    checks: pieces && 'Failures · ' + pieces.failures.toLocaleString() + ' / Repeats · ' + pieces.repeats.toLocaleString(),
    overlap: pieces && 'FUSE overlaps · ' + pieces.fuse_read_overlaps.toLocaleString(),
    warmup: warm && 'Retries started · ' + warm.retries_started.toLocaleString(),
  };
  function choose(key) {
    inspection = key;
    for (const button of controls.children) button.setAttribute('aria-pressed', button.value === key);
    detail.replaceChildren();
    if (key === 'warmup' && warm) {
      detail.append(highlights([['Retries scheduled', warm.retries_scheduled], ['Retries started', warm.retries_started],
        ['Retries exhausted', warm.retries_exhausted]]),
      stats([['Timeouts', warm.timeouts], ['Wake errors', warm.wake_errors], ['Lost windows', warm.lost],
        ['Write failures', warm.write_failed], ['Index mismatches', warm.index_mismatch],
        ['No room', warm.no_room], ['Full queue drops', warm.dropped_queue_full]]),
      el('p', 'ca-note', 'Automatic retries wait 10 min, 1 h, then 6 h. Timers can merge or be cancelled. ' +
        'Only worker starts count. Failures include retry attempts and do not measure the queue.'));
    } else if (key === 'checks' && pieces) {
      detail.append(highlights([['Failure events', pieces.failures], ['Repeat failures', pieces.repeats],
        ['Passed after failure', pieces.completions_after_failure]]),
      stats([['Failed after passing', pieces.failures_after_completion], ['File spans', pieces.file_spans],
        ['Unmapped', pieces.unmapped]]),
      el('p', 'ca-note', 'Failures include repeats on the same piece. A repeated failure can follow a passing check. ' +
        'One piece can cross several files. A pass verifies the piece in RAM only.'));
    } else if (key === 'overlap' && pieces) {
      detail.append(highlights([['FUSE overlaps', pieces.fuse_read_overlaps], ['Incomplete scans', pieces.incomplete_scans],
        ['Pump signals', pieces.pump_invalidations]]),
      stats([['RAM chunks dropped', pieces.ram_chunks_dropped]]),
      el('p', 'ca-note', 'The first cleanup pass checks in-flight FUSE requests and discards incomplete scans. ' +
        'One pump read can receive several signals. Drops cover both passes. These counts cannot establish player impact.'));
    } else {
      detail.append(el('p', 'ca-empty', key === 'warmup' ? 'Warmup outcomes unavailable. Check Core support and the disk warmer.' :
        'Piece observations unavailable. Check Core support and read access.'));
    }
  }
  for (const [key, title, path] of inspections) {
    const button = el('button', 'ca-choice');
    button.type = 'button';
    button.value = key;
    button.setAttribute('aria-controls', detail.id);
    const icon = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
    icon.append(svg('path', { d: path }));
    button.append(icon, el('strong', '', title), el('span', '', hints[key] ?? 'Unavailable'));
    button.onclick = () => choose(key);
    controls.append(button);
  }
  choose(inspection ?? (pieces ? 'checks' : 'warmup'));
  body.append(controls, detail);
  section.append(body);
  return section;
}

function rate(value) {
  if (!count(value)) return '—';
  const bits = value * 8;
  if (bits < 1000) return bits + ' bps';
  return bits < 1000000 ? (bits / 1000).toFixed(1) + ' kbps' : (bits / 1000000).toFixed(1) + ' Mbps';
}

function deliveryPanel(io, traffic) {
  const section = panel('Torrent delivery', traffic ? 'At refresh · ' + traffic.interval_ms + ' ms sample' : 'Rates unavailable');
  const list = el('dl', 'ca-delivery');
  for (const [label, key] of [['FUSE total', 'torrent_delivery'], ['RAM', 'ram'], ['Disk cache', 'disk'],
    ['Engine fetch', 'fetch'], ['Unattributed', 'unknown']]) {
    const value = io?.[key + '_bytes'];
    const pair = el('div', key === 'torrent_delivery' ? 'ca-total' : 'ca-' + key);
    pair.append(el('dt', '', label), el('dd', '', io ? bytes(value) : '—'));
    if (key !== 'unknown') pair.append(el('dd', 'muted', rate(traffic?.[key + '_bps'])));
    if (io?.torrent_delivery_bytes && key !== 'torrent_delivery') {
      const meter = el('progress', '');
      meter.max = io.torrent_delivery_bytes;
      meter.value = value;
      meter.setAttribute('aria-hidden', 'true');
      pair.append(meter);
    }
    list.append(pair);
  }
  section.append(list, el('p', 'ca-note',
    'Successful file reads since Core started, including scans and rereads. Disk includes warmup and rolling SSD. Engine fetch can hit its own cache.'));
  return section;
}

function volumePanel(v, filesystem) {
  const volume = panel('Volume guard', !v.enabled ? 'Disabled' : v.startup_verified ? 'Verified' : 'Unverified',
    !v.enabled ? 'off' : v.startup_verified ? 'online' : 'error');
  if (!v.enabled) {
    volume.append(el('p', 'ca-empty', 'The volume guard is disabled. Free space is unknown.'));
    return volume;
  }
  const rows = [['Guard limit', bytes(v.limit_bytes)], ['Reserved', bytes(v.reserved_bytes)], ['Refusals', v.refusals]];
  if (filesystem) {
    rows.unshift(['Free', bytes(filesystem.free_bytes)], ['Volume use', bytes(filesystem.capacity_bytes - filesystem.free_bytes)]);
  } else rows.unshift(['Volume use', 'Unobserved']);
  volume.append(stats(rows), el('p', 'ca-note', filesystem ?
    'Free includes reserved blocks. Volume use includes other files. Reservations include pending work and safety margins.' :
    'Verification runs at startup. No recent filesystem sample.'));
  return volume;
}

function svg(tag, attributes) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
  return node;
}

const readings = ['Minimum ahead', 'Readers with gaps', 'Repair attempts', 'Publications'];
const ago = ms => (ms < 60000 ? Math.floor(ms / 1000) + ' s' : Math.floor(ms / 60000) + ' min') + ' ago';
const duration = ms => ms === null ? '—' : (ms / 1000).toLocaleString() + ' s';
const reading = (n, index) => index === 0 ? bytes(n) : n.toLocaleString();

function historyPanel(rows) {
  const last = rows.at(-1);
  const readers = !last || last[2] === null ? 'Readers unobserved' :
    last[2] + (last[2] === 1 ? ' active reader' : ' active readers');
  const section = panel('Read-ahead & pump gaps', last ? readers + ' · ' + ago(last[0]) : 'Last hour');
  section.classList.add('ca-history');
  if (!last) {
    section.append(el('p', 'ca-empty', 'No samples in the last hour. Core samples about once a minute.'));
    return section;
  }
  const figure = el('figure', 'ca-plot');
  const caption = el('figcaption', 'ca-caption');
  caption.append(el('span', '', rows.length === 1 ? 'One sample · no trend yet' :
    'Last hour · ' + rows.length + ' samples'), el('span', '', last[1] === null ?
    'No latest repair interval' : 'Latest repair interval · ' + duration(last[1])));
  figure.append(caption);
  readings.forEach((name, i) => {
    const { points, max } = engineTrace(rows, i + 3);
    const line = el('div', 'ca-trace');
    const legend = el('div', 'ca-key');
    const value = last[i + 3];
    legend.append(el('span', '', name), el('strong', 'ca-latest', value === null ? '—' : reading(value, i)),
      el('small', 'muted', points.length ? '0 – ' + reading(max, i) : 'Unobserved'));
    const graph = svg('svg', { viewBox: '0 0 100 100', preserveAspectRatio: 'none', 'aria-hidden': 'true' });
    // Non-scaling strokes keep isolated readings visible even at zero.
    graph.append(svg('path', { class: 'ca-bars', d: points.map(([x, y]) => 'M' + x + ' 100V' + y).join('') }),
      svg('path', { class: 'ca-dots', d: points.map(([x, y]) => 'M' + x + ' ' + y + 'v0.01').join('') }));
    line.append(legend, graph);
    figure.append(line);
  });
  const axis = el('div', 'ca-axis');
  for (const label of ['1 h ago', '45 m', '30 m', '15 m', 'Latest']) axis.append(el('span', '', label));
  figure.append(axis);
  section.append(figure, el('p', 'ca-note',
    'Minimum ahead counts contiguous bytes up to 1 GiB for readers at least 60 s old. Gap counts include new readers. ' +
    'Blanks and dashes mean no observation. Publication means the cache accepted bytes. Playback remains unverified.'));
  return section;
}

function disclosure(cls, title) {
  const details = el('details', cls);
  details.append(el('summary', 'panel', title));
  return details;
}

function sampleList(rows, expanded) {
  const details = disclosure('ca-samples', 'Samples from the last hour');
  // Avoid rebuilding up to 60 full text records on each poll while closed.
  function populate() {
    if (details.querySelector('ol')) return;
    const list = el('ol', 'panel');
    for (const row of rows.toReversed()) {
      const item = el('li', '');
      const [age, interval, readers] = row;
      const fields = [['Sample age', duration(age)], ['Interval', interval === null ? 'Baseline' : duration(interval)],
        ['Active readers', readers ?? 'Unobserved']];
      readings.forEach((name, i) => fields.push([name,
        row[i + 3] === null ? 'Unobserved' : reading(row[i + 3], i)]));
      item.append(stats(fields));
      list.append(item);
    }
    details.append(list);
  }
  // Restore the full height synchronously before watchVisible restores scroll.
  if (expanded) populate();
  else details.addEventListener('toggle', populate, { once: true });
  return details;
}

export function waitSummary(w) {
  // Individual counters fit in a safe integer. Their sum need not.
  const total = BigInt(w.acquired_total) + BigInt(w.cancelled_total) + BigInt(w.timeout_total);
  if (!total) return { total, mean: '—' };
  const mean = w.wait_ms_total / Number(total);
  return { total, mean: (mean > 0 && mean < 0.1 ? '<0.1' :
    mean.toLocaleString(undefined, { maximumFractionDigits: 1 })) + ' ms' };
}

function waitPanel(name, w) {
  const { total, mean } = waitSummary(w);
  const section = panel(name);
  section.append(stats([['Waiting', w.waiters], ['Completed waits', total], ['Acquired', w.acquired_total],
    ['Cancelled', w.cancelled_total], ['Timed out', w.timeout_total],
    ['Total wait', w.wait_ms_total.toLocaleString() + ' ms'], ['Mean wait', mean]]),
    el('p', 'ca-note', 'Totals since startup. Mean includes every completed contended wait, across all outcomes.'));
  return section;
}

function engineDetails({ memory: m, fetch: f, data_slot, wake_lifecycle, age_ms }) {
  const pressure = !m.piece_budget_bytes ? 'Trimming off' : m.piece_pressure ? 'Under pressure' : 'Below threshold';
  const details = disclosure('ca-engine', 'Engine memory & waits');
  const summary = details.querySelector('summary');
  summary.append(el('span', 'muted', 'Piece cache · ' + pressure + ' · ' + ago(age_ms)));
  const panels = el('div', 'ca-more');
  const ra = panel('Read-ahead buffers');
  ra.append(stats([['Active / budget', bytes(m.readahead_active_bytes) + ' / ' + bytes(m.readahead_budget_bytes)],
    ['Payload', bytes(m.readahead_payload_bytes)], ['Backing capacity', bytes(m.readahead_buffer_bytes)],
    ['Pool', bytes(m.readahead_pool_bytes)], ['Copy buffers', bytes(m.readahead_copy_bytes)]]),
    el('p', 'ca-note', 'Sampled buffer sizes exclude allocator overhead and other process memory. They cannot measure RSS.'));
  const pieces = panel('Piece cache', pressure, !m.piece_budget_bytes ? 'off' : m.piece_pressure ? 'error' : 'online');
  pieces.append(stats([['Complete writes', bytes(m.piece_complete_bytes)],
    ['Complete capacity', bytes(m.piece_complete_capacity_bytes)], ['Partial writes', bytes(m.piece_partial_bytes)],
    ['Partial capacity', bytes(m.piece_partial_capacity_bytes)], ['Free buffers', bytes(m.piece_free_bytes)],
    ['Stranded partial', bytes(m.piece_stranded_bytes)], ['Shared budget', bytes(m.piece_budget_bytes)],
    ['Trimmed since startup', bytes(m.piece_trimmed_bytes_total)]]),
    el('p', 'ca-note', 'Accounted writes can overlap. Free buffers still occupy memory.'));
  const loans = panel('Buffers in use');
  loans.append(stats([['Warmup writes', bytes(m.warmup_write_bytes)], ['Demand loans', bytes(m.demand_loan_bytes)],
    ['Pump loans', bytes(m.pump_loan_bytes)], ['Prefetch loans', bytes(m.prefetch_loan_bytes)]]),
    el('p', 'ca-note', 'Samples can overlap when a buffer changes hands.'));
  const fetch = panel('Demand fetches');
  fetch.append(stats([['Ahead in flight', f.ahead_in_flight], ['Direct in flight', f.direct_in_flight],
    ['Subtitle in flight', f.subtitle_in_flight], ['Initial calls', f.initial_total], ['Retries', f.retry_total]]),
    el('p', 'ca-note', 'Call counts accumulate since startup and include probes. They do not measure rates.'));
  const slots = waitPanel('Data slots', data_slot);
  slots.classList.add('ca-slot');
  panels.append(ra, pieces, loans, fetch, slots, waitPanel('Wake lifecycle', wake_lifecycle));
  details.append(panels);
  return details;
}

export function watchCache(signal, receive, visibility = document, request = fetch, updates) {
  return watchVisible(signal, visibility, {
    updates,
    read: (child, capture) => loadCache(child, request, capture),
    pause: () => receive(null),
    receive(data, expire) {
      if (data?.engine_health) {
        const { engine_health, ...rest } = data;
        expire(() => receive(rest), 45001 - engine_health.age_ms);
      }
      return receive(data);
    },
  });
}

// The shell replaces the entire container on manual refresh. Keep only the
// disclosure and inspector choices while this tab remains on Cache.
const expanded = new Map();

function render(container, { signal, updates }) {
  container.replaceChildren(el('p', 'muted', 'Checking Core…'));
  function remember() {
    for (const details of container.querySelectorAll('details')) {
      expanded.set(details.className, details.open);
    }
  }
  signal.addEventListener('abort', () => {
    if (location.hash === '#cache') remember();
    else {
      expanded.clear();
      inspection = undefined;
      showBytes = false;
    }
  }, { once: true });
  return watchCache(signal, data => {
    remember();
    const focused = container.querySelector('details:focus-within')?.className;
    const chosen = container.querySelector('button:focus')?.value;
    const message = display(container, data, updates.paused);
    let target;
    for (const details of container.querySelectorAll('details')) {
      details.open = expanded.get(details.className) ?? false;
      if (focused === details.className) target = details.querySelector('summary');
    }
    if (chosen) target = Array.from(container.querySelectorAll('button')).find(b => b.value === chosen);
    if (focused || chosen) (target ?? document.getElementById('refresh'))?.focus({ preventScroll: true });
    return message;
  }, document, fetch, updates);
}

function display(container, data, paused) {
  if (!data) {
    container.replaceChildren(el('p', 'muted', paused ? 'No Core sample.' : 'Checking Core…'));
    return 'Cache paused while hidden.';
  }
  if (data.error) {
    container.replaceChildren(el('p', 'panel issue', data.error));
    return data.error;
  }
  const { memory, cache } = data;
  const top = el('div', 'ca-main');
  top.append(ramPanel(memory, data.playback_protection));
  if (data.rolling_cache) top.append(rollingPanel(data.rolling_cache));
  const context = el('div', 'ca-context');
  const toggle = el('button', 'ca-bytes', 'Exact bytes');
  toggle.type = 'button';
  toggle.value = 'bytes';
  function exact(on) {
    showBytes = on;
    toggle.setAttribute('aria-pressed', on);
    top.classList.toggle('ca-show-bytes', on);
  }
  exact(showBytes);
  toggle.onclick = () => exact(!showBytes);
  container.replaceChildren(context, top);
  const conditions = allocationSignals(data);
  if (conditions.length) {
    const list = el('ul', 'ca-conditions');
    list.setAttribute('aria-label', 'At refresh');
    for (const condition of conditions) list.append(el('li', '', condition));
    context.append(list);
  }
  context.append(toggle);
  container.append(inspector(data));
  if (data.engine_health) {
    const { history } = data.engine_health;
    container.append(historyPanel(history));
    if (history.length) container.append(sampleList(history, expanded.get('ca-samples')));
    container.append(engineDetails(data.engine_health));
  } else {
    container.append(el('p', 'panel ca-empty ca-engine-missing',
      'No recent engine sample. Check the Core version and read access.'));
  }
  const extra = disclosure('ca-extra', 'Cache diagnostics');
  const counters = data.playback_protection || data.rolling_cache?.ready;
  if (cache || data.io || data.traffic || counters) container.append(extra);
  if (counters) extra.append(playbackCounters(data.playback_protection, data.rolling_cache));
  if (data.io || data.traffic) extra.append(deliveryPanel(data.io, data.traffic));
  if (!cache) {
    const note = 'Core omitted warmup statistics. Check the Core version.';
    top.append(el('p', 'panel ca-empty', note));
    return 'RAM refreshed. ' + note;
  }
  top.append(diskPanel(cache));
  if (cache.filesystem) top.append(filesystemPanel(cache.filesystem));
  if (!cache.ready) {
    extra.append(volumePanel(cache.volume, cache.filesystem));
    return cache.enabled ? 'RAM refreshed. Warmup cache unavailable. Check Core storage settings.' :
      'RAM refreshed. Warmup cache disabled.';
  }
  const lower = el('div', 'ca-more');
  const warm = panel('Disk warmup', cache.paused ? 'Paused' : 'Not paused');
  warm.append(stats([['Warm heads', cache.heads], ['Warm tails', cache.tails],
    ['Queued', cache.queued], ['Warmed', cache.warmed],
    ['Failed', cache.failed], ['No room', cache.no_room]]),
    el('p', 'ca-note', 'Fill outcomes count attempts since Core started.'));
  const losses = panel('Evictions & drops');
  losses.append(stats([['Heads evicted', cache.evicted_heads], ['Tails evicted', cache.evicted_tails],
    ['Unverified drops', cache.unverified_drops], ['Write queue drops', cache.write_queue_drops]]),
    el('p', 'ca-note', 'Counts since Core started.'));
  lower.append(warm, losses, volumePanel(cache.volume, cache.filesystem));
  extra.append(lower);
  return 'Cache refreshed. RAM in use ' + bytes(memory.used_bytes) + '. Warmup tracked ' + bytes(cache.tracked_bytes) + '.';
}
