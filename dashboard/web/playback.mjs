export const view = {
  id: 'playback', title: 'Playback', group: 'Monitor', icon: 'playback', render,
};

const count = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
const number = n => n === null ? '—' : n.toLocaleString();
const time = ms => ms === null ? '—' : number(ms) + ' ms';
const offsets = ['last_read_offset', 'player_offset', 'frontier_offset'];
const network = ['peers', 'seeders', 'rate_bps'];
const measures = [
  'size_bytes', 'bytes_served', 'reads', 'failed_reads', 'stalls', 'stalls_after_seek',
  'max_stall_ms', 'first_byte_ms', 'ahead_bytes', 'session_age_seconds', ...offsets,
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
  return { state, total, confirmed: null, unconfirmed: null, rows: [] };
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
    for (const key of network) row[key] = fresh && source === 'torrent' ? count(session[key]) : null;
    const end = count(session.last_read_end);
    if (end !== null && row.last_read_offset !== null && row.size_bytes !== null &&
        end >= row.last_read_offset && end <= row.size_bytes) row.last_read_end = end;
    addPlex(row, session.plex);
    addDelivery(row, session.activity, elapsedMs);
    addStalls(row, session.recent_stalls);
    rows.push(row);
  }
  const confirmed = rows.filter(row => row.confirmed).length;
  return {
    state: total ? 'ready' : 'empty', rows, total, confirmed, unconfirmed: rows.length - confirmed,
    partial: total > rows.length, age, fresh,
    expiresInMs: fresh ? (46 - sampleAge) * 1000 - elapsedMs : 0,
  };
}

export function visibleRows(data, filter) {
  if (filter === 'all') return data.rows;
  return data.rows.filter(row => row.confirmed === (filter === 'confirmed'));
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
  let interval, expiry, pending;
  async function poll() {
    if (pending || signal.aborted || visibility.hidden) return;
    const controller = new AbortController();
    pending = controller;
    const data = await readPlayback(controller.signal, request);
    if (controller.signal.aborted) return;
    pending = null;
    clearTimeout(expiry);
    if (data.fresh) {
      expiry = setTimeout(() => {
        const rows = data.rows.map(row => ({ ...row, peers: null, seeders: null, rate_bps: null }));
        receive({ ...data, rows, fresh: false, expiresInMs: 0 });
      }, data.expiresInMs);
    }
    return receive(data);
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
    receive(message('loading'));
    if (visibility.hidden) return 'Playback paused while hidden.';
    interval = setInterval(poll, 15000);
    return poll();
  }
  signal.addEventListener('abort', stop, { once: true });
  visibility.addEventListener('visibilitychange', resume, { signal });
  return resume();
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

function plexProgress(plex) {
  const box = el('div', 'pb-plex');
  const line = el('div', 'pb-line');
  const state = { playing: ' · Playing', paused: ' · Paused' }[plex.state] ?? '';
  const details = [
    plex.client === 'unknown' ? null : plex.client,
    { directplay: 'Direct Play', copy: 'Stream copy', transcode: 'Transcode' }[plex.decision],
    ...[plex.resolution, plex.video_codec, plex.audio_codec].filter(value => value !== 'unknown').map(value => value.toUpperCase()),
  ];
  line.append(el('strong', '', 'Plex' + state), el('span', 'muted', details.filter(Boolean).join(' · ')),
    el('span', 'pb-clock', clock(plex.position_ms) + ' / ' + clock(plex.duration_ms)));
  box.append(line);
  if (plex.position_ms !== null && plex.duration_ms !== null) {
    box.append(track('pb-progress', [['playing', plex.position_ms]], plex.duration_ms));
  }
  return box;
}

function delivery(activity) {
  const box = el('div', 'pb-delivery');
  const facts = el('dl', 'pb-rates');
  const coverage = activity.buffer_seconds;
  const estimate = coverage === null ? '—' : !coverage ? '< 1 s' :
    '≈ ' + duration(coverage, true);
  facts.append(metric('Delivery', rate(activity.delivery_bps)), metric('Recent average', rate(activity.average_bps)),
    metric('Est. coverage', estimate));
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

function sessionCard(row, timers) {
  const card = el('article', 'pb-session');
  const header = el('header', 'pb-identity');
  const badge = el('span', 'pb-glyph');
  const icon = svg('svg', {viewBox:'0 0 24 24', 'aria-hidden':'true'});
  icon.append(svg('path', {d: row.confirmed ? 'M6 4v16l13-8z' : 'M2 4h20v13H2zM12 17v4M7 21h10'}));
  badge.append(icon);
  const info = el('div', 'pb-name');
  const source = {torrent:'Torrent', usenet:'Usenet', unknown:'Source unknown'}[row.source];
  info.append(el('h3', '', row.title), el('p', 'muted',
    source + ' · ' + formatBytes(row.size_bytes) + ' · Open ' + duration(row.session_age_seconds)));
  const player = row.plex?.player_label ?? row.player_label;
  if (player) info.append(el('p', 'pb-player', 'Player · ' + player));
  const state = el('span', 'pb-status', row.confirmed ? 'Confirmed' : 'Unconfirmed');
  if (row.confirmed) state.classList.add('pb-confirmed');
  header.append(badge, info, state);
  const stats = el('dl', 'pb-stats');
  stats.append(
    metric('First byte', time(row.first_byte_ms)), metric('Served', formatBytes(row.bytes_served)),
    metric('Reads', number(row.reads)), metric('Failed reads', number(row.failed_reads), row.failed_reads ? 'pb-alert' : ''),
    metric('Stalls', number(row.stalls)), metric('After seek', number(row.stalls_after_seek)),
    metric('Longest stall', time(row.max_stall_ms)),
  );
  card.append(header);
  if (row.plex) card.append(plexProgress(row.plex));
  card.append(ruler(row));
  const remaining = row.activityUntil - Date.now();
  if (remaining > 0) {
    const panel = delivery(row.activity);
    card.append(panel);
    timers.push(setTimeout(() => panel.remove(), remaining));
  }
  card.append(stats);
  if (row.recent_stalls) card.append(recentStalls(row.recent_stalls));
  if (row.source === 'torrent') {
    card.append(el('p', 'pb-swarm', 'Torrent download ' + rate(row.rate_bps) +
      ' · Peers ' + number(row.peers) + ' · Seeders ' + number(row.seeders)));
  }
  return card;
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
  const filters = el('div', 'pb-filters');
  filters.setAttribute('role', 'group');
  filters.setAttribute('aria-label', 'Filter sessions');
  toolbar.append(el('h2', '', 'Open files'), filters);
  const cards = el('div');
  list.append(toolbar, cards);
  const key = el('details', 'panel pb-key');
  key.append(el('summary', '', 'How to read these measurements'),
    el('p', '', 'One open file session may have several handles. Scans can open files too. Confirmation means Core received a matching playback event. Only torrent sessions currently appear here.'),
    el('p', '', 'Dots mark byte positions within the file. The pump follows the player offset. The frontier ends the consecutive verified pieces after the last read. Available ahead also includes RAM. Both checks look up to 1 GiB ahead.'),
    el('p', '', 'Plex time comes from matched playback. The file ruler shows the last read, then verified pieces and any additional availability. Gray marks unknown coverage.'),
    el('p', '', 'Delivery measures successful file reads. Estimated coverage uses the recent average, up to 30 seconds. RAM, disk and fetch are cumulative delivery paths. Fetch can include engine cache hits. Recent stalls are slow reads at refresh, including those after a seek.'),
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
  function showRows() {
    for (const button of filters.children) {
      button.setAttribute('aria-pressed', button.value === filter);
    }
    const rows = visibleRows(data, filter);
    clearDeliveryTimers();
    cards.replaceChildren(...rows.map(row => sessionCard(row, timers)));
    if (!rows.length) cards.append(el('p', 'pb-empty', 'No matching sessions in this sample.'));
  }
  for (const label of ['All', 'Confirmed', 'Unconfirmed']) {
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
      metric('Confirmed in sample', number(data.confirmed)), metric('Unconfirmed in sample', number(data.unconfirmed)));
    list.hidden = data.state !== 'ready';
    note.textContent = messages[data.state] || (data.partial ?
      'Core returned ' + data.rows.length + ' of ' + data.total + ' open sessions. The selection can change on refresh.' :
      'Scans can open files too. Confirmed sessions have a matching playback event.');
    status.textContent = data.state === 'ready' ? (data.fresh ? 'Swarm age at refresh · ' + data.age + ' s' :
      data.age === null ? 'Swarm unavailable' : 'Swarm stale') : '';
    if (list.hidden) {
      clearDeliveryTimers();
      cards.replaceChildren();
    } else showRows();
    return messages[data.state] || 'Playback refreshed. ' + data.total + ' open sessions. ' +
      data.confirmed + ' confirmed in this sample.';
  });
}
