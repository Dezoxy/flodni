export const view = {
  id: 'live-network', title: 'Live network', group: 'Monitor', icon: 'live-network', render,
};

const count = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
const number = n => n === null ? '—' : n.toLocaleString();
const lastFreshSecond = 45;

// Both views validate independently to keep each route's asset requests local.
function safeText(value, limit) {
  return typeof value === 'string' && value.trim() !== '' && new TextEncoder().encode(value).length <= limit &&
    /^[\p{L}0-9 ()+'’-]+$/u.test(value) &&
    !/[a-z0-9]{24}|[a-f0-9]{8}|\d{1,3}(?:[ -]+\d{1,3}){3}/iu.test(value) &&
    !/\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|tmdb|imdb|tvdb|tt\d{7,})\b/iu.test(value);
}

function playerLabels(core) {
  const rows = core?.sessions;
  if (core?.sessions_visible !== true || !Array.isArray(rows) ||
      rows.length > Math.min(64, count(core.open_sessions))) return [];
  const labels = new Set();
  for (const row of rows) {
    if (row?.confirmed === true && row.source === 'torrent' && safeText(row.player_label, 64)) {
      labels.add(row.player_label);
    }
  }
  return [...labels];
}

export function snapshot(core) {
  const age = count(core?.swarm?.age_seconds);
  const stale = age !== null && age > lastFreshSecond;
  const swarm = age === null || stale ? null : core.swarm;
  const rate = count(swarm?.rate_bps);
  const memory = core?.memory;
  const news = core?.usenet?.enabled === true ? core.usenet : null;
  const usenet = news && (news.degraded === true ? 'Degraded' :
    news.ready === true ? 'Ready' : 'Not ready');
  return {
    age, stale, rate, usenet, players: playerLabels(core),
    speed: rate ? Math.min(5, Math.max(1, Math.floor(Math.log10(rate)) - 2)) : 0,
    active: count(swarm?.active), peers: count(swarm?.peers), seeders: count(swarm?.seeders),
    sessions: count(core?.open_sessions), entries: count(memory?.entries),
    used: count(memory?.used_bytes), activeBytes: count(memory?.active_bytes),
    budget: count(memory?.budget_bytes), limit: count(news?.connections),
  };
}

export function formatRate(bytes) {
  if (bytes === null) return '—';
  const bits = bytes * 8;
  if (bits < 1000) return bits + ' bps';
  if (bits < 1000000) return (bits / 1000).toFixed(1) + ' kbps';
  return (bits / 1000000).toFixed(1) + ' Mbps';
}

function size(bytes) {
  if (bytes === null) return '—';
  if (bytes < 1024) return bytes + ' B';
  const unit = Math.min(4, Math.floor(Math.log2(bytes) / 10));
  return (bytes / 1024 ** unit).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB'][unit];
}

// Stable, bounded marks encode the total only. No per-peer samples are available.
export function peerPaths(peers) {
  return Array.from({ length: Math.min(peers, 64) }, (_, i) => {
    const x = 145 + (i * 73 + 31) % 167;
    const y = 130 + (i * 467 + 91) % 760;
    return { x, y, d: 'M' + x + ' ' + y + ' C300 ' + y + ' 277 320 390 320' };
  });
}

async function readCore(signal, request) {
  try {
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 401) return { ...snapshot(), error: 'Sign in again to check Core.' };
    if (!response.ok) return { ...snapshot(), error: 'Core unavailable. Check the connection.' };
    const core = await response.json();
    const data = snapshot(core);
    if ([data.used, data.activeBytes, data.budget, data.entries, data.sessions].every(n => n !== null)) {
      return data;
    }
  } catch (error) {
    if (error.name !== 'SyntaxError') return { ...snapshot(), error: 'Core unavailable. Check the connection.' };
  }
  return { ...snapshot(), error: 'Invalid Core response. Check the Dashboard version.' };
}

// The shell awaits only the first visible check. Later polls update in place.
export function watchNetwork(signal, receive, visibility = document, request = fetch) {
  let interval, expiry, pending;
  let hasResult = false;
  async function poll() {
    if (pending || signal.aborted || visibility.hidden) return;
    const controller = new AbortController();
    pending = controller;
    const data = await readCore(controller.signal, request);
    if (controller.signal.aborted) return;
    pending = null;
    clearTimeout(expiry);
    if (data.age !== null && !data.stale) {
      expiry = setTimeout(() => {
        receive({ ...data, stale: true, speed: 0, rate: null, peers: null, seeders: null, active: null });
      }, (lastFreshSecond + 1 - data.age) * 1000);
    }
    hasResult = true;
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
    if (hasResult) {
      hasResult = false;
      receive({ ...snapshot(), checking: true });
    }
    if (signal.aborted || visibility.hidden) return 'Live network paused while hidden.';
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
  for (const [key, value] of Object.entries(attrs)) node.setAttribute(key, value);
  return node;
}

const stages = [
  ['peers', 'Peers', 'M4 8a3 3 0 1 0 6 0 3 3 0 1 0-6 0M2 19v-2a5 5 0 0 1 10 0v2M14 5a3 3 0 0 1 0 6M16 13q5 0 5 6'],
  ['engine', 'Torrent engine', 'M12 2v13m-5-5 5 5 5-5M3 15v5h18v-5'],
  ['usenet', 'Usenet', 'M5 4v9a7 7 0 1 0 14 0V4'],
  ['cache', 'RAM cache', 'M2 7l10-5 10 5-10 5zM2 12l10 5 10-5M2 17l10 5 10-5'],
  ['fuse', 'FUSE', 'M3 6h7l2 3h9v10H3z'],
  ['readers', 'Readers', 'M2 4h20v13H2zM12 17v4M7 21h10'],
];

function routes() {
  const drawing = svg('svg', {
    class: 'net-routes', viewBox: '0 0 1000 1000', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  const group = svg('g', {});
  const fan = svg('g', { class: 'net-fan' });
  const inlet = 'M80 320H390';
  const news = svg('path', { class: 'net-route', d: 'M390 790C550 790 610 560 750 560' });
  group.append(
    svg('path', { class: 'net-guides', d: 'M390 65V940M590 65V940M750 65V940M910 65V940' }),
    fan, news,
    svg('path', { class: 'net-route', d: 'M390 320C490 320 490 560 590 560H750C835 560 825 320 910 320' }),
    svg('path', { class: 'net-inlet', d: inlet }),
    svg('path', { class: 'net-flow', d: inlet }),
  );
  drawing.append(group);
  return { drawing, update(data) {
    news.setAttribute('visibility', data.usenet ? 'visible' : 'hidden');
    const paths = peerPaths(data.peers);
    fan.replaceChildren(...paths.map(p => svg('path', { d: p.d })),
      ...paths.map(p => svg('path', { class: 'net-point', d: 'M' + p.x + ' ' + p.y + 'h.1' })));
  } };
}

function stage([key, name, path]) {
  const button = el('button', 'net-node net-' + key);
  button.type = 'button';
  button.setAttribute('aria-controls', 'net-details');
  const glyph = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
  glyph.append(svg('path', { d: path }));
  const description = el('span', 'net-caption');
  const value = el('span', 'net-value');
  description.append(el('span', '', name), value);
  button.append(glyph, description);
  return { key, name, button, value };
}

function readings(data) {
  return {
    peers: [number(data.peers), 'Connected peers across open torrents. Seeders: ' + number(data.seeders) + '.'],
    engine: [formatRate(data.rate), data.rate === null ?
      'Waiting for a fresh swarm sample. The intake line is paused.' :
      'Combined torrent download rate. Core samples the swarm every 15 seconds.'],
    cache: [size(data.used), 'Active: ' + size(data.activeBytes) + ' · Budget: ' + size(data.budget) +
      ' · Entries: ' + number(data.entries) + '. Memory use describes occupancy.'],
    fuse: ['File system', 'FUSE exposes media files to readers. This route has no throughput measurement.'],
    readers: [number(data.sessions) + ' open', 'Open file sessions can include probes and idle readers.'],
    usenet: [data.usenet, 'Configured connection limit: ' + number(data.limit) +
      '. Readiness is independent of torrent intake. Usenet throughput is unavailable.'],
  };
}

function render(container, { signal }) {
  const panel = el('section', 'panel net-panel');
  const heading = el('header', 'panel-head');
  const summary = el('span', 'net-summary', 'Checking Core…');
  heading.append(el('h2', '', 'Live network'), summary);
  const graph = el('div', 'net-graph');
  graph.setAttribute('role', 'group');
  graph.setAttribute('aria-label', 'Select a stage for details');
  const { drawing, update } = routes();
  const nodes = stages.map(stage);
  graph.append(drawing, ...nodes.map(node => node.button));
  const legend = el('div', 'net-legend');
  const motion = el('button', 'net-motion', 'Pause motion');
  motion.type = 'button';
  motion.onclick = () => {
    const paused = panel.classList.toggle('net-paused');
    motion.textContent = paused ? 'Resume motion' : 'Pause motion';
  };
  legend.append(el('span', 'net-density', 'Peers · up to 64 dots'),
    el('span', 'net-measured', 'Measured intake'), el('span', 'net-logical', 'Logical route'), motion);
  const details = el('div', 'net-details');
  details.id = 'net-details';
  const name = el('h2');
  const explanation = el('p', 'muted');
  details.append(name, explanation);
  panel.append(heading, graph, legend, details);
  container.replaceChildren(panel);

  let selected = 'engine';
  let values, players;
  function select(key) {
    selected = key;
    for (const node of nodes) node.button.setAttribute('aria-pressed', node.key === key);
    name.textContent = nodes.find(node => node.key === key).name;
    explanation.textContent = values[key][1];
    if (key === 'readers' && players.length) {
      explanation.append(' Confirmed player labels · ' + players.join(' · '));
    }
  }
  for (const node of nodes) node.button.onclick = () => select(node.key);

  function display(data) {
    panel.dataset.speed = data.speed;
    const status = data.checking ? 'Checking Core…' : data.error || (data.stale ? 'Swarm stale' :
      data.rate === null ? 'Swarm unavailable' : '↓ ' + formatRate(data.rate));
    summary.textContent = data.rate === null ? status : [
      status, 'Torrents ' + number(data.active), 'Peers ' + number(data.peers),
      'Seeders ' + number(data.seeders),
    ].join(' · ');
    summary.classList.toggle('net-warning', Boolean(data.error || data.stale));
    values = readings(data);
    players = data.players;
    for (const node of nodes) {
      node.button.hidden = node.key === 'usenet' && !data.usenet;
      node.value.textContent = values[node.key][0];
      node.button.setAttribute('aria-description', values[node.key][1]);
    }
    if (!data.usenet && selected === 'usenet') selected = 'engine';
    select(selected);
    update(data);
    return 'Live network. ' + status;
  }
  display({ ...snapshot(), checking: true });
  return watchNetwork(signal, display);
}
