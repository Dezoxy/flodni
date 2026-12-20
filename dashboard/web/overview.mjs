export const view = { id: 'overview', title: 'Overview', group: 'Monitor', icon: 'overview', render };

const count = n => Number.isSafeInteger(n) && n >= 0;
const optional = n => n === null || count(n);
const number = n => n == null ? '—' : n.toLocaleString();
const now = () => Math.floor(Date.now() / 1000);

function safeTitle(value) {
  if (typeof value !== 'string' || !value.trim() || new TextEncoder().encode(value).length > 160 ||
      !/^[\p{L}0-9 ()+'’-]+$/u.test(value) ||
      /[a-z0-9]{24}|[a-f0-9]{8}|\d{1,3}(?:[ -]+\d{1,3}){3}/i.test(value) ||
      /\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|tmdb|imdb|tvdb|tt\d{7,})\b/i.test(value)) {
    return 'Hidden title';
  }
  return value;
}

function session(row) {
  if (!['torrent', 'usenet', 'unknown'].includes(row?.source) || typeof row.confirmed !== 'boolean' ||
      !count(row.size_bytes) || ![row.first_byte_ms, row.player_offset, row.ahead_bytes].every(optional)) return null;
  const { title, confirmed, source, first_byte_ms, player_offset, ahead_bytes, size_bytes } = row;
  return { title: safeTitle(title), confirmed, source, first_byte_ms, player_offset, ahead_bytes, size_bytes };
}

export function summary(core, elapsed = 0) {
  if (typeof core?.version !== 'string' || !/^(dev|v?\d{4}\.(?:[1-9]|1[0-2])\.\d{1,10})$/.test(core.version) ||
      !count(core.open_sessions) || !count(core.uptime_seconds) || !core.memory) return null;
  const { used_bytes: used, active_bytes: active, budget_bytes: budget, entries } = core.memory;
  if (![used, active, budget, entries].every(count)) return null;
  let rows = null;
  if ('sessions_visible' in core || 'sessions' in core) {
    if (typeof core.sessions_visible !== 'boolean' || !Array.isArray(core.sessions) ||
        core.sessions.length > Math.min(core.open_sessions, 64) ||
        (!core.sessions_visible && core.sessions.length)) return null;
    if (core.sessions_visible) {
      rows = core.sessions.map(session);
      if (rows.includes(null)) return null;
    }
  }
  let swarm = null, stale = false;
  if (core.swarm !== null) {
    if (!core.swarm) return null;
    const { active, peers, seeders, rate_bps: rate, age_seconds } = core.swarm;
    if (![active, peers, rate, age_seconds].every(count) || !optional(seeders)) return null;
    const age = age_seconds + elapsed;
    stale = age > 45;
    if (!stale) swarm = { active, peers, seeders, rate, age, sampledAt: core.uptime_seconds - age_seconds };
  }
  return { version: core.version, uptime: core.uptime_seconds, used, active, budget, entries,
    total: core.open_sessions, rows, swarm, stale };
}

// Core reports both clocks in whole seconds. A single observation can
// round to adjacent uptime seconds. Request delay affects only its position
// and expiry, never its identity.
export function timeline() {
  let runs = [], gap = false, lastUptime, lastSample;
  return (time, swarm, uptime) => {
    runs = runs.map(run => run.filter(p => p.at >= time - 300 && p.at <= time)).filter(run => run.length);
    if (uptime !== undefined) {
      if (uptime < lastUptime) {
        gap = true;
        lastSample = undefined;
      }
      lastUptime = uptime;
    }
    if (!swarm) {
      gap = true;
      return runs;
    }
    const at = time - swarm.age;
    const previous = runs.at(-1)?.at(-1);
    const interval = lastSample === undefined ? Infinity : swarm.sampledAt - lastSample;
    if (previous && (interval <= 1 || at <= previous.at)) return runs;
    if (gap || !previous || interval > 22 || at - previous.at > 22) runs.push([]);
    runs.at(-1).push({ at, rate: swarm.rate });
    lastSample = swarm.sampledAt;
    gap = false;
    return runs;
  };
}

const record = timeline();

export function rateLabel(bytes) {
  if (bytes == null) return '—';
  const bits = bytes * 8;
  if (bits < 1000) return bits + ' bps';
  return bits < 1000000 ? (bits / 1000).toFixed(1) + ' kbps' : (bits / 1000000).toFixed(1) + ' Mbps';
}

function size(bytes) {
  if (bytes == null) return '—';
  if (bytes < 1024) return bytes + ' B';
  const power = Math.floor(Math.log2(bytes) / 10);
  return (bytes / 1024 ** power).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][power];
}

function duration(seconds) {
  if (seconds >= 86400) return Math.floor(seconds / 86400) + 'd ' + Math.floor(seconds / 3600) % 24 + 'h';
  if (seconds >= 3600) return Math.floor(seconds / 3600) + 'h ' + Math.floor(seconds / 60) % 60 + 'm';
  return seconds >= 60 ? Math.floor(seconds / 60) + 'm' : seconds + 's';
}

async function read(signal, request) {
  const started = now();
  try {
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 404) return [null, 'Core disabled. Check Dashboard settings.'];
    if (response.status === 401) return [null, 'Sign in again to check Core.'];
    if (response.status === 403) return [null, 'Access denied. Check the proxy settings.'];
    if (response.ok) {
      const core = await response.json();
      const data = summary(core, Math.max(0, now() - started));
      if (data) return [data];
      return [null, 'Invalid Core response. Check the Dashboard version.'];
    }
  } catch (error) {
    if (error?.name === 'TimeoutError') return [null, 'Core timed out. Refresh to retry.'];
  }
  return [null, 'Core unavailable. Check the connection.'];
}

export function watch(signal, receive, visibility = document, request = fetch) {
  let interval, expiry, pending;
  async function poll() {
    if (pending || signal.aborted || visibility.hidden) return;
    const controller = new AbortController();
    pending = controller;
    const [data, error] = await read(controller.signal, request);
    if (controller.signal.aborted) return;
    pending = null;
    clearTimeout(expiry);
    if (data?.swarm) {
      expiry = setTimeout(() => receive({ ...data, stale: true, swarm: null }), (46 - data.swarm.age) * 1000);
    }
    return receive(data, error);
  }
  function stop() {
    clearInterval(interval);
    clearTimeout(expiry);
    pending?.abort();
    pending = null;
  }
  function resume() {
    stop();
    if (signal.aborted) return;
    if (visibility.hidden) return receive(null, 'Overview paused while hidden.');
    interval = setInterval(poll, 15000);
    return poll();
  }
  signal.addEventListener('abort', stop, { once: true });
  visibility.addEventListener('visibilitychange', resume, { signal });
  return resume();
}

function el(tag, cls = '', text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

function svg(tag, attrs) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [key, value] of Object.entries(attrs)) node.setAttribute(key, value);
  return node;
}

function link(id, title) {
  const node = el('a', 'ov-link', title + ' →');
  node.href = '#' + id;
  node.hidden = !document.querySelector('#views a[href="#' + id + '"]');
  return node;
}

function panel(label, detail) {
  const node = el('section', 'panel');
  const header = el('header', 'panel-head');
  header.append(el('h2', '', label), detail);
  const body = el('div', 'ov-body');
  node.append(header, body);
  return { node, body };
}

function chart(runs, time) {
  const box = el('div', 'ov-plot');
  const plot = svg('svg', { viewBox: '0 0 600 180', preserveAspectRatio: 'none', role: 'img' });
  const points = runs.flat();
  const peak = Math.max(...points.map(p => p.rate), 0);
  plot.setAttribute('aria-label', points.length + ' samples in this tab over five minutes.' +
    (points.length ? ' Peak ' + rateLabel(peak) + '.' : ''));
  const axis = el('div', 'ov-axis');
  const tick = 10 ** Math.max(0, Math.floor(Math.log10(peak * 8 / 3)) - 1);
  const step = Math.ceil(peak * 8 / 3 / tick) * tick;
  const ceiling = step * 3;
  for (const y of [0, 60, 120, 180]) {
    plot.append(svg('path', { class: 'ov-grid', d: 'M0 ' + y + 'h600' }));
    axis.append(el('span', '', peak ? rateLabel(step * (3 - y / 60) / 8) : ''));
  }
  for (const run of runs) {
    const coords = run.map(p => [600 - 2 * (time - p.at), peak ? 180 * (1 - p.rate * 8 / ceiling) : 180]);
    const d = 'M' + coords.join(' L');
    if (coords.length > 1) {
      plot.append(svg('path', { class: 'ov-fill', d: d + ' V180 H' + coords[0][0] + ' Z' }),
        svg('path', { class: 'ov-line', d }));
    }
    const [x, y] = coords.at(-1);
    plot.append(svg('path', { class: 'ov-point', d: 'M' + x + ' ' + y + 'h.01' }));
  }
  const ticks = el('div', 'ov-ticks');
  for (const label of ['−5m', '−4m', '−3m', '−2m', '−1m', 'Now']) ticks.append(el('span', '', label));
  box.append(plot, axis, ticks);
  return box;
}

function download(body, data) {
  const time = now();
  const runs = record(time, data?.swarm, data?.uptime);
  const headline = el('div', 'ov-speed');
  const [value, unit] = rateLabel(data?.swarm?.rate).split(' ');
  headline.append(el('strong', '', value), el('span', 'muted', unit));
  const note = data?.stale ? 'Stale sample' : !data?.swarm ? 'No sample' :
    runs.flat().length === 1 ? 'First sample' : 'Every 15 s';
  const foot = el('div', 'ov-between');
  foot.append(el('span', 'muted', 'Useful torrent data · This tab'), el('span', data?.stale ? 'ov-alert' : '', note));
  body.replaceChildren(headline, chart(runs, time), foot);
}

function resources(body, data) {
  const counts = el('dl', 'metrics');
  for (const [label, key] of [['Active', 'active'], ['Peers', 'peers'], ['Seeders', 'seeders']]) {
    const group = el('div');
    group.append(el('dt', '', label), el('dd', '', number(data?.swarm?.[key])));
    counts.append(group);
  }
  const cache = el('div', 'ov-cache');
  const head = el('div', 'ov-between');
  head.append(el('h2', '', 'RAM buffer'), el('span', 'muted', size(data?.budget) + ' budget'));
  const track = svg('svg', { class: 'ov-track', viewBox: '0 0 100 1', preserveAspectRatio: 'none', 'aria-hidden': 'true' });
  if (data?.budget) {
    for (const [cls, bytes] of [['ov-used', data.used], ['ov-active', data.active]]) {
      track.append(svg('rect', { class: cls, x: 0, y: 0, width: Math.min(100, 100 * bytes / data.budget), height: 1 }));
    }
  }
  const legend = el('div', 'ov-between');
  legend.append(el('span', '', 'Active ' + size(data?.active)), el('span', '', 'Used ' + size(data?.used)));
  cache.append(head, track, legend);
  const service = el('div', 'ov-service');
  const state = el('div', 'ov-between');
  state.append(el('h2', '', 'Core'), el('span', data ? 'ov-reachable' : 'muted', data ? 'Reachable' : 'Unknown'));
  service.append(state, el('p', 'muted', data ? data.version + ' · Uptime ' + duration(data.uptime) : 'Awaiting summary'));
  body.replaceChildren(counts, cache, service);
}

function sessionRow(row) {
  const item = el('li', 'ov-session');
  const icon = svg('svg', { class: 'ov-icon', viewBox: '0 0 24 24', 'aria-hidden': 'true' });
  icon.append(svg('path', { d: 'M3 4h18v13H3zM12 17v4M8 21h8' }));
  const description = el('div', 'ov-title');
  const source = { torrent: 'Torrent', usenet: 'Usenet', unknown: 'Unknown source' }[row.source];
  description.append(el('strong', '', row.title), el('span', 'muted', source + ' · ' + size(row.size_bytes)));
  const status = el('span', 'ov-state', row.confirmed ? 'Confirmed' : 'Open only');
  if (row.confirmed) status.classList.add('ov-confirmed');
  const metrics = el('dl', 'ov-readings');
  const latency = row.first_byte_ms === null ? 'Pending' : number(row.first_byte_ms) + ' ms';
  for (const [key, value] of [['First byte', latency], ['Player offset', size(row.player_offset)], ['Ahead', size(row.ahead_bytes)]]) {
    const metric = el('div');
    metric.append(el('dt', 'muted', key), el('dd', '', value));
    metrics.append(metric);
  }
  item.append(icon, description, status, metrics);
  return item;
}

function sessions(body, data) {
  const rows = data?.rows;
  if (!rows?.length) {
    const message = !data ? 'Session count unavailable.' : !data.total ? 'No open file sessions.' :
      number(data.total) + ' open · Session details unavailable.';
    body.replaceChildren(el('p', 'ov-note muted', message));
    return;
  }
  const list = el('ul', 'ov-list');
  list.append(...rows.map(sessionRow));
  const note = rows.length < data.total ? 'Showing ' + rows.length + ' of ' + number(data.total) + ' open' :
    number(data.total) + ' open';
  const confirmed = rows.filter(row => row.confirmed).length;
  body.replaceChildren(el('p', 'ov-note muted', note + ' · ' + confirmed + ' confirmed in view'), list);
}

function render(container, { signal }) {
  const warning = el('p', 'panel issue');
  warning.hidden = true;
  warning.setAttribute('role', 'status');
  const grid = el('div', 'ov-grid-panels');
  const speed = panel('Download speed', el('span', 'ov-range muted', 'Last 5 min'));
  const activity = panel('Torrents', link('live-network', 'Live network'));
  const files = panel('File sessions', link('playback', 'Playback'));
  const footer = el('div', 'ov-between ov-footer muted');
  footer.append(el('span', '', 'Open files can include scans. Offsets measure file position in bytes.'),
    link('service-health', 'Service health'));
  grid.append(speed.node, activity.node);
  container.replaceChildren(warning, grid, files.node, footer);

  function display(data, error) {
    warning.hidden = !error;
    warning.textContent = error || '';
    download(speed.body, data);
    resources(activity.body, data);
    sessions(files.body, data);
    return error || 'Overview refreshed. ' + number(data.total) + ' open file sessions.' +
      (data.stale ? ' Swarm sample stale.' : '');
  }
  return watch(signal, display);
}
