import { watchVisible } from './app.mjs';

export const view = { id: 'usenet', title: 'Usenet', group: 'Monitor', icon: 'usenet', render };

const count = n => Number.isSafeInteger(n) && n >= 0;
const invalid = name => ({ error: 'Invalid ' + name + ' response. Check the service versions.' });
const events = {
  rejected: 'NZB rejections', held: 'Holds', admission_failed: 'Admission failures',
  client_failed_jobs: 'Failed client jobs', client_failed_rows: 'Failed history rows',
};

function project(source, flags, counts, known) {
  if (!source || flags.some(key => typeof source[key] !== 'boolean') ||
      counts.some(key => !count(source[key]))) return null;
  const fields = [...flags, ...counts];
  if (known) {
    if (source[known] ? !count(source.used_bytes) : source.used_bytes !== null) return null;
    fields.push('used_bytes');
  }
  return Object.fromEntries(fields.map(key => [key, source[key]]));
}

export function hitRatio(hits, misses) {
  return hits || misses ? hits / (hits + misses) : null;
}

function readTraffic(local, { io, traffic }, elapsedMs) {
  const rates = project(traffic, [], ['age_ms', 'interval_ms', 'usenet_bps', 'usenet_delivery_bps']);
  if (rates && rates.interval_ms > 0 && rates.interval_ms <= 6000 && rates.age_ms + elapsedMs <= 6000) {
    local.traffic = rates;
  }
  if (local.traffic || (traffic === undefined && io && elapsedMs <= 6000)) {
    local.sampleUntil = Date.now() + 6001 - (rates?.age_ms ?? 0) - elapsedMs;
  }
  const totals = project(io, [], ['usenet_bytes', 'downloaded_articles', 'usenet_delivery_bytes',
    'usenet_disk_hits', 'usenet_disk_misses', 'usenet_ram_hits', 'usenet_ram_misses',
    'usenet_served_bytes', 'usenet_disk_bytes', 'usenet_ram_bytes', 'usenet_network_bytes']);
  if (!totals) return;
  // Shared and encrypted reads may have no single known answering path.
  const attributed = totals.usenet_disk_bytes + totals.usenet_ram_bytes + totals.usenet_network_bytes;
  if (attributed > totals.usenet_served_bytes) return;
  totals.unknown_bytes = totals.usenet_served_bytes - attributed;
  // The baseline can include socket gauges before Core has two rate samples.
  if (local.sampleUntil !== undefined && count(io.connected_sockets) && count(io.active_transfers)) {
    totals.connected_sockets = io.connected_sockets;
    totals.active_transfers = io.active_transfers;
  }
  local.io = totals;
}

const bodyOutcomes = {
  verified: ['Verified', 'Verified payload'], missing: ['Missing', 'Missing article'],
  timeout: ['Timeouts', 'Transfer timeout'], canceled: ['Canceled', 'Canceled transfer'],
  invalid: ['Invalid', 'Invalid payload'], unconfirmed: ['Unconfirmed', 'Unconfirmed failure'],
};

function bodySnapshot(data, uptime) {
  if (!count(uptime)) return;
  const keys = Object.keys(bodyOutcomes);
  const values = project(data, [], ['samples', ...keys]);
  if (!values || Object.keys(data).length !== 10 || values.samples > 64 ||
      values.samples !== keys.reduce((sum, key) => sum + values[key], 0)) return;
  const { latest, age_seconds: age, verified_age_seconds: verifiedAge } = data;
  if (!values.samples) {
    if (latest !== 'none' || age !== null || verifiedAge !== null) return;
  } else {
    if (typeof latest !== 'string' || !Object.hasOwn(bodyOutcomes, latest) || !values[latest] ||
        !count(age) || age > uptime) return;
    if (verifiedAge === null) {
      if (values.verified) return;
    } else if (!count(verifiedAge) || verifiedAge > uptime || verifiedAge < age ||
        (!values.verified && values.samples < 64) ||
        (latest === 'verified' && verifiedAge !== age)) return;
  }
  return { ...values, latest, age_seconds: age, verified_age_seconds: verifiedAge };
}

function retirementSnapshot(data) {
  if (!data || !count(data.age_seconds) || !['apply', 'restore', 'rebind'].includes(data.mode) ||
      !['ok', 'deferred', 'failed'].includes(data.status)) return;
  const { age_seconds, mode, status, stats: s } = data;
  const report = { age_seconds, mode, status };
  if (status !== 'ok') return Object.keys(data).length === 3 ? report : undefined;
  if (Object.keys(data).length !== 4 || !s || Object.keys(s).length !== 11 ||
      !count(s.grace_days) || s.grace_days < 14 || s.grace_days > 36500 ||
      !count(s.quota_bytes) || !s.quota_bytes || s.quota_bytes > 2 ** 31) return;
  const valid = (n, size) => count(n) && count(size) && size <= 2 ** 50 &&
    (n === 0 ? size === 0 : n <= size);
  const subset = (a, b) => valid(b.count - a.count, b.bytes - a.bytes);
  for (const key of ['active', 'referenced', 'unlinked', 'eligible', 'quarantined', 'moved', 'restored']) {
    const total = s[key];
    if (!total || Object.keys(total).length !== 2 || !valid(total.count, total.bytes)) return;
  }
  const { active, referenced, unlinked, moved, restored, growth_bytes_per_day: rate, days_to_quota: days } = s;
  if ((mode === 'rebind' && (s.eligible.count || rate !== null)) ||
      (!referenced.count && !(mode === 'rebind' && s.quarantined.count > 0)) ||
      active.bytes > 2 ** 31 || active.count !== referenced.count + unlinked.count ||
      active.bytes !== referenced.bytes + unlinked.bytes || !subset(s.eligible, unlinked) ||
      !subset(moved, s.quarantined) || !subset(restored, active) ||
      restored.count !== Number(mode === 'restore') || (mode !== 'apply' && moved.count) ||
      moved.count > 50 || moved.bytes > 32 * 1024 ** 2 ||
      (rate !== null && (!Number.isSafeInteger(rate) || Math.abs(rate) > 2 ** 32)) ||
      days !== (rate > 0 ? Math.ceil(Math.max(0, s.quota_bytes - active.bytes) / rate) : null)) return;
  return { ...report, stats: s };
}

export function usenetSnapshot(core, elapsedMs = 0) {
  if (core?.usenet === undefined) return { error: 'Core omitted Usenet statistics. Check the Core version.' };
  const u = core.usenet;
  const local = project(u, ['enabled', 'ready', 'degraded'], ['connections']);
  if (!local) return invalid('Core');
  const catalog = project(u.catalog, ['usage_known'],
    ['limit_bytes', 'releases', 'invalid', 'locked', 'unloaded', 'remnants'], 'usage_known');
  const window_cache = project(u.window_cache, ['enabled', 'ready'],
    ['limit_bytes', 'hits', 'misses', 'writes', 'refusals', 'evictions', 'corrupt'], 'ready');
  const window_warmup = project(u.window_warmup, ['enabled', 'ready', 'inflight', 'paused'],
    ['queued', 'enqueued', 'dropped', 'completed', 'skipped', 'failed', 'pauses', 'canceled',
      'fetch_starts', 'estimated_bytes', 'fetched_bytes']);
  if (!catalog || !window_cache || !window_warmup) return invalid('Core');
  if (local.enabled && local.ready) {
    const report = retirementSnapshot(u.retirement);
    if (report) local.retirement = report;
    readTraffic(local, core, elapsedMs);
    const body = core.sessions_visible === true && bodySnapshot(core.usenet_body, core.uptime_seconds);
    if (body) local.body = body;
  }
  return { ...local, catalog, window_cache, window_warmup };
}

const dayMs = 86400000;
function utc(day) {
  if (typeof day !== 'string' || !/^\d{4}-\d{2}-\d{2}$/.test(day)) return null;
  const ms = Date.parse(day);
  return Number.isFinite(ms) && new Date(ms).toISOString().slice(0, 10) === day ? ms : null;
}

function blank() {
  return Object.fromEntries(Object.keys(events).map(key => [key, 0n]));
}

export function historySnapshot(bridge) {
  const h = bridge?.history;
  if (h === undefined) return { error: 'Bridge omitted daily history. Check its version and counter store.' };
  if (h?.status === 'busy') return { error: 'Bridge history is busy. Refresh to try again.' };
  if (h?.status === 'degraded') return { error: 'Bridge history is degraded. Check the daily counter store.' };
  const today = utc(h?.today);
  if (h?.status !== 'ok' || today === null || !Array.isArray(h.rows) || h.rows.length > 120) {
    return invalid('Bridge');
  }
  const days = Array.from({ length: 30 }, (_, i) => ({
    day: new Date(today - (29 - i) * dayMs).toISOString().slice(0, 10), counts: blank(),
  }));
  const seen = new Set();
  for (const row of h.rows) {
    const date = utc(row?.day);
    if (date === null || date > today || date < today - 29 * dayMs ||
        !['sonarr', 'radarr'].includes(row.app) || !['torrent', 'usenet'].includes(row.protocol) ||
        !row.counts || typeof row.counts !== 'object' || Array.isArray(row.counts) ||
        !Object.keys(row.counts).length || Object.values(row.counts).some(n => !count(n) || !n)) {
      return invalid('Bridge');
    }
    if (row.protocol !== 'usenet') continue;
    const id = row.day + row.app;
    if (seen.has(id)) return invalid('Bridge');
    seen.add(id);
    const day = days[29 - (today - date) / dayMs];
    // Two individually safe counts can exceed Number's exact range together.
    for (const key of Object.keys(events)) day.counts[key] += BigInt(row.counts[key] ?? 0);
  }
  return days;
}

const refused = {
  admission_unavailable: 'Not ready', invalid_upload: 'Invalid upload',
  upload_busy: 'Upload slots full', slots_busy: 'Job slots full',
};
const responses = {
  admission_rejected: 'Other rejection', article_missing: 'Missing article',
  core_busy: 'Core busy', core_timeout: 'Core timeout', core_failure: 'Other Core response',
  core_malformed: 'Invalid Core reply', core_storage: 'Conflict or storage full',
  provider_timeout: 'Provider timeout', provider_other: 'Other provider error',
};
const operations = {
  staging_failure: 'Staging or cleanup', journal_failure: 'Journal write',
  bridge_storage: 'Space or quota errors', worker_failure: 'Worker', transport_failure: 'Transport',
};

const activityKeys = ['retries', 'refusals', ...Object.keys(refused), ...Object.keys(responses), ...Object.keys(operations)];
const sum = (c, group) => Object.keys(group).reduce((n, key) => n + c[key], 0);

function admissionWindow(data) {
  if (!data || Object.keys(data).length !== 10 || utc(data.today) === null || data.today.startsWith('0000') ||
      data.days !== 30 || data.window !== 256 || !count(data.samples) || data.samples > data.window) return;
  const { counts, samples } = data;
  if (!counts || typeof counts !== 'object' || Array.isArray(counts)) return;
  for (const name of ['wait', 'probe']) {
    const p95 = data[name + '_p95_ms'], p99 = data[name + '_p99_ms'];
    if (!samples) {
      if (p95 !== null || p99 !== null) return;
    } else if (!count(p95) || !count(p99) || p95 > p99 ||
        (Math.ceil(samples * 95 / 100) === Math.ceil(samples * 99 / 100) && p95 !== p99)) return;
  }
  if (data.status === 'degraded' && !Object.keys(counts).length) return data;
  const fields = [...activityKeys, 'new_jobs', 'deduplicated_posts', 'refused_retries'];
  if (data.status !== 'ok' || Object.keys(counts).length !== fields.length || !project(counts, [], fields) ||
      counts.refused_retries > counts.slots_busy || Math.min(Number.MAX_SAFE_INTEGER, sum(counts, refused)) > counts.refusals ||
      counts.bridge_storage > counts.staging_failure + counts.journal_failure) return;
  return data;
}

function bridgeSnapshot(body) {
  const history = historySnapshot(body);
  if (typeof body?.version !== 'string' || !/^\d{4}\.([1-9]|1[0-2])\.\d{1,10}$/.test(body.version)) return history;
  const admission = admissionWindow(body.usenet_admission);
  const result = admission ? { history, admission } : { history };
  const fields = ['slots_active', 'slots_peak', 'slots_limit', 'wait_ms', 'wait_count',
    'probe_ms', 'probe_count', ...activityKeys];
  const c = project(body.usenet_activity, [], fields);
  if (!c || Object.keys(body.usenet_activity).length !== fields.length || c.slots_limit !== 2 ||
      c.slots_active > c.slots_peak || c.slots_peak > c.slots_limit || c.wait_count !== c.probe_count ||
      (!c.probe_count && (c.wait_ms || c.probe_ms)) || sum(c, refused) > c.refusals ||
      sum(c, responses) > c.probe_count || c.bridge_storage > c.staging_failure + c.journal_failure) {
    return admission ? result : history;
  }
  return { ...result, activity: c };
}

export function trend(snapshot, length) {
  if (![1, 7, 30].includes(length)) return;
  const days = snapshot.slice(-length);
  const totals = blank();
  for (const day of days) {
    for (const key of Object.keys(events)) totals[key] += day.counts[key];
  }
  return { days, totals };
}

export async function watchUsenet(signal, receiveCore, receiveBridge, visibility = document, request = fetch, updates) {
  async function read(child, path, name, parse, capture) {
    const unavailable = { error: name + ' unavailable. Check the connection and refresh.' };
    try {
      const started = Date.now();
      const response = await request(path, {
        mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
        signal: AbortSignal.any([child, AbortSignal.timeout(8000)]),
      });
      if (response.status === 401) return { error: 'Reload and sign in as viewer.' };
      if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
      if (response.status === 404) return { error: 'Configure the optional ' + name + ' connection.' };
      if (!response.ok) return unavailable;
      const body = await response.json();
      capture?.(body);
      return parse(body, Math.max(0, Date.now() - started));
    } catch (error) {
      if (error.name === 'TimeoutError') return { error: name + ' timed out. Refresh to try again.' };
      return error.name === 'SyntaxError' ? invalid(name) : unavailable;
    }
  }
  // Core can refresh again while the first Bridge check is still pending.
  let core;
  function updateCore(data) {
    core = receiveCore(data);
  }
  const [, bridge] = await Promise.all([
    watchVisible(signal, visibility, {
      updates,
      read: (child, capture) => read(child, '/api/core', 'Core', usenetSnapshot, capture),
      pause: () => updateCore(null),
      receive: updateCore,
    }),
    watchVisible(signal, visibility, {
      updates,
      read: child => read(child, '/api/bridge', 'Bridge', bridgeSnapshot),
      receive: receiveBridge,
      once: true,
    }),
  ]);
  if (!signal.aborted) return { core, bridge };
}

function el(tag, cls, text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

function bytes(value) {
  if (value === null) return 'Unknown';
  if (value < 1024) return value + ' B';
  const unit = Math.floor(Math.log2(value) / 10);
  return (value / 1024 ** unit).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

function panel(title, label, tone) {
  const section = el('section', 'panel un-panel');
  const head = el('div', 'panel-head');
  head.append(el('h2', '', title));
  if (label) {
    const status = el('span', 'state', label);
    status.dataset.state = tone;
    head.append(status);
  }
  section.append(head);
  return section;
}

function stats(rows) {
  const list = el('dl', 'un-stats');
  for (const [label, value] of rows) {
    const pair = el('div', '');
    pair.append(el('dt', '', label), el('dd', '', value.toLocaleString()));
    list.append(pair);
  }
  return list;
}

function usage(data) {
  const { used_bytes: used, limit_bytes: limit } = data;
  const line = el('div', 'un-usage');
  line.append(el('strong', '', bytes(used)), el('span', '', limit ? ' of ' + bytes(limit) : ' · Unknown limit'));
  if (used !== null && limit) {
    const bar = meter(Math.min(used, limit), limit);
    if (used >= limit) bar.className = 'un-full';
    line.append(bar);
  }
  return line;
}

function state(data) {
  if (!data.enabled) return ['Disabled', 'off'];
  if (data.degraded) return [data.ready ? 'Ready · degraded' : 'Unavailable · degraded', 'error'];
  return data.ready ? ['Ready', 'online'] : ['Unavailable', 'error'];
}

// Catalog counts describe the current library. Cache and warmup event
// counters accumulate since startup and cannot establish a current problem.
export function currentIssues(u) {
  const issues = [];
  if (!u.enabled) return issues;
  const { catalog, window_cache: cache, window_warmup: warmup } = u;
  if (u.ready) {
    for (const [label, value] of [['Invalid manifests', catalog.invalid], ['Locked', catalog.locked],
      ['Unloaded', catalog.unloaded], ['Remnants', catalog.remnants]]) {
      if (value) issues.push(label + ' · ' + value.toLocaleString());
    }
    if (catalog.limit_bytes && catalog.used_bytes >= catalog.limit_bytes) issues.push('Catalog at limit');
  }
  if (cache.enabled) {
    if (!cache.ready) issues.push('Window cache unavailable');
    else if (cache.limit_bytes && cache.used_bytes >= cache.limit_bytes) issues.push('Window cache at limit');
  }
  if (warmup.enabled) {
    if (!warmup.ready) issues.push('Warmup unavailable');
    else if (warmup.paused) issues.push('Warmup paused');
  }
  return issues;
}

function rate(value) {
  if (!count(value)) return '—';
  const bits = value * 8;
  if (bits < 1000) return bits + ' bps';
  return bits < 1000000 ? (bits / 1000).toFixed(1) + ' kbps' : (bits / 1000000).toFixed(1) + ' Mbps';
}

function meter(value, limit) {
  const bar = el('progress', '');
  bar.max = limit;
  bar.value = value;
  bar.setAttribute('aria-hidden', 'true');
  return bar;
}

export function providerSignal(u, now = Date.now()) {
  if (!(now < u.sampleUntil) || !u.traffic) return 'Rates unavailable';
  if (u.traffic.usenet_bps) return 'Receiving payload';
  return u.io?.active_transfers ? 'Requests outstanding' : 'No payload this interval';
}

function provider(io, traffic, fresh) {
  const list = el('dl', 'un-provider');
  for (const [label, value, note] of [
    ['Provider download', rate(traffic?.usenet_bps), io && bytes(io.usenet_bytes) + ' downloaded'],
    ['FUSE delivery', rate(traffic?.usenet_delivery_bps), io && bytes(io.usenet_delivery_bytes) + ' delivered'],
    ['Connected sockets', fresh ? io?.connected_sockets ?? '—' : '—', 'Includes idle sockets'],
    ['Active transfers', fresh ? io?.active_transfers ?? '—' : '—', 'Includes setup'],
    ['Articles downloaded', io?.downloaded_articles ?? '—', 'Verified payloads'],
  ]) {
    const pair = el('div', '');
    pair.append(el('dt', '', label), el('dd', '', value.toLocaleString()));
    if (note) pair.append(el('dd', 'muted', note));
    list.append(pair);
  }
  return list;
}

function transferAge(seconds) {
  if (seconds === null) return 'None recorded';
  if (seconds < 60) return seconds + ' s ago';
  if (seconds < 3600) return Math.floor(seconds / 60) + ' min ago';
  if (seconds < 86400) return Math.floor(seconds / 3600) + ' h ago';
  return Math.floor(seconds / 86400).toLocaleString() + ' d ago';
}

function bodyPanel(body) {
  const section = panel('Article transfers');
  section.classList.add('un-body');
  if (!body?.samples) {
    section.append(el('p', 'un-note', body ? 'No completed transfers' : 'Transfer history unavailable'));
    return section;
  }
  const older = body.age_seconds >= 300;
  if (older) section.classList.add('un-past');
  const label = el('span', 'muted', body.samples + ' of 64 · At refresh');
  section.firstChild.append(label);
  const latest = el('div', 'un-latest');
  if (older) latest.append(el('strong', 'un-past-label', 'Past activity'));
  latest.append(el('span', 'muted', 'Latest'), el('strong', '', bodyOutcomes[body.latest][1]),
    el('span', '', transferAge(body.age_seconds)), el('span', 'muted', 'Last verified'),
    el('strong', '', transferAge(body.verified_age_seconds)));
  const list = el('dl', 'un-outcomes');
  for (const [key, [title]] of Object.entries(bodyOutcomes)) {
    const row = el('div', 'un-outcome-' + key);
    const value = el('dd', '', String(body[key]));
    value.append(meter(body[key], body.samples));
    row.append(el('dt', '', title), value);
    list.append(row);
  }
  const help = el('details', 'un-body-help');
  help.append(el('summary', '', 'How to read these outcomes'),
    el('p', 'un-note', 'Core counts completed BODY fetches across all lanes, excluding cache hits and STAT checks. ' +
      'A missing article was confirmed absent. Invalid payloads failed verification. Timeouts include local deadlines. ' +
      'Cancellation includes interrupted background work. Other failures remain unconfirmed.'),
    el('p', 'un-note', 'Ages are measured at refresh. Past activity means the latest fetch ended at least five minutes ago. ' +
      'The last verified transfer can predate this window. These observations cannot establish current availability.'));
  section.append(latest, list, help);
  return section;
}

function lookup(label, hits, misses) {
  const box = el('div', 'un-lookup');
  const ratio = hitRatio(hits, misses);
  const caption = el('div', 'un-caption');
  let share = 'No lookups';
  if (ratio !== null) {
    share = (ratio * 100).toFixed(1) + '% hits';
    if (hits && ratio < .001) share = '<0.1% hits';
    if (misses && ratio > .999) share = '>99.9% hits';
  }
  caption.append(el('span', '', label), el('strong', '', share));
  box.append(caption);
  if (ratio !== null) box.append(meter(ratio, 1));
  box.append(el('p', 'muted', hits.toLocaleString() + ' hits · ' + misses.toLocaleString() + ' misses'));
  return box;
}

function libraryReads(u) {
  const { io, window_cache: disk } = u;
  const section = el('details', 'panel un-panel un-library');
  section.append(el('summary', '', 'Library reads'));
  const body = el('div', 'un-reads');
  const hits = el('div', 'un-hits');
  if (disk.enabled && disk.ready) hits.append(lookup('Disk windows', io.usenet_disk_hits, io.usenet_disk_misses));
  hits.append(lookup('Article RAM', io.usenet_ram_hits, io.usenet_ram_misses));
  const sources = el('dl', 'un-sources');
  for (const [label, value] of [['Library total', io.usenet_served_bytes], ['Disk', io.usenet_disk_bytes],
    ['RAM', io.usenet_ram_bytes], ['Network', io.usenet_network_bytes], ['Unattributed', io.unknown_bytes]]) {
    const pair = el('div', '');
    pair.append(el('dt', '', label), el('dd', '', bytes(value)));
    if (io.usenet_served_bytes && label !== 'Library total') pair.append(meter(value, io.usenet_served_bytes));
    sources.append(pair);
  }
  body.append(hits, sources);
  section.append(body, el('p', 'un-note',
    'Library bytes include partial reads. Shared or encrypted reads can lack a single source. FUSE counts only successful replies.'));
  return section;
}

function localPanel(u) {
  const [labelState, tone] = state(u);
  const section = panel('Provider activity', 'Library · ' + labelState, tone);
  const content = el('div', 'un-local');
  // A slow Bridge response can delay the first paint after Core responds.
  const fresh = Date.now() < u.sampleUntil;
  const traffic = fresh ? u.traffic : undefined;
  const sampled = u.io || traffic;
  const label = traffic ? 'At refresh · ' + traffic.interval_ms + ' ms sample' : 'At refresh · rates unavailable';
  const status = el('div', 'un-signal');
  const message = !u.enabled ? 'Usenet disabled' : !u.ready ? 'Local library unavailable' : providerSignal(u);
  status.append(el('strong', '', message), el('span', '', sampled ? label : 'No rate sample'));
  content.append(status, el('p', '', 'Connection limit · ' + (u.connections || 'Unknown')));
  section.append(content);
  if (u.enabled && u.ready) section.append(provider(u.io, traffic, fresh));
  section.append(el('p', 'un-note', 'Totals since Core started. Socket counts cannot establish provider health or playback.'));
  const issues = currentIssues(u);
  if (issues.length) {
    const list = el('ul', 'un-issues');
    list.setAttribute('aria-label', 'Current conditions');
    for (const issue of issues) list.append(el('li', '', issue));
    section.append(list);
  }
  return section;
}

function maintenance(report, catalog) {
  const section = panel('Catalog maintenance');
  section.classList.add('un-maintenance');
  if (!report) {
    section.append(el('p', 'un-note', 'No maintenance report was available when Core started.'));
    return section;
  }
  const { age_seconds: age, mode, status, stats: s } = report;
  const overdue = age > 36 * 3600;
  const outcome = { ok: 'Completed', failed: 'Failed', deferred: 'Deferred' }[status];
  const run = { apply: 'Cleanup', restore: 'Restore', rebind: 'Rebind' }[mode] + ' · ' + transferAge(age);
  const label = el('span', 'state', (overdue ? 'Overdue · ' : '') + outcome);
  label.dataset.state = status === 'failed' ? 'error' : overdue || !s ? 'off' : 'online';
  section.firstChild.append(el('span', 'muted', run), label);
  if (!s) {
    section.append(el('p', 'un-note', 'This run did not confirm the inventory. Counts and estimates are unavailable.'));
    return section;
  }
  const total = item => item.count.toLocaleString() + ' · ' + bytes(item.bytes);
  const days = value => value.toLocaleString() + (value === 1 ? ' day' : ' days');
  const rate = s.growth_bytes_per_day;
  const growth = rate === null ? 'Unknown' : (rate > 0 ? '+' : rate < 0 ? '−' : '') + bytes(Math.abs(rate));
  const estimate = !overdue && s.quota_bytes === catalog.limit_bytes && s.days_to_quota !== null
    ? days(s.days_to_quota) : 'Unknown';
  const groups = el('div', 'un-inventory');
  groups.append(
    stats([['Referenced', total(s.referenced)], ['Unlinked', total(s.unlinked)], ['Eligible', total(s.eligible)]]),
    stats([['Quarantined', total(s.quarantined)], ['Moved this run', total(s.moved)], ['Restored this run', total(s.restored)]]),
    stats([['Grace period', days(s.grace_days)], ['Net growth per day', growth], ['Estimated time to quota', estimate]]));
  section.append(groups, el('p', 'un-note',
    'These figures reflect the last check. Eligible manifests could free catalog space, but batch limits may delay moves. ' +
    'Quarantined files still use disk space. Growth uses up to seven days of checks.'));
  return section;
}

function storage(u) {
  const { catalog: c, window_cache: w, window_warmup: job } = u;
  const cards = el('div', 'un-cards');
  const catalog = panel('Catalog');
  catalog.append(usage(c));
  if (u.ready) {
    const remaining = c.usage_known && c.limit_bytes ? Math.max(0, c.limit_bytes - c.used_bytes) : null;
    catalog.append(stats([['Space left', bytes(remaining)], ['Releases', c.releases], ['Invalid manifests', c.invalid],
      ['Locked', c.locked], ['Unloaded', c.unloaded], ['Remnants', c.remnants]]));
  } else catalog.append(el('p', 'un-note', 'Catalog counts unavailable until the library opens.'));

  const cache = panel('Window cache', ...state(w));
  if (w.enabled) cache.append(usage(w));
  if (w.enabled && w.ready) {
    cache.append(stats([['Hits', w.hits], ['Misses', w.misses], ['Writes', w.writes],
      ['Refusals', w.refusals], ['Evictions', w.evictions], ['Corrupt records', w.corrupt]]));
  } else cache.append(el('p', 'un-note', 'No window cache measurements available.'));

  const warm = panel('Warmup', ...state(job));
  if (job.enabled && job.ready) {
    const activity = el('div', 'un-usage');
    activity.append(el('strong', '', job.queued.toLocaleString() + ' queued'),
      el('span', '', job.inflight ? ' · In flight' : ' · No file in flight'));
    warm.append(activity, stats([['Paused', job.paused ? 'Yes' : 'No'], ['Completed', job.completed],
      ['Failed', job.failed], ['Estimated', bytes(job.estimated_bytes)], ['Fetched', bytes(job.fetched_bytes)]]));
    const details = el('details', 'un-extra');
    details.append(el('summary', '', 'More warmup counters'),
      stats([['Enqueued', job.enqueued], ['Dropped', job.dropped], ['Skipped', job.skipped],
        ['Pauses', job.pauses], ['Canceled', job.canceled], ['Fetch starts', job.fetch_starts]]));
    warm.append(details);
  } else warm.append(el('p', 'un-note', 'No warmup measurements available.'));
  cards.append(catalog, cache, warm);
  const details = el('details', 'un-storage');
  details.append(el('summary', 'panel', 'Storage & warmup'), cards,
    el('p', 'un-scope', 'Cache and warmup event counts cover the current Core process.'));
  if (u.ready) details.append(maintenance(u.retirement, c));
  return details;
}

function chart(days, event, total) {
  const box = el('div', 'un-chart');
  const caption = el('p', 'un-caption');
  const range = days.length === 1 ? days[0].day : days[0].day + ' – ' + days.at(-1).day;
  caption.append(el('strong', '', events[event] + ' · ' + total.toLocaleString()),
    el('span', '', range + ' UTC'));
  box.append(caption);
  if (!total || days.length === 1) {
    if (!total) box.append(el('p', 'muted', 'No such events recorded in this period.'));
    return box;
  }
  const peak = days.reduce((max, day) => day.counts[event] > max ? day.counts[event] : max, 0n);
  const plot = el('div', 'un-plot');
  const short = days.length === 7;
  if (short && peak < 10000n) plot.classList.add('un-labeled');
  plot.setAttribute('aria-hidden', 'true');
  const details = el('details', 'un-days');
  const values = [];
  for (const { day, counts } of days) {
    const value = counts[event];
    values.push([day, value]);
    const column = el('div', 'un-column');
    column.title = day + ' UTC · ' + value.toLocaleString();
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('viewBox', '0 0 100 100');
    svg.setAttribute('preserveAspectRatio', 'none');
    const bar = document.createElementNS(svg.namespaceURI, 'rect');
    const height = Number(value) / Number(peak) * 100;
    bar.setAttribute('y', 100 - height);
    bar.setAttribute('height', height);
    bar.setAttribute('width', 100);
    svg.append(bar);
    column.append(svg);
    if (short) {
      if (peak < 10000n) column.append(el('strong', '', value.toString()));
      column.append(el('span', '', day.slice(5)));
    }
    plot.append(column);
  }
  details.append(el('summary', '', 'Daily counts · peak ' + peak.toLocaleString()), stats(values));
  box.append(plot);
  if (!short) {
    const labels = el('div', 'un-axis');
    labels.setAttribute('aria-hidden', 'true');
    for (const index of [0, 7, 14, 21, 29]) labels.append(el('span', '', days[index].day.slice(5)));
    box.append(labels);
  }
  box.append(details);
  return box;
}

function admissionPanel(c) {
  const section = panel('Bridge admission');
  section.classList.add('un-admission');
  section.firstChild.append(el('span', 'muted', 'Since Bridge started'));
  const rows = [['Job slots', c.slots_active + ' / ' + c.slots_limit], ['Peak slots', c.slots_peak],
    ['Retries', c.retries], ['Refusals', c.refusals], ['Completed probes', c.probe_count]];
  for (const [label, ms, n] of [['Mean wait', c.wait_ms, c.wait_count], ['Mean probe', c.probe_ms, c.probe_count]]) {
    if (n) rows.push([label, ms && ms < n ? '<1 ms' : (ms / n).toLocaleString(undefined, { maximumFractionDigits: 1 }) + ' ms']);
  }
  const pressure = c.slots_active === c.slots_limit ? 'Job slots full at refresh' : 'Job slots in use at refresh';
  const occupancy = el('div', 'un-slots');
  const slots = meter(c.slots_active, c.slots_limit);
  if (c.slots_active === c.slots_limit) slots.className = 'un-saturated';
  occupancy.append(slots, el('span', '', pressure));
  section.append(occupancy, stats(rows), el('p', 'un-note', c.probe_count ?
    'Both means cover the same completed probes, including errors. Wait runs from slot reservation to probe start.' :
    'No completed probes to time.'), causeDetails(c));
  return section;
}

function causeDetails(c) {
  const causes = el('details', 'un-causes ' + (c.slots_limit ? 'un-process-causes' : 'un-retained-causes'));
  const columns = el('div', 'un-cause-groups');
  for (const [name, group] of [['Before acceptance', refused], ['Core replies', responses], ['Bridge operations', operations]]) {
    const column = el('div', '');
    column.append(el('h3', '', name), stats(Object.entries(group).map(([key, label]) => [label, c[key]])));
    columns.append(column);
  }
  causes.append(el('summary', '', 'Refusals and failure causes'), columns,
    el('p', 'un-note', 'Space or quota errors are included in staging and journal counts. ' +
      'Provider errors require an explicit Core signal. ' +
      'A retry is a new claim after a saved failure. Refusals happen before a job is accepted.'));
  return causes;
}

function retainedPanel(data) {
  const section = panel('Admission events');
  section.classList.add('un-retained');
  section.firstChild.append(el('span', 'muted', '30 UTC days through ' + data.today));
  if (data.status === 'degraded') {
    section.append(el('p', 'un-note', 'Counter store degraded. Retained counts are unavailable.'));
    return section;
  }
  const c = data.counts;
  const rows = [['New jobs', c.new_jobs], ['Retries', c.retries], ['Duplicate posts', c.deduplicated_posts],
    ['Refusals', c.refusals], ['Refused retries', c.refused_retries]];
  section.append(stats(rows));
  const signals = el('dl', 'un-signals');
  for (const [key, title] of [['slots_busy', 'Job slot refusals'], ['upload_busy', 'Upload slot refusals'],
    ['provider_timeout', 'Provider timeouts'], ['provider_other', 'Other provider errors']]) {
    const item = el('div', '');
    item.append(el('dt', '', title), el('dd', c[key] ? 'un-observed' : '', c[key].toLocaleString()));
    signals.append(item);
  }
  section.append(signals, el('p', 'un-note', 'New jobs exclude retries. Refused retries are a subset of job slot refusals. ' +
    'Counts can overlap and have gaps. Today is partial.'), causeDetails(c));
  return section;
}

function timingPanel(data) {
  const section = panel('Recent probes');
  section.classList.add('un-times');
  section.firstChild.append(el('span', 'muted', data.samples + ' of 256 · This process'));
  if (!data.samples) {
    section.append(el('p', 'un-note', 'No completed probes in this process.'));
    return section;
  }
  const peak = Math.max(data.wait_p99_ms, data.probe_p99_ms);
  const values = [['Wait p95', data.wait_p95_ms], ['Wait p99', data.wait_p99_ms],
    ['Probe p95', data.probe_p95_ms], ['Probe p99', data.probe_p99_ms]];
  const rows = stats(values.map(([label, ms]) => [label, ms.toLocaleString() + ' ms']));
  if (peak) {
    for (const [i, row] of Array.from(rows.children).entries()) row.append(meter(values[i][1], peak));
  }
  section.append(rows, el('p', 'un-note', 'Wait starts at slot reservation. Probe covers submission to Core and reply validation, including errors. ' +
    'Bars share the largest p99 as their scale.'));
  return section;
}

function historyPanel(snapshot, selection) {
  const section = panel('Import failures & holds');
  if (snapshot.error) {
    section.append(el('p', 'un-note', snapshot.error));
    return section;
  }
  const periods = el('div', 'un-periods');
  const measures = el('div', 'un-measures');
  const output = el('div', '');
  const announcement = el('p', 'visually-hidden');
  announcement.setAttribute('role', 'status');
  for (const [group, label] of [[periods, 'UTC calendar days'], [measures, 'Daily series']]) {
    group.setAttribute('role', 'group');
    group.setAttribute('aria-label', label);
  }
  for (const days of [1, 7, 30]) {
    const button = el('button', '', days === 1 ? 'Today' : days + ' days');
    button.value = days;
    button.onclick = () => { selection.length = days; update(); };
    periods.append(button);
  }
  for (const [key, label] of Object.entries(events)) {
    const button = el('button', '');
    button.value = key;
    button.append(el('span', '', label), el('strong', ''));
    button.onclick = () => { selection.event = key; update(); };
    measures.append(button);
  }
  function update() {
    const { length, event } = selection;
    const { days, totals } = trend(snapshot, length);
    for (const b of periods.children) b.setAttribute('aria-pressed', Number(b.value) === length);
    for (const b of measures.children) {
      b.setAttribute('aria-pressed', b.value === event);
      b.lastChild.textContent = totals[b.value].toLocaleString();
    }
    output.replaceChildren(chart(days, event, totals[event]));
    const period = length === 1 ? ' today in UTC' : ' over ' + length + ' UTC calendar days';
    announcement.textContent = events[event] + period + ', ' + totals[event].toLocaleString();
  }
  section.firstChild.append(periods);
  section.append(measures, announcement, output, el('p', 'un-note',
    'Bridge history updates on manual refresh. Totals include the partial UTC day at that check. ' +
    'Checks can be off and records can have gaps. ' +
    'One job may have several history rows. Rejection reasons are unavailable by day.'));
  update();
  return section;
}

async function render(container, { signal, updates }) {
  const local = el('div', 'view un-core');
  const history = el('div', 'view un-bridge');
  const selection = { length: 7, event: 'rejected' };
  const checking = el('p', 'muted', 'Checking Bridge…');
  history.append(checking);
  updates.onPause(() => { checking.textContent = 'No Bridge sample.'; });
  local.append(el('p', 'muted', 'Checking Core…'));
  container.replaceChildren(local, history);

  const expanded = new Map();
  let expiry;
  function showCore(core) {
    updates.clear(expiry);
    let focused;
    for (const selector of ['.un-storage', '.un-extra', '.un-library', '.un-body-help']) {
      const details = local.querySelector(selector);
      if (!details) continue;
      expanded.set(selector, details.open);
      if (details.querySelector(':scope > summary') === document.activeElement) focused = selector;
    }
    if (!core) {
      local.replaceChildren(el('p', 'muted', updates.paused ? 'No Core sample.' : 'Checking Core…'));
      return 'Usenet paused while hidden.';
    }
    if (core.error) {
      local.replaceChildren(el('p', 'panel un-note', core.error));
      return core.error;
    }
    local.replaceChildren(localPanel(core));
    if (core.sampleUntil) {
      expiry = updates.after(() => local.firstChild.replaceWith(localPanel(core)), Math.max(0, core.sampleUntil - Date.now()));
    }
    if (core.enabled && core.ready) local.append(bodyPanel(core.body));
    if (core.enabled) local.append(storage(core));
    if (core.io) local.append(libraryReads(core));
    for (const [selector, open] of expanded) {
      const details = local.querySelector(selector);
      if (!details) continue;
      details.open = open;
      if (selector === focused) details.querySelector('summary').focus({ preventScroll: true });
    }
    return 'Local Usenet status. ' + state(core)[0] + '.';
  }
  function showBridge(bridge) {
    const daily = bridge.history ?? bridge;
    const focused = history.querySelector('button:focus')?.value;
    let focusedDetails;
    for (const details of history.querySelectorAll('details')) {
      expanded.set(details.className, details.open);
      if (details.querySelector('summary') === document.activeElement) focusedDetails = details.className;
    }
    const panels = [];
    if (!daily.error || bridge.activity || bridge.admission) {
      panels.push(el('p', 'muted un-receipt', 'Bridge received ' + new Date().toLocaleTimeString([], { hourCycle: 'h23' })));
    }
    if (bridge.activity) panels.push(admissionPanel(bridge.activity));
    if (bridge.admission) {
      const row = el('div', 'un-window');
      row.append(retainedPanel(bridge.admission), timingPanel(bridge.admission));
      panels.push(row);
    }
    if (!bridge.activity || !bridge.admission) {
      const missing = [!bridge.activity && 'Process counters', !bridge.admission && 'Retained counts and recent timings']
        .filter(Boolean).join(' · ');
      panels.push(el('p', 'un-missing muted', 'Bridge admission unavailable · ' + missing));
    }
    history.replaceChildren(...panels, historyPanel(daily, selection));
    for (const details of history.querySelectorAll('details')) {
      details.open = expanded.get(details.className) ?? false;
      if (focusedDetails === details.className) details.querySelector('summary').focus({ preventScroll: true });
    }
    if (focused) Array.from(history.querySelectorAll('button')).find(b => b.value === focused)?.focus({ preventScroll: true });
    return daily.error || 'Bridge history refreshed.';
  }
  const result = await watchUsenet(signal, showCore, showBridge, document, fetch, updates);
  if (result) return [result.core, result.bridge].filter(Boolean).join(' ');
}
