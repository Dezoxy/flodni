import {
  watchVisible, safeText, plexDetails, filePlayback, webhookPlayer, sessionActivity, sessionStalls, readWarning,
  fileCoverage, coverageExplanation, scanCap, duration, fileKey as displayKey, continuesSession,
} from './app.mjs';

export const view = {
  id: 'playback', title: 'Playback', group: 'Monitor', icon: 'playback', render,
};

const count = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
const number = n => n === null ? '—' : n.toLocaleString();
const report = row => row.plex ?? row.file_playback;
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

function addDelivery(row, session, elapsedMs, now) {
  const activity = sessionActivity(session, elapsedMs);
  if (!activity) return;
  row.activity = activity;
  row.activityAge = activity.age_ms + elapsedMs;
  row.activityUntil = now + 6001 - row.activityAge;
  const coverage = fileCoverage(session, activity, report(row));
  row.coverageSeconds = coverage?.seconds ?? null;
  row.coverageText = coverage?.text ?? '—';
}

function attention(rows) {
  return {
    attention: rows.filter(row => row.warning).length,
    unconfirmedAttention: rows.filter(row => !row.confirmed && row.warning).length,
  };
}

// Keep only the decisions actually reported on this match. The overall
// decision and the source codecs cannot identify a converted stream.
function addStream(plex, reported) {
  for (const key of ['video_decision', 'audio_decision', 'subtitle_decision']) {
    const value = reported[key];
    if (['directplay', 'copy', 'transcode'].includes(value) || (key === 'subtitle_decision' && value === 'burn')) {
      plex[key] = value;
    }
  }
  const { speed, throttled } = reported;
  if (Number.isFinite(speed) && speed >= 0 && speed <= 1000 && Math.round(speed * 1000) / 1000 === speed) {
    plex.speed = speed;
  }
  if (typeof throttled === 'boolean') plex.throttled = throttled;
}

// All event times refer to this response alone. A refresh can match a
// different viewer or open, even when the displayed file name is identical.
function addTimeline(row, t, elapsed, now) {
  if (!t || row.source === 'unknown' || count(elapsed) === null) return;
  const { pending_ms, seek_age_ms, failure_age_ms, plex_age_ms, buffering, ambiguous, shared_history } = t;
  const events = [pending_ms, seek_age_ms, failure_age_ms];
  if (!events.every(n => n === null || (count(n) !== null && n <= 60000)) ||
      typeof buffering !== 'boolean' || typeof ambiguous !== 'boolean' ||
      (shared_history !== undefined && (shared_history !== true || row.source !== 'torrent')) ||
      (ambiguous && (row.plex || events.some(n => n !== null) || shared_history)) ||
      (failure_age_ms !== null && row.source === 'usenet' && !row.failed_reads) ||
      (buffering && row.plex?.state !== 'unknown') ||
      (row.plex ? count(plex_age_ms) === null || plex_age_ms >= 10000 : plex_age_ms !== null)) return;
  // A stale report cannot make this session's earlier reads attributable.
  if (ambiguous || shared_history) row.excludeHistory = true;
  if (elapsed > 6000 || (row.plex && plex_age_ms + elapsed >= 10000)) return;
  row.timeline = { pending_ms, seek_age_ms, failure_age_ms, plex_age_ms, buffering, ambiguous, shared_history };
  row.timelineUntil = now - elapsed + Math.min(6001, 10000 - plex_age_ms);
}

export function timelineEvents(row) {
  const t = row.timeline;
  if (!t || t.ambiguous) return [];
  const events = [];
  if (t.seek_age_ms !== null) events.push({ age: t.seek_age_ms, label: 'Read offset jump' });
  if (!t.shared_history) {
    for (const stall of row.recent_stalls ?? []) {
      if (stall.age_ms <= 60000) events.push({ age: stall.age_ms, kind: 'slow',
        label: 'Slow read · ' + time(stall.duration_ms) + (stall.after_seek ? ' after seek' : '') });
    }
  }
  if (t.pending_ms !== null) events.push({ age: t.pending_ms, label: 'Oldest pending read began', kind: 'pending' });
  if (row.plex) {
    const state = t.buffering ? 'buffering' : row.plex.state;
    events.push({ age: t.plex_age_ms, kind: 'player',
      label: state === 'unknown' ? 'Plex state unknown' : 'Plex reported ' + state });
  }
  if (t.failure_age_ms !== null) events.push({ age: t.failure_age_ms, kind: 'failure', label: 'Terminal read failure' });
  if (!t.shared_history && row.ahead_bytes !== null) {
    events.push({ age: 0, label: formatBytes(row.ahead_bytes) + ' available ahead' });
  }
  return events.sort((a, b) => b.age - a.age);
}

export function playback(core, elapsedMs = 0, now = Date.now()) {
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
    const player = webhookPlayer(session);
    if (player) row.player_label = player;
    for (const key of measures) row[key] = count(session[key]);
    if (source !== 'torrent' || row.size_bytes === null || row.pump_offset > row.size_bytes) row.pump_offset = null;
    for (const key of network) row[key] = fresh && source === 'torrent' ? count(session[key]) : null;
    const end = count(session.last_read_end);
    if (end !== null && row.last_read_offset !== null && row.size_bytes !== null &&
        end >= row.last_read_offset && end <= row.size_bytes) row.last_read_end = end;
    const cached = count(session.cached_ahead_bytes);
    if (source === 'torrent' && session.ahead_bytes === null && session.frontier_offset === null &&
        row.last_read_end > row.last_read_offset && cached > 0 && cached <= Math.min(row.size_bytes - end, scanCap)) {
      row.cached_ahead_bytes = cached;
    }
    const plex = plexDetails(session);
    if (plex) {
      addStream(plex, session.plex);
      row.plex = plex;
    } else if (session.file_playback !== undefined) {
      const file = filePlayback(session);
      if (file) {
        addStream(file, session.file_playback);
        row.file_playback = file;
      }
      row.excludeHistory = true;
    }
    if (row.rate_bps !== null) row.swarmAge = age;
    addDelivery(row, session, elapsedMs, now);
    Object.assign(row, sessionStalls(session.recent_stalls, elapsedMs, now));
    if (total === sessions.length && (!row.excludeHistory || row.file_playback)) {
      addTimeline(row, session.timeline, elapsedMs, now);
    }
    if (row.timeline || row.recent_stalls) row.sampledAt = now - elapsedMs;
    row.warning = readWarning(row.failed_reads, row.slowUntil, now);
    rows.push(row);
  }
  const confirmed = rows.filter(row => row.confirmed).length;
  return {
    state: total ? 'ready' : 'empty', rows, total, confirmed, unconfirmed: rows.length - confirmed,
    sampledAt: now - elapsedMs, receivedAt: now,
    playing: rows.filter(row => report(row)?.state === 'playing').length,
    paused: rows.filter(row => report(row)?.state === 'paused').length,
    ...attention(rows),
    partial: total > rows.length, age, fresh, uptime: count(core.uptime_seconds),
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

const playerLabel = row => report(row)?.player_label ?? row.player_label;

// Never infer continuity from list order, changing speeds or playback offsets.
// A missing, incomplete, restarted or ambiguous sample ends automatic focus.
export function matchSession(target, data) {
  if (!target || data.partial || data.state !== 'ready') return null;
  const matches = data.rows.filter(row => displayKey(row) === target.key);
  const [row] = matches;
  if (matches.length !== 1 || !row.confirmed) return null;
  return continuesSession(target, { key: displayKey(row), viewer: report(row)?.viewer_label,
    age: row.session_age_seconds, uptime: data.uptime, sampledAt: data.sampledAt, receivedAt: data.receivedAt }) ? row : null;
}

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

export function formatBytes(n, lowerBound = false) {
  if (count(n) === null) return '—';
  if (n < 1024) return n + ' B';
  const unit = Math.floor(Math.log2(n) / 10);
  const value = n / 1024 ** unit;
  const display = lowerBound ? Math.floor(value * 10) / 10 : value;
  return display.toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

function rate(bytes) {
  if (bytes === null) return '—';
  const bits = bytes * 8;
  if (bits < 1000) return bits + ' bps';
  return bits < 1000000 ? (bits / 1000).toFixed(1) + ' kbps' : (bits / 1000000).toFixed(1) + ' Mbps';
}

async function readPlayback(signal, request, capture) {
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
    capture?.(core);
    const receivedAt = Date.now();
    return playback(core, Math.max(0, receivedAt - started), receivedAt);
  } catch (error) {
    return message(error.name === 'SyntaxError' ? 'invalid' : 'unavailable');
  }
}

export function watchPlayback(signal, receive, visibility = document, request = fetch, updates) {
  receive(message('loading'));
  return watchVisible(signal, visibility, {
    updates, valid: data => data.total !== null,
    read: (child, capture) => readPlayback(child, request, capture),
    pause() {
      receive(message('loading'));
      return 'Playback paused while hidden.';
    },
    receive(data, expire) {
      const swarmUntil = Date.now() + data.expiresInMs;
      // Use the same cancellable timer for swarm and warning deadlines. A
      // delayed poll must never revive an expired warning or a stale rate.
      function publish(sample) {
        const deadlines = sample.rows.filter(row => row.warning === 'Slow read').map(row => row.slowUntil);
        if (sample.fresh) deadlines.push(swarmUntil);
        if (deadlines.length) expire(() => {
          const now = Date.now();
          const fresh = sample.fresh && now < swarmUntil;
          const rows = sample.rows.map(row => ({
            ...row, warning: readWarning(row.failed_reads, row.slowUntil, now),
            ...(!fresh && { peers: null, seeders: null, rate_bps: null }),
          }));
          publish({ ...sample, rows, ...attention(rows), fresh, expiresInMs: fresh ? swarmUntil - now : 0 });
        }, Math.max(0, Math.min(...deadlines) - Date.now()));
        return receive(sample);
      }
      return publish(data);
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
export function bufferSegments(row) {
  const segments = [];
  const { last_read_offset: start, last_read_end: end, frontier_offset: frontier, ahead_bytes: ahead } = row;
  if (count(end) === null || count(start) === null || end < start || end > row.size_bytes) return segments;
  if (end > start) segments.push({ kind: 'read', start, end });
  if (row.cached_ahead_bytes) {
    segments.push({ kind: 'cached', start: end, end: end + row.cached_ahead_bytes });
    return segments;
  }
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

function delivery({ activity, coverageText, coverageSeconds, activityAge, plex, file_playback }) {
  const box = el('div', 'pb-delivery');
  const facts = el('dl', 'pb-rates');
  facts.append(metric('Delivery', rate(activity.delivery_bps)), metric('Recent average', rate(activity.average_bps)));
  if (!file_playback || coverageSeconds !== null) {
    facts.append(metric(file_playback ? 'File coverage' : 'Est. coverage', coverageText));
  }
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
  if (file_playback && coverageSeconds !== null) {
    box.append(el('small', 'muted', 'File coverage starts after the last combined read. ' +
      'Scans can affect both the read position and the rate. ' + coverageExplanation));
  }
  if (plex?.viewer_label) box.append(el('small', 'pb-activity-age muted', 'FUSE sample age at refresh · ' + activityAge + ' ms'));
  return box;
}

function recentStalls(events, sampledAt) {
  const box = el('div', 'pb-stalls');
  box.append(el('strong', '', 'Recent stalls at ' + new Date(sampledAt).toLocaleTimeString()));
  const timeline = el('ol', 'pb-events');
  for (const event of events) {
    const item = el('li', event.after_seek ? 'pb-seek' : '');
    const age = Math.floor(event.age_ms / 1000);
    item.append(el('span', 'muted', age ? duration(age) + ' earlier' : '< 1 s earlier'),
      el('span', '', time(event.duration_ms) + (event.after_seek ? ' · seek' : '')));
    timeline.append(item);
  }
  box.append(timeline);
  return box;
}

function readWindow(row, now) {
  const box = el('div', 'pb-window');
  const t = row.timeline;
  if (!t || now >= row.timelineUntil) {
    box.append(el('span', 'muted', t || row.excludeHistory ? 'Live evidence expired.' : 'Live evidence unavailable.'));
    if (row.recent_stalls && !row.excludeHistory) {
      box.append(recentStalls(row.recent_stalls, row.sampledAt));
    }
    return box;
  }
  if (t.ambiguous) {
    box.append(el('span', 'muted', 'Multiple opens · Player and read timing cannot be matched.'));
    return box;
  }
  const list = el('ol', 'pb-observations' + (row.recent_stalls && !t.shared_history ? ' pb-stalls' : ''));
  for (const event of timelineEvents(row)) {
    const item = el('li', event.kind ? 'pb-event-' + event.kind : '');
    const age = event.age === 0 ? 'At sample' :
      event.kind === 'pending' && event.age === 60000 ? '≥60 s prior' : event.age / 1000 + ' s prior';
    item.append(el('span', 'muted', age), el('strong', '', event.label));
    list.append(item);
  }
  const notes = [];
  if (!row.plex) notes.push('No matched player report');
  if (t.shared_history) notes.push('Shared history · This timeline excludes earlier reads and file coverage');
  else if (row.ahead_bytes === null) notes.push('Full availability unknown');
  if (t.pending_ms === null) notes.push('No pending read');
  if (row.failed_reads && t.failure_age_ms === null) notes.push('No recent failure time');
  if (row.source === 'torrent' && t.failure_age_ms !== null && row.failed_reads === 0) {
    notes.push('A checked read can fail without increasing the swarm failure count');
  }
  box.append(el('span', 'muted', 'Last minute at ' + new Date(row.sampledAt).toLocaleTimeString()));
  if (list.childElementCount) box.append(list);
  if (notes.length) box.append(el('span', 'muted', notes.join(' · ')));
  if (row.recent_stalls && !t.shared_history) {
    const older = row.recent_stalls.filter(stall => stall.age_ms > 60000);
    if (older.length) box.append(recentStalls(older, row.sampledAt));
  }
  return box;
}

function history(row, now) {
  const box = el('section', 'pb-history');
  const header = el('div', 'pb-line');
  header.append(el('h4', '', 'Session timeline'), el('span', 'muted', 'Open ' + duration(row.session_age_seconds)));
  const start = el('div', 'pb-start');
  start.append(el('strong', '', 'First byte'), el('span', '', time(row.first_byte_ms)));
  box.append(header, start, readWindow(row, now));
  const summary = el('div', 'pb-history-summary');
  if (row.failed_reads !== null) {
    const failure = row.source === 'torrent' ? 'swarm read failure' : 'failed read';
    summary.append(el('span', row.failed_reads ? 'pb-alert' : '',
      number(row.failed_reads) + ' ' + failure + (row.failed_reads === 1 ? '' : 's') + ' since open'));
  }
  if (row.stalls_after_seek !== null) {
    summary.append(el('span', '', number(row.stalls_after_seek) +
      (row.stalls_after_seek === 1 ? ' stall after a seek' : ' stalls after seeks')));
  }
  if (!row.excludeHistory && row.activityUntil > now && row.coverageSeconds !== null) {
    summary.append(el('span', 'pb-current-coverage', 'Estimated coverage ' + row.coverageText));
  }
  if (summary.childElementCount) box.append(summary);
  return box;
}

function availabilityNote(row) {
  if (row.source !== 'torrent') return;
  if (row.last_read_offset === null) return 'No last read position reported.';
  if (row.last_read_end === undefined) return 'Read end unavailable. Ahead ranges need both read offsets.';
  if (row.last_read_end === row.size_bytes) return 'The last read reached the end of the file.';
  if (row.cached_ahead_bytes) return 'Piece map unavailable. The highlighted range shows contiguous data in RAM or on SSD after the last read.';
  if (row.ahead_bytes === 0) return 'No contiguous data available after the last read.';
  if (row.ahead_bytes === null && row.frontier_offset === null) return 'Piece map unavailable. The amount of data available ahead is unknown.';
}

function readPercent(point) {
  if (point > 0 && point < .1) return '<0.1%';
  if (point > 99.9 && point < 100) return '>99.9%';
  return point.toFixed(1) + '%';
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
    legend.append(el('strong', '', row.file_playback ? 'File positions · Combined reads' : 'File positions'));
    for (const { kind, start, end } of segments) {
      const label = { read: 'Last read', verified: 'Verified pieces', cached: 'Cached ahead · at least',
        ahead: row.frontier_offset === null ? 'Available' : 'Additional ahead' }[kind];
      legend.append(el('span', 'pb-' + kind, label + ' ' + formatBytes(end - start, kind === 'cached')));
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
      if (index === 0) {
        // A short read can span less than one pixel. Mark its start without
        // widening the measured range, even when the pump is at the same byte.
        const tick = { x1: x, x2: x, y1: 3, y2: 29 };
        scale.append(svg('line', { ...tick, class: 'pb-read-halo' }), svg('line', { ...tick, class: 'pb-read-marker' }));
      }
      scale.append(svg('circle', { cx: x, cy: index === 0 ? 5 : 9 + index * 7, r: 4, class: mark }));
    }
    const value = row[offsets[index]];
    const percent = index === 0 && point !== null ? ' · ' + readPercent(point) : '';
    const label = metric(names[index], formatBytes(value) + percent, mark);
    if (value !== null) label.title = number(value) + ' bytes';
    labels.append(label);
  });
  const ahead = row.cached_ahead_bytes ? metric('Cached ahead', 'At least ' + formatBytes(row.cached_ahead_bytes, true)) :
    metric('Available ahead', formatBytes(row.ahead_bytes));
  if (row.ahead_bytes !== null && row.ahead_bytes <= scanCap && row.last_read_end === undefined) {
    ahead.append(track('pb-lookahead', [['ahead', row.ahead_bytes]], scanCap), el('small', 'muted', '1 GiB scan limit'));
  }
  labels.append(ahead);
  box.append(labels);
  const note = availabilityNote(row);
  if (note) box.append(el('p', 'pb-availability muted', note));
  return box;
}

function addConversion(card, plex) {
  const { video_decision: video, audio_decision: audio, subtitle_decision: subtitles, speed, throttled } = plex;
  if (!video && !audio && !subtitles && speed === undefined && throttled === undefined) return;
  const panel = el('section', 'pb-conversion');
  const facts = el('dl');
  const decision = (label, value) => metric(label,
    value === 'burn' ? 'Burned in' : value === 'copy' ? 'Copy' : decisions[value] ?? '—',
    value === 'transcode' || value === 'burn' ? 'pb-converted' : '');
  facts.append(decision('Video', video), decision('Audio', audio), decision('Subtitles', subtitles),
    metric('Speed', speed === undefined ? '—' : speed + '×'),
    metric('Throttled', throttled === undefined ? '—' : throttled ? 'Yes' : 'No'));
  panel.append(el('h4', '', 'Plex stream'), facts);
  card.append(panel);
}

function diagnostics(row, now) {
  const card = el('div', 'pb-diagnostics');
  const file = el('p', 'muted', formatBytes(row.size_bytes));
  const plex = report(row);
  if (plex) {
    const codecs = [plex.video_codec, plex.audio_codec].filter(value => value !== 'unknown');
    if (codecs.length) file.append(' · ', el('span', 'pb-codecs', codecs.join(' · ').toUpperCase()));
  }
  if (!row.file_playback) card.append(history(row, now));
  if (plex) addConversion(card, plex);
  card.append(file);
  if (row.file_playback) {
    card.append(el('h4', 'pb-combined', 'Combined file reads'),
      el('p', 'muted', 'This file is open more than once. Reads and pump position reflect file activity, ' +
        'which can include scans. Use Plex time for viewer progress.'));
    if (row.warning) card.append(el('span', 'pb-warning', row.failed_reads ? 'Failed file read' : 'Slow file read'));
  }
  const stats = el('dl', 'pb-stats');
  if (!row.file_playback) stats.append(metric('First byte', time(row.first_byte_ms)));
  stats.append(
    metric('Served', formatBytes(row.bytes_served)),
    metric('Reads', number(row.reads)), metric('Failed reads', number(row.failed_reads), row.failed_reads ? 'pb-alert' : ''),
    metric('Stalls', number(row.stalls)),
  );
  if (!row.file_playback) {
    stats.append(metric('After seek', number(row.stalls_after_seek)), metric('Longest stall', time(row.max_stall_ms)));
  }
  card.append(ruler(row));
  if (!row.file_playback && row.source === 'torrent') card.append(el('p', 'pb-coverage-note muted', coverageExplanation));
  if (row.activityUntil > now) card.append(delivery(row));
  card.append(stats);
  if (row.source === 'torrent') {
    const swarm = el('p', 'pb-swarm', 'Torrent download ' + rate(row.rate_bps) +
      ' · Peers ' + number(row.peers) + ' · Seeders ' + number(row.seeders));
    if (plex?.torrent_shared) swarm.append(' · ', el('strong', 'pb-shared', 'Shared torrent'));
    if (row.plex?.viewer_label && row.rate_bps !== null) {
      swarm.append(' · ', el('span', 'pb-swarm-age', 'Sample age at refresh · ' + row.swarmAge + ' s'));
    }
    card.append(swarm);
  }
  return card;
}

const columns = ['Title', 'Player / client', 'State', 'Plex time', 'Source / stream', 'Avg. delivery', 'Est. coverage', 'Details'];

function session(row, group, timers, toggleGroup, updates) {
  const body = el('tbody', 'pb-session' + (row.confirmed ? ' pb-confirmed' : ' pb-unconfirmed'));
  const line = el('tr', 'pb-compact');
  const name = el('th', 'pb-name');
  name.scope = 'row';
  name.append(el('h3', '', row.title));
  if (row.file_playback) name.append(el('small', 'muted', 'Multiple opens · Combined file reads'));
  const plex = report(row);
  const device = el('td', 'pb-device');
  const player = playerLabel(row);
  if (plex?.viewer_label) device.append(el('strong', 'pb-viewer', plex.viewer_label));
  if (player) device.append(el('span', 'pb-player', player));
  if (plex && plex.client !== 'unknown') device.append(el('span', 'pb-client', plex.client));
  if (!device.childElementCount) device.textContent = '—';

  const state = el('td', 'pb-status');
  const current = row.timelineUntil > updates.now();
  const label = current && row.timeline.buffering ? 'Buffering' :
    { playing: 'Playing', paused: 'Paused' }[plex?.state] ?? (row.confirmed ? 'Confirmed' : 'Unconfirmed');
  state.append(el('span', 'pb-state pb-' + label.toLowerCase(), label));
  if (row.warning && !row.file_playback) state.append(el('span', 'pb-warning', row.warning));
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

  if (current) {
    timers.push(updates.after(() => {
      if (row.timeline.buffering) state.firstChild.replaceWith(el('span', 'pb-state pb-confirmed', 'Confirmed'));
      cell.querySelector('.pb-window')?.replaceWith(readWindow(row, updates.now()));
    }, row.timelineUntil - updates.now()));
  }
  const remaining = row.activityUntil - updates.now();
  if (remaining > 0) {
    if (!row.file_playback) speed.textContent = rate(row.activity.average_bps);
    coverage.textContent = row.coverageText;
    if (row.file_playback && row.coverageSeconds !== null) coverage.prepend(el('small', 'muted', 'File coverage'));
    timers.push(updates.after(() => {
      speed.textContent = coverage.textContent = '—';
      cell.querySelector('.pb-delivery')?.remove();
      cell.querySelector('.pb-current-coverage')?.remove();
    }, remaining));
  }
  function update() {
    toggle.setAttribute('aria-expanded', group.expanded);
    details.hidden = !group.expanded;
    if (group.expanded && !cell.firstChild) cell.append(diagnostics(row, updates.now()));
  }
  update();
  group.controls.push({ toggle, update });
  return body;
}

function render(container, { signal, updates, target, rememberSession }) {
  const matchNote = el('p', 'panel pb-match-note', 'The selected file could not be matched uniquely. Choose a file below.');
  matchNote.setAttribute('role', 'status');
  matchNote.hidden = true;
  let opening = target !== undefined;
  function releaseSelection() {
    target = undefined;
    rememberSession?.(undefined);
  }
  const overview = el('section', 'panel pb-summary');
  const header = el('header', 'panel-head');
  const status = el('span', 'muted');
  header.append(el('h2', '', 'Session activity'), status);
  const counts = el('dl', 'metrics');
  const note = el('p', 'pb-note');
  note.tabIndex = -1;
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
    el('p', '', 'Playing and Paused count only reported Plex states. Attention counts files with a reported swarm or Usenet read failure this session or a slow read in the last 30 seconds. Neither proves playback is buffering.'),
    el('p', '', 'Files with the same displayed title, source, player and size expand together.'),
    el('p', '', 'Plex viewer names appear on matched sessions when enabled. Shared torrent means another open session uses the same torrent. File delivery and torrent download do not measure a viewer’s connection.'),
    el('p', '', 'The vertical marker and percentage locate the last read start within the file. Dots mark the pump and the end of consecutive verified pieces. Available ahead also includes RAM and SSD data. Both checks look up to 1 GiB ahead.'),
    el('p', '', 'Plex stream shows how Plex handles each track. Burned in means subtitles are drawn into the video. Speed compares conversion with real time. Plex may throttle when it is ahead of playback.'),
    el('p', '', 'Plex time comes from matched playback. The file ruler shows the last read, then verified pieces and any additional availability. Gray marks unknown coverage.'),
    el('p', '', 'Avg. delivery measures successful file reads over up to 30 seconds. Delivery in Details shows the latest interval. Estimated coverage divides available bytes ahead by the recent average, even between bursts of torrent reads.'),
    el('p', '', 'RAM, disk and fetch are cumulative delivery paths. Fetch can include engine cache hits. Recent stalls are slow reads at refresh, including those after a seek.'),
    el('p', '', 'These offsets do not measure viewing time. Rereads can push served bytes past the file size. After seek counts a subset of stalls. Swarm figures cover the entire torrent and may repeat across open files. A dash means unavailable.'));
  container.replaceChildren(matchNote, overview, list, key);

  const timers = [];
  function clearDeliveryTimers() {
    timers.forEach(updates.clear);
    timers.length = 0;
  }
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
    if (target && disclosures.get(target.key) === group) releaseSelection();
    matchNote.hidden = true;
    setExpanded(group, !group.expanded);
    updateAll();
  }
  all.onclick = () => {
    releaseSelection();
    matchNote.hidden = true;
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
  function showRows(selected) {
    for (const button of filters.children) {
      button.setAttribute('aria-pressed', button.value === filter);
    }
    const rows = visibleRows(data, filter, unconfirmedOpen);
    clearDeliveryTimers();
    const previous = disclosures;
    disclosures = detailGroups(data.rows, previous);
    for (const group of disclosures.values()) group.controls = [];
    if (selected) disclosures.get(displayKey(selected)).expanded = true;
    const bodies = rows.map(row => session(row, disclosures.get(displayKey(row)), timers, toggleGroup, updates));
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
    // If the focused row disappeared or lost its match, stay in the
    // session controls without following a different file.
    if (!focus && table.contains(document.activeElement)) {
      focus = filters.querySelector('button[aria-pressed=true]');
    }
    table.replaceChildren(head, ...bodies);
    table.hidden = !bodies.length;
    empty.hidden = !!bodies.length;
    updateAll();
    if (selected) {
      focus = disclosures.get(displayKey(selected)).controls[0].toggle;
      const body = focus.closest('tbody');
      const bottom = body.querySelector('.pb-history, .pb-combined').getBoundingClientRect().bottom;
      if (bottom > window.innerHeight || document.getElementById('shortcuts').offsetHeight) {
        body.scrollIntoView({ block: 'start' });
      }
    }
    focus?.focus({ preventScroll: true });
  }
  for (const label of ['All', 'Confirmed', 'Unconfirmed', 'Attention']) {
    const button = el('button', '', label);
    button.type = 'button';
    button.value = label.toLowerCase();
    button.onclick = () => {
      filter = button.value;
      matchNote.hidden = true;
      showRows();
    };
    filters.append(button);
  }

  return watchPlayback(signal, next => {
    data = next;
    let selected;
    if (data.state !== 'loading' && (opening || target)) {
      const match = matchSession(target, data);
      if (match) {
        target = { ...target, age: match.session_age_seconds, uptime: data.uptime,
          sampledAt: data.sampledAt, receivedAt: data.receivedAt };
        rememberSession?.(target);
        if (opening) selected = match;
      } else {
        if (target) disclosures.delete(target.key);
        matchNote.hidden = data.state !== 'ready';
        releaseSelection();
      }
      opening = false;
    } else if (!opening && data.state === 'loading') releaseSelection();
    counts.hidden = data.total === null;
    counts.replaceChildren(metric('Open sessions', number(data.total)),
      metric('Playing', number(data.playing)), metric('Paused', number(data.paused)),
      metric('Attention', number(data.attention), data.attention ? 'pb-alert' : ''));
    groups.replaceChildren(el('span', 'pb-group', 'Confirmed · ' + number(data.confirmed)),
      el('span', 'pb-group', 'Unconfirmed · ' + number(data.unconfirmed)));
    const tableFocused = table.contains(document.activeElement);
    list.hidden = data.state !== 'ready';
    note.textContent = data.state === 'loading' && updates.paused ? 'No Core sample.' : messages[data.state] || (data.partial ?
      'Core returned ' + data.rows.length + ' of ' + data.total + ' open sessions. The selection can change on refresh.' :
      'Playing, paused and buffering are Plex reports. Scans can also open files.');
    status.textContent = data.state === 'ready' ? (data.fresh ? 'Swarm age at refresh · ' + data.age + ' s' :
      data.age === null ? 'Swarm unavailable' : 'Swarm stale') : '';
    if (list.hidden) {
      clearDeliveryTimers();
      disclosures.clear();
      table.replaceChildren();
      if (tableFocused) note.focus({ preventScroll: true });
    } else showRows(selected);
    return messages[data.state] || 'Playback refreshed. ' + data.total + ' open sessions. ' +
      data.confirmed + ' confirmed in this sample.';
  }, document, fetch, updates);
}
