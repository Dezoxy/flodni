import { watchVisible, safeText, plexDetails, sessionActivity } from './app.mjs';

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
  const readers = [];
  for (const row of rows) {
    if (row?.confirmed !== true || !['torrent', 'usenet'].includes(row.source)) continue;
    const player = row.source === 'torrent' && safeText(row.player_label, 64) ? row.player_label : null;
    if (player) labels.add(player);
    const plex = plexDetails(row);
    const client = plex?.client && plex.client !== 'unknown' ? plex.client : null;
    const activity = sessionActivity(row, elapsedMs);
    const deliveryAge = activity ? activity.age_ms + elapsedMs : null;
    readers.push({
      name: plex?.viewer_label ?? null, device: plex?.player_label ?? player ?? client, client,
      title: safeText(row.title, 160) ? row.title : 'Hidden title',
      source: row.source, state: plex?.state, shared: plex?.torrent_shared === true,
      torrent: swarm && plex?.viewer_label && row.source === 'torrent' ? count(row.rate_bps) : null,
      delivery: activity?.delivery_bps ?? null, deliveryAge,
      deliveryUntil: activity ? Date.now() + 6001 - deliveryAge : null,
    });
  }
  return { players: [...labels], readers, viewers: readers.filter(reader => reader.name) };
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

function trafficSample(core) {
  const t = core?.traffic;
  return {
    legacy: t === undefined && core?.io === undefined,
    enabled: core?.usenet?.enabled !== false,
    age: count(t?.age_ms), interval: count(t?.interval_ms),
    rates: Object.fromEntries(Object.entries(rateFields).map(([key, field]) => [key, count(t?.[field])])),
    history: routeHistory(t),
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

async function readCore(signal, request) {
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
export function watchNetwork(signal, receive, visibility = document, request = fetch) {
  let hasResult = false;
  return watchVisible(signal, visibility, {
    read: child => readCore(child, request),
    pause() {
      if (hasResult) receive({ ...snapshot(), checking: true });
      hasResult = false;
      return 'Live network paused while hidden.';
    },
    receive(data, expire) {
      if (data.age !== null && !data.stale) {
        expire(() => {
          const readers = data.readers.map(reader => ({ ...reader, torrent: null }));
          receive({ ...data, readers, viewers: readers.filter(r => r.name),
            stale: true, speed: 0, rate: null, peers: null, seeders: null, active: null });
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

const stages = [
  ['peers', 'Peers', 'M4 8a3 3 0 1 0 6 0 3 3 0 1 0-6 0M2 19v-2a5 5 0 0 1 10 0v2M14 5a3 3 0 0 1 0 6M16 13q5 0 5 6'],
  ['engine', 'Torrent engine', 'M12 2v13m-5-5 5 5 5-5M3 15v5h18v-5'],
  ['nntp', 'NNTP', 'M4 3h16v7H4zM4 14h16v7H4zM8 6h1M8 17h1'],
  ['usenet', 'Usenet', 'M5 4v9a7 7 0 1 0 14 0V4'],
  ['cache', 'RAM cache', 'M2 7l10-5 10 5-10 5zM2 12l10 5 10-5M2 17l10 5 10-5'],
  ['disk', 'Warmup disk', 'M3 16l3-12h12l3 12v4H3zM3 14h18M7 17h1M12 17h1'],
  ['fuse', 'FUSE', 'M3 6h7l2 3h9v10H3z'],
  ['readers', 'Readers', 'M2 4h20v13H2zM12 17v4M7 21h10'],
];

// Keep paths mounted across polls so width changes can transition in place.
const wires = [
  ['torrent', 'M80 340H300'],
  ['usenet', 'M80 810H300'],
  ['ramFill', 'M300 340C410 340 410 190 520 190'],
  ['warmupWrite', 'M300 340C410 340 410 540 520 540'],
  ['ram', 'M520 190C650 190 610 360 740 360'],
  ['disk', 'M520 540C650 540 610 360 740 360'],
  ['fetch', 'M300 340C450 340 550 360 740 360'],
  ['usenetDelivery', 'M300 810H530C740 810 625 360 740 360'],
  ['delivery', 'M740 360H920'],
];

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
  } else if (key === 'ramFill' || key === 'warmupWrite') {
    total = rate === null ? null : rates.ramFill + rates.warmupWrite;
  }
  // Never redistribute unmeasured bytes across the known paths.
  const share = total > 0 && rate !== null && rate <= total ? rate / total : null;
  const width = rate > 0 ? 3 + 9 * (share ?? 0) : 1.8;
  return { width, rate: formatRate(rate), percent: percentage(share) };
}

function routes() {
  const drawing = svg('svg', {
    class: 'net-routes', viewBox: '0 0 1000 1000', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  const group = svg('g', {});
  const fan = svg('g', { class: 'net-fan' });
  group.append(fan);
  const edges = wires.map(([key, d]) => {
    const edge = svg('g', { class: 'net-edge', 'data-route': key });
    const track = svg('path', { class: 'net-track', d });
    const pulse = svg('path', { class: 'net-flow', d });
    edge.append(track, pulse);
    group.append(edge);
    return { key, edge, track, pulse, d };
  });
  drawing.append(group);
  let previous;
  return { drawing, update(data, flow) {
    for (const { key, edge, track, pulse, d } of edges) {
      if (key === 'delivery') {
        const path = data.readers.length ? 'M740 360H800' : d;
        track.setAttribute('d', path);
        pulse.setAttribute('d', path);
      }
      const rate = flow.rates[key];
      const hidden = key.startsWith('usenet') && !flow.news;
      edge.setAttribute('visibility', hidden ? 'hidden' : 'visible');
      const band = rate === undefined ? 'logical' : hidden || rate === null ? 'unknown' : String(rateBand(rate));
      if (edge.dataset.speed !== band) edge.dataset.speed = band;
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

function readerBranches(graph, map, heading, total, signal) {
  const lines = svg('svg', {
    class: 'net-branches', viewBox: '0 0 1000 1000', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  const list = el('ul', 'net-reader-list');
  list.setAttribute('aria-label', 'Readers and live FUSE delivery');
  const elbow = svg('svg', {
    class: 'net-elbow', viewBox: '0 0 100 40', preserveAspectRatio: 'none', 'aria-hidden': 'true',
  });
  elbow.append(svg('path', { d: 'M100 0C100 24 0 16 0 40' }));
  map.prepend(lines, elbow);
  graph.append(list);
  const slots = [];
  function slot() {
    const branch = svg('path', {});
    lines.append(branch);
    const item = el('li', 'net-reader');
    const circle = el('span', 'net-reader-icon');
    const glyph = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
    const icon = svg('path', {});
    glyph.append(icon);
    circle.append(glyph);
    const caption = el('span', 'net-reader-caption');
    const name = el('strong');
    const device = el('span', 'muted');
    const value = el('span', 'net-value');
    caption.append(name, device, value);
    item.append(circle, caption);
    list.append(item);
    return { branch, item, icon, name, device, value };
  }
  const clearTimers = () => slots.forEach(s => clearTimeout(s.timer));
  signal.addEventListener('abort', clearTimers, { once: true });
  return data => {
    clearTimers();
    const readers = data.readers;
    const other = readers.length && data.sessions - readers.length;
    const count = readers.length + Number(other > 0);
    list.hidden = !count;
    elbow.setAttribute('visibility', count ? 'visible' : 'hidden');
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
        branch.remove();
      }
      while (slots.length < count) slots.push(slot());
      slots.forEach(({ branch }, i) => {
        // The list uses equal-height rows ending at the right edge of the map.
        const y = 1000 * (i + .5) / count;
        branch.setAttribute('d', `M800 360C895 360 905 ${y} 1000 ${y}`);
      });
    }
    slots.forEach((s, i) => {
      const reader = readers[i];
      s.item.classList.toggle('net-other', !reader);
      s.icon.setAttribute('d', reader ? readerIcon(reader) : readerIcons.other);
      s.name.textContent = reader ? reader.name ?? 'Reader ' + (i + 1) : 'Other readers';
      s.device.textContent = reader ? reader.device ?? 'Unknown device' : number(other) + ' open';
      s.item.title = s.name.textContent + ' · ' + s.device.textContent;
      s.value.hidden = !reader;
      const remaining = reader?.deliveryUntil - Date.now();
      s.value.textContent = formatRate(remaining > 0 ? reader.delivery : null);
      if (remaining > 0) s.timer = setTimeout(() => { s.value.textContent = '—'; }, remaining);
    });
  };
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
    disk: [formatRate(r.disk), 'Torrent reads served from warmup head and tail windows.'],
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
    ['ram', 'RAM cache'], ['disk', 'Warmup disk'], ['fetch', 'Engine fetch'], ['usenetDelivery', 'Usenet delivery'],
    ['torrentUnknown', 'Unattributed torrent'],
  ].map(([key, label]) => {
    const item = el('div');
    item.dataset.source = key;
    const value = el('dd');
    const rate = el('span', 'net-rate');
    const share = el('span', 'net-share');
    value.append(rate, share);
    item.append(el('dt', '', label), value);
    list.append(item);
    // These two paths have no stage of their own. At narrow widths only
    // the breakdown has enough room for their labels.
    let caption;
    if (key === 'fetch' || key === 'usenetDelivery') {
      caption = el('span', 'net-route-label');
      caption.dataset.source = key;
      caption.setAttribute('aria-hidden', 'true');
      graph.append(caption);
    }
    return flow => {
      if (key === 'torrentUnknown') {
        if (!(flow.rates[key] > 0)) {
          item.remove();
          return;
        }
        if (!item.parentNode) list.append(item);
      }
      const reading = routeReading(flow, key);
      item.hidden = key === 'usenetDelivery' && !flow.news;
      rate.textContent = reading.rate;
      share.textContent = reading.percent;
      if (caption) {
        caption.hidden = item.hidden;
        caption.textContent = label + ' · ' + reading.rate;
      }
    };
  });
  return { list, update: flow => sources.forEach(set => set(flow)) };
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
      ram: 'RAM delivery', disk: 'Warmup delivery', fetch: 'Engine fetch',
    });
    if (rates.demand === undefined) {
      content.append(el('p', 'muted', 'Attribution unavailable for this interval.'));
      return content;
    }
  }
  group('Cache work and torrent delivery', {
    ramFill: 'RAM fill', warmupWrite: 'Warmup writes', ramEviction: 'RAM budget evictions',
    torrentUnknown: 'Unattributed torrent delivery',
  });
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
  const captions = ['ramFill', 'warmupWrite'].map(key => {
    const caption = el('span', 'net-work-label');
    caption.dataset.source = key;
    caption.setAttribute('aria-hidden', 'true');
    const value = el('span', 'net-value');
    caption.append(key === 'ramFill' ? 'RAM fill' : 'Warmup writes', value);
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
    current.hidden = history.hidden = !available;
    captions.forEach(set => set(flow.rates));
    if (!available) {
      latest = null;
      history.open = false;
      selection.onchange = null;
      selection.replaceChildren();
      sample.replaceChildren();
      current.replaceChildren();
      return;
    }
    latest = { rows: flow.history, news: flow.news, captured: new Date(requestedAt) };
    current.replaceChildren(measurements(flow.rates, flow.news));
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

function viewerList(signal) {
  const section = el('section', 'net-viewers');
  const list = el('ul');
  section.append(el('h3', '', 'Plex viewers'), el('p', 'muted',
    'Each row is a matched file session. Whole-torrent downloads can repeat across sessions. FUSE delivery measures file reads. Neither rate measures the viewer’s connection. Ages are at refresh.'), list);
  const timers = [];
  function clearTimers() {
    timers.forEach(clearTimeout);
    timers.length = 0;
  }
  signal.addEventListener('abort', clearTimers, { once: true });
  return { section, update(data) {
    clearTimers();
    section.hidden = !data.viewers.length;
    list.replaceChildren(...data.viewers.map(viewer => {
      const item = el('li', 'net-viewer');
      const name = el('div');
      const source = viewer.source === 'torrent' ? 'Torrent' : 'Usenet';
      const state = { playing: 'Playing', paused: 'Paused' }[viewer.state];
      name.append(el('strong', 'net-viewer-name', viewer.name), el('span', 'muted', state ? source + ' · ' + state : source));
      const rates = el('dl');
      const torrent = viewerRate('torrent', 'Torrent download', viewer.torrent, data.age + ' s');
      if (viewer.shared) torrent.append(el('dd', 'net-viewer-shared', 'Shared torrent'));
      const remaining = viewer.deliveryUntil - Date.now();
      const delivery = viewerRate('delivery', 'FUSE delivery', remaining > 0 ? viewer.delivery : null,
        viewer.deliveryAge + ' ms');
      if (remaining > 0) timers.push(setTimeout(() => {
        delivery.replaceWith(viewerRate('delivery', 'FUSE delivery', null));
      }, remaining));
      rates.append(torrent, delivery);
      item.append(name, el('span', 'net-viewer-title', viewer.title), rates);
      return item;
    }));
  } };
}

function render(container, { signal }) {
  const panel = el('section', 'panel net-panel');
  const heading = el('header', 'panel-head');
  const summary = el('span', 'net-summary', 'Checking Core…');
  heading.append(el('h2', '', 'Live network'), summary);
  const rates = el('dl', 'net-rates');
  const graph = el('div', 'net-graph');
  graph.setAttribute('role', 'group');
  graph.setAttribute('aria-label', 'Select a stage for details');
  const { drawing, update } = routes();
  const nodes = stages.map(stage);
  const map = el('div', 'net-map');
  map.append(drawing, ...nodes.map(node => node.button));
  graph.append(map);
  const readers = readerBranches(graph, map, heading, nodes.find(n => n.key === 'readers').button, signal);
  const breakdown = contributions(map);
  const routesPanel = routeDetails(map);
  const viewers = viewerList(signal);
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
  const scale = el('p', 'net-scale', 'Widths compare downloads, cache work and file delivery separately. Cache fills and writes can reuse data in RAM or on disk. The percentages below show shares of file delivery.');
  const details = el('details', 'net-details');
  details.id = 'net-details';
  const name = el('summary');
  const explanation = el('p', 'muted');
  details.append(name, explanation);
  panel.append(heading, rates, graph, legend, scale, breakdown.list, details, metrics.list,
    viewers.section, routesPanel.current, routesPanel.history);
  container.replaceChildren(panel);

  let selected = 'engine';
  let values, players;
  function select(key) {
    selected = key;
    for (const node of nodes) node.button.setAttribute('aria-pressed', node.key === key);
    name.textContent = nodes.find(node => node.key === key).name + ' details';
    explanation.textContent = values[key][1];
    if (key === 'readers' && players.length) {
      explanation.append(' Confirmed player labels · ' + players.join(' · '));
    }
  }
  for (const node of nodes) node.button.onclick = event => {
    select(node.key);
    details.open = true;
    if (!event.detail) name.focus({ preventScroll: true });
    details.scrollIntoView({ block: 'nearest' });
  };

  let expiry, seenTraffic = false;
  signal.addEventListener('abort', () => clearTimeout(expiry), { once: true });
  function display(data) {
    clearTimeout(expiry);
    if (!data.sample.legacy) seenTraffic = true;
    const flow = liveFlow(data, undefined, seenTraffic);
    if (flow.expires !== null) expiry = setTimeout(() => display(data), flow.expires);
    freshness.textContent = flow.state === 'fresh' ? 'Traffic · ' + data.sample.interval + ' ms sample' :
      flow.state === 'stale' ? 'Traffic stale' : flow.state === 'legacy' && data.rate !== null ?
        'Swarm rate only' : 'Traffic unavailable';
    freshness.classList.toggle('net-warning', flow.state === 'stale');
    motion.hidden = !wires.some(([key]) => (flow.news || !key.startsWith('usenet')) && flow.rates[key] > 0);
    rates.replaceChildren(...keyRates(flow).map(([label, value]) => {
      const item = el('div');
      item.append(el('dt', '', label), el('dd', '', value));
      return item;
    }));
    breakdown.update(flow);
    metrics.update(flow, data);
    routesPanel.update(flow, data.requestedAt);
    viewers.update(data);
    readers(data);
    const status = data.checking ? 'Checking Core…' : data.error || (data.stale ? 'Swarm stale' :
      data.rate === null ? 'Swarm unavailable' : flow.state === 'legacy' ? 'Swarm ↓ ' + formatRate(data.rate) : 'Swarm');
    summary.textContent = data.rate === null ? status : [
      status, 'Torrents ' + number(data.active), 'Peers ' + number(data.peers),
      'Seeders ' + number(data.seeders), 'Swarm age at refresh · ' + data.age + ' s',
    ].join(' · ');
    summary.classList.toggle('net-warning', Boolean(data.error || data.stale));
    values = readings(data, flow);
    players = data.players;
    for (const node of nodes) {
      node.button.hidden = ['nntp', 'usenet'].includes(node.key) && !flow.news;
      node.value.textContent = values[node.key][0];
      node.button.setAttribute('aria-description', values[node.key][1]);
    }
    if (!flow.news && ['nntp', 'usenet'].includes(selected)) selected = 'engine';
    select(selected);
    update(data, flow);
    return 'Live network. ' + status;
  }
  display({ ...snapshot(), checking: true });
  return watchNetwork(signal, display);
}
