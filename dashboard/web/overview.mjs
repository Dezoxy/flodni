import {
  watchVisible, plexDetails, filePlayback, webhookPlayer, sessionActivity, sessionStalls, fileKey,
  continuesSession, lastCheck, mediaTime,
} from './app.mjs';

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
  const result = { title: safeTitle(title), confirmed, source, first_byte_ms, player_offset, ahead_bytes, size_bytes };
  if (row.file_playback !== undefined) {
    const file = filePlayback(row);
    if (file) result.file_playback = file;
    return result;
  }
  const { position_ms, duration_ms } = row.plex ?? {};
  if (confirmed && source !== 'unknown' && count(position_ms) && optional(duration_ms) &&
      (duration_ms === null || (duration_ms > 0 && position_ms <= duration_ms))) {
    result.plex = { position_ms, duration_ms };
  }
  return result;
}

// Use labels and readings from the same confirmed file. The webhook
// label is torrent-only, and confirmation alone says nothing about pause.
function feature(row, source, elapsedMs, target) {
  const combined = !!row.file_playback;
  const plex = row.file_playback ?? plexDetails(source);
  const known = value => value === 'unknown' ? null : value ?? null;
  const player = webhookPlayer(source);
  const activity = combined ? null : sessionActivity(source, elapsedMs);
  const key = !combined && plex && source.plex.artwork_key;
  const progress = row.file_playback ?? row.plex;
  return {
    title: row.title, source: row.source, target, combined,
    firstByte: combined ? null : row.first_byte_ms, ahead: combined ? null : row.ahead_bytes,
    failed: !combined && count(source.failed_reads) ? source.failed_reads : null,
    slowUntil: combined ? null : sessionStalls(source.recent_stalls, elapsedMs, Date.now())?.slowUntil ?? null,
    artwork: elapsedMs <= 6000 && typeof key === 'string' && /^[a-f0-9]{32}$/.test(key) ? key : null,
    artworkUntil: Date.now() + 6001 - elapsedMs,
    viewer: plex?.viewer_label ?? null, device: plex?.player_label ?? player ?? known(plex?.client),
    state: known(plex?.state), decision: known(plex?.decision),
    codec: known(plex?.video_codec), resolution: known(plex?.resolution),
    position: progress?.position_ms ?? null, duration: progress?.duration_ms ?? null,
    delivery: activity?.delivery_bps ?? null,
    deliveryUntil: activity ? Date.now() + 6001 - activity.age_ms - elapsedMs : null,
  };
}

export function summary(core, elapsed = 0, receivedAt = Date.now()) {
  if (typeof core?.version !== 'string' || !/^(dev|v?\d{4}\.(?:[1-9]|1[0-2])\.\d{1,10})$/.test(core.version) ||
      !count(core.open_sessions) || !count(core.uptime_seconds) || !core.memory) return null;
  const { used_bytes: used, active_bytes: active, budget_bytes: budget, entries } = core.memory;
  if (![used, active, budget, entries].every(count)) return null;
  let rows = null;
  const features = [];
  if ('sessions_visible' in core || 'sessions' in core) {
    if (typeof core.sessions_visible !== 'boolean' || !Array.isArray(core.sessions) ||
        core.sessions.length > Math.min(core.open_sessions, 64) ||
        (!core.sessions_visible && core.sessions.length)) return null;
    if (core.sessions_visible) {
      rows = core.sessions.map(session);
      if (rows.includes(null)) return null;
      const elapsedMs = Math.round(elapsed * 1000);
      const keys = rows.map((row, i) => {
        const original = core.sessions[i];
        return fileKey({ ...row, plex: plexDetails(original), player_label: webhookPlayer(original) });
      });
      for (const [i, row] of rows.entries()) {
        if (!row.confirmed || row.source === 'unknown') continue;
        const original = core.sessions[i];
        const key = keys[i];
        const unique = rows.length === core.open_sessions && keys.indexOf(key) === keys.lastIndexOf(key);
        const target = unique && row.title !== 'Hidden title' && count(original.session_age_seconds) && elapsedMs <= 6000
          ? { key, age: original.session_age_seconds, uptime: core.uptime_seconds,
            viewer: (row.file_playback ?? plexDetails(original))?.viewer_label,
            sampledAt: receivedAt - elapsedMs, receivedAt } : null;
        features.push(feature(row, original, elapsedMs, target));
        if (features.length === 2) break;
      }
    }
  }
  let swarm = null, stale = false;
  if (core.swarm !== null) {
    if (!core.swarm) return null;
    const { active, peers, seeders, rate_bps: rate, age_seconds } = core.swarm;
    if (![active, peers, rate, age_seconds].every(count) || !optional(seeders)) return null;
    const age = age_seconds + Math.floor(elapsed);
    stale = age > 45;
    if (!stale) {
      const expiresInMs = (46 - age_seconds) * 1000 - Math.round(elapsed * 1000);
      swarm = { active, peers, seeders, rate, age, expiresInMs, sampledAt: core.uptime_seconds - age_seconds };
    }
  }
  return { version: core.version, uptime: core.uptime_seconds, used, active, budget, entries,
    total: core.open_sessions, rows, features, swarm, stale, traffic: trafficSnapshot(core, Math.round(elapsed * 1000)) };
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

async function read(signal, request, capture) {
  const started = Date.now();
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
      capture?.(core);
      const receivedAt = Date.now();
      const data = summary(core, Math.max(0, receivedAt - started) / 1000, receivedAt);
      if (data) return [data];
      return [null, 'Invalid Core response. Check the Dashboard version.'];
    }
  } catch (error) {
    if (error?.name === 'TimeoutError') return [null, 'Core timed out. Refresh to retry.'];
  }
  return [null, 'Core unavailable. Check the connection.'];
}

export function watch(signal, receive, visibility = document, request = fetch, updates) {
  return watchVisible(signal, visibility, {
    updates, valid: ([data]) => !!data,
    read: (child, capture) => read(child, request, capture),
    pause: () => receive(null, updates?.paused ? 'No Core sample.' : 'Overview paused while hidden.'),
    receive([data, error], expire) {
      if (data?.swarm) {
        expire(() => receive({ ...data, stale: true, swarm: null }), data.swarm.expiresInMs);
      }
      return receive(data, error);
    },
  });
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
  for (const label of ['−5m', '−4m', '−3m', '−2m', '−1m', 'Latest']) ticks.append(el('span', '', label));
  box.append(plot, axis, ticks);
  return box;
}

function download(body, data) {
  const time = now();
  const runs = record(time, data?.swarm, data?.uptime);
  const headline = el('dl', 'ov-chart-key');
  for (const [i, label] of series.entries()) {
    const item = el('div', 'ov-series-' + i);
    const [value, unit] = rateLabel(i === 1 ? data?.swarm?.rate : null).split(' ');
    const rate = el('dd', 'ov-flow-rate');
    rate.append(el('strong', '', value), el('span', 'muted', unit));
    item.append(el('dt', '', label), rate);
    headline.append(item);
  }
  const note = data?.stale ? 'Stale sample' : !data?.swarm ? 'No sample' :
    'Swarm age at refresh · ' + data.swarm.age + ' s';
  const foot = el('div', 'ov-between');
  foot.append(el('span', 'muted', 'Useful torrent data · This tab'), el('span', data?.stale ? 'ov-alert' : '', note));
  const graph = chart(runs, time);
  if (runs.flat().length === 1) {
    graph.append(el('span', 'ov-single', 'One sample · Waiting for history'));
  }
  body.replaceChildren(headline, graph, foot);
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

export function positionMetric(row) {
  const progress = row.file_playback ?? row.plex;
  if (!progress) return ['Byte offset', size(row.player_offset)];
  const { position_ms, duration_ms } = progress;
  if (position_ms === null) return ['Plex time', '—'];
  return ['Plex time', mediaTime(position_ms) + (duration_ms === null ? '' : ' / ' + mediaTime(duration_ms))];
}

function sessionRow(row) {
  const item = el('li', 'ov-session');
  const icon = svg('svg', { class: 'ov-icon', viewBox: '0 0 24 24', 'aria-hidden': 'true' });
  icon.append(svg('path', { d: 'M3 4h18v13H3zM12 17v4M8 21h8' }));
  const description = el('div', 'ov-title');
  const source = { torrent: 'Torrent', usenet: 'Usenet', unknown: 'Unknown source' }[row.source];
  description.append(el('strong', '', row.title), el('span', 'muted', source + ' · ' + size(row.size_bytes)));
  if (row.file_playback) {
    const { viewer_label, player_label, state } = row.file_playback;
    description.append(el('span', '', [viewer_label, player_label, { playing: 'Playing', paused: 'Paused' }[state]]
      .filter(Boolean).join(' · ')), el('span', 'muted', 'Multiple opens · Combined file reads'));
  }
  const status = el('span', 'ov-state', row.confirmed ? 'Confirmed' : 'Open only');
  if (row.confirmed) status.classList.add('ov-confirmed');
  const metrics = el('dl', 'ov-readings');
  const latency = row.first_byte_ms === null ? 'Pending' : number(row.first_byte_ms) + ' ms';
  const readings = row.file_playback ? [positionMetric(row)] :
    [['First byte', latency], positionMetric(row), ['Ahead', size(row.ahead_bytes)]];
  for (const [key, value] of readings) {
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

// A key belongs to a current Plex match. Keep only the two featured
// images, and never put keys into URLs, DOM attributes or storage.
export function artworkStore(changed, request = fetch) {
  const live = new Map();
  async function load(key, entry) {
    entry.attempts++;
    entry.pending = true;
    try {
      const signal = AbortSignal.any([entry.controller.signal, AbortSignal.timeout(5000)]);
      const response = await request('/api/artwork', {
        headers: { 'X-Flodni-Artwork': key }, credentials: 'same-origin', mode: 'same-origin',
        cache: 'no-store', redirect: 'error', signal,
      });
      if (response.status !== 200 || response.headers.get('Content-Type') !== 'image/jpeg') return;
      const blob = await response.blob();
      if (signal.aborted || !blob.size || blob.size > 256 * 1024) return;
      entry.url = URL.createObjectURL(blob);
    } catch {
      // Artwork is optional. A later fresh sample can retry once.
      return;
    } finally {
      entry.pending = false;
      entry.retryAt = Date.now() + 6000;
    }
    changed();
  }
  return {
    url: key => live.get(key)?.url,
    pause() {
      for (const [key, entry] of live) {
        if (!entry.pending) continue;
        entry.controller.abort();
        live.delete(key);
      }
    },
    update(keys, frozen = false) {
      for (const [key, entry] of live) {
        if (keys.includes(key)) continue;
        entry.controller.abort();
        if (entry.url) URL.revokeObjectURL(entry.url);
        live.delete(key);
      }
      if (frozen) return;
      for (const key of keys) {
        if (!key) continue;
        const entry = live.get(key) ?? { controller: new AbortController(), attempts: 0, retryAt: 0 };
        live.set(key, entry);
        if (!entry.url && !entry.pending && entry.attempts < 2 && Date.now() >= entry.retryAt) load(key, entry);
      }
    },
  };
}

// Keep only the display choice across renders. Keys and images belong to
// the current Overview and are released when the view is left.
let showArtwork = true;

// The fallback is decorative and unrelated to any file, player or network.
function landscape() {
  const backdrop = el('div', 'ov-landscape');
  backdrop.setAttribute('aria-hidden', 'true');
  const peaks = svg('svg', { viewBox: '0 0 720 240', preserveAspectRatio: 'none' });
  // Distant ridge, lit slopes and two darker silhouettes.
  for (const [fill, d] of [
    ['#bed0d2', 'M0 180L90 147 130 153 212 110 236 114 326 72 345 86 372 90 427 130 525 96 560 101 627 68 670 82 720 52V240H0Z'],
    ['#8299a8', 'M0 210L124 156 203 148 311 101 361 112 421 70 447 62 468 43 480 48 488 60 510 69 571 112 650 135 720 85V240H0Z'],
    ['#eff1ed', 'M468 43L447 62 421 70 388 94 444 75 436 86 459 67 456 83 470 58 492 76 488 60 480 48Z'],
    ['#526d7c', 'M468 43L496 121 476 93 496 145 571 112 510 69 488 60 480 48Z'],
    ['#36505e', 'M0 176L110 124 155 139 185 128 275 151 378 144 413 136 470 141 538 116 590 105 676 57 720 40V240H0Z'],
    ['#142c3c', 'M0 126L90 134 146 159 280 172 372 154 466 179 529 147 592 132 668 87 720 88V240H0Z'],
    ['#101d2c', 'M0 162L145 174 211 192 357 201 457 188 510 201 599 166 680 142 720 141V240H0Z'],
  ]) peaks.append(svg('path', { fill, d }));
  backdrop.append(peaks);
  return backdrop;
}

export function featureFocus(previous, index, rows) {
  if (previous.target) return rows.findIndex(row => continuesSession(previous.target, row.target));
  // An unmatched action opens the list only. Preserve its keyboard slot
  // while its visible labels stay unchanged, never upgrade it to a match.
  const next = rows[index];
  return next && !next.target && ['title', 'source', 'device', 'viewer', 'combined'].every(key => previous[key] === next[key])
    ? index : -1;
}

function featuredSessions(signal, updates, playback, inspectSession) {
  const node = el('section', 'ov-features');
  node.hidden = true;
  const title = el('h2', 'visually-hidden', 'Featured sessions');
  title.id = 'ov-feature-title';
  node.setAttribute('aria-labelledby', title.id);
  const toggle = el('button', 'ov-art-toggle');
  toggle.type = 'button';
  const cards = el('div', 'ov-feature-list');
  node.append(title, toggle, cards);

  const timers = [];
  function stop() {
    timers.forEach(updates.clear);
    timers.length = 0;
  }

  let rows = [], keys = [], expiry;
  const artwork = artworkStore(paint);
  updates.onPause(() => {
    artwork.pause();
    sync();
    for (const badge of cards.querySelectorAll('.ov-feature-state')) {
      if (badge.lastChild.textContent === 'Now playing') badge.lastChild.textContent = 'Playing';
    }
  });
  function paint() {
    for (const [i, item] of Array.from(cards.children).entries()) {
      const url = artwork.url(keys[i]);
      const previous = item.querySelector('img');
      if (previous?.src === url) continue;
      previous?.remove();
      if (url) {
        const image = el('img');
        image.alt = '';
        image.onerror = () => image.remove();
        image.src = url;
        item.prepend(image);
      }
    }
  }
  function sync() {
    updates.clear(expiry);
    const now = updates.now();
    const current = rows.filter(row => row.artwork && row.artworkUntil > now &&
      (!updates.frozen || artwork.url(row.artwork)));
    if (!current.length && toggle === document.activeElement) playback.focus({ preventScroll: true });
    toggle.hidden = !current.length;
    toggle.textContent = showArtwork ? 'Hide artwork' : 'Show artwork';
    keys = rows.map(row => showArtwork && current.includes(row) ? row.artwork : null);
    // A local hide/show may reuse a frozen picture, never fetch a new one.
    artwork.update(updates.frozen ? current.map(row => row.artwork) : keys, updates.frozen);
    paint();
    if (current.length) expiry = updates.after(sync, Math.min(...current.map(row => row.artworkUntil)) - now);
  }
  toggle.onclick = () => {
    showArtwork = !showArtwork;
    sync();
  };
  signal.addEventListener('abort', () => {
    updates.clear(expiry);
    artwork.update([]);
  }, { once: true });

  function card(row) {
    const item = el('div', 'ov-feature-info');
    const top = el('div', 'ov-feature-top');
    const state = { playing: updates.frozen ? 'Playing' : 'Now playing', paused: 'Paused' }[row.state] ?? 'Confirmed';
    const decision = { directplay: 'Direct Play', copy: 'Stream copy', transcode: 'Transcode' }[row.decision];
    const spec = [row.source === 'torrent' ? 'Torrent' : 'Usenet', decision,
      row.codec?.toUpperCase(), row.resolution?.toUpperCase()].filter(Boolean).join(' · ');
    const status = el('span', 'ov-feature-state', state);
    const symbol = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
    const path = row.state === 'paused' ? 'M6 4h4v16H6z M14 4h4v16h-4z' :
      row.state === 'playing' ? 'M6 4v16l13-8z' : 'M3 5h18v13H3z';
    symbol.append(svg('path', { d: path }));
    status.prepend(symbol);
    top.append(status);
    if (row.failed) top.append(el('span', 'ov-failure', number(row.failed) +
      (row.failed === 1 ? ' failed read' : ' failed reads')));
    const until = row.slowUntil - updates.now();
    if (until > 0) {
      const slow = el('span', 'ov-slow', 'Recent slow read');
      top.append(slow);
      timers.push(updates.after(() => slow.remove(), until));
    }
    item.append(top, el('h3', '', row.title), el('span', 'ov-feature-spec', spec));
    const meta = el('div', 'ov-feature-meta');
    if (row.viewer) meta.append(el('span', '', row.viewer));
    if (row.device) meta.append(el('span', '', row.device));
    const rate = el('strong', 'ov-feature-rate', 'FUSE —');
    const remaining = row.deliveryUntil - updates.now();
    if (remaining > 0) {
      rate.textContent = 'FUSE ' + flowRate(row.delivery);
      timers.push(updates.after(() => { rate.textContent = 'FUSE —'; }, remaining));
    }
    if (meta.childElementCount) item.append(meta);
    const time = el('div', 'ov-feature-time');
    if (row.position !== null) {
      if (row.duration !== null) {
        const progress = el('progress');
        progress.setAttribute('aria-label', 'Plex playback progress');
        progress.max = row.duration;
        progress.value = row.position;
        time.append(progress);
      }
      time.append(el('span', '', mediaTime(row.position) + (row.duration === null ? '' : ' / ' + mediaTime(row.duration))));
    }
    if (!row.combined && row.position === null) {
      if (row.firstByte !== null) time.append(el('span', '', 'First byte ' + number(row.firstByte) + ' ms'));
      if (row.ahead !== null) time.append(el('span', '', size(row.ahead) + ' ahead'));
    }
    if (row.combined) time.append(el('strong', '', 'Multiple opens · Combined file reads'));
    else time.append(rate);
    item.append(time);
    const inspect = el('button', 'ov-inspect');
    inspect.type = 'button';
    const name = row.target ? 'Inspect ' + row.title : 'Choose a file in Playback';
    inspect.setAttribute('aria-label', name);
    inspect.title = name;
    const arrow = svg('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' });
    arrow.append(svg('path', { d: 'M5 19 19 5M6 5h13v13' }));
    inspect.append(arrow);
    inspect.onclick = () => inspectSession(row.target);
    item.append(inspect);
    return item;
  }

  return { node, update(next = []) {
    const focused = rows.findIndex((_, i) => cards.children[i].contains(document.activeElement));
    const previous = rows[focused];
    rows = next;
    stop();
    node.hidden = !rows.length;
    // Keep an unchanged image node in place across two-second updates.
    while (cards.children.length > rows.length) cards.lastChild.remove();
    rows.forEach((row, i) => {
      const item = cards.children[i];
      if (item) item.lastChild.replaceWith(card(row));
      else {
        const article = el('article', 'ov-feature');
        article.append(landscape(), card(row));
        cards.append(article);
      }
    });
    sync();
    if (focused >= 0) {
      const index = featureFocus(previous, focused, rows);
      const button = cards.children[index]?.querySelector('.ov-inspect');
      (button ?? playback).focus({ preventScroll: true });
    }
  } };
}

function serviceStatus() {
  const panelView = panel('Service health', link('service-health', 'Check now'));
  panelView.node.classList.add('ov-health');
  const services = [
    ['Core', 'M6 6h12v12H6zM9 3v3M15 3v3M9 18v3M15 18v3M3 9h3M3 15h3M18 9h3M18 15h3M10 10h4v4h-4z'],
    ['Bridge', 'M2 17h20M4 6v14M20 6v14M4 7q8 14 16 0M9 13v4M15 13v4'],
    ['Dashboard', 'M3 4h18v16H3z M3 9h18M10 9v11'],
  ];
  const rows = services.map(([name, path]) => {
    const row = el('div', 'ov-health-row');
    const icon = svg('svg', { class: 'ov-icon', viewBox: '0 0 24 24', 'aria-hidden': 'true' });
    icon.append(svg('path', { d: path }));
    const heading = el('div');
    const detail = el('small', 'muted');
    const status = el('span', 'state');
    heading.append(el('strong', '', name), detail);
    row.append(icon, heading, status);
    panelView.body.append(row);
    const last = lastCheck(name);
    detail.textContent = last ? 'Last check ' + last.time + ' · ' + last.duration : 'In this tab';
    status.textContent = last?.status ?? 'Not checked';
    return { status, detail };
  });
  panelView.body.append(el('p', 'muted', 'API checks only. Playback is measured separately.'));
  const { status, detail } = rows[0];
  return { node: panelView.node, update(data) {
    status.dataset.state = data ? 'online' : 'off';
    status.textContent = data ? 'Reachable' : 'Unknown';
    detail.textContent = data ? 'Summary · ' + data.version : 'No current summary';
  } };
}

function render(container, { signal, updates, inspectSession }) {
  const warning = el('p', 'panel issue');
  warning.hidden = true;
  warning.setAttribute('role', 'status');
  const grid = el('div', 'ov-grid-panels');
  const speed = panel('Traffic', el('span', 'ov-range muted', 'Swarm only · 5 min'));
  speed.node.classList.add('ov-fallback');
  const traffic = trafficPanel(updates);
  const overview = el('dl', 'ov-summary ov-legend');
  const health = serviceStatus();
  const open = el('div', 'ov-open');
  const total = el('dd');
  open.append(el('dt', '', 'Open sessions'), total);
  overview.append(open);
  traffic.node.hidden = true;
  let aggregate = false;
  const activity = panel('Torrents', link('live-network', 'Live network'));
  const playback = link('playback', 'Playback');
  activity.node.classList.add('ov-resources');
  const featured = featuredSessions(signal, updates, playback, inspectSession);
  const files = panel('File sessions', playback);
  files.node.querySelector('header').insertBefore(overview, playback);
  const footer = el('div', 'ov-between ov-footer muted');
  footer.append(el('span', '', 'Open files can include scans. Offsets measure file position in bytes.'),
    link('service-health', 'Service health'));
  grid.append(speed.node, traffic.node, health.node);
  container.replaceChildren(warning, featured.node, grid, files.node, activity.node, footer);

  function display(data, error) {
    warning.hidden = !error;
    warning.textContent = error || '';
    // A missing sample after an aggregate response is a gap. Never
    // silently switch a delivery graph to the older swarm measurement.
    if (data?.traffic) aggregate = true;
    speed.node.hidden = aggregate;
    traffic.node.hidden = !aggregate;
    total.textContent = number(data?.total);
    health.update(data);
    featured.update(data?.features);
    traffic.update(data?.traffic);
    if (!aggregate) download(speed.body, data);
    resources(activity.body, data);
    sessions(files.body, data);
    return error || 'Overview refreshed. ' + number(data.total) + ' open file sessions.' +
      (data.stale ? ' Swarm sample stale.' : '');
  }
  return watch(signal, display, document, fetch, updates);
}

const series = ['File delivery', 'Torrent', 'Usenet'];
const fiveMinutes = 300000;
const oneHour = 3600000;

// Keep the Core intervals intact. Repeated polls replace the observation
// window and never contribute extra samples.
function trafficSnapshot(core, elapsed) {
  if (!('traffic' in core) && !('io' in core)) return;
  const unavailable = { state: 'unavailable' };
  const t = core.traffic;
  const fields = ['age_ms', 'interval_ms', 'torrent_bps', 'usenet_bps', 'delivery_bps', 'ram_bps', 'disk_bps'];
  if (!t || ![...fields, 'torrent_delivery_bps', 'usenet_delivery_bps', 'fetch_bps'].every(key => count(t[key])) ||
      t.age_ms > 6000 || t.interval_ms < 1 || t.interval_ms > 6000 ||
      !Array.isArray(t.history) || !t.history.length || t.history.length > 256) return unavailable;
  const rows = [];
  for (const row of t.history) {
    if (!Array.isArray(row) || row.length !== 7 || !row.every(count)) return unavailable;
    const [age, interval, torrent, usenet, delivery] = row;
    const end = age + elapsed;
    const start = end + interval;
    if (age >= oneHour || !interval || interval >= 66000 || (rows.length && start > rows.at(-1).end)) return unavailable;
    rows.push({ start, end, rates: [delivery, torrent, usenet] });
  }
  if (fields.some((key, i) => t[key] !== t.history.at(-1)[i])) return unavailable;
  const { end, rates } = rows.at(-1);
  if (end > 6000) return { state: 'stale' };
  return { state: rates.some(Boolean) ? 'live' : 'idle', rows, expiresAt: Date.now() + 6001 - end };
}

export function trafficWindow(snapshot, span) {
  const rows = [];
  const peak = [0, 0, 0], total = [0, 0, 0];
  let measured = 0;
  for (const { start, end, rates } of snapshot.rows) {
    if (end >= span) continue;
    const clipped = Math.min(start, span);
    const interval = clipped - end;
    measured += interval;
    rows.push({ start: clipped, end, rates });
    for (const [i, rate] of rates.entries()) {
      peak[i] = Math.max(peak[i], rate);
      total[i] += rate * interval;
    }
  }
  const maximum = Math.max(...peak);
  const step = 10 ** Math.floor(Math.log10(Math.max(1, maximum * 8 / 4)));
  const ceiling = Math.max(1, Math.ceil(maximum * 8 / 4 / step)) * step * 4 / 8;
  return { rows, span, peak, measured, ceiling, average: total.map(value => value / measured) };
}

export function trafficReading(rows, age) {
  return rows.find(row => row.start >= age && row.end <= age);
}

// Horizontal segments show actual interval rates. Start a new path after
// every gap instead of drawing a ramp or assuming zero between windows.
export function trafficPath({ rows, span, ceiling }, index, fill = false) {
  const x = age => (1000 * (1 - age / span)).toFixed(3);
  let path = '', previous;
  for (const { start, end, rates } of rows) {
    const y = (200 * (1 - rates[index] / ceiling)).toFixed(2);
    if (previous !== start) {
      if (fill && path) path += 'V200Z';
      path += 'M' + x(start) + ' ' + (fill ? '200V' : '') + y;
    } else path += 'V' + y;
    path += 'H' + x(end);
    previous = end;
  }
  return fill ? path + 'V200Z' : path;
}

function flowRate(bytes) {
  if (bytes > 0 && bytes * 8 < 1) return '<1 bps';
  if (bytes * 8 < 1000) return Math.round(bytes * 8) + ' bps';
  if (bytes * 8 >= 1e9) return (bytes * 8 / 1e9).toFixed(1) + ' Gbps';
  return rateLabel(bytes);
}

export function currentRates(snapshot, now = Date.now()) {
  const latest = snapshot?.expiresAt > now ? snapshot.rows.at(-1) : null;
  return series.map((_, i) => latest ? flowRate(latest.rates[i]) : '—');
}

function intervalLabel(ms) {
  if (ms < 1000) return ms + ' ms';
  if (ms < 60000) return (ms / 1000).toFixed(1) + ' s';
  return Math.floor(ms / 60000) + ' min ' + Math.floor(ms / 1000) % 60 + ' s';
}

function drawTraffic(plot, axis, ticks, window) {
  const { span, ceiling } = window;
  plot.replaceChildren();
  axis.replaceChildren();
  for (let i = 0; i <= 4; i++) {
    plot.append(svg('path', { class: 'ov-grid', d: 'M0 ' + i * 50 + 'h1000' }));
    axis.append(el('span', '', flowRate(ceiling * (4 - i) / 4)));
  }
  const labels = span === fiveMinutes ? [5, 4, 3, 2, 1, 0] : [60, 45, 30, 15, 0];
  ticks.replaceChildren(...labels.map(m => el('span', '', m ? '−' + m + 'm' : 'Latest')));
  plot.append(svg('path', { class: 'ov-fill', d: trafficPath(window, 0, true) }));
  for (const i of series.keys()) {
    plot.append(svg('path', { class: 'ov-trace ov-series-' + i, d: trafficPath(window, i) }));
  }
}

function trafficPanel(updates) {
  const controls = el('div', 'ov-periods');
  controls.setAttribute('role', 'group');
  controls.setAttribute('aria-label', 'Traffic history range');
  const { node, body } = panel('Traffic', controls);
  node.classList.add('ov-traffic');
  const notice = el('p', 'ov-missing muted');
  const legend = el('dl', 'ov-summary ov-chart-key');
  const metrics = series.map((name, i) => {
    const item = el('div', 'ov-series-' + i);
    const value = el('dd', 'ov-flow-rate');
    const amount = el('strong');
    const unit = el('span', 'muted');
    const stats = el('dd', 'ov-flow-stats muted');
    value.append(amount, unit);
    item.append(el('dt', '', name), value, stats);
    legend.append(item);
    return { amount, unit, stats };
  });
  const chart = el('div', 'ov-plot');
  const area = el('div', 'ov-history');
  area.tabIndex = 0;
  area.setAttribute('role', 'slider');
  area.setAttribute('aria-label', 'Traffic history. Use arrow keys to inspect intervals.');
  area.setAttribute('aria-valuemin', '0');
  const plot = svg('svg', { viewBox: '0 0 1000 200', preserveAspectRatio: 'none', 'aria-hidden': 'true' });
  const cursor = svg('path', { class: 'ov-cursor' });
  const axis = el('div', 'ov-axis');
  const ticks = el('div', 'ov-ticks');
  area.append(plot);
  chart.append(area, axis, ticks);
  const footer = el('div', 'ov-between ov-flow-foot');
  const state = el('span');
  const detail = el('span', 'muted');
  footer.append(state, detail);
  body.append(legend, notice, chart, footer);

  let span = fiveMinutes, sample, view, expiry, selection;
  for (const [label, period] of [['5 min', fiveMinutes], ['1 h', oneHour]]) {
    const button = el('button', '', label);
    button.type = 'button';
    button.value = period;
    button.onclick = () => {
      span = period;
      selection = undefined;
      update(sample);
    };
    controls.append(button);
  }

  function inspect(age) {
    if (!view) return;
    selection = age;
    const inspecting = age !== undefined;
    const row = inspecting ? trafficReading(view.rows, age) : view.rows.at(-1);
    const at = age ?? row.end;
    const position = span - at;
    const time = intervalLabel(at) + ' ago';
    const rates = row ? series.map((name, i) => name + ' ' + flowRate(row.rates[i])).join(', ') : 'No observation';
    area.setAttribute('aria-valuenow', position);
    area.setAttribute('aria-valuetext', time + '. ' + rates);
    if (inspecting) {
      cursor.setAttribute('d', 'M' + (1000 * position / span) + ' 0v200');
      plot.append(cursor);
      state.textContent = row ? time + ' · ' + intervalLabel(row.start - row.end) + ' interval' : time;
      detail.textContent = rates;
    } else {
      cursor.remove();
      const status = sample.state === 'live' ? 'Active' : 'Idle';
      state.textContent = status + ' · ' + intervalLabel(row.end) + ' old at refresh';
      detail.textContent = intervalLabel(view.measured) + ' observed · Tap or use arrows';
    }
  }

  function point(event) {
    const bounds = area.getBoundingClientRect();
    const fraction = Math.max(0, Math.min(1, (event.clientX - bounds.left) / bounds.width));
    inspect(Math.round(span * (1 - fraction)));
  }
  area.onpointerdown = area.onpointermove = point;
  area.onpointerleave = event => {
    if (event.pointerType === 'mouse') inspect();
  };
  area.onblur = () => inspect();
  area.onkeydown = event => {
    if (!view) return;
    const { rows } = view;
    const age = selection ?? rows.at(-1).end;
    let row;
    switch (event.key) {
      case 'ArrowLeft': case 'ArrowDown': row = rows.findLast(r => r.end > age) ?? rows[0]; break;
      case 'ArrowRight': case 'ArrowUp': row = rows.find(r => r.end < age) ?? rows.at(-1); break;
      case 'Home': row = rows[0]; break;
      case 'End': row = rows.at(-1); break;
      case 'Escape': inspect(); return;
      default: return;
    }
    event.preventDefault();
    inspect(row.end);
  };

  function update(next) {
    updates.clear(expiry);
    sample = next;
    const remaining = next?.expiresAt - updates.now();
    const fresh = remaining > 0;
    for (const [i, rate] of currentRates(next, updates.now()).entries()) {
      const [amount, unit = ''] = rate.split(' ');
      metrics[i].amount.textContent = amount;
      metrics[i].unit.textContent = unit;
    }
    for (const button of controls.children) button.setAttribute('aria-pressed', Number(button.value) === span);
    notice.hidden = fresh;
    chart.hidden = footer.hidden = !fresh;
    for (const metric of metrics) metric.stats.hidden = !fresh;
    if (!fresh) {
      selection = view = undefined;
      plot.replaceChildren();
      notice.textContent = next?.state === 'stale' || next?.rows ? 'Stale traffic sample. Waiting for Core.' :
        'Traffic unavailable. Waiting for a measured interval.';
      return;
    }
    view = trafficWindow(next, span);
    for (const [i, metric] of metrics.entries()) {
      metric.stats.replaceChildren(el('span', '', 'Avg ' + flowRate(view.average[i])),
        el('span', '', 'Peak ' + flowRate(view.peak[i])));
    }
    area.setAttribute('aria-valuemax', span);
    drawTraffic(plot, axis, ticks, view);
    inspect(selection);
    expiry = updates.after(() => update({ state: 'stale' }), remaining);
  }
  return { node, update };
}
