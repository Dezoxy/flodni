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

export function usenetSnapshot(core) {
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
      const response = await request(path, {
        mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
        signal: AbortSignal.any([child, AbortSignal.timeout(8000)]),
      });
      if (response.status === 401) return { error: 'Reload and sign in as viewer.' };
      if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
      if (response.status === 404) return { error: 'Configure the optional ' + name + ' connection.' };
      if (!response.ok) return unavailable;
      return parse(await response.json());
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
      read: child => read(child, '/api/bridge', 'Bridge', historySnapshot),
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
    const meter = el('progress', '');
    meter.max = limit;
    meter.value = Math.min(used, limit);
    meter.setAttribute('aria-hidden', 'true');
    if (used >= limit) meter.className = 'un-full';
    line.append(meter);
  }
  return line;
}

function state(data) {
  if (!data.enabled) return ['Disabled', 'off'];
  if (data.degraded) return [data.ready ? 'Ready · degraded' : 'Unavailable · degraded', 'error'];
  return data.ready ? ['Ready', 'online'] : ['Unavailable', 'error'];
}

function localPanel(u) {
  const section = panel('Local readiness', ...state(u));
  const content = el('div', 'un-local');
  content.append(el('p', '', 'This check does not test the provider or playback.'),
    el('p', '', 'Connection limit · ' + (u.connections || 'Unknown')));
  section.append(content);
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
  return cards;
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

  let expanded = false;
  function showCore(core) {
    const details = local.querySelector('.un-extra');
    if (details) expanded = details.open;
    const focused = details?.contains(document.activeElement);
    if (!core) {
      local.replaceChildren(el('p', 'muted', 'Checking Core…'));
      return 'Usenet paused while hidden.';
    }
    if (core.error) {
      local.replaceChildren(el('p', 'panel un-note', core.error));
      return core.error;
    }
    local.replaceChildren(localPanel(core));
    if (core.enabled) {
      local.append(storage(core), el('p', 'un-scope',
        'Cache and warmup event counts cover the current Core process.'));
      const next = local.querySelector('.un-extra');
      if (next) {
        next.open = expanded;
        if (focused) next.querySelector('summary').focus({ preventScroll: true });
      }
    }
    return 'Local Usenet status. ' + state(core)[0] + '.';
  }
  function showBridge(bridge) {
    history.replaceWith(historyPanel(bridge));
    return bridge.error || 'Bridge history refreshed.';
  }
  const result = await watchUsenet(signal, showCore, showBridge);
  if (result) return [result.core, result.bridge].filter(Boolean).join(' ');
}
