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
  if (local.enabled && local.ready) readTraffic(local, core, elapsedMs);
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

function bridgeSnapshot(body) {
  const history = historySnapshot(body);
  const fields = ['slots_active', 'slots_peak', 'slots_limit', 'wait_ms', 'wait_count',
    'probe_ms', 'probe_count', 'retries', 'refusals', ...Object.keys(refused),
    ...Object.keys(responses), ...Object.keys(operations)];
  const c = project(body?.usenet_activity, [], fields);
  const sum = group => Object.keys(group).reduce((n, key) => n + c[key], 0);
  if (!c || typeof body.version !== 'string' || !/^\d{4}\.([1-9]|1[0-2])\.\d{1,10}$/.test(body.version) ||
      Object.keys(body.usenet_activity).length !== fields.length || c.slots_limit !== 2 ||
      c.slots_active > c.slots_peak || c.slots_peak > c.slots_limit || c.wait_count !== c.probe_count ||
      (!c.probe_count && (c.wait_ms || c.probe_ms)) || sum(refused) > c.refusals ||
      sum(responses) > c.probe_count || c.bridge_storage > c.staging_failure + c.journal_failure) return history;
  return { history, activity: c };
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

export async function watchUsenet(signal, receiveCore, receiveBridge, visibility = document, request = fetch) {
  async function read(child, path, name, parse) {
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
      read: child => read(child, '/api/core', 'Core', usenetSnapshot),
      pause: () => updateCore(null),
      receive: updateCore,
    }),
    watchVisible(signal, visibility, {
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
  const section = panel('Local readiness', ...state(u));
  const content = el('div', 'un-local');
  // A slow Bridge response can delay the first paint after Core responds.
  const fresh = Date.now() < u.sampleUntil;
  const traffic = fresh ? u.traffic : undefined;
  const sampled = u.io || traffic;
  const label = traffic ? 'At refresh · ' + traffic.interval_ms + ' ms sample' : 'At refresh · rates unavailable';
  content.append(el('p', '', sampled ? label + ' · Totals since Core started' : 'This check does not test the provider or playback.'),
    el('p', '', 'Connection limit · ' + (u.connections || 'Unknown')));
  section.append(content);
  if (sampled) section.append(provider(u.io, traffic, fresh));
  const issues = currentIssues(u);
  if (issues.length) {
    const list = el('ul', 'un-issues');
    list.setAttribute('aria-label', 'Current conditions');
    for (const issue of issues) list.append(el('li', '', issue));
    section.append(list);
  }
  return section;
}

function storage(u) {
  const { catalog: c, window_cache: w, window_warmup: job } = u;
  const cards = el('div', 'un-cards');
  const catalog = panel('Catalog');
  catalog.append(usage(c));
  if (u.ready) {
    catalog.append(stats([['Releases', c.releases], ['Invalid manifests', c.invalid],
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
  const causes = el('details', 'un-causes');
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
  section.append(stats(rows), el('p', 'un-note', c.probe_count ?
    'Both means cover the same completed probes, including errors. Wait runs from slot reservation to probe start.' :
    'No completed probes to time.'), causes);
  return section;
}

function historyPanel(snapshot) {
  const section = panel('Import failures & holds');
  if (snapshot.error) {
    section.append(el('p', 'un-note', snapshot.error));
    return section;
  }
  let length = 7, event = 'rejected';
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
    button.onclick = () => { length = days; update(); };
    periods.append(button);
  }
  for (const [key, label] of Object.entries(events)) {
    const button = el('button', '');
    button.value = key;
    button.append(el('span', '', label), el('strong', ''));
    button.onclick = () => { event = key; update(); };
    measures.append(button);
  }
  function update() {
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

async function render(container, { signal }) {
  const local = el('div', 'view');
  const history = el('p', 'muted', 'Checking Bridge…');
  local.append(el('p', 'muted', 'Checking Core…'));
  container.replaceChildren(local, history);

  const expanded = new Map();
  function showCore(core) {
    let focused;
    for (const selector of ['.un-storage', '.un-extra', '.un-library']) {
      const details = local.querySelector(selector);
      if (!details) continue;
      expanded.set(selector, details.open);
      if (details.querySelector(':scope > summary') === document.activeElement) focused = selector;
    }
    if (!core) {
      local.replaceChildren(el('p', 'muted', 'Checking Core…'));
      return 'Usenet paused while hidden.';
    }
    if (core.error) {
      local.replaceChildren(el('p', 'panel un-note', core.error));
      return core.error;
    }
    local.replaceChildren(localPanel(core));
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
    if (bridge.activity) history.before(admissionPanel(bridge.activity));
    history.replaceWith(historyPanel(daily));
    return daily.error || 'Bridge history refreshed.';
  }
  const result = await watchUsenet(signal, showCore, showBridge);
  if (result) return [result.core, result.bridge].filter(Boolean).join(' ');
}
