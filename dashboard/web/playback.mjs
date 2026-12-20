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

function duration(seconds) {
  if (seconds === null) return '—';
  const minutes = Math.floor(seconds / 60);
  if (minutes >= 60) return Math.floor(minutes / 60) + ' h ' + minutes % 60 + ' min';
  return minutes ? minutes + ' min ' + seconds % 60 + ' s' : seconds + ' s';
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

function ruler(row) {
  const box = el('div', 'pb-offsets');
  const scale = svg('svg', { class: 'pb-scale', 'aria-hidden': 'true', height: 32, width: '100%' });
  const labels = el('dl', 'pb-labels');
  const names = ['Last read start', 'Pump position', 'Piece frontier'];
  const points = positions(row);
  if (points.some(point => point !== null)) {
    for (let i = 0; i <= 20; i++) {
      const x = i * 5 + '%';
      scale.append(svg('line', { x1: x, x2: x, y1: 2, y2: i % 5 ? 5 : 10 }));
    }
    scale.append(svg('line', { x1: '0%', x2: '100%', y1: 16, y2: 16, class: 'pb-rail' }));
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
  labels.append(metric('Available ahead', formatBytes(row.ahead_bytes)));
  box.append(labels);
  return box;
}

function sessionCard(row) {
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
  if (row.player_label) info.append(el('p', 'muted', 'Player · ' + row.player_label));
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
  card.append(header, ruler(row), stats);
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
    el('p', '', 'One torrent session may represent several open handles. Each Usenet handle has its own row when supported by Core. Scans can open files too. Confirmation means Core matched playback.'),
    el('p', '', 'Dots mark byte positions within the file. The pump follows the player offset. The frontier ends the consecutive verified pieces after the last read. Available ahead also includes RAM. Both checks look up to 1 GiB ahead.'),
    el('p', '', 'These offsets do not measure viewing time. Rereads can push served bytes past the file size. After seek counts a subset of stalls. Swarm figures cover the entire torrent and may repeat across open files. A dash means unavailable.'));
  container.replaceChildren(overview, list, key);

  let data;
  let filter = 'all';
  function showRows() {
    for (const button of filters.children) {
      button.setAttribute('aria-pressed', button.value === filter);
    }
    const rows = visibleRows(data, filter);
    cards.replaceChildren(...rows.map(sessionCard));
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
    if (list.hidden) cards.replaceChildren();
    else showRows();
    return messages[data.state] || 'Playback refreshed. ' + data.total + ' open sessions. ' +
      data.confirmed + ' confirmed in this sample.';
  });
}
