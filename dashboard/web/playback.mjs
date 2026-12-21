import { watchVisible } from './app.mjs';

export const view = {
  id: 'playback', title: 'Playback', group: 'Monitor', icon: 'playback', render,
};

const count = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
const number = n => n === null ? '—' : n.toLocaleString();
const time = ms => ms === null ? '—' : number(ms) + ' ms';
const offsets = ['last_read_offset', 'pump_offset', 'frontier_offset'];
const network = ['peers', 'seeders', 'rate_bps'];
const measures = [
  'size_bytes', 'bytes_served', 'reads', 'failed_reads', 'stalls', 'stalls_after_seek',
  'max_stall_ms', 'first_byte_ms', 'ahead_bytes', 'session_age_seconds', 'player_offset', ...offsets,
];

const messages = {
  loading: 'Checking open sessions…',
  unconfigured: 'Core is not configured. Connect a read-only Core source to see playback.',
  login: 'Sign in again to check playback.',
  unavailable: 'Core is unavailable. Check the connection and refresh.',
  invalid: 'Unexpected Core response. Check the Dashboard and Core versions.',
  older: 'This Core build reports totals only. Session details are unavailable.',
  restricted: 'Session details are hidden. Check Core authentication and read access.',
  empty: 'No open file sessions.',
};

function message(state, total = null) {
  return { state, total, confirmed: null, unconfirmed: null, playing: null, paused: null, attention: null, rows: [] };
}

// Both views validate independently to keep each route's asset requests local.
function safeText(value, limit) {
  return typeof value === 'string' && value.trim() !== '' && new TextEncoder().encode(value).length <= limit &&
    /^[\p{L}0-9 ()+'’-]+$/u.test(value) &&
    !/[a-z0-9]{24}|[a-f0-9]{8}|\d{1,3}(?:[ -]+\d{1,3}){3}/iu.test(value) &&
    !/\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|tmdb|imdb|tvdb|tt\d{7,})\b/iu.test(value);
}

// Keep each optional group independent. Only copy measured values and known
// enum strings into the view, even when a newer Core adds more fields.
const nullableCount = value => value === null || count(value) !== null;
const plexChoices = {
  state: ['playing', 'paused'],
  decision: ['directplay', 'copy', 'transcode'],
  client: ['Plex Web', 'Plex for Android', 'Plex for iOS', 'Plex for Apple TV', 'Plex for Roku',
    'Plex for Mac', 'Plex for Windows', 'Plex for Linux', 'Plex HTPC', 'Plex for Samsung',
    'Plex for LG', 'Plex for Android (TV)'],
  video_codec: ['h264', 'hevc', 'av1', 'vp9', 'mpeg2video', 'mpeg4', 'vc1'],
  audio_codec: ['aac', 'ac3', 'eac3', 'truehd', 'dca', 'dts', 'flac', 'mp3', 'opus', 'pcm'],
  resolution: ['sd', '480', '576', '720', '1080', '2160', '4k', '8k'],
};

function addPlex(row, match) {
  if (!match || !row.confirmed || row.source === 'unknown') return;
  const { position_ms, duration_ms } = match;
  if (!nullableCount(position_ms) || !nullableCount(duration_ms) || duration_ms === 0 ||
      (duration_ms !== null && position_ms > duration_ms)) return;
  const plex = { position_ms, duration_ms };
  for (const [key, choices] of Object.entries(plexChoices)) {
    if (match[key] !== 'unknown' && !choices.includes(match[key])) return;
    plex[key] = match[key];
  }
  if (safeText(match.player_label, 64)) plex.player_label = match.player_label;
  row.plex = plex;
}

function addDelivery(row, activity, elapsedMs) {
  if (!activity) return;
  const { age_ms, interval_ms, delivery_bps, average_bps, buffer_seconds, ram_bytes, disk_bytes, fetch_bytes } = activity;
  const sources = [ram_bytes, disk_bytes, fetch_bytes];
  if (![age_ms, interval_ms, delivery_bps, average_bps].every(n => count(n) !== null) ||
      age_ms + elapsedMs > 6000 || !interval_ms || interval_ms > 6000 ||
      !(sources.every(n => n === null) || (row.source === 'torrent' && sources.every(n => count(n) !== null)))) return;
  if (buffer_seconds !== null && (row.ahead_bytes === null || !delivery_bps || !average_bps ||
      buffer_seconds !== Math.floor(row.ahead_bytes / average_bps))) return;
  row.activity = { age_ms, interval_ms, delivery_bps, average_bps, buffer_seconds, ram_bytes, disk_bytes, fetch_bytes };
  row.activityUntil = Date.now() + 6001 - age_ms - elapsedMs;
  row.coverageSeconds = buffer_seconds;
  if (row.source === 'torrent' && buffer_seconds === null && delivery_bps === 0 &&
      average_bps > 0 && row.ahead_bytes !== null) {
    row.coverageSeconds = Math.floor(row.ahead_bytes / average_bps);
  }
}

function addStalls(row, events) {
  if (!Array.isArray(events) || !events.length || events.length > 8) return;
  const stalls = [];
  for (const event of events) {
    if (count(event?.age_ms) === null || count(event.duration_ms) === null || event.duration_ms < 1000 ||
        typeof event.after_seek !== 'boolean' || event.age_ms < (stalls.at(-1)?.age_ms ?? 0)) return;
    stalls.push({ age_ms: event.age_ms, duration_ms: event.duration_ms, after_seek: event.after_seek });
  }
  row.recent_stalls = stalls;
}

export function playback(core, elapsedMs = 0) {
  const total = count(core?.open_sessions);
  if (total === null) return message('invalid');
  const { sessions, sessions_visible: visible } = core;
  if (visible === undefined && sessions === undefined) return message('older', total);
  if (typeof visible !== 'boolean' || !Array.isArray(sessions) ||
      sessions.length > Math.min(total, 64) || (!visible && sessions.length)) return message('invalid');
  if (!visible) return message('restricted', total);

  const sampleAge = count(core.swarm?.age_seconds);
  const age = sampleAge === null ? null : sampleAge + Math.floor(elapsedMs / 1000);
  const fresh = age !== null && age <= 45;
  const rows = [];
  for (const session of sessions) {
    if (typeof session?.confirmed !== 'boolean') return message('invalid');
    const source = ['torrent', 'usenet'].includes(session.source) ? session.source : 'unknown';
    const title = safeText(session.title, 160) ? session.title : 'Hidden title';
    const row = { title, confirmed: session.confirmed, source };
    if (source === 'torrent' && row.confirmed && safeText(session.player_label, 64)) {
      row.player_label = session.player_label;
    }
    for (const key of measures) row[key] = count(session[key]);
    if (source !== 'torrent' || row.size_bytes === null || row.pump_offset > row.size_bytes) row.pump_offset = null;
    for (const key of network) row[key] = fresh && source === 'torrent' ? count(session[key]) : null;
    const end = count(session.last_read_end);
    if (end !== null && row.last_read_offset !== null && row.size_bytes !== null &&
        end >= row.last_read_offset && end <= row.size_bytes) row.last_read_end = end;
    addPlex(row, session.plex);
    addDelivery(row, session.activity, elapsedMs);
    addStalls(row, session.recent_stalls);
    if (row.failed_reads) row.warning = 'Failed read';
    else if (row.recent_stalls?.[0].age_ms <= 30000) row.warning = 'Slow read';
    rows.push(row);
  }
  const confirmed = rows.filter(row => row.confirmed).length;
  return {
    state: total ? 'ready' : 'empty', rows, total, confirmed, unconfirmed: rows.length - confirmed,
    playing: rows.filter(row => row.plex?.state === 'playing').length,
    paused: rows.filter(row => row.plex?.state === 'paused').length,
    attention: rows.filter(row => row.warning).length,
    unconfirmedAttention: rows.filter(row => !row.confirmed && row.warning).length,
    partial: total > rows.length, age, fresh,
    expiresInMs: fresh ? (46 - sampleAge) * 1000 - elapsedMs : 0,
  };
}

export function visibleRows(data, filter, unconfirmedOpen = false) {
  return data.rows.filter(row => {
    if (filter === 'all') return row.confirmed || unconfirmedOpen;
    if (filter === 'attention') return row.warning;
    return row.confirmed === (filter === 'confirmed');
  }).sort((a, b) => b.confirmed - a.confirmed);
}

const playerLabel = row => row.plex?.player_label ?? row.player_label;
const displayKey = row => JSON.stringify([row.title, row.source, playerLabel(row), row.size_bytes]);

// Keep only the current sample. Indistinguishable rows share one disclosure
// and a change in group size resets it. Neither position nor rates identify a file.
export function detailGroups(rows, previous = new Map()) {
  const groups = new Map();
  for (const row of rows) {
    const key = displayKey(row);
    if (!groups.has(key)) groups.set(key, { count: 0, expanded: false });
    groups.get(key).count++;
  }
  for (const [key, group] of groups) {
    const old = previous.get(key);
    if (old?.count === group.count) group.expanded = old.expanded;
  }
  return groups;
}

// Independent coordinates, never a range of downloaded or watched bytes.
export function positions(row) {
  const size = count(row.size_bytes);
  return offsets.map(key => {
    const value = count(row[key]);
    return !size || value === null || value > size ? null : value / size * 100;
  });
}

export function formatBytes(n) {
  if (count(n) === null) return '—';
  if (n < 1024) return n + ' B';
  const unit = Math.floor(Math.log2(n) / 10);
  return (n / 1024 ** unit).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

function duration(seconds, compact = false) {
  if (seconds === null) return '—';
  const minutes = Math.floor(seconds / 60);
  const [h, m, s] = compact ? ['h', 'm', 's'] : [' h', ' min', ' s'];
  if (minutes >= 60) return Math.floor(minutes / 60) + h + ' ' + minutes % 60 + m;
  return minutes ? minutes + m + ' ' + seconds % 60 + s : seconds + s;
}

function rate(bytes) {
  if (bytes === null) return '—';
  const bits = bytes * 8;
  if (bits < 1000) return bits + ' bps';
  return bits < 1000000 ? (bits / 1000).toFixed(1) + ' kbps' : (bits / 1000000).toFixed(1) + ' Mbps';
}

async function readPlayback(signal, request) {
  const started = Date.now();
  try {
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 404) return message('unconfigured');
    if (response.status === 401) return message('login');
    if (!response.ok) return message('unavailable');
    const core = await response.json();
    return playback(core, Math.max(0, Date.now() - started));
  } catch (error) {
    return message(error.name === 'SyntaxError' ? 'invalid' : 'unavailable');
  }
}

export function watchPlayback(signal, receive, visibility = document, request = fetch) {
  receive(message('loading'));
  return watchVisible(signal, visibility, {
    read: child => readPlayback(child, request),
    pause() {
      receive(message('loading'));
      return 'Playback paused while hidden.';
    },
    receive(data, expire) {
      if (data.fresh) {
        expire(() => {
          const rows = data.rows.map(row => ({ ...row, peers: null, seeders: null, rate_bps: null }));
          receive({ ...data, rows, fresh: false, expiresInMs: 0 });
        }, data.expiresInMs);
      }
      return receive(data);
    },
  });
}

function el(tag, className = '', text = '') {
  const node = document.createElement(tag);
  node.className = className;
  node.textContent = text;
  return node;
}

function svg(tag, attrs) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  return node;
}

function metric(label, value, className = '') {
  const item = el('div', className);
  item.append(el('dt', '', label), el('dd', '', value));
  return item;
}

// A read start, pump marker or served total cannot locate the end of a read.
const scanCap = 1024 ** 3;
export function bufferSegments(row) {
  const segments = [];
  const { last_read_offset: start, last_read_end: end, frontier_offset: frontier, ahead_bytes: ahead } = row;
  if (count(end) === null || count(start) === null || end < start || end > row.size_bytes) return segments;
  if (end > start) segments.push({ kind: 'read', start, end });
  const limit = Math.min(row.size_bytes - end, scanCap);
  if ((ahead !== null && ahead > limit) ||
      (frontier !== null && (frontier < end || frontier - end > (ahead ?? limit)))) return segments;
  if (frontier !== null && frontier > end) segments.push({ kind: 'verified', start: end, end: frontier });
  if (ahead !== null && end + ahead > (frontier ?? end)) {
    segments.push({ kind: 'ahead', start: frontier ?? end, end: end + ahead });
  }
  return segments;
}

function track(className, values, total) {
  const bar = svg('svg', { class: 'pb-track ' + className, 'aria-hidden': 'true' });
  let start = 0;
  for (const [kind, value] of values) {
    if (value) bar.append(svg('rect', {
      x: start / total * 100 + '%', width: value / total * 100 + '%', height: '100%', class: 'pb-' + kind,
    }));
    start += value;
  }
  return bar;
}

function clock(ms) {
  if (ms === null) return '—';
  const seconds = Math.floor(ms / 1000);
  const two = n => String(n).padStart(2, '0');
  return Math.floor(seconds / 3600) + ':' + two(Math.floor(seconds / 60) % 60) + ':' + two(seconds % 60);
}

const decisions = { directplay: 'Direct Play', copy: 'Stream copy', transcode: 'Transcode' };

function estimate(coverage) {
  return coverage === null ? '—' : !coverage ? '< 1 s' : '≈ ' + duration(coverage, true);
}

function delivery({ activity, coverageSeconds }) {
  const box = el('div', 'pb-delivery');
  const facts = el('dl', 'pb-rates');
  facts.append(metric('Delivery', rate(activity.delivery_bps)), metric('Recent average', rate(activity.average_bps)),
    metric('Est. coverage', estimate(coverageSeconds)));
  box.append(facts);
  if (activity.ram_bytes !== null) {
    const split = el('div', 'pb-split');
    const legend = el('dl', 'pb-sources');
    const values = [['ram', activity.ram_bytes], ['disk', activity.disk_bytes], ['fetch', activity.fetch_bytes]];
    for (const [kind, value] of values) {
      legend.append(metric(kind === 'ram' ? 'RAM' : kind === 'disk' ? 'Disk' : 'Fetch', formatBytes(value), 'pb-' + kind));
    }
    const total = activity.ram_bytes + activity.disk_bytes + activity.fetch_bytes;
    split.append(legend);
    if (total) split.append(track('pb-breakdown', values, total));
    box.append(split);
  }
  return box;
}

function recentStalls(events) {
  const box = el('div', 'pb-stalls');
  box.append(el('strong', '', 'Recent stalls'));
  const timeline = el('ol', 'pb-events');
  for (const event of events) {
    const item = el('li', event.after_seek ? 'pb-seek' : '');
    const age = Math.floor(event.age_ms / 1000);
    item.append(el('span', 'muted', age ? duration(age) + ' ago' : '< 1 s ago'),
      el('span', '', time(event.duration_ms) + (event.after_seek ? ' · seek' : '')));
    timeline.append(item);
  }
  box.append(timeline);
  return box;
}

function ruler(row) {
  const box = el('div', 'pb-offsets');
  const scale = svg('svg', { class: 'pb-scale', 'aria-hidden': 'true', height: 32, width: '100%' });
  const labels = el('dl', 'pb-labels');
  const names = ['Last read start', 'Pump position', 'Piece frontier'];
  const points = positions(row);
  const segments = bufferSegments(row);
  if (points.some(point => point !== null)) {
    const legend = el('div', 'pb-line pb-legend');
    legend.append(el('strong', '', 'File positions'));
    for (const { kind, start, end } of segments) {
      const label = { read: 'Last read', verified: 'Verified pieces', ahead: row.frontier_offset === null ? 'Available' : 'Additional ahead' }[kind];
      legend.append(el('span', 'pb-' + kind, label + ' ' + formatBytes(end - start)));
    }
    if (segments.length) legend.append(el('span', 'pb-unknown', 'Unknown'));
    box.append(legend);
    for (let i = 0; i <= 20; i++) {
      const x = i * 5 + '%';
      scale.append(svg('line', { x1: x, x2: x, y1: 2, y2: i % 5 ? 5 : 10 }));
    }
    scale.append(svg('line', { x1: '0%', x2: '100%', y1: 16, y2: 16, class: 'pb-rail' }));
    for (const { kind, start, end } of segments) {
      scale.append(svg('rect', { x: start / row.size_bytes * 100 + '%',
        width: (end - start) / row.size_bytes * 100 + '%', y: 12, height: 8, class: 'pb-' + kind }));
    }
    box.append(scale);
  }
  points.forEach((point, index) => {
    const mark = 'pb-offset-' + index;
    if (point !== null) {
      const x = point + '%';
      scale.append(svg('circle', { cx: x, cy: 9 + index * 7, r: 4, class: mark }));
    }
    const value = row[offsets[index]];
    const label = metric(names[index], formatBytes(value), mark);
    if (value !== null) label.title = number(value) + ' bytes';
    labels.append(label);
  });
  const ahead = metric('Available ahead', formatBytes(row.ahead_bytes));
  if (row.ahead_bytes !== null && row.ahead_bytes <= scanCap && row.last_read_end === undefined) {
    ahead.append(track('pb-lookahead', [['ahead', row.ahead_bytes]], scanCap), el('small', 'muted', '1 GiB scan limit'));
  }
  labels.append(ahead);
  box.append(labels);
  return box;
}

function diagnostics(row) {
  const card = el('div', 'pb-diagnostics');
  const file = el('p', 'muted', formatBytes(row.size_bytes) + ' · Open ' + duration(row.session_age_seconds));
  if (row.plex) {
    const codecs = [row.plex.video_codec, row.plex.audio_codec].filter(value => value !== 'unknown');
    if (codecs.length) file.append(' · ', el('span', 'pb-codecs', codecs.join(' · ').toUpperCase()));
  }
  card.append(file);
  const stats = el('dl', 'pb-stats');
  stats.append(
    metric('First byte', time(row.first_byte_ms)), metric('Served', formatBytes(row.bytes_served)),
    metric('Reads', number(row.reads)), metric('Failed reads', number(row.failed_reads), row.failed_reads ? 'pb-alert' : ''),
    metric('Stalls', number(row.stalls)), metric('After seek', number(row.stalls_after_seek)),
    metric('Longest stall', time(row.max_stall_ms)),
  );
  card.append(ruler(row));
  if (row.activityUntil > Date.now()) card.append(delivery(row));
  card.append(stats);
  if (row.recent_stalls) card.append(recentStalls(row.recent_stalls));
  if (row.source === 'torrent') {
    card.append(el('p', 'pb-swarm', 'Torrent download ' + rate(row.rate_bps) +
      ' · Peers ' + number(row.peers) + ' · Seeders ' + number(row.seeders)));
  }
  return card;
}

const columns = ['Title', 'Player / client', 'State', 'Plex time', 'Source / stream', 'Avg. delivery', 'Est. coverage', 'Details'];

function session(row, group, timers, toggleGroup) {
  const body = el('tbody', 'pb-session' + (row.confirmed ? ' pb-confirmed' : ' pb-unconfirmed'));
  const line = el('tr', 'pb-compact');
  const name = el('th', 'pb-name');
  name.scope = 'row';
  name.append(el('h3', '', row.title));
  const { plex } = row;
  const device = el('td', 'pb-device');
  const player = playerLabel(row);
  if (player) device.append(el('span', 'pb-player', player));
  if (plex && plex.client !== 'unknown') device.append(el('span', 'pb-client', plex.client));
  if (!device.childElementCount) device.textContent = '—';

  const state = el('td', 'pb-status');
  const label = { playing: 'Playing', paused: 'Paused' }[plex?.state] ?? (row.confirmed ? 'Confirmed' : 'Unconfirmed');
  state.append(el('span', 'pb-state pb-' + label.toLowerCase(), label));
  if (row.warning) state.append(el('span', 'pb-warning', row.warning));
  const progress = el('td', 'pb-position');
  if (plex && (plex.position_ms !== null || plex.duration_ms !== null)) {
    progress.append(el('span', 'pb-time', clock(plex.position_ms) + ' / ' + clock(plex.duration_ms)));
    if (plex.position_ms !== null && plex.duration_ms !== null) {
      progress.append(track('pb-timeline', [['playing', plex.position_ms]], plex.duration_ms));
    }
  } else progress.textContent = '—';

  const format = el('td', 'pb-format');
  const source = { torrent: 'Torrent', usenet: 'Usenet', unknown: 'Source unknown' }[row.source];
  format.append(el('span', 'pb-source', source));
  const stream = [plex && plex.resolution !== 'unknown' && plex.resolution.toUpperCase(),
    decisions[plex?.decision]].filter(Boolean).join(' · ');
  if (stream) format.append(el('span', 'pb-stream', stream));

  const speed = el('td', 'pb-rate', '—');
  const coverage = el('td', 'pb-coverage', '—');
  const control = el('td', 'pb-control');
  const toggle = el('button', 'pb-toggle');
  toggle.type = 'button';
  const description = group.count > 1 ? 'Details for ' + group.count + ' matching files' : 'Details';
  toggle.setAttribute('aria-label', [description, row.title, player].filter(Boolean).join(' · '));
  toggle.title = description;
  const arrow = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
  arrow.append(svg('path', { d: 'M6 9l6 6 6-6' }));
  toggle.append(arrow);
  toggle.onclick = () => toggleGroup(group);
  control.append(toggle);
  line.append(name, device, state, progress, format, speed, coverage, control);
  const details = el('tr', 'pb-details');
  const cell = el('td');
  cell.colSpan = columns.length;
  details.append(cell);
  body.append(line, details);

  const remaining = row.activityUntil - Date.now();
  if (remaining > 0) {
    speed.textContent = rate(row.activity.average_bps);
    coverage.textContent = estimate(row.coverageSeconds);
    timers.push(setTimeout(() => {
      speed.textContent = coverage.textContent = '—';
      cell.querySelector('.pb-delivery')?.remove();
    }, remaining));
  }
  function update() {
    toggle.setAttribute('aria-expanded', group.expanded);
    details.hidden = !group.expanded;
    if (group.expanded && !cell.firstChild) cell.append(diagnostics(row));
  }
  update();
  group.controls.push({ toggle, update });
  return body;
}

function render(container, { signal }) {
  const overview = el('section', 'panel pb-summary');
  const header = el('header', 'panel-head');
  const status = el('span', 'muted');
  header.append(el('h2', '', 'Session activity'), status);
  const counts = el('dl', 'metrics');
  const note = el('p', 'pb-note');
  overview.append(header, counts, note);

  const list = el('section', 'panel pb-list');
  const toolbar = el('header', 'panel-head');
  const groups = el('div', 'pb-groups');
  const filters = el('div', 'pb-filters');
  filters.setAttribute('role', 'group');
  filters.setAttribute('aria-label', 'Filter sessions');
  const all = el('button', 'pb-all', 'Show all details');
  all.type = 'button';
  toolbar.append(groups, filters, all);
  const table = el('table', 'pb-table');
  table.setAttribute('aria-label', 'Open files');
  const head = el('thead');
  const headings = el('tr');
  for (const label of columns) {
    const th = el('th', '', label);
    th.scope = 'col';
    headings.append(th);
  }
  head.append(headings);
  const unconfirmed = el('tbody', 'pb-unconfirmed-group');
  const groupRow = el('tr');
  const groupCell = el('td');
  groupCell.colSpan = columns.length;
  const groupToggle = el('button', 'pb-unconfirmed-toggle');
  groupToggle.type = 'button';
  groupCell.append(groupToggle);
  groupRow.append(groupCell);
  unconfirmed.append(groupRow);
  const empty = el('p', 'pb-empty', 'No matching sessions in this sample.');
  list.append(toolbar, table, empty);
  const key = el('details', 'panel pb-key');
  key.append(el('summary', '', 'How to read these measurements'),
    el('p', '', 'One torrent session may represent several open handles. Each Usenet handle has its own row when supported by Core. Scans can open files too. Confirmation means Core matched playback.'),
    el('p', '', 'Playing and Paused count only reported Plex states. Attention counts files with a failed read this session or a slow read within 30 seconds of the sample. Neither proves playback is buffering.'),
    el('p', '', 'Files with the same displayed title, source, player and size expand together.'),
    el('p', '', 'Dots mark byte positions within the file. The pump follows the player offset. The frontier ends the consecutive verified pieces after the last read. Available ahead also includes RAM. Both checks look up to 1 GiB ahead.'),
    el('p', '', 'Plex time comes from matched playback. The file ruler shows the last read, then verified pieces and any additional availability. Gray marks unknown coverage.'),
    el('p', '', 'Avg. delivery measures successful file reads over up to 30 seconds. Delivery in Details shows the latest interval. Estimated coverage divides available bytes ahead by the recent average, even between bursts of torrent reads.'),
    el('p', '', 'RAM, disk and fetch are cumulative delivery paths. Fetch can include engine cache hits. Recent stalls are slow reads at refresh, including those after a seek.'),
    el('p', '', 'These offsets do not measure viewing time. Rereads can push served bytes past the file size. After seek counts a subset of stalls. Swarm figures cover the entire torrent and may repeat across open files. A dash means unavailable.'));
  container.replaceChildren(overview, list, key);

  const timers = [];
  function clearDeliveryTimers() {
    timers.forEach(clearTimeout);
    timers.length = 0;
  }
  signal.addEventListener('abort', clearDeliveryTimers, { once: true });
  let data;
  let filter = 'all';
  let unconfirmedOpen = false;
  const hasGroup = () => filter === 'all' && data.unconfirmed > 0;
  groupToggle.onclick = () => {
    unconfirmedOpen = !unconfirmedOpen;
    showRows();
  };
  let disclosures = new Map();
  let allExpanded = false;
  function updateAll() {
    const visible = [...disclosures.values()].filter(group => group.controls.length);
    all.disabled = !visible.length && !hasGroup();
    allExpanded = (!hasGroup() || unconfirmedOpen) && visible.length > 0 && visible.every(group => group.expanded);
    all.textContent = allExpanded ? 'Hide all details' : 'Show all details';
  }
  function setExpanded(group, expanded) {
    group.expanded = expanded;
    for (const control of group.controls) control.update();
  }
  function toggleGroup(group) {
    setExpanded(group, !group.expanded);
    updateAll();
  }
  all.onclick = () => {
    const expand = !allExpanded;
    if (hasGroup() && !unconfirmedOpen) {
      unconfirmedOpen = true;
      showRows();
    }
    for (const group of disclosures.values()) {
      if (group.controls.length) setExpanded(group, expand);
    }
    updateAll();
  };
  function showRows() {
    for (const button of filters.children) {
      button.setAttribute('aria-pressed', button.value === filter);
    }
    const rows = visibleRows(data, filter, unconfirmedOpen);
    clearDeliveryTimers();
    const previous = disclosures;
    disclosures = detailGroups(data.rows, previous);
    for (const group of disclosures.values()) group.controls = [];
    const bodies = rows.map(row => session(row, disclosures.get(displayKey(row)), timers, toggleGroup));
    if (hasGroup()) {
      groupToggle.setAttribute('aria-expanded', unconfirmedOpen);
      groupToggle.textContent = 'Unconfirmed · ' + number(data.unconfirmed);
      const warnings = data.unconfirmedAttention;
      if (warnings) groupToggle.append(el('span', 'pb-warning', number(warnings) +
        (warnings === 1 ? ' read warning' : ' read warnings')));
      bodies.splice(data.confirmed, 0, unconfirmed);
    }
    // Duplicate buttons operate on the whole group. Only the keyboard cursor
    // has an ordinal, and only while the same number of controls is visible.
    let focus = hasGroup() && document.activeElement === groupToggle ? groupToggle : null;
    for (const [key, group] of disclosures) {
      const old = previous.get(key);
      if (old?.count !== group.count || old.controls.length !== group.controls.length) continue;
      const index = old.controls.findIndex(control => control.toggle === document.activeElement);
      if (index >= 0) focus = group.controls[index].toggle;
    }
    table.replaceChildren(head, ...bodies);
    table.hidden = !bodies.length;
    empty.hidden = !!bodies.length;
    updateAll();
    focus?.focus({ preventScroll: true });
  }
  for (const label of ['All', 'Confirmed', 'Unconfirmed', 'Attention']) {
    const button = el('button', '', label);
    button.type = 'button';
    button.value = label.toLowerCase();
    button.onclick = () => {
      filter = button.value;
      showRows();
    };
    filters.append(button);
  }

  return watchPlayback(signal, next => {
    data = next;
    counts.hidden = data.total === null;
    counts.replaceChildren(metric('Open sessions', number(data.total)),
      metric('Playing', number(data.playing)), metric('Paused', number(data.paused)),
      metric('Attention', number(data.attention), data.attention ? 'pb-alert' : ''));
    groups.replaceChildren(el('span', 'pb-group', 'Confirmed · ' + number(data.confirmed)),
      el('span', 'pb-group', 'Unconfirmed · ' + number(data.unconfirmed)));
    list.hidden = data.state !== 'ready';
    note.textContent = messages[data.state] || (data.partial ?
      'Core returned ' + data.rows.length + ' of ' + data.total + ' open sessions. The selection can change on refresh.' :
      'Playing and paused are Plex reports. Scans can also open files.');
    status.textContent = data.state === 'ready' ? (data.fresh ? 'Swarm age at refresh · ' + data.age + ' s' :
      data.age === null ? 'Swarm unavailable' : 'Swarm stale') : '';
    if (list.hidden) {
      clearDeliveryTimers();
      disclosures.clear();
      table.replaceChildren();
    } else showRows();
    return messages[data.state] || 'Playback refreshed. ' + data.total + ' open sessions. ' +
      data.confirmed + ' confirmed in this sample.';
  });
}
