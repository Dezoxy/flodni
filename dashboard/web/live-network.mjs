import {
  watchVisible, safeText, plexDetails, filePlayback, webhookPlayer, sessionActivity, sessionStalls, readWarning,
  fileCoverage, coverageExplanation, fileKey, continuesSession, mediaTime,
} from './app.mjs';

export const view = {
  id: 'live-network', title: 'Live network', group: 'Monitor', icon: 'live-network', render,
};

const count = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
const number = n => n === null ? '—' : n.toLocaleString();
const lastFreshSecond = 45;
const rateBand = rate => rate ? Math.min(5, Math.max(1, Math.floor(Math.log10(rate)) - 2)) : 0;

function sessionLabels(core, swarm, elapsedMs) {
  const rows = core?.sessions;
  if (core?.sessions_visible !== true || !Array.isArray(rows) ||
      rows.length > Math.min(64, count(core.open_sessions))) return { players: [], viewers: [], readers: [] };
  const labels = new Set();
  const readers = [], viewers = [];
  const now = Date.now();
  for (const row of rows) {
    if (row?.confirmed !== true || !['torrent', 'usenet'].includes(row.source)) continue;
    const player = webhookPlayer(row);
    if (player) labels.add(player);
    const plex = plexDetails(row);
    const file = filePlayback(row);
    const client = plex?.client && plex.client !== 'unknown' ? plex.client : null;
    const activity = sessionActivity(row, elapsedMs);
    const deliveryAge = activity ? activity.age_ms + elapsedMs : null;
    const stalls = sessionStalls(row.recent_stalls, elapsedMs, now);
    const reader = {
      name: plex?.viewer_label ?? null, device: plex?.player_label ?? player ?? client, client,
      title: safeText(row.title, 160) ? row.title : 'Hidden title',
      source: row.source, state: plex?.state, size: count(row.size_bytes),
      ahead: row.source === 'torrent' ? count(row.ahead_bytes) : null,
      stalls: count(row.stalls), failed: count(row.failed_reads),
      slowUntil: stalls?.slowUntil ?? null, slowRead: stalls?.recent_stalls[0],
      age: count(row.session_age_seconds), uptime: count(core.uptime_seconds),
      sampledAt: now - elapsedMs, receivedAt: now,
      // An unconfirmed handle can acquire the same display labels on
      // promotion. Require the file itself to be unique in the full sample.
      complete: rows.length === core.open_sessions && elapsedMs <= 6000 &&
        !rows.some(other => other !== row && other?.source === row.source &&
          other.title === row.title && other.size_bytes === row.size_bytes),
      estimate: fileCoverage(row, activity, plex),
      activity,
      delivery: activity?.delivery_bps ?? null, deliveryAge,
      deliveryUntil: activity ? now + 6001 - deliveryAge : null,
    };
    if (file) reader.file_playback = file;
    readers.push(reader);
    if (file?.viewer_label) viewers.push({
      name: file.viewer_label, device: file.player_label, state: file.state,
      source: row.source, title: reader.title, combined: true,
    });
    else if (reader.name) viewers.push({
      ...reader, shared: plex.torrent_shared === true,
      torrent: swarm && row.source === 'torrent' ? count(row.rate_bps) : null,
    });
  }
  return { players: [...labels], readers, viewers };
}

// Keep a selection across refreshes only when both samples distinguish it.
// Neither the slot number nor transient measurements identify a playback.
function readerTarget(reader) {
  if (!reader.complete || reader.title === 'Hidden title' || reader.size === null ||
      reader.age === null || reader.uptime === null) return null;
  const key = fileKey({ ...reader, size_bytes: reader.size, player_label: reader.device });
  return { ...reader, key, viewer: reader.name };
}

export function readerMatch(reader, previous, current) {
  if (!reader) return null;
  if (current.includes(reader)) return reader;
  const matches = row => row.name === reader.name && row.device === reader.device &&
    row.title === reader.title && row.size === reader.size && row.source === reader.source;
  const candidates = current.filter(matches);
  if (candidates.length !== 1 || previous.filter(matches).length !== 1) return null;
  return continuesSession(readerTarget(reader), readerTarget(candidates[0])) ? candidates[0] : null;
}

export function readerReading(reader, now = Date.now()) {
  const activity = reader.deliveryUntil > now ? reader.activity : null;
  const delivery = activity?.delivery_bps ?? null;
  const estimate = activity && reader.estimate;
  const state = { playing: 'Playing', paused: 'Paused' }[reader.file_playback?.state ?? reader.state] ?? 'Unknown';
  const warning = readWarning(reader.failed, reader.slowUntil, now);
  const evidence = [];
  if (reader.failed) evidence.push(reader.failed + ' failed read' + (reader.failed === 1 ? '' : 's') + ' since open');
  if (reader.file_playback && reader.slowUntil > now) evidence.push('Slow file read');
  else if (reader.slowUntil > now) {
    const slow = reader.slowRead;
    evidence.push('Slow read · ' + slow.duration_ms + ' ms' + (slow.after_seek ? ' after a seek' : ''));
  }
  if (estimate && reader.ahead === 0) evidence.push('No contiguous bytes ahead at the last read');
  if (!activity) evidence.push('No fresh delivery sample');
  else if (!delivery) evidence.push('No bytes delivered in this interval');
  else evidence.push('Successful reads in this interval');
  const width = delivery ? Math.min(12, 3 + 3 * Math.log10(1 + delivery / 125000)) : 1.8;
  return { activity, delivery, coverage: estimate?.seconds ?? null, coverageText: estimate?.text ?? '—',
    state, warning, width, evidence };
}

const shareWidth = share => 3 + 9 * share;
const readerTolerance = .01;

export function readerReadings({ readers, sessions }, total, now) {
  // A line ending at a named Plex viewer cannot carry the combined rate.
  // Keep the measurements in the separate file details.
  const rows = readers.map(reader => {
    const reading = readerReading(reader, now);
    return reader.file_playback ? { state: reading.state, warning: null, delivery: null, width: 1.8 } : reading;
  });
  // Session windows and FUSE are sampled independently. Allow small timing
  // differences, then size both branches and the mobile trunk by reader sum.
  if (!total || sessions !== readers.length || rows.some(r => r.delivery === null)) return rows;
  const sum = rows.reduce((n, r) => n + r.delivery, 0);
  if (Math.abs(sum - total) > total * readerTolerance) return rows;
  const width = rate => rate ? shareWidth(rate / sum) : 1.8;
  let remaining = sum;
  return rows.map(r => {
    remaining -= r.delivery;
    return { ...r, width: width(r.delivery), downstream: { delivery: remaining, width: width(remaining) } };
  });
}

export function snapshot(core, elapsedMs = 0) {
  const reported = count(core?.swarm?.age_seconds);
  const age = reported === null ? null : reported + Math.floor(elapsedMs / 1000);
  const stale = age !== null && age > lastFreshSecond;
  const swarm = age === null || stale ? null : core.swarm;
  const rate = count(swarm?.rate_bps);
  const memory = core?.memory;
  const news = core?.usenet?.enabled === true ? core.usenet : null;
  const usenet = news && (news.degraded === true ? 'Degraded' :
    news.ready === true ? 'Ready' : 'Not ready');
  return {
    expiresInMs: swarm ? (lastFreshSecond + 1 - reported) * 1000 - elapsedMs : 0,
    age, stale, rate, usenet, ...sessionLabels(core, swarm, elapsedMs),
    speed: rateBand(rate),
    active: count(swarm?.active), peers: count(swarm?.peers), seeders: count(swarm?.seeders),
    sessions: count(core?.open_sessions), entries: count(memory?.entries),
    used: count(memory?.used_bytes), activeBytes: count(memory?.active_bytes),
    budget: count(memory?.budget_bytes), limit: count(news?.connections),
    sample: trafficSample(core), requestedAt: Date.now(),
  };
}

const rateFields = {
  torrent: 'torrent_bps', usenet: 'usenet_bps', delivery: 'delivery_bps',
  torrentDelivery: 'torrent_delivery_bps', usenetDelivery: 'usenet_delivery_bps',
  ram: 'ram_bps', disk: 'disk_bps', fetch: 'fetch_bps',
};

function routeHistory(t) {
  const history = t?.history, routes = t?.route_history;
  if (!Array.isArray(history) || !history.length || history.length > 256 ||
      !Array.isArray(routes) || routes.length !== history.length) return [];
  const rows = [];
  const valid = (row, length) => Array.isArray(row) && row.length === length && row.every(n => count(n) !== null);
  for (const [i, base] of history.entries()) {
    if (!valid(base, 7)) return [];
    const [age, interval, torrent, usenet, delivery, ram, disk] = base;
    if (age >= 3600000 || !interval || interval >= 66000 || (i && age + interval > rows.at(-1).age)) return [];
    const rates = { torrent, usenet, delivery, ram, disk };
    rows.push({ age, interval, rates });
    const row = routes[i];
    if (row === null) continue;
    if (!valid(row, 17) || age !== row[0] || interval !== row[1]) return [];
    const [, , torrentDelivery, usenetDelivery, fetch, torrentUnknown, ramFill, ramEviction, warmupWrite,
      demand, verified, unobserved, readAhead, usenetRam, usenetDisk, usenetNetwork, usenetUnknown] = row;
    // Each component rounds down separately, losing at most N - 1 bytes/s.
    const combined = delivery - torrentDelivery - usenetDelivery;
    const torrentGap = torrentDelivery - ram - disk - fetch - torrentUnknown;
    const usenetGap = usenetDelivery - usenetRam - usenetDisk - usenetNetwork - usenetUnknown;
    if (combined < 0 || combined > 1 || torrentGap < 0 || torrentGap > 3 ||
        usenetGap < 0 || usenetGap > 3 || verified + unobserved > demand) return [];
    Object.assign(rates, { torrentDelivery, usenetDelivery, fetch, torrentUnknown, ramFill, ramEviction,
      warmupWrite, demand, verified, unobserved, readAhead, usenetRam, usenetDisk, usenetNetwork, usenetUnknown });
  }
  const last = rows.at(-1);
  if (routes.at(-1) === null || last.age !== t.age_ms || last.interval !== t.interval_ms ||
      Object.entries(rateFields).some(([key, field]) => last.rates[key] !== t[field])) return [];
  return rows;
}

function diskRoutes(traffic) {
  const routes = traffic?.disk_routes;
  const disk = count(traffic?.disk_bps);
  const warmup = count(routes?.warmup_bps);
  const rolling = count(routes?.rolling_bps);
  const rollingWrite = count(routes?.rolling_write_bps);
  if ([disk, warmup, rolling, rollingWrite].includes(null)) return null;
  // The combined counter and each source round down independently.
  const gap = disk - warmup - rolling;
  return gap === 0 || gap === 1 ? { warmup, rolling, rollingWrite } : null;
}

function trafficSample(core) {
  const t = core?.traffic;
  return {
    legacy: t === undefined && core?.io === undefined,
    enabled: core?.usenet?.enabled !== false,
    age: count(t?.age_ms), interval: count(t?.interval_ms),
    rates: Object.fromEntries(Object.entries(rateFields).map(([key, field]) => [key, count(t?.[field])])),
    history: routeHistory(t), diskRoutes: diskRoutes(t),
    sockets: count(core?.io?.connected_sockets), transfers: count(core?.io?.active_transfers),
  };
}

// A traffic gap must not silently switch to a different measurement.
// Legacy Core can still supply an independently aged swarm rate.
export function liveFlow(data, elapsed = Math.max(0, Date.now() - data.requestedAt), seenTraffic = false) {
  const s = data.sample;
  const age = (s.age ?? 0) + elapsed;
  const legacy = s.legacy && !seenTraffic;
  const stale = !s.legacy && age > 6000;
  const fresh = !stale && s.age !== null && s.interval > 0 && s.interval <= 6000;
  const history = fresh ? s.history : [];
  const rates = Object.fromEntries(Object.keys(rateFields).map(key => [key, fresh ? s.rates[key] : null]));
  if (history.length) Object.assign(rates, history.at(-1).rates);
  if (fresh && s.diskRoutes) Object.assign(rates, s.diskRoutes);
  if (legacy) rates.torrent = data.rate;
  return {
    rates, history, state: legacy ? 'legacy' : stale ? 'stale' : fresh ? 'fresh' : 'unavailable',
    expires: s.legacy || stale ? null : 6001 - age,
    sockets: stale ? null : s.sockets, transfers: stale ? null : s.transfers,
    news: Boolean(data.usenet || (s.enabled && (fresh || s.sockets !== null || s.transfers !== null))),
  };
}

export function formatRate(bytes) {
  if (bytes === null) return '—';
  const bits = bytes * 8;
  if (bits < 1000) return bits + ' bps';
  if (bits < 1000000) return (bits / 1000).toFixed(1) + ' kbps';
  if (bits < 1e9) return (bits / 1e6).toFixed(1) + ' Mbps';
  if (bits < 1e12) return (bits / 1e9).toFixed(1) + ' Gbps';
  if (bits < 1e15) return (bits / 1e12).toFixed(1) + ' Tbps';
  return (bits / 1e15).toFixed(1) + ' Pbps';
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
    const x = 136 + (i * 73 + 31) % 110;
    const y = 170 + (i * 467 + 91) % 330;
    return { x, y, d: 'M' + x + ' ' + y + ' C260 ' + y + ' 255 340 300 340' };
  });
}

async function readCore(signal, request, capture) {
  const started = Date.now();
  try {
    const requestedAt = Date.now();
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 401) return { ...snapshot(), error: 'Sign in again to check Core.' };
    if (!response.ok) return { ...snapshot(), error: 'Core unavailable. Check the connection.' };
    const core = await response.json();
    capture?.(core);
    const data = snapshot(core, Math.max(0, Date.now() - started));
    if ([data.used, data.activeBytes, data.budget, data.entries, data.sessions].every(n => n !== null)) {
      return { ...data, requestedAt };
    }
  } catch (error) {
    if (error.name !== 'SyntaxError') return { ...snapshot(), error: 'Core unavailable. Check the connection.' };
  }
  return { ...snapshot(), error: 'Invalid Core response. Check the Dashboard version.' };
}

// The shell awaits only the first visible check. Later polls update in place.
export function watchNetwork(signal, receive, visibility = document, request = fetch, updates) {
  let hasResult = false;
  return watchVisible(signal, visibility, {
    updates,
    read: (child, capture) => readCore(child, request, capture),
    pause() {
      if (hasResult || updates?.paused) receive({ ...snapshot(), checking: true });
      hasResult = false;
      return 'Live network paused while hidden.';
    },
    receive(data, expire) {
      if (data.age !== null && !data.stale) {
        expire(() => {
          const viewers = data.viewers.map(viewer => viewer.combined ? viewer : { ...viewer, torrent: null });
          receive({ ...data, viewers, stale: true, speed: 0, rate: null, peers: null, seeders: null, active: null });
        }, data.expiresInMs);
      }
      hasResult = true;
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
  for (const [key, value] of Object.entries(attrs)) node.setAttribute(key, value);
  return node;
}

const diskIcon = 'M3 16l3-12h12l3 12v4H3zM3 14h18M7 17h1M12 17h1';
const stages = [
  ['peers', 'Peers', 'M4 8a3 3 0 1 0 6 0 3 3 0 1 0-6 0M2 19v-2a5 5 0 0 1 10 0v2M14 5a3 3 0 0 1 0 6M16 13q5 0 5 6'],
  ['engine', 'Torrent engine', 'M12 2v13m-5-5 5 5 5-5M3 15v5h18v-5'],
  ['nntp', 'NNTP', 'M4 3h16v7H4zM4 14h16v7H4zM8 6h1M8 17h1'],
  ['usenet', 'Usenet', 'M5 4v9a7 7 0 1 0 14 0V4'],
  ['cache', 'RAM cache', 'M2 7l10-5 10 5-10 5zM2 12l10 5 10-5M2 17l10 5 10-5'],
  ['rolling', 'Rolling SSD', 'M3 5h18v14H3zM7 9h4v6H7zM15 9h2M15 12h2M15 15h2'],
  ['warmup', 'Warmup disk', diskIcon],
  ['disk', 'Disk cache', diskIcon],
  ['fuse', 'FUSE', 'M3 6h7l2 3h9v10H3z'],
  ['readers', 'Readers', 'M2 4h20v13H2zM12 17v4M7 21h10'],
];

// The split layout makes room for a second stage along the RAM branch.
const wires = [
  ['torrent', 'M80 340H300'],
  ['usenet', 'M80 810H300'],
  ['ramFill', 'M300 340C410 340 410 190 520 190', 'M300 340C370 340 370 190 440 190'],
  ['warmupWrite', 'M300 340C410 340 410 540 520 540'],
  ['rollingWrite', 'M440 190H615'],
  ['ram', 'M520 190C650 190 610 360 740 360', 'M440 190C480 325 620 280 740 360'],
  ['rolling', 'M615 190C665 190 648 340 740 360'],
  ['warmup', 'M520 540C650 540 610 360 740 360'],
  ['disk', 'M520 540C650 540 610 360 740 360'],
  ['fetch', 'M300 340C450 340 550 360 740 360'],
  ['usenetDelivery', 'M300 810H530C740 810 625 360 740 360'],
  ['delivery', 'M740 360H920'],
];

function diskHidden(key, flow) {
  const split = flow.rates.rolling !== undefined;
  return key === 'disk' ? split : !split && ['warmup', 'rolling', 'rollingWrite'].includes(key);
}

function percentage(share) {
  if (share === null) return '—';
  if (share > 0 && share < .01) return '<1%';
  if (share > .99 && share < 1) return '>99%';
  return Math.round(share * 100) + '%';
}

export function verifiedReading({ demand, verified, unobserved }) {
  return formatRate(verified) + ' · ' + percentage(demand > unobserved ? verified / demand : null);
}

export function routeReading({ rates, news }, key) {
  const rate = rates[key] ?? null;
  let total = rates.delivery;
  if (key === 'torrent' || key === 'usenet') {
    const usenet = news ? rates.usenet : 0;
    total = rates.torrent === null || usenet === null ? null : rates.torrent + usenet;
  } else if (key === 'ramFill' || key === 'warmupWrite' || key === 'rollingWrite') {
    total = rates.ramFill === undefined ? null : rates.ramFill + rates.warmupWrite + (rates.rollingWrite ?? 0);
  }
  // Never redistribute unmeasured bytes across the known paths.
  const share = total > 0 && rate !== null && rate <= total ? rate / total : null;
  const width = rate > 0 ? shareWidth(share ?? 0) : 1.8;
  return { width, rate: formatRate(rate), percent: percentage(share) };
}

function setSpeed(edge, band) {
  if (edge.dataset.speed === band) return;
  // SVG paints later siblings on top. Keep already active paths mounted
  // so their pulses and width transitions keep running through refreshes.
  if (!(Number(band) > 0)) edge.parentNode.prepend(edge);
  else if (!(Number(edge.dataset.speed) > 0)) edge.parentNode.append(edge);
  edge.dataset.speed = band;
}

function routes() {
  const drawing = svg('svg', {
    class: 'net-routes', viewBox: '0 0 1000 1000', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  const group = svg('g', {});
  const fan = svg('g', { class: 'net-fan' });
  group.append(fan);
  const edges = wires.map(([key, d, splitPath]) => {
    const edge = svg('g', { class: 'net-edge', 'data-route': key });
    const track = svg('path', { class: 'net-track', d });
    const pulse = svg('path', { class: 'net-flow', d });
    edge.append(track, pulse);
    group.append(edge);
    return { key, edge, track, pulse, d, splitPath };
  });
  drawing.append(group);
  let previous;
  return { drawing, update(data, flow) {
    for (const { key, edge, track, pulse, d, splitPath } of edges) {
      if (diskHidden(key, flow)) {
        delete edge.dataset.speed;
        edge.remove();
        continue;
      }
      if (!edge.parentNode) group.prepend(edge);
      if (key === 'delivery' || splitPath) {
        const path = key === 'delivery' ? (data.readers.length ? 'M740 360H800' : d) :
          flow.rates.rolling !== undefined ? splitPath : d;
        track.setAttribute('d', path);
        pulse.setAttribute('d', path);
      }
      const rate = flow.rates[key];
      const hidden = key.startsWith('usenet') && !flow.news;
      edge.setAttribute('visibility', hidden ? 'hidden' : 'visible');
      const band = rate === undefined ? 'logical' : hidden || rate === null ? 'unknown' : String(rateBand(rate));
      setSpeed(edge, band);
      track.setAttribute('stroke-width', routeReading(flow, key).width);
    }
    if (previous === data.peers) return;
    previous = data.peers;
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

const readerIcons = {
  display: 'M2 4h20v13H2zM12 17v4M7 21h10',
  tv: 'M2 4h20v14H2zM7 18l-2 3M17 18l2 3',
  web: 'M2 4h20v16H2zM2 9h20M6 6.5h.2M9 6.5h.2',
  tablet: 'M5 2h14v20H5zM11 19h2',
  phone: 'M7 2h10v20H7zM11 19h2',
  laptop: 'M4 5h16v12H4zM4 17l-3 3h22l-3-3',
  other: 'M5 12h.2M12 12h.2M19 12h.2',
};

function readerIcon({ device, client }) {
  if (/\b(iPad|tablet)\b/i.test(device)) return readerIcons.tablet;
  if (/\b(iPhone|phone)\b/i.test(device)) return readerIcons.phone;
  if (/\b(laptop|MacBook)\b/i.test(device)) return readerIcons.laptop;
  if (client === 'Plex Web') return readerIcons.web;
  if (/\b(TV|Roku|Samsung|LG)\b/.test(client) || /\bTV\b/i.test(device)) return readerIcons.tv;
  return readerIcons.display;
}

function readerBranch(parent, path) {
  const edge = svg('g', { class: 'net-edge' });
  const track = svg('path', { class: 'net-track' });
  const flow = svg('path', { class: 'net-flow' });
  const route = d => {
    track.setAttribute('d', d);
    flow.setAttribute('d', d);
  };
  if (path) route(path);
  edge.append(track, flow);
  parent.append(edge);
  return { edge, route, update(reading) {
    setSpeed(edge, reading?.delivery == null ? 'unknown' : String(rateBand(reading.delivery)));
    edge.classList.toggle('net-still', reading?.state === 'Paused');
    track.setAttribute('stroke-width', reading?.width ?? 1.8);
  } };
}

function readerBranches(graph, map, heading, total, activate) {
  const lines = svg('svg', {
    class: 'net-branches', viewBox: '0 0 1000 1000', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  const list = el('ul', 'net-reader-list');
  list.setAttribute('aria-label', 'Readers and FUSE delivery');
  const elbow = svg('svg', {
    class: 'net-elbow', viewBox: '0 0 100 40', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  const connector = readerBranch(elbow, 'M100 0C100 24 0 16 0 40');
  map.prepend(lines, elbow);
  graph.append(list);
  const slots = [];
  function slot() {
    const branch = readerBranch(lines);
    const item = el('li', 'net-reader');
    const mobile = svg('svg', {
      class: 'net-mobile-branch', viewBox: '0 0 100 50', preserveAspectRatio: 'none', 'aria-hidden': 'true',
    });
    const bend = readerBranch(mobile, 'M0 0C0 50 30 50 100 50');
    const trunk = readerBranch(mobile, 'M0 0V100');
    trunk.edge.classList.add('net-trunk');
    const button = el('button', 'net-reader-button');
    button.type = 'button';
    button.setAttribute('aria-controls', 'net-details');
    const circle = el('span', 'net-reader-icon');
    const glyph = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
    const icon = svg('path', {});
    glyph.append(icon);
    circle.append(glyph);
    const caption = el('span', 'net-reader-caption');
    const name = el('strong');
    const device = el('span', 'muted');
    const value = el('span', 'net-value');
    const state = el('span', 'net-reader-state');
    caption.append(name, device, value, state);
    button.append(circle, caption);
    item.append(mobile, button);
    list.append(item);
    const s = { branch, bend, trunk, item, button, icon, name, device, value, state };
    button.onclick = event => activate(s.reader ?? 'readers', event);
    return s;
  }
  let previous = [];
  function update(data, flow, selected, now) {
    const readers = data.readers;
    const readings = readerReadings(data, flow.rates.delivery, now);
    const focused = slots.find(s => s.button === document.activeElement);
    // undefined tracks the grouped Other readers button. A lost match is
    // null and must fall back to the aggregate instead of that group.
    const focusTarget = focused?.reader && readerMatch(focused.reader, previous, readers);
    const current = typeof selected === 'string' ? selected : readerMatch(selected, previous, readers) ?? 'readers';
    previous = readers;
    const other = readers.length && data.sessions - readers.length;
    const count = readers.length + Number(other > 0);
    list.hidden = !count;
    elbow.setAttribute('visibility', count ? 'visible' : 'hidden');
    connector.update({ delivery: flow.rates.delivery, width: routeReading(flow, 'delivery').width });
    const parent = count ? heading : map;
    if (total.parentNode !== parent) {
      const focused = document.activeElement === total;
      parent.append(total);
      if (focused) total.focus({ preventScroll: true });
    }
    if (count !== slots.length) {
      while (slots.length > count) {
        const { item, branch } = slots.pop();
        item.remove();
        branch.edge.remove();
      }
      while (slots.length < count) slots.push(slot());
      slots.forEach(({ branch }, i) => {
        // The list uses equal-height rows ending at the right edge of the map.
        const y = 1000 * (i + .5) / count;
        // Clear the fixed-width FUSE caption before rising. A tall reader
        // list stretches the curve vertically but not this horizontal lead.
        const start = y < 360 ? 'M740 360H865C895 360 825' : 'M740 360C870 360 905';
        branch.route(`${start} ${y} 1000 ${y}`);
      });
    }
    slots.forEach((s, i) => {
      const reader = readers[i];
      s.reader = reader;
      s.item.classList.toggle('net-other', !reader);
      const file = reader?.file_playback;
      const device = file ? file.player_label ?? (file.client === 'unknown' ? null : file.client) : reader?.device;
      s.icon.setAttribute('d', reader ? readerIcon(file ? { device, client: file.client } : reader) : readerIcons.other);
      s.name.textContent = reader ? file?.viewer_label ?? reader.name ?? (file ? 'Plex' : 'Reader ' + (i + 1)) : 'Other readers';
      s.device.textContent = reader ? device ?? 'Unknown device' : number(other) + ' open';
      const reading = readings[i];
      s.value.hidden = s.state.hidden = !reader;
      s.value.textContent = file ? 'Multiple opens' : formatRate(reading?.delivery ?? null);
      s.state.textContent = reading ? [reading.state, reading.warning].filter(Boolean).join(' · ') : '';
      s.state.classList.toggle('net-warning', Boolean(reading?.warning));
      s.item.title = [s.name, s.device, s.state].map(el => el.textContent).filter(Boolean).join(' · ');
      s.branch.update(reading);
      s.bend.update(reading);
      s.trunk.update(reading?.downstream);
    });
    if (focused) {
      const target = slots.find(s => s.reader === focusTarget)?.button ?? total;
      if (target !== document.activeElement) target.focus({ preventScroll: true });
    }
    return current;
  }
  return { update, highlight(selected) {
    if (selected.source) graph.dataset.readerSource = selected.source;
    else delete graph.dataset.readerSource;
    for (const s of slots) {
      const active = s.reader === selected;
      s.button.setAttribute('aria-pressed', active);
      s.branch.edge.classList.toggle('net-selected', active);
      s.bend.edge.classList.toggle('net-selected', active);
    }
  } };
}

function readings(data, flow) {
  const r = flow.rates;
  return {
    peers: [number(data.peers), 'Connected peers across open torrents. Seeders · ' + number(data.seeders)],
    engine: [formatRate(r.torrent), flow.state === 'legacy' ?
      'Useful torrent download rate from the swarm sample. Separate delivery measurements are unavailable.' :
      'Useful torrent payload before piece verification. Engine fetches can also use cached data.'],
    cache: [flow.state === 'legacy' ? size(data.used) : formatRate(r.ram),
      'Torrent reads served from RAM. Used · ' + size(data.used) +
      ' · Active · ' + size(data.activeBytes) + ' · Budget · ' + size(data.budget) +
      ' · Entries · ' + number(data.entries)],
    disk: [formatRate(r.disk), 'Torrent reads served from warmup windows or the rolling SSD cache.'],
    warmup: [formatRate(r.warmup ?? null), 'FUSE delivery from warmup windows · ' + formatRate(r.warmup ?? null) +
      '. Warmup writes · ' + formatRate(r.warmupWrite ?? null) + '.'],
    rolling: [formatRate(r.rolling ?? null), 'FUSE delivery · ' + formatRate(r.rolling ?? null) +
      '. Verified SSD saves from RAM evictions · ' + formatRate(r.rollingWrite ?? null) +
      '. Core copies verified engine data for evicted ranges.'],
    fuse: [formatRate(r.delivery), 'Successful FUSE replies to all readers, including scans and rereads.'],
    readers: [number(data.sessions) + ' open', 'Open file sessions can include probes and idle readers.'],
    nntp: [number(flow.sockets) + ' sockets', 'Connected sockets include idle connections. Active transfers include connection setup.'],
    usenet: [flow.state === 'legacy' ? data.usenet : formatRate(r.usenet),
      'Verified article payload across all lanes. Local status · ' + (data.usenet ?? 'Unknown')],
  };
}

export function keyRates(flow) {
  const rates = [
    ['File delivery', formatRate(flow.rates.delivery)],
    ['Torrent download', formatRate(flow.rates.torrent)],
  ];
  if (flow.news) rates.push(['Usenet download', formatRate(flow.rates.usenet)]);
  return rates;
}

function contributions(graph) {
  const list = el('dl', 'net-contributions');
  list.setAttribute('aria-label', 'Share of file delivery');
  const sources = [
    ['ram', 'RAM cache'], ['disk', 'Disk cache'], ['warmup', 'Warmup disk'], ['rolling', 'Rolling SSD'],
    ['fetch', 'Engine fetch'], ['usenetDelivery', 'Usenet delivery'],
    ['torrentUnknown', 'Unattributed torrent'],
  ].map(([key, label]) => {
    const item = el('div');
    item.dataset.source = key;
    const value = el('dd');
    const rate = el('span', 'net-rate');
    const share = el('span', 'net-share');
    value.append(rate, share);
    item.append(el('dt', '', label), value);
    // These two paths have no stage of their own. At narrow widths only
    // the breakdown has enough room for their labels.
    let caption;
    if (key === 'fetch' || key === 'usenetDelivery') {
      caption = el('span', 'net-route-label');
      caption.dataset.source = key;
      caption.setAttribute('aria-hidden', 'true');
      graph.append(caption);
    }
    return { key, item, update(flow) {
      const reading = routeReading(flow, key);
      item.hidden = key === 'usenetDelivery' && !flow.news;
      rate.textContent = reading.rate;
      share.textContent = reading.percent;
      if (caption) {
        caption.hidden = item.hidden;
        caption.textContent = label + ' · ' + reading.rate;
      }
    } };
  });
  return { list, update(flow) {
    const active = sources.filter(({ key }) => !diskHidden(key, flow) &&
      (key !== 'torrentUnknown' || flow.rates[key] > 0));
    if (active.length !== list.children.length || active.some(s => !s.item.parentNode)) {
      list.replaceChildren(...active.map(s => s.item));
    }
    active.forEach(s => s.update(flow));
  } };
}

function flowMetrics() {
  const list = el('dl', 'net-metrics');
  const metrics = [
    ['Torrent delivery', f => formatRate(f.rates.torrentDelivery)],
    ['Active transfers', f => number(f.transfers), true],
    ['Connection limit', (_, d) => d.limit > 0 ? number(d.limit) : 'Unknown', true],
  ].map(([label, value, newsOnly]) => {
    const item = el('div');
    const reading = el('dd');
    item.append(el('dt', '', label), reading);
    list.append(item);
    return (flow, data) => {
      item.hidden = Boolean(newsOnly && !flow.news);
      reading.textContent = value(flow, data);
    };
  });
  return { list, update: (flow, data) => metrics.forEach(set => set(flow, data)) };
}

function measurements(rates, news, historical = false) {
  const content = document.createDocumentFragment();
  function group(title, labels) {
    const list = el('dl', 'net-measures');
    for (const [key, label] of Object.entries(labels)) {
      if (rates[key] === undefined || (!news && key.startsWith('usenet'))) continue;
      const item = el('div');
      item.dataset.measure = key;
      const value = key === 'verified' ? verifiedReading(rates) : formatRate(rates[key]);
      const measurement = el('dd', '', value);
      measurement.title = number(rates[key]) + ' bytes/s';
      item.append(el('dt', '', label), measurement);
      list.append(item);
    }
    content.append(el('h3', '', title), list);
  }
  if (historical) {
    group('Downloads and file delivery', {
      torrent: 'Torrent download', usenet: 'Usenet download', delivery: 'File delivery',
      torrentDelivery: 'Torrent delivery', usenetDelivery: 'Usenet delivery',
      ram: 'RAM delivery', disk: 'Combined disk delivery', fetch: 'Engine fetch',
    });
    if (rates.demand === undefined) {
      content.append(el('p', 'muted', 'Attribution unavailable for this interval.'));
      return content;
    }
  }
  group('Cache work and torrent delivery', {
    ramFill: 'RAM fill', warmupWrite: 'Warmup writes', rollingWrite: 'Rolling SSD saves',
    ramEviction: 'RAM budget evictions',
    torrentUnknown: 'Unattributed torrent delivery',
  });
  if (rates.demand === undefined) return content;
  group('Engine reads', {
    demand: 'Demand', verified: 'Verified at start', unobserved: 'Unobserved demand', readAhead: 'Read-ahead',
  });
  content.append(el('p', 'muted', 'Verified at start counts bytes in pieces already complete when a read began. The percentage uses all demand, including reads without a snapshot. A dash means there was no demand or no snapshot was available.'));
  if (news) group('Successful Usenet delivery', {
    usenetRam: 'From RAM', usenetDisk: 'From disk', usenetNetwork: 'From network', usenetUnknown: 'Unattributed',
  });
  return content;
}

function intervalLabel(ms) {
  if (ms < 1000) return ms + ' ms';
  const minutes = Math.floor(ms / 60000);
  return (minutes ? minutes + 'm ' : '') + (ms % 60000) / 1000 + ' s';
}

function routeDetails(graph) {
  const current = el('section', 'net-current');
  const captions = [
    ['ramFill', 'RAM fill'], ['warmupWrite', 'Warmup writes'], ['rollingWrite', 'SSD saves'],
  ].map(([key, label]) => {
    const caption = el('span', 'net-work-label');
    caption.dataset.source = key;
    caption.setAttribute('aria-hidden', 'true');
    const value = el('span', 'net-value');
    caption.append(label, value);
    graph.append(caption);
    return rates => {
      caption.hidden = rates[key] === undefined;
      value.textContent = formatRate(rates[key] ?? null);
    };
  });
  const history = el('details', 'net-history');
  const selection = el('select');
  selection.setAttribute('aria-label', 'Historical interval');
  const note = el('p', 'muted');
  const sample = el('div');
  history.append(el('summary', '', 'Route history'), note, selection, sample);

  // Neither array indexes nor relative ages identify an interval across polls.
  // Hold one bounded history while open and keep the live view independent.
  let latest;
  history.ontoggle = () => {
    if (!history.open || history.hidden) return;
    const { news, captured } = latest;
    const rows = latest.rows.toReversed();
    note.textContent = 'Ages at ' + captured.toLocaleTimeString() + '. Close and reopen to refresh this snapshot.';
    selection.replaceChildren(...rows.map(({ age, interval, rates }) => {
      const gap = rates.demand === undefined ? ' · Attribution unavailable' : '';
      const option = el('option', '', intervalLabel(age) + ' ago · ' + intervalLabel(interval) + ' interval' + gap);
      option.title = number(age) + ' ms ago · ' + number(interval) + ' ms interval';
      return option;
    }));
    selection.onchange = () => sample.replaceChildren(measurements(rows[selection.selectedIndex].rates, news, true));
    selection.onchange();
  };
  return { current, history, update(flow, requestedAt) {
    const available = flow.history.length > 0;
    history.hidden = !available;
    current.hidden = !available && flow.rates.rolling === undefined;
    if (current.hidden) current.replaceChildren();
    else current.replaceChildren(measurements(flow.rates, flow.news));
    captions.forEach(set => set(flow.rates));
    if (!available) {
      latest = null;
      history.open = false;
      selection.onchange = null;
      selection.replaceChildren();
      sample.replaceChildren();
      return;
    }
    latest = { rows: flow.history, news: flow.news, captured: new Date(requestedAt) };
  } };
}

function viewerRate(kind, label, rate, age) {
  const field = el('div', 'net-viewer-' + kind);
  const value = el('dd');
  value.append(el('span', 'net-viewer-rate', formatRate(rate)));
  if (rate !== null) value.append(el('span', 'net-viewer-age', age));
  field.append(el('dt', '', label), value);
  return field;
}

function viewerList(updates) {
  const section = el('section', 'net-viewers');
  const list = el('ul');
  section.append(el('h3', '', 'Plex viewers'), el('p', 'muted',
    'Each row is a matched file session. Whole-torrent downloads can repeat across sessions. FUSE delivery measures file reads. Neither rate measures the viewer’s connection. Ages are at refresh.'), list);
  const timers = [];
  function clearTimers() {
    timers.forEach(updates.clear);
    timers.length = 0;
  }
  return { section, update(data) {
    clearTimers();
    section.hidden = !data.viewers.length;
    list.replaceChildren(...data.viewers.map(viewer => {
      const item = el('li', 'net-viewer');
      const name = el('div');
      const source = viewer.source === 'torrent' ? 'Torrent' : 'Usenet';
      const state = { playing: 'Playing', paused: 'Paused' }[viewer.state];
      const description = [source, state, viewer.combined && viewer.device].filter(Boolean).join(' · ');
      name.append(el('strong', 'net-viewer-name', viewer.name), el('span', 'muted', description));
      item.append(name, el('span', 'net-viewer-title', viewer.title));
      if (viewer.combined) {
        item.append(el('span', 'net-viewer-shared', 'Multiple opens · Combined file reads in details'));
        return item;
      }
      const rates = el('dl');
      const torrent = viewerRate('torrent', 'Torrent download', viewer.torrent, data.age + ' s');
      if (viewer.shared) torrent.append(el('dd', 'net-viewer-shared', 'Shared torrent'));
      const remaining = viewer.deliveryUntil - updates.now();
      const delivery = viewerRate('delivery', 'FUSE delivery', remaining > 0 ? viewer.delivery : null,
        viewer.deliveryAge + ' ms');
      if (remaining > 0) timers.push(updates.after(() => {
        delivery.replaceWith(viewerRate('delivery', 'FUSE delivery', null));
      }, remaining));
      rates.append(torrent, delivery);
      item.append(rates);
      return item;
    }));
  } };
}

function readerDetails(reader, name, explanation, focus, facts, now) {
  const { activity, delivery, coverageText, state, evidence } = readerReading(reader, now);
  const file = reader.file_playback;
  if (file) {
    name.textContent = [file.viewer_label ?? 'Plex', file.player_label, file.client !== 'unknown' && file.client,
      state].filter(Boolean).join(' · ');
    const time = file.position_ms === null ? null : mediaTime(file.position_ms) +
      (file.duration_ms === null ? '' : ' / ' + mediaTime(file.duration_ms));
    const decision = { directplay: 'Direct Play', copy: 'Stream copy', transcode: 'Transcode' }[file.decision];
    explanation.textContent = [reader.title, time, decision, file.resolution !== 'unknown' && file.resolution.toUpperCase(),
      'Multiple opens · Reads are combined across this file.'].filter(Boolean).join(' · ');
  } else {
    name.textContent = [reader.name ?? 'Reader', reader.device ?? 'Unknown device'].join(' · ');
    explanation.textContent = reader.title + ' · Plex ' + state.toLowerCase();
  }
  const path = el('ol', 'net-path');
  path.setAttribute('aria-label', 'File read path');
  path.append(el('li', '', reader.source === 'torrent' ? 'Torrent' : 'Usenet'),
    el('li', '', 'FUSE'), el('li', '', 'Selected file'));
  const observations = el('ul', 'net-observations');
  for (const text of evidence) observations.append(el('li', '', text));
  focus.append(path, observations);
  function fact(label, value) {
    const item = el('div');
    item.append(el('dt', '', label), el('dd', '', value));
    facts.append(item);
  }
  fact(file ? 'Combined file reads' : 'FUSE delivery', formatRate(delivery));
  fact('Recent average', formatRate(activity?.average_bps ?? null));
  if (!file) {
    fact('Available ahead', size(reader.ahead));
    fact('Est. coverage', coverageText);
  }
  fact('Stalls', number(reader.stalls));
  fact('Failed reads', number(reader.failed));
  if (activity?.ram_bytes != null) {
    fact('RAM this session', size(activity.ram_bytes));
    fact('Disk this session', size(activity.disk_bytes));
    fact('Fetch this session', size(activity.fetch_bytes));
  }
}

function render(container, { signal, updates }) {
  const panel = el('section', 'panel net-panel');
  const heading = el('header', 'panel-head');
  const summary = el('span', 'net-summary', 'Checking Core…');
  heading.append(el('h2', '', 'Aggregate traffic'), summary);
  const rates = el('dl', 'net-rates');
  const graph = el('div', 'net-graph');
  graph.setAttribute('role', 'group');
  graph.setAttribute('aria-label', 'Select a stage for details');
  const { drawing, update } = routes();
  const nodes = stages.map(stage);
  const map = el('div', 'net-map');
  map.append(drawing, ...nodes.map(node => node.button));
  graph.append(map);
  const readers = readerBranches(graph, map, heading, nodes.find(n => n.key === 'readers').button, activate);
  const breakdown = contributions(map);
  const routesPanel = routeDetails(map);
  const viewers = viewerList(updates);
  const metrics = flowMetrics();
  const freshness = el('span', 'net-freshness');
  const legend = el('div', 'net-legend');
  const motion = el('button', 'net-motion', 'Pause motion');
  motion.type = 'button';
  motion.onclick = () => {
    const paused = panel.classList.toggle('net-paused');
    motion.textContent = paused ? 'Resume motion' : 'Pause motion';
  };
  legend.append(el('span', 'net-density', 'Peers · up to 64 dots'),
    el('span', 'net-measured', 'Active'), el('span', 'net-idle', 'Zero'),
    el('span', 'net-unknown', 'Unknown rate'), el('span', 'net-logical', 'Logical route'), freshness, motion);
  const scale = el('p', 'net-scale', 'Widths compare downloads, cache work and file delivery separately. Reader lines show shares when all reader rates are fresh and their sum is within 1% of FUSE delivery. Otherwise they use a logarithmic scale. Cache fills and writes can reuse data in RAM or on disk. The percentages below show shares of file delivery.');
  const details = el('details', 'net-details');
  details.id = 'net-details';
  const name = el('summary');
  const explanation = el('p', 'muted');
  const focus = el('div', 'net-focus');
  const facts = el('dl', 'net-measures net-reader-facts');
  const coverageNote = el('p', 'muted', coverageExplanation);
  details.append(name, explanation, focus, facts, coverageNote);
  const scope = el('p', 'net-scope');
  panel.append(heading, rates, scope, graph, details, legend, scale, breakdown.list, metrics.list,
    viewers.section, routesPanel.current, routesPanel.history);
  container.replaceChildren(panel);

  let selected = 'engine';
  let values, players;
  function select(key) {
    selected = key;
    for (const node of nodes) node.button.setAttribute('aria-pressed', node.key === key);
    readers.highlight(key);
    facts.replaceChildren();
    focus.replaceChildren();
    focus.hidden = facts.hidden = typeof key === 'string';
    coverageNote.hidden = key?.source !== 'torrent' || !!key.file_playback;
    if (!facts.hidden) return readerDetails(key, name, explanation, focus, facts, updates.now());
    name.textContent = nodes.find(node => node.key === key).name + ' details';
    explanation.textContent = values[key][1];
    if (key === 'readers' && players.length) {
      explanation.append(' Confirmed player labels · ' + players.join(' · '));
    }
  }
  function activate(key, event) {
    select(key);
    details.open = true;
    if (!event.detail) name.focus({ preventScroll: true });
    details.scrollIntoView({ block: 'nearest' });
  }
  for (const node of nodes) node.button.onclick = event => activate(node.key, event);

  let expiry, readerExpiry, seenTraffic = false;
  function displayReaders(data, flow) {
    updates.clear(readerExpiry);
    const now = updates.now();
    const deadlines = data.readers.flatMap(r => [r.deliveryUntil, r.slowUntil]).filter(until => until > now);
    if (deadlines.length) readerExpiry = updates.after(() => displayReaders(data, flow), Math.min(...deadlines) - now);
    motion.hidden = !wires.some(([key]) => (flow.news || !key.startsWith('usenet')) && flow.rates[key] > 0) &&
      !data.readers.some(r => !r.file_playback && r.delivery > 0 && r.deliveryUntil > now && r.state !== 'paused');
    select(readers.update(data, flow, selected, now));
  }
  function display(data) {
    updates.clear(expiry);
    if (!data.sample.legacy) seenTraffic = true;
    const flow = liveFlow(data, undefined, seenTraffic);
    if (flow.expires !== null) expiry = updates.after(() => display(data), flow.expires);
    freshness.textContent = flow.state === 'fresh' ? 'Traffic · ' + data.sample.interval + ' ms sample' :
      flow.state === 'stale' ? 'Traffic stale' : flow.state === 'legacy' && data.rate !== null ?
        'Swarm rate only' : 'Traffic unavailable';
    freshness.classList.toggle('net-warning', flow.state === 'stale');
    rates.replaceChildren(...keyRates(flow).map(([label, value]) => {
      const item = el('div');
      item.append(el('dt', '', label), el('dd', '', value));
      return item;
    }));
    scope.textContent = (data.readers.length ? 'Select a reader to inspect file reads. ' : '') +
      (data.readers.some(r => r.file_playback) ? 'Multiple opens show combined file reads in details. ' : '') +
      'Downloads include background work. FUSE excludes direct HTTP streams.';
    breakdown.update(flow);
    metrics.update(flow, data);
    routesPanel.update(flow, data.requestedAt);
    viewers.update(data);
    const checking = updates.paused ? 'No Core sample.' : 'Checking Core…';
    const status = data.checking ? checking : data.error || (data.stale ? 'Swarm stale' :
      data.rate === null ? 'Swarm unavailable' : flow.state === 'legacy' ? 'Swarm ↓ ' + formatRate(data.rate) : 'Swarm');
    summary.textContent = data.rate === null ? status : [
      status, 'Torrents ' + number(data.active), 'Peers ' + number(data.peers),
      'Seeders ' + number(data.seeders), 'Swarm age at refresh · ' + data.age + ' s',
    ].join(' · ');
    summary.classList.toggle('net-warning', Boolean(data.error || data.stale));
    values = readings(data, flow);
    players = data.players;
    graph.classList.toggle('net-split', flow.rates.rolling !== undefined);
    const focused = nodes.find(node => node.button === document.activeElement);
    const diskTarget = flow.rates.rolling !== undefined ? 'warmup' : 'disk';
    for (const node of nodes) {
      node.button.hidden = diskHidden(node.key, flow) || (['nntp', 'usenet'].includes(node.key) && !flow.news);
      node.value.textContent = values[node.key][0];
      node.button.setAttribute('aria-description', values[node.key][1]);
    }
    if (diskHidden(selected, flow)) selected = diskTarget;
    if (focused && diskHidden(focused.key, flow)) {
      nodes.find(node => node.key === diskTarget).button.focus({ preventScroll: true });
    }
    if (!flow.news && ['nntp', 'usenet'].includes(selected)) selected = 'engine';
    displayReaders(data, flow);
    update(data, flow);
    return 'Live network. ' + status;
  }
  display({ ...snapshot(), checking: true });
  return watchNetwork(signal, display, document, fetch, updates);
}
