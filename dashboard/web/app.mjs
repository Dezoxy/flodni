// Only literal registry entries supply asset names. The URL fragment is
// used solely to select an entry, never to construct a request.
function moduleView(id, title, group, refresh = 'Manual refresh') {
  let stylesheet;
  function loadStyles() {
    return new Promise((resolve, reject) => {
      const link = document.createElement('link');
      link.rel = 'stylesheet';
      link.href = '/' + id + '.css';
      link.onload = resolve;
      link.onerror = () => {
        stylesheet = undefined;
        link.remove();
        reject(new Error('View stylesheet unavailable'));
      };
      document.head.append(link);
    });
  }
  async function render(container, context) {
    if (id !== 'share') stylesheet ??= loadStyles();
    const [{ view }] = await Promise.all([import('./' + id + '.mjs'), stylesheet]);
    if (!context.signal.aborted) return view.render(container, context);
  }
  return { id, title, group, icon: id, refresh, render };
}

const pollMs = 2000;
const coreRefresh = 'Core every ' + pollMs / 1000 + ' s';

// A view has one display clock, even when Core and Bridge finish separately.
// Parsing and request timeouts always use real time. Local interactions use
// the frozen clock until a new Core response replaces the displayed sample.
export function liveUpdates(signal, changed, comparison) {
  if (comparison?.current) comparison.refresh();
  const sources = [];
  const timers = new Set();
  const pauseHandlers = [];
  let paused = false, frozenAt = null, receivedAt = null, manual;
  function clearTimers() {
    timers.forEach(clearTimeout);
    timers.clear();
  }
  signal.addEventListener('abort', clearTimers, { once: true });
  return {
    get paused() { return paused; },
    get frozen() { return frozenAt !== null; },
    get receivedAt() { return receivedAt; },
    get busy() { return !!manual; },
    now: () => frozenAt ?? Date.now(),
    onPause(handler) { pauseHandlers.push(handler); },
    after(callback, delay) {
      if (frozenAt !== null || signal.aborted) return;
      const timer = setTimeout(() => {
        timers.delete(timer);
        callback();
      }, delay);
      timers.add(timer);
      return timer;
    },
    clear(timer) {
      timers.delete(timer);
      clearTimeout(timer);
    },
    register(source) {
      sources.push(source);
      changed();
    },
    sample(valid, sample) {
      const wasFrozen = frozenAt !== null;
      receivedAt = valid ? Date.now() : null;
      frozenAt = paused ? Date.now() : null;
      comparison?.observe(valid ? sample : null);
      if (wasFrozen) changed();
    },
    pause() {
      if (paused || signal.aborted) return;
      paused = true;
      frozenAt ??= Date.now();
      for (const source of sources) source.stop();
      clearTimers();
      if (receivedAt === null) comparison?.observe(null);
      for (const handler of pauseHandlers) handler();
      changed();
    },
    async once() {
      if (!paused || manual || signal.aborted) return;
      const run = Promise.all(sources.map(source => source.poll(true)));
      manual = run;
      changed();
      try {
        await run;
      } finally {
        if (manual === run && !signal.aborted) {
          manual = null;
          changed();
        }
      }
    },
    resume() {
      if (!paused || signal.aborted) return;
      paused = false;
      manual = null;
      changed();
      for (const source of sources) source.resume(true);
    },
  };
}

// The shell awaits the first check. Subsequent checks update the same view.
// Each source has its own pending request, so slow history cannot block Core.
export function watchVisible(signal, visibility, {
  read, receive, pause, once = false, updates, valid = data => data && !data.error,
}) {
  let interval, expiry, pending, completed = false;
  function expire(callback, delay) {
    if (!updates?.paused) expiry = setTimeout(callback, delay);
  }
  async function poll(repeat = false) {
    if (pending || signal.aborted || visibility.hidden) return;
    const controller = new AbortController();
    pending = controller;
    const started = Date.now();
    let sample = null;
    const data = await read(controller.signal, core => {
      sample = trafficSample(core, started, Date.now());
    });
    if (controller.signal.aborted) return;
    pending = null;
    clearTimeout(expiry);
    completed = true;
    // Mobile WebKit can reset the viewport while a view replaces its rows.
    // Sample after the request so scrolling during a slow poll still counts.
    const viewport = repeat ? visibility.defaultView : null;
    const top = viewport?.scrollY;
    if (!once) updates?.sample(valid(data), sample);
    const result = receive(data, expire);
    if (top > 0 && viewport.scrollY !== top) viewport.scrollTo(viewport.scrollX, top);
    return result;
  }
  function stop() {
    clearInterval(interval);
    clearTimeout(expiry);
    pending?.abort();
    pending = null;
  }
  function resume(repeat = false) {
    if (signal.aborted) return;
    if (updates?.paused) {
      if (visibility.hidden) stop();
      return;
    }
    stop();
    if (once && completed) return;
    if (visibility.hidden) {
      completed = false;
      if (!once) updates?.sample(false);
      return pause?.();
    }
    if (!once) interval = setInterval(() => poll(true), pollMs);
    return poll(repeat);
  }
  signal.addEventListener('abort', stop, { once: true });
  visibility.addEventListener('visibilitychange', () => resume(), { signal });
  // Only replace an unfinished check. A completed error is still a result.
  updates?.onPause(() => { if (!completed) pause?.(); });
  updates?.register({ stop, resume, poll });
  return resume();
}

export function safeText(value, limit) {
  return typeof value === 'string' && value.trim() !== '' && new TextEncoder().encode(value).length <= limit &&
    /^[\p{L}0-9 ()+'’-]+$/u.test(value) &&
    !/[a-z0-9]{24}|[a-f0-9]{8}|\d{1,3}(?:[ -]+\d{1,3}){3}/iu.test(value) &&
    !/\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|tmdb|imdb|tvdb|tt\d{7,})\b/iu.test(value);
}

// Keep each optional group independent. Only copy measured values and known
// enum strings into the view, even when a newer Core adds more fields.
const count = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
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

function safeViewer(value) {
  if (typeof value !== 'string' || value.trim() !== value || !/\p{L}/u.test(value)) return false;
  if (/fl_[a-zA-Z0-9_-]{43}/.test(value)) return false;
  const text = value.replaceAll('_', ' ');
  return safeText(text, 64) && !/secret|token|password|passkey|bearer|api[ -]*key/iu.test(text);
}

export function plexDetails({ confirmed, source, plex: match, file_playback }) {
  if (file_playback !== undefined || !match || confirmed !== true || !['torrent', 'usenet'].includes(source)) return;
  const { position_ms, duration_ms } = match;
  if (!nullableCount(position_ms) || !nullableCount(duration_ms) || duration_ms === 0 ||
      (duration_ms !== null && position_ms > duration_ms)) return;
  const plex = { position_ms, duration_ms };
  for (const [key, choices] of Object.entries(plexChoices)) {
    if (match[key] !== 'unknown' && !choices.includes(match[key])) return;
    plex[key] = match[key];
  }
  if (safeText(match.player_label, 64)) plex.player_label = match.player_label;
  if (safeViewer(match.viewer_label)) {
    plex.viewer_label = match.viewer_label;
    if (source === 'torrent' && match.torrent_shared === true) plex.torrent_shared = true;
  }
  return plex;
}

// A file match describes one Plex session across multiple opens. It cannot
// coexist with individual reader evidence, even when the labels agree.
export function filePlayback({ confirmed, source, plex, file_playback, timeline }) {
  if (!file_playback || source !== 'torrent' || plex !== undefined) return;
  if (timeline !== undefined && (timeline?.ambiguous !== true || timeline.buffering !== false ||
      timeline.shared_history !== undefined || timeline.plex_age_ms !== null ||
      timeline.pending_ms !== null || timeline.seek_age_ms !== null || timeline.failure_age_ms !== null)) return;
  return plexDetails({ confirmed, source, plex: file_playback });
}

// Older Core samples may still carry a webhook device across multiple opens.
export function webhookPlayer({ confirmed, source, file_playback, timeline, player_label }) {
  if (confirmed === true && source === 'torrent' && file_playback === undefined &&
      timeline?.ambiguous !== true && safeText(player_label, 64)) return player_label;
}

// Only screened display fields cross the Overview → Playback boundary.
// Never serialize this comparison into navigation, markup or browser storage.
export function fileKey(row) {
  if (row.file_playback) {
    const { player_label, viewer_label, client } = row.file_playback;
    return JSON.stringify([row.title, row.source, player_label, row.size_bytes, 'file', viewer_label, client]);
  }
  const player = row.plex?.player_label ?? row.player_label;
  return JSON.stringify([row.title, row.source, player, row.size_bytes]);
}

// A snapshot can occur anywhere between request start and response.
// Only the gap outside both requests is guaranteed. Allow a second for
// whole-second counters, but never let both clocks stand still across a gap.
export function continuesSession(target, next) {
  if (!target || !next || target.key !== next.key || target.viewer !== next.viewer) return false;
  const elapsed = Date.now() - target.sampledAt;
  if (elapsed < 0 || elapsed > 6000 || count(next.age) === null || count(next.uptime) === null) return false;
  const minimum = Math.max(0, Math.ceil((next.sampledAt - target.receivedAt) / 1000) - 1);
  const maximum = Math.ceil((next.receivedAt - target.sampledAt) / 1000) + 1;
  const age = next.age - target.age;
  const uptime = next.uptime - target.uptime;
  return age >= minimum && age <= maximum && uptime >= minimum && uptime <= maximum &&
    Math.abs(age - uptime) <= 1;
}

export function sessionActivity({ activity, source, ahead_bytes }, elapsedMs) {
  if (!activity) return;
  const { age_ms, interval_ms, delivery_bps, average_bps, buffer_seconds, ram_bytes, disk_bytes, fetch_bytes } = activity;
  const sources = [ram_bytes, disk_bytes, fetch_bytes];
  if (count(elapsedMs) === null || ![age_ms, interval_ms, delivery_bps, average_bps].every(n => count(n) !== null) ||
      age_ms + elapsedMs > 6000 || !interval_ms || interval_ms > 6000 ||
      !(sources.every(n => n === null) || (source === 'torrent' && sources.every(n => count(n) !== null)))) return;
  if (buffer_seconds !== null && (count(ahead_bytes) === null || !delivery_bps || !average_bps ||
      buffer_seconds !== Math.floor(ahead_bytes / average_bps))) return;
  return { age_ms, interval_ms, delivery_bps, average_bps, buffer_seconds, ram_bytes, disk_bytes, fetch_bytes };
}

export function duration(seconds, compact = false) {
  if (seconds === null) return '—';
  const minutes = Math.floor(seconds / 60);
  const [h, m, s] = compact ? ['h', 'm', 's'] : [' h', ' min', ' s'];
  if (minutes >= 60) return Math.floor(minutes / 60) + h + ' ' + minutes % 60 + m;
  return minutes ? minutes + m + ' ' + seconds % 60 + s : seconds + s;
}

export function mediaTime(ms) {
  const seconds = Math.floor(ms / 1000);
  const two = n => String(n).padStart(2, '0');
  const minutes = Math.floor(seconds / 60);
  return (minutes >= 60 ? Math.floor(minutes / 60) + ':' + two(minutes % 60) : minutes) + ':' + two(seconds % 60);
}

export const scanCap = 1024 ** 3;
export const coverageExplanation = 'Coverage uses contiguous local bytes ahead at the recent average FUSE rate. ' +
  'The pump can pass gaps. Plex time and the player’s buffer are separate. ' +
  '≥ means more data may be ready beyond the 1 GiB scan.';

// Only a fresh positive average can bridge a quiet delivery interval. An
// explicit null during active delivery means Core withheld the estimate.
export function fileCoverage(session, activity, match) {
  const { source, size_bytes: size, ahead_bytes: ahead, last_read_offset: start, last_read_end: end } = session;
  if (source !== 'torrent' || !activity?.average_bps ||
      ((session.plex || session.file_playback !== undefined) && match?.state !== 'playing') ||
      (activity.delivery_bps && activity.buffer_seconds === null)) return null;
  const frontier = session.frontier_offset;
  if ([size, ahead, start, end].some(value => count(value) === null) ||
      start > end || end >= size || ahead > Math.min(scanCap, size - end) ||
      (frontier != null && (count(frontier) === null || frontier < end || frontier - end > ahead))) return null;
  const seconds = Math.floor(ahead / activity.average_bps);
  const limited = ahead === scanCap && size - end > scanCap;
  let text;
  if (!ahead) text = '0 s';
  else if (seconds) text = (limited ? '≥ ' : '≈ ') + duration(seconds, true);
  else if (limited) {
    const ms = Math.floor(ahead * 1000 / activity.average_bps);
    text = ms ? '≥ ' + ms + ' ms' : '> 0 s';
  } else text = '< 1 s';
  return { seconds, text };
}

export function sessionStalls(events, elapsedMs, now) {
  if (count(elapsedMs) === null || !Array.isArray(events) || !events.length || events.length > 8) return;
  const stalls = [];
  for (const event of events) {
    if (count(event?.age_ms) === null || count(event.duration_ms) === null || event.duration_ms < 1000 ||
        typeof event.after_seek !== 'boolean' || event.age_ms < (stalls.at(-1)?.age_ms ?? 0)) return;
    stalls.push({ age_ms: event.age_ms, duration_ms: event.duration_ms, after_seek: event.after_seek });
  }
  const age = stalls[0].age_ms + elapsedMs;
  return { recent_stalls: stalls, slowUntil: age <= 30000 ? now + 30001 - age : null };
}

export function readWarning(failed, slowUntil, now) {
  return failed ? 'Failed read' : slowUntil > now ? 'Slow read' : null;
}

export const views = [
  moduleView('overview', 'Overview', 'Monitor', coreRefresh),
  moduleView('live-network', 'Live network', 'Monitor', coreRefresh),
  moduleView('playback', 'Playback', 'Monitor', coreRefresh),
  moduleView('reliability', 'Reliability', 'Monitor'),
  moduleView('cache', 'Cache', 'Monitor', coreRefresh),
  moduleView('usenet', 'Usenet', 'Monitor', coreRefresh),
  moduleView('trends', 'Import trends', 'Monitor'),
  moduleView('movies-tv', 'Movies and TV', 'Library'),
  moduleView('imports', 'Imports', 'Library'),
  { id: 'service-health', title: 'Service health', group: 'System', icon: 'service-health',
    refresh: 'Manual refresh', render: renderHealth },
];

export const shortcuts = ['overview', 'playback', 'live-network', 'imports'].map(id => {
  const view = views.find(view => view.id === id);
  return id === 'live-network' ? { ...view, title: 'Network' } : view;
});

const icons = {
  overview: 'M3 3h7v10H3ZM14 3h7v6h-7ZM3 17h7v4H3ZM14 13h7v8h-7Z',
  'live-network': 'M7 6a2.5 2.5 0 1 1-5 0 2.5 2.5 0 1 1 5 0 M22 12a2.5 2.5 0 1 1-5 0 2.5 2.5 0 1 1 5 0 M7 18a2.5 2.5 0 1 1-5 0 2.5 2.5 0 1 1 5 0 M7 7l10 4M7 17l10-4M4.5 8.5v7',
  playback: 'M22 12a10 10 0 1 1-20 0 10 10 0 1 1 20 0 M10 8l6 4-6 4Z',
  reliability: 'M12 2l8 3v6c0 5-4 9-8 11-4-2-8-6-8-11V5ZM8 12l3 3 5-6',
  cache: 'M21 6a9 3.5 0 1 1-18 0 9 3.5 0 1 1 18 0 M3 6v12a9 3.5 0 0 0 18 0V6 M3 12a9 3.5 0 0 0 18 0',
  usenet: 'M3 5h14v14a2 2 0 0 0 4 0V9h-4 M3 5v14a2 2 0 0 0 2 2h14 M7 9h6M7 13h6M7 17h3',
  trends: 'M3 3v17h18M7 15l4-5 4 2 6-7M16 5h5v5',
  'movies-tv': 'M3 4h18v16H3Z M7 4v16M17 4v16M3 9h4M17 9h4M3 15h4M17 15h4M7 12h10',
  imports: 'M12 3v12m-5-5 5 5 5-5M4 13v6a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-6',
  'service-health': 'M2 12h5l3-9 5 18 2-9h5',
  settings: 'M3 6h4m4 0h10M3 18h10m4 0h4M7 6a2 2 0 1 0 4 0 2 2 0 1 0-4 0M13 18a2 2 0 1 0 4 0 2 2 0 1 0-4 0',
};

export async function adminAccess(enabled, request = fetch, signal) {
  if (!enabled) return false;
  try {
    const response = await request('/api/admin/access', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: signal ? AbortSignal.any([signal, AbortSignal.timeout(8000)]) : AbortSignal.timeout(8000),
    });
    return response.status === 204;
  } catch {
    return false;
  }
}

export function resolveView(hash, registry = views) {
  return registry.find(view => '#' + view.id === hash) ?? registry[0];
}

export function findViews(query, registry = views) {
  const term = query.trim().toLowerCase();
  return registry.filter(view => (view.group + ' ' + view.title).toLowerCase().includes(term));
}

export function themePreference(value) {
  return ['light', 'dark', 'auto'].includes(value) ? value : 'dark';
}

export const coreVersion = /^(dev|v?\d{4}\.([1-9]|1[0-2])\.\d{1,10})$/;
const services = [
  { name: 'Dashboard', path: '/api/version', version: /^\d{4}\.([1-9]|1[0-2])\.\d{1,8}$/ },
  { name: 'Core', path: '/api/core', version: coreVersion },
  { name: 'Bridge', path: '/api/bridge', version: /^\d{4}\.([1-9]|1[0-2])\.\d{1,10}$/ },
];

const comparisonFields = [
  ['torrent_bytes', 'Torrent download'], ['usenet_bytes', 'Usenet download'],
  ['torrent_delivery_bytes', 'Torrent via FUSE'], ['usenet_delivery_bytes', 'Usenet via FUSE'],
];

// Core takes all four totals together. Only traffic supplies their age.
// Copy values at parse time, and commit only after the poll survives abort.
export function trafficSample(core, started, received) {
  const { version, uptime_seconds: uptime, traffic, io } = core ?? {};
  const age = traffic?.age_ms;
  if (typeof version !== 'string' || !coreVersion.test(version) || count(uptime) === null ||
      count(started) === null || count(received) === null || received < started ||
      count(age) === null || age + received - started > 6000 || age >= (uptime + 1) * 1000 ||
      !count(traffic.interval_ms) || traffic.interval_ms > 6000) return null;
  const totals = comparisonFields.map(([key]) => count(io?.[key]));
  return totals.includes(null) ? null : { version, uptime, started, received, at: received - age, totals };
}

// Whole-second uptime can round in either direction. A possible restart
// inside the request window is enough to withhold the difference.
function discontinuity(previous, next) {
  if (next.version !== previous.version) return 'version';
  if (next.started < previous.received) return 'clock';
  const elapsed = next.received - previous.started;
  const advance = next.uptime - previous.uptime;
  if (advance < Math.floor((next.started - previous.received) / 1000) ||
      next.uptime * 1000 <= elapsed) return 'restart';
  if (advance > Math.ceil(elapsed / 1000) || next.at < previous.at - (previous.received - previous.started)) return 'clock';
  if (next.totals.some((n, i) => n < previous.totals[i])) return 'reset';
  return null;
}

export function trafficComparison(changed = () => {}) {
  let baseline = null, current = null, reason = null, refreshing = false;
  return {
    get baseline() { return baseline; },
    get current() { return refreshing ? null : current; },
    get reason() { return reason; },
    get changes() {
      if (refreshing || !baseline || reason || current.at - (current.received - current.started) <= baseline.at) return null;
      return current.totals.map((n, i) => n - baseline.totals[i]);
    },
    refresh() {
      // The new view is empty. Keep the last result only to detect resets.
      refreshing = true;
      changed();
    },
    observe(next) {
      refreshing = false;
      // Even if counters later pass the original totals, keep a break
      // visible until the viewer chooses a new starting point.
      if (baseline && !reason) {
        reason = next ? discontinuity(current, next) || discontinuity(baseline, next) : 'gap';
      }
      current = next;
      changed();
    },
    pin() {
      if (refreshing || !current) return;
      baseline = current;
      reason = null;
      changed();
    },
    clear() {
      baseline = reason = null;
      changed();
    },
  };
}

const routeLabels = {
  core: 'Core summary', bridge: 'Bridge summary and import pages',
  movies: 'Movies', tv: 'TV', artwork: 'Artwork',
};
const failureLabels = {
  timeout: 'Timed out', busy: 'Busy', invalid: 'Invalid payload', too_large: 'Too large',
  upstream: 'Upstream response', transport: 'Transport error', canceled: 'Canceled',
};

function readRoute(row) {
  if (!row || typeof row !== 'object') return;
  const { samples, p95_ms, last_success_unix, history } = row;
  if (count(samples) === null || samples > 64 || !Array.isArray(history) || history.length !== Math.ceil(samples / 8) ||
      (samples ? count(p95_ms) === null : p95_ms !== null) ||
      (last_success_unix !== null && (!samples || !count(last_success_unix) || last_success_unix > 253402300799))) return;
  const groups = [];
  for (const [index, group] of history.entries()) {
    if (group?.samples !== Math.min(8, samples - index * 8)) return;
    let failed = 0;
    const clean = { samples: group.samples };
    for (const [key, value] of Object.entries(group)) {
      if (key === 'samples') continue;
      if (!Object.hasOwn(failureLabels, key) || !count(value)) return;
      failed += value;
      clean[key] = value;
    }
    if (failed > group.samples || (failed < group.samples && last_success_unix === null)) return;
    groups.push(clean);
  }
  return { samples, p95_ms, last_success_unix, history: groups };
}

function readRoutes(data) {
  if (!data || typeof data !== 'object' || Array.isArray(data)) return;
  const routes = {};
  for (const name of Object.keys(routeLabels)) {
    const row = readRoute(data[name]);
    if (row) routes[name] = row;
  }
  if (Object.keys(routes).length || !Object.keys(data).length) return routes;
}

export function checkVersion(signal, request = fetch) {
  return readVersion(services[0], signal, request);
}

async function readVersion(service, signal, request) {
  try {
    const response = await request(service.path, {
      ...(service === services[0] ? { headers: { 'X-Flodni-Health': '1' } } : {}),
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 401) return { status: 'Sign-in required' };
    if (response.status === 403) return { status: 'Access denied' };
    if (response.status === 404 && service.name !== 'Dashboard') return { status: 'Not configured' };
    if (!response.ok) return { status: 'Unavailable' };
    const data = await response.json();
    if (typeof data?.version !== 'string' || !service.version.test(data.version)) {
      return { status: 'Invalid response' };
    }
    const result = { status: 'Online', version: data.version };
    const routes = service === services[0] ? readRoutes(data.routes) : undefined;
    if (routes) result.routes = routes;
    return result;
  } catch (error) {
    if (error.name === 'TimeoutError') return { status: 'Timed out' };
    if (error.name === 'SyntaxError') return { status: 'Invalid response' };
    return { status: 'Unavailable' };
  }
}

export function checkServices(signal, receive, request = fetch) {
  return Promise.all(services.map(async service => {
    const start = performance.now();
    const result = await readVersion(service, signal, request);
    const check = {
      name: service.name, ...result,
      duration: Math.round(performance.now() - start) + ' ms',
      time: new Date().toLocaleTimeString([], { hourCycle: 'h23' }),
    };
    if (!signal.aborted) receive(check);
    return check;
  }));
}

export function rememberCheck(rows, result) {
  return [result, ...rows.slice(0, 9)];
}

const byId = id => document.getElementById(id);

function element(tag, className = '', text = '') {
  const node = document.createElement(tag);
  node.className = className;
  node.textContent = text;
  return node;
}

const help = {
  'Sign-in required': 'Reload the page and sign in as viewer.',
  'Access denied': 'Check the Dashboard proxy and origin settings.',
  'Not configured': 'Set the optional source URL and token file to enable checks.',
  'Invalid response': 'Check that the proxy and service versions support this endpoint.',
  'Timed out': 'No response within 8 seconds. Refresh to try again.',
  'Unavailable': 'Check the service connection and refresh to try again.',
};

export function healthAnnouncement(result) {
  const name = result.name || 'Dashboard';
  return result.version ? name + ' online.' : name + '. ' + result.status + '. ' + help[result.status];
}

let checks = [];

export function lastCheck(name) {
  return checks.find(check => check.name === name);
}

export function healthSummary(results) {
  const pending = services.length - results.length;
  const off = results.filter(result => result.status === 'Not configured').length;
  const failures = results.filter(result => !result.version && result.status !== 'Not configured');
  const online = results.length - off - failures.length;
  const counts = [online + ' online'];
  if (failures.length) counts.push(failures.length + ' failed');
  if (off) counts.push(off + ' not configured');
  if (pending) counts.push(pending + ' pending');
  let title = off ? 'Configured services online' : 'All services online';
  if (pending) title = 'Checking services…';
  if (failures.length) {
    title = failures.length === 1 ? '1 service needs attention' : failures.length + ' services need attention';
  }
  return { title, detail: counts.join(' · '), failures, state: failures.length ? 'error' : pending ? 'pending' : 'online' };
}

function updateSummary(panel, results) {
  const { title, detail, failures, state } = healthSummary(results);
  panel.dataset.state = state;
  const heading = element('div');
  heading.append(element('p', 'health-kicker', 'Browser checks'), element('h2', 'state', title));
  panel.replaceChildren(heading, element('p', 'health-total', detail));
  for (const result of failures) {
    const message = element('p', 'health-failure');
    message.append(element('strong', '', result.name + ' · ' + result.status), ' ', help[result.status]);
    panel.append(message);
  }
}

function state(node, result, text) {
  node.textContent = text;
  node.dataset.state = result.version ? 'online' : result.status === 'Not configured' ? 'off' : 'error';
}

function healthCard(result) {
  const service = element('section', 'panel');
  const top = element('header', 'panel-head');
  const status = element('span', 'state');
  state(status, result, result.status);
  top.append(element('h2', '', result.name), status);
  const metrics = element('dl', 'metrics');
  for (const [label, value] of [
    ['Version', result.version ?? '—'],
    ['Browser time', result.duration],
    ['Last checked', result.time],
  ]) {
    const metric = element('div');
    metric.append(element('dt', '', label), element('dd', '', value));
    metrics.append(metric);
  }
  service.append(top, metrics);
  if (result.status === 'Not configured') {
    service.append(element('p', 'health-note muted', help[result.status]));
  }
  return service;
}

function healthHistory() {
  const history = element('details', 'panel health-history');
  const heading = element('summary', '', 'Recent checks');
  heading.append(element('span', 'muted', checks.length + ' in this tab'));
  const table = element('table', 'checks');
  table.setAttribute('aria-label', 'Recent service checks');
  const header = table.createTHead().insertRow();
  for (const title of ['Service', 'Time', 'Result', 'Duration']) {
    header.append(element('th', '', title));
  }
  const body = table.createTBody();
  for (const row of checks) {
    const tr = body.insertRow();
    const outcome = element('span', 'state');
    state(outcome, row, row.status);
    tr.insertCell().textContent = row.name;
    tr.insertCell().textContent = row.time;
    tr.insertCell().append(outcome);
    tr.insertCell().textContent = row.duration;
  }
  history.append(heading, table);
  return history;
}

function routeTime(seconds) {
  if (seconds === null) return 'None yet';
  return new Date(seconds * 1000).toLocaleString([], {
    day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
  });
}

function routeHistory(name, row) {
  const details = element('details', 'health-route');
  const summary = element('summary');
  const list = element('ol', 'health-groups');
  list.setAttribute('aria-label', 'Attempts from oldest to newest');
  const strip = element('span', 'health-strip');
  strip.setAttribute('aria-hidden', 'true');
  let failed = 0;
  for (let empty = row.history.length; empty < 8; empty++) strip.append(element('span'));
  for (const [index, group] of row.history.entries()) {
    let total = 0;
    const classes = [];
    for (const [key, label] of Object.entries(failureLabels)) {
      if (!group[key]) continue;
      total += group[key];
      classes.push(label + ' × ' + group[key]);
    }
    failed += total;
    strip.append(element('span', total ? 'health-miss' : 'health-hit', String(total)));
    const entry = element('li');
    const start = index * 8 + 1;
    const label = group.samples === 1 ? 'Attempt ' + start : 'Attempts ' + start + '–' + (start + group.samples - 1);
    entry.append(element('span', 'muted', label), element('span', total ? 'health-errors' : '', classes.join(' · ') || 'All succeeded'));
    list.append(entry);
  }
  const metrics = [
    ['Samples', String(row.samples)], ['P95', row.samples ? row.p95_ms + ' ms' : '—'],
    ['Last success', routeTime(row.last_success_unix)], ['Failures', row.samples ? String(failed) : '—'],
  ];
  summary.append(element('strong', '', routeLabels[name]));
  for (const [label, value] of metrics) {
    const cell = element('span', label === 'Failures' && failed ? 'health-errors' : '');
    cell.append(element('span', 'health-caption', label), value);
    summary.append(cell);
  }
  strip.setAttribute('title', 'Failures per group, oldest to newest');
  summary.append(strip);
  details.append(summary);
  if (name === 'bridge') {
    details.append(element('p', 'health-note muted',
      'Each page counts separately alongside summary requests. An expired or replaced snapshot (HTTP 409) counts as an Upstream response.'));
  }
  details.append(row.samples ? list : element('p', 'health-note muted', 'No requests since Dashboard started.'));
  return details;
}

function routePanel(panel, routes) {
  const head = element('header', 'panel-head');
  head.append(element('h2', '', 'Server timing'), element('span', 'muted', 'Latest 64 attempts per row'));
  panel.replaceChildren(head);
  if (!routes || !Object.keys(routes).length) {
    panel.append(element('p', 'health-note muted', routes ? 'No viewer sources configured.' :
      'Route history unavailable. Check the Dashboard version and refresh.'));
    return;
  }
  const labels = element('div', 'health-labels muted');
  labels.setAttribute('aria-hidden', 'true');
  for (const text of ['Requests', 'Samples', 'P95', 'Last success', 'Failures', 'Older → Newer']) labels.append(element('span', '', text));
  panel.append(labels);
  for (const [name, row] of Object.entries(routes)) panel.append(routeHistory(name, row));
  panel.append(element('p', 'health-note muted', 'Dashboard measures all attempts through validation. Each block counts failures in up to eight attempts. Expand a row for causes. The snapshot can precede this browser check.'));
}

async function renderHealth(container, { signal }) {
  const summary = element('section', 'panel health-summary');
  const completed = [];
  updateSummary(summary, completed);
  const cards = element('div', 'health-cards');
  const pending = new Map();
  for (const { name } of services) {
    const slot = element('p', 'panel panel-head muted', 'Checking ' + name + '…');
    pending.set(name, slot);
    cards.append(slot);
  }
  const panel = element('section', 'panel health-routes');
  panel.append(element('p', 'health-note muted', 'Loading server timing…'));
  container.append(summary, cards, panel);
  const results = await checkServices(signal, result => {
    completed.push(result);
    updateSummary(summary, completed);
    pending.get(result.name).replaceWith(healthCard(result));
    const { routes, ...check } = result;
    checks = rememberCheck(checks, check);
    if (result.name === 'Dashboard') {
      routePanel(panel, routes);
      const connection = byId('connection');
      state(connection, result, 'Dashboard ' + (result.version ? 'online' : 'unavailable'));
      connection.hidden = false;
    }
  });
  if (signal.aborted) return;
  container.append(healthHistory());
  return results.map(healthAnnouncement).join(' ');
}

function viewLink(view) {
  const link = element('a', 'view-link');
  link.href = '#' + view.id;
  link.append(element('span', '', view.title));
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS(svg.namespaceURI, 'path');
  path.setAttribute('d', icons[view.icon]);
  svg.append(path);
  link.prepend(svg);
  return link;
}

function navigation() {
  const sidebar = byId('sidebar');
  const drawer = byId('drawer');
  const menu = byId('views');
  const mobile = matchMedia('(max-width: 760px)');
  const open = byId('open');
  const close = byId('close');
  const bar = byId('shortcuts');
  for (const shortcut of shortcuts) open.before(viewLink(shortcut));
  for (const group of new Set(views.map(view => view.group))) {
    menu.append(element('h2', '', group));
    for (const view of views.filter(view => view.group === group)) {
      const link = viewLink(view);
      link.title = view.title;
      menu.append(link);
    }
  }

  let collapsed = false;
  function sizeSidebar() {
    const compact = collapsed && !mobile.matches;
    sidebar.toggleAttribute('data-collapsed', compact);
    const label = mobile.matches ? 'Close navigation' : compact ? 'Expand navigation' : 'Collapse navigation';
    close.setAttribute('aria-label', label);
    close.title = label;
    if (mobile.matches) close.removeAttribute('aria-expanded');
    else close.setAttribute('aria-expanded', String(!compact));
  }
  function restore() {
    if (drawer.open) drawer.close();
    drawer.before(sidebar);
    sidebar.hidden = mobile.matches;
    open.setAttribute('aria-expanded', 'false');
    sizeSidebar();
  }
  restore();
  mobile.addEventListener('change', restore);
  open.onclick = () => {
    sidebar.hidden = false;
    drawer.append(sidebar);
    // A WebKit tap need not focus More. Give the dialog a focus target to
    // restore before handing off to another control such as view search.
    open.focus();
    drawer.showModal();
    open.setAttribute('aria-expanded', 'true');
    close.focus();
  };
  close.onclick = () => {
    if (drawer.open) {
      restore();
      open.focus();
      return;
    }
    collapsed = !collapsed;
    sizeSidebar();
  };
  drawer.oncancel = restore;
  drawer.onclick = event => {
    if (event.target === drawer) restore();
  };
  menu.onclick = bar.onclick = event => {
    if (!event.target.closest('a')) return;
    if (drawer.open) restore();
    byId('content').focus();
  };
  return restore;
}

export function searchShortcut(event) {
  return !!(event.ctrlKey || event.metaKey) && !event.shiftKey && !event.altKey &&
    !event.isComposing && event.key.toLowerCase() === 'k';
}

export function search(input, results, toggle) {
  const field = input.closest('search');
  function expanded(value) {
    toggle.setAttribute('aria-expanded', String(value));
    toggle.setAttribute('aria-label', value ? 'Close view search' : 'Find a view');
  }
  function focusSearch() {
    expanded(true);
    input.focus();
    if (results.hidden) show();
    input.select();
  }
  function show() {
    expanded(true);
    const matches = findViews(input.value);
    results.replaceChildren(...matches.map(viewLink));
    if (!matches.length) results.append(element('p', 'muted', 'No matching views'));
    results.hidden = false;
  }
  function hide() {
    results.hidden = true;
    input.value = '';
    expanded(false);
  }
  // Keep the search field focused until click, including on WebKit where
  // tapping a button can fire focusout with no related target first.
  toggle.onmousedown = results.onmousedown = event => {
    if (event.button === 0) event.preventDefault();
  };
  toggle.onclick = () => {
    if (results.hidden) focusSearch();
    else {
      toggle.focus();
      hide();
    }
  };
  input.onfocus = input.oninput = show;
  input.onclick = show;
  field.addEventListener('focusout', event => {
    if (!field.contains(event.relatedTarget)) hide();
  });
  results.onclick = event => {
    if (!event.target.closest('a')) return;
    hide();
    byId('content').focus();
  };
  field.onkeydown = event => {
    if (event.key === 'Escape') {
      event.preventDefault();
      if (toggle.getClientRects().length) toggle.focus();
      else input.focus();
      hide();
    } else if (event.key === 'Enter' && event.target === input && !results.hidden) {
      results.querySelector('a')?.click();
    } else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault();
      if (results.hidden) show();
      const links = [input, ...results.querySelectorAll('a')];
      const delta = event.key === 'ArrowDown' ? 1 : -1;
      links[(links.indexOf(event.target) + delta + links.length) % links.length].focus();
    }
  };
  return focusSearch;
}

function appearance() {
  const key = 'flodni-dashboard-theme';
  const root = document.documentElement;
  try {
    root.dataset.theme = themePreference(localStorage.getItem(key));
  } catch { /* Storage can be disabled. Keep the initial dark theme. */ }
  for (const button of document.querySelectorAll('input[name=theme]')) {
    button.checked = button.value === root.dataset.theme;
    button.onchange = () => {
      root.dataset.theme = button.value;
      try {
        localStorage.setItem(key, button.value);
      } catch { /* The preference still applies in this document. */ }
    };
  }
}

const comparisonNotice = {
  gap: 'Gap in Core samples.',
  restart: 'Core restart detected or uptime no longer matches.',
  version: 'Core version changed.',
  reset: 'Counter reset detected.',
  clock: 'Sample times no longer agree.',
};

function comparisonSize(n, compact = false) {
  if (n < 1024) return n + ' B';
  const unit = Math.floor(Math.log2(n) / 10);
  const scaled = n / 1024 ** unit;
  return (compact ? Number(scaled.toFixed(3)) : scaled.toFixed(1)) + ' ' +
    ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

// A small increment can disappear when the two totals are rounded.
function comparisonRange(from, to) {
  const [a, unit] = comparisonSize(from, true).split(' ');
  const [b, endUnit] = comparisonSize(to, true).split(' ');
  const start = unit === endUnit ? a : a + ' ' + unit;
  const end = b + ' ' + endUnit;
  const text = start === b ? (from === to ? end + ' total' : '≈ ' + end + ' total') : start + ' → ' + end;
  const range = element('span', '', text);
  range.title = from + ' B → ' + to + ' B';
  return range;
}

function comparisonTime(label, sample) {
  const box = element('span', '', label + ' ');
  if (!sample) {
    box.append('unavailable');
    return box;
  }
  const date = new Date(sample.at);
  const time = element('time', '', date.toLocaleTimeString([], { hourCycle: 'h23' }));
  time.dateTime = date.toISOString();
  time.title = 'Estimated sample time ' + date.toLocaleString() + ' · Core ' + sample.version;
  box.append(time);
  return box;
}

function showComparison({ baseline, current, changes, reason }) {
  const panel = byId('comparison');
  const pin = byId('pin');
  const label = baseline ? 'Replace baseline' : 'Pin baseline';
  pin.querySelector('span').textContent = label;
  pin.setAttribute('aria-label', label);
  pin.setAttribute('aria-disabled', String(!current));
  pin.title = current ? label : 'A fresh Core traffic sample is required';
  pin.setAttribute('aria-description', current ? 'Compare Core traffic in this view' : pin.title);
  pin.classList.toggle('pinned', !!baseline);
  panel.hidden = !baseline;
  const times = byId('comparison-times');
  const note = byId('comparison-note');
  const metrics = panel.querySelector('dl');
  if (!baseline) {
    times.replaceChildren();
    note.textContent = '';
    metrics.replaceChildren();
    return;
  }
  times.replaceChildren(comparisonTime('Baseline', baseline), comparisonTime('Current', current));
  const message = reason ? comparisonNotice[reason] + (current ? ' Replace the baseline to compare again.' :
    ' Waiting for fresh Core traffic data.') : changes ? 'Change since baseline' : 'Waiting for a later sample';
  if (message !== note.textContent) {
    note.textContent = message;
    byId('announcement').textContent = message;
  }
  note.classList.toggle('interrupted', !!reason);
  metrics.replaceChildren(...comparisonFields.map(([, title], i) => {
    const row = element('div');
    const before = baseline.totals[i];
    const value = element('dd');
    if (changes) {
      value.append(element('strong', '', (changes[i] ? '+' : '') + comparisonSize(changes[i])),
        comparisonRange(before, current.totals[i]));
    } else {
      value.append(element('span', '', 'Baseline ' + comparisonSize(before, true)));
    }
    row.append(element('dt', '', title), value);
    return row;
  }));
}

const shareKey = 'flodni-dashboard-sharing';
const shared = moduleView('share', 'Screen sharing', 'System');

// The fragment survives reloads without storage. The tab flag covers older
// history entries too. Err on the side of privacy during a blocked restore.
function sharingRequested(restored) {
  if (/^#share/i.test(location.hash)) return true;
  const historyEntry = restored || performance.getEntriesByType('navigation')[0]?.type === 'back_forward';
  try {
    const flag = sessionStorage.getItem(shareKey);
    return flag === '1' || (historyEntry && flag !== '0');
  } catch {
    return historyEntry;
  }
}

function rememberSharing(value) {
  try {
    // Drop a previous private marker first. If quota prevents the write,
    // a missing flag must still protect older documents on restoration.
    if (value) sessionStorage.removeItem(shareKey);
    sessionStorage.setItem(shareKey, value ? '1' : '0');
  } catch { /* The fragment and in-memory flag still apply. */ }
}

function start() {
  appearance();
  const restore = navigation();
  const enabled = document.documentElement.dataset.admin === 'enabled';
  const finder = document.querySelector('search');
  const enter = byId('share');
  const exit = byId('exit-share');
  let sharing = false, discovery, sharedLibrary;
  const focusSearch = search(byId('find'), byId('results'), byId('search-toggle'));
  window.addEventListener('keydown', event => {
    if (sharing || !searchShortcut(event)) return;
    event.preventDefault();
    if (byId('drawer').open) restore();
    focusSearch();
  });
  const content = byId('content');
  const refresh = byId('refresh');
  const pause = byId('pause');
  const pin = byId('pin');
  const announcement = byId('announcement');
  let active, currentView, selection, controls, comparison, captureRefresh;
  pin.onclick = () => {
    if (pin.getAttribute('aria-disabled') === 'true') return;
    comparison.pin();
    announcement.textContent = 'Baseline pinned. Waiting for a later Core sample.';
  };
  byId('clear-baseline').onclick = () => {
    comparison.clear();
    pin.focus();
    announcement.textContent = 'Baseline cleared.';
  };
  function inspectSession(target) {
    selection = target;
    location.hash = 'playback';
  }
  function forgetAdmin() {
    discovery?.abort();
    const index = views.findIndex(view => view.id === 'settings');
    if (index >= 0) views.splice(index, 1);
    document.querySelectorAll('a[href="#settings"]').forEach(link => link.remove());
    document.querySelector('.viewer').lastChild.textContent = 'Read-only viewer';
  }
  function denySettings() {
    active.abort();
    forgetAdmin();
    const message = 'Settings access denied. Reload the page to check access again.';
    announcement.textContent = message;
    content.replaceChildren(element('p', 'issue', message));
    content.setAttribute('aria-busy', 'false');
    refresh.removeAttribute('aria-disabled');
  }
  function setSharing(value) {
    sharing = value;
    rememberSharing(value);
    enter.hidden = value;
    byId('sharing').hidden = !value;
    if (value) {
      active?.abort('discard');
      forgetAdmin();
      delete document.documentElement.dataset.admin;
      document.querySelectorAll('link[href="/settings.css"]').forEach(link => link.remove());
      document.querySelector('.viewer').lastChild.textContent = 'Screen sharing on';
      checks = [];
      selection = undefined;
      comparison = undefined;
      currentView = undefined;
      content.replaceChildren();
      window.getSelection()?.removeAllRanges();
      byId('find').value = '';
      byId('results').replaceChildren();
      byId('results').hidden = true;
      byId('search-toggle').setAttribute('aria-expanded', 'false');
      byId('search-toggle').setAttribute('aria-label', 'Find a view');
      finder.remove();
      restore();
      window.scrollTo(0, 0);
    } else {
      document.querySelector('.viewer').lastChild.textContent = 'Read-only viewer';
      if (enabled) document.documentElement.dataset.admin = 'enabled';
      pin.before(finder);
    }
    for (const link of document.querySelectorAll('#views a, #shortcuts a')) {
      link.href = (value ? '#share/' : '#') + link.hash.replace(/^#(share\/)?/, '');
    }
  }
  async function render({ previous } = {}) {
    const hash = sharing ? location.hash.replace(/^#share\//i, '#') : location.hash;
    const view = resolveView(hash);
    const fragment = (sharing ? '#share/' : '#') + view.id;
    if (sharing && location.hash !== fragment) history.replaceState(null, '', fragment);
    if (view.id !== 'playback') selection = undefined;
    if (!sharing || view.id !== 'movies-tv') sharedLibrary = undefined;
    else sharedLibrary ??= { tv: false };
    active?.abort();
    // Cached views can replace a long page without ever shrinking the document.
    if (currentView && currentView !== view) window.scrollTo(0, 0);
    if (currentView !== view) {
      comparison = trafficComparison(() => showComparison(comparison));
      showComparison(comparison);
    }
    currentView = view;
    active = new AbortController();
    const { signal } = active;
    document.title = view.title + ' · Flodni Dashboard';
    if (sharing) document.title = 'Screen sharing · ' + document.title;
    byId('group').textContent = view.id === 'overview' ? 'Monitor · Overview' : view.group;
    byId('title').textContent = view.id === 'overview' ? 'Screening Room' : view.title;
    const update = byId('update');
    update.textContent = sharing ? 'Manual refresh' : view.refresh;
    pause.hidden = pin.hidden = true;
    pin.setAttribute('aria-disabled', 'true');
    const workspace = byId('workspace');
    workspace.removeAttribute('data-paused');
    workspace.removeAttribute('data-frozen');
    function refreshLabel(label) {
      refresh.title = label;
      refresh.setAttribute('aria-label', label);
    }
    refreshLabel('Refresh view');
    let controlled = false;
    function updateControls() {
      if (signal.aborted) return;
      const { paused, frozen, busy, receivedAt } = controls;
      pause.hidden = pin.hidden = false;
      if (!paused && !controlled) {
        pause.querySelector('span').textContent = 'Pause updates';
        return;
      }
      controlled = true;
      workspace.toggleAttribute('data-paused', paused);
      workspace.toggleAttribute('data-frozen', frozen);
      pause.querySelector('span').textContent = paused ? 'Resume' : 'Pause updates';
      refreshLabel(paused ? 'Update once' : 'Refresh view');
      if (busy) refresh.setAttribute('aria-disabled', 'true');
      else refresh.removeAttribute('aria-disabled');
      content.setAttribute('aria-busy', String(busy));
      if (paused) {
        const sample = receivedAt === null ? 'No Core sample' :
          'Core ' + new Date(receivedAt).toLocaleTimeString([], { hourCycle: 'h23' });
        const stamp = element('span', '', sample);
        if (receivedAt !== null) stamp.title = 'Core received ' + new Date(receivedAt).toLocaleString();
        update.replaceChildren(element('strong', '', 'Paused'), stamp);
        const notice = comparison.reason ? ' ' + byId('comparison-note').textContent : '';
        announcement.textContent = busy ? 'Updates paused. Checking once…' : 'Updates paused. ' + sample + '.' + notice;
      } else {
        update.textContent = frozen ? 'Refreshing…' : view.refresh;
        announcement.textContent = frozen ? 'Resuming updates…' : 'Automatic updates resumed.';
      }
    }
    controls = !sharing && view.refresh === coreRefresh ? liveUpdates(signal, updateControls, comparison) : null;
    const connection = byId('connection');
    connection.hidden = true;
    connection.textContent = '';
    delete connection.dataset.state;
    for (const link of document.querySelectorAll('#views a, #shortcuts a')) {
      if (link.hash === fragment) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    }
    byId('open').toggleAttribute('data-current', !shortcuts.some(item => item.id === view.id));
    refresh.setAttribute('aria-disabled', 'true');
    content.setAttribute('aria-busy', 'true');
    announcement.textContent = 'Refreshing ' + view.title + '…';
    const container = element('div', 'view');
    content.replaceChildren(container);
    if (view.id === 'settings') {
      container.before(element('p', 'share-warning', 'Screen sharing discards unsaved edits. Requests already sent may still finish.'));
    }
    try {
      const target = selection;
      selection = undefined;
      const message = await (sharing ? shared : view).render(container, {
        sharedView: view.id, sharedLibrary, signal, updates: controls, denySettings, inspectSession, target,
        rememberSession(next) { if (!signal.aborted) selection = next; },
        previous,
        onRefresh(capture) {
          if (signal.aborted) return;
          captureRefresh = capture;
          signal.addEventListener('abort', () => { captureRefresh = undefined; }, { once: true });
        },
      });
      if (!signal.aborted && !controlled) announcement.textContent = message || view.title + ' refreshed.';
    } catch {
      if (!signal.aborted) {
        pause.hidden = pin.hidden = true;
        comparison.clear();
        controls = null;
        controlled = false;
        update.textContent = 'Manual refresh';
        announcement.textContent = view.title + ' unavailable. Refresh to try again.';
        container.replaceChildren(element('p', 'issue', 'Unable to load this view. Refresh to try again.'));
      }
    } finally {
      if (!signal.aborted && !controlled) {
        refresh.removeAttribute('aria-disabled');
        content.setAttribute('aria-busy', 'false');
      }
    }
  }
  pause.onclick = () => {
    if (controls.paused) controls.resume();
    else controls.pause();
  };
  refresh.onclick = () => {
    if (refresh.hasAttribute('aria-disabled')) return;
    if (controls?.paused) controls.once();
    else render({ previous: captureRefresh?.() });
  };
  document.querySelector('.skip').onclick = event => {
    event.preventDefault();
    content.focus();
  };
  function openView() {
    // Resolve private deep links after discovery. A shared tab never probes
    // admin access, including on an explicit Settings fragment.
    if (sharing || !enabled || location.hash !== '#settings') render();
    if (sharing || !enabled) return;
    discovery = new AbortController();
    const { signal } = discovery;
    adminAccess(true, fetch, signal).then(allowed => {
      if (signal.aborted) return;
      if (allowed) {
        const settings = moduleView('settings', 'Settings', 'System');
        views.push(settings);
        const link = viewLink(settings);
        link.title = settings.title;
        byId('views').append(link);
        document.querySelector('.viewer').lastChild.textContent = 'Admin access';
      }
      if (location.hash === '#settings') render();
    });
  }
  enter.onclick = () => {
    if (currentView?.id === 'settings' &&
        !window.confirm('Enter screen sharing mode? Unsaved edits will be lost. Sent requests may still finish.')) return;
    setSharing(true);
    render();
    exit.focus();
  };
  exit.onclick = () => {
    if (!window.confirm('Exit screen sharing mode and reveal private details?')) return;
    history.replaceState(null, '', '#' + currentView.id);
    setSharing(false);
    openView();
    content.focus();
  };
  window.addEventListener('hashchange', () => {
    if (!sharing && /^#share/i.test(location.hash)) setSharing(true);
    render();
  });
  window.addEventListener('pagehide', event => {
    if (!sharing) rememberSharing(false);
    if (!event.persisted) return;
    active?.abort('discard');
    if (!sharing) forgetAdmin();
    content.replaceChildren();
  });
  window.addEventListener('pageshow', event => {
    if (!event.persisted) return;
    if (sharing) rememberSharing(true);
    else if (sharingRequested(true)) setSharing(true);
    openView();
  });
  if (sharingRequested(false)) setSharing(true);
  openView();
}

if (typeof document !== 'undefined') start();
