import { checkServices, coreVersion } from './app.mjs';

export const view = { render };
const count = n => Number.isSafeInteger(n) && n >= 0;
const units = (n, divisor) => count(n) ? Math.floor(n / divisor) : null;
const ready = value => value?.enabled === true && value.ready === true && value.degraded === false;

// The label and every key are literals. No response strings, rows, error text
// or source objects cross this boundary into the DOM or the copy handler.
function totals(label, values) {
  if (!Object.values(values).every(count)) return null;
  const rows = Object.entries(values);
  return { label, rows, summary: ['Flodni · ' + label, ...rows.map(row => row.join(' '))].join('\n') };
}

function coreTotals(id, core, started) {
  if (typeof core?.version !== 'string' || !coreVersion.test(core.version)) return null;
  const { open_sessions, memory, sessions, swarm, cache, usenet } = core;
  switch (id) {
    case 'overview':
      return totals('Overview', {
        'Open sessions': open_sessions, 'Uptime (min)': units(core.uptime_seconds, 60),
        'RAM used (MiB)': units(memory?.used_bytes, 1048576), 'RAM budget (MiB)': units(memory?.budget_bytes, 1048576),
      });
    case 'playback':
      if (core.sessions_visible !== true || !Array.isArray(sessions) || sessions.length !== open_sessions ||
          sessions.length > 64 || !sessions.every(row => typeof row?.confirmed === 'boolean' &&
            count(row.failed_reads) && count(row.stalls))) return null;
      return totals('Playback', {
        'Open sessions': open_sessions, 'Confirmed sessions': sessions.filter(row => row.confirmed).length,
        'Failed reads': sessions.reduce((n, row) => n + row.failed_reads, 0),
        'Read stalls': sessions.reduce((n, row) => n + row.stalls, 0),
      });
    case 'live-network': {
      if (!count(swarm?.age_seconds)) return null;
      const age = swarm.age_seconds + Math.floor(Math.max(0, Date.now() - started) / 1000);
      if (age > 45) return null;
      return totals('Torrent network', {
        'Active torrents': swarm.active, Peers: swarm.peers, 'Download (KiB/s)': units(swarm.rate_bps, 1024),
        'Sample age at receipt (s)': age,
      });
    }
    case 'cache':
      if (!ready(cache)) return null;
      return totals('Disk cache', {
        'Tracked (MiB)': units(cache.tracked_bytes, 1048576), Heads: cache.heads, Tails: cache.tails, Queued: cache.queued,
      });
    case 'usenet': {
      const windows = usenet?.window_cache;
      if (!ready(usenet) || windows?.enabled !== true || windows.ready !== true) return null;
      return totals('Usenet window cache', {
        Hits: windows.hits, Misses: windows.misses, Writes: windows.writes, Evictions: windows.evictions,
      });
    }
  }
}

async function collect(id, signal, request) {
  switch (id) {
    case 'overview': case 'playback': case 'live-network': case 'cache': case 'usenet': {
      const started = Date.now();
      const response = await request('/api/core', {
        mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
        signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
      });
      return response.ok && !signal.aborted ? coreTotals(id, await response.json(), started) : null;
    }
    case 'imports': {
      const { loadImports } = await import('./imports.mjs');
      const data = await loadImports(signal, request);
      if (!data?.jobs) return null;
      const values = { 'Total jobs': data.total_jobs };
      if (data.status) {
        for (const [stage, label] of [['in_progress', 'In progress'], ['staged', 'Staged'], ['failed', 'Failed'], ['on_hold', 'On hold']]) {
          values[label] = data.status.groups.reduce((n, row) => n + (row.stage === stage ? row.count : 0), 0);
        }
      }
      return totals('Import journal', values);
    }
    case 'trends': {
      const { readHistory, series } = await import('./trends.mjs');
      const data = await readHistory(signal, request);
      if (!data?.rows) return null;
      const values = {};
      for (const [metric, label] of [['jobs', 'New jobs'], ['staged', 'Staged'], ['client_imported_jobs', 'Imported']]) {
        const { total } = series(data, 30, metric);
        if (total !== null) values[label] = Number(total);
      }
      return Object.keys(values).length ? totals('Recorded events · last 30 days', values) : null;
    }
    case 'reliability': {
      const { readReliability } = await import('./reliability.mjs');
      const data = await readReliability(signal, request);
      if (!data?.totals || data.degraded || data.truncated) return null;
      const { attempts, failedStart, interrupted, served } = data.totals;
      return totals('Recorded torrent plays · last 30 days', {
        Attempts: attempts, 'Failed starts': failedStart, Interrupted: interrupted, Served: served,
      });
    }
    case 'movies-tv': case 'tv': {
      const { readLibrary } = await import('./movies-tv.mjs');
      const data = await readLibrary(id === 'tv' ? 'tv' : 'movies', signal, request);
      if (!data?.items) return null;
      const label = id === 'tv' ? 'TV scan' : 'Movie scan';
      return totals(label + (data.truncated ? ' · partial' : ''), {
        'Rows returned': data.items.length, Linked: data.items.filter(item => item.linked === true).length,
        Unlinked: data.items.filter(item => item.linked === false).length,
        'Link unknown': data.items.filter(item => item.linked === null).length,
      });
    }
    case 'service-health': {
      const results = await checkServices(signal, () => {}, request);
      const online = results.filter(row => row.status === 'Online').length;
      const off = results.filter(row => row.status === 'Not configured').length;
      return totals('Service checks', { Online: online, 'Not configured': off, Unavailable: results.length - online - off });
    }
    default:
      return null;
  }
}

export async function readShare(id, signal, request = fetch) {
  if (signal.aborted) return null;
  try {
    const result = await collect(id, signal, request);
    return signal.aborted ? null : result;
  } catch {
    return null;
  }
}

function node(tag, text) {
  const item = document.createElement(tag);
  if (text) item.textContent = text;
  return item;
}

function display(panel, result, signal) {
  if (!result) {
    panel.replaceChildren(node('p', 'Totals unavailable. Refresh to try again.'));
    return;
  }
  const metrics = node('dl');
  for (const [name, value] of result.rows) {
    const card = node('div');
    card.append(node('dt', name), node('dd', value.toLocaleString()));
    metrics.append(card);
  }
  const copy = node('button', 'Copy summary');
  const status = node('span');
  status.setAttribute('role', 'status');
  const fallback = node('pre');
  fallback.hidden = true;
  fallback.tabIndex = 0;
  copy.onclick = async () => {
    try {
      await navigator.clipboard.writeText(result.summary);
      if (!signal.aborted) {
        status.textContent = 'Summary copied.';
        fallback.hidden = true;
      }
    } catch {
      if (signal.aborted) return;
      status.textContent = 'Select and copy the summary below.';
      fallback.textContent = result.summary;
      fallback.hidden = false;
      fallback.focus();
      window.getSelection()?.selectAllChildren(fallback);
    }
  };
  panel.replaceChildren(node('h2', result.label), node('p', 'Received ' + new Date().toLocaleTimeString()),
    metrics, copy, status, fallback);
}

async function render(container, { signal, sharedView }) {
  const panel = node('section');
  panel.className = 'share-summary';
  const note = node('p', 'Only totals are shown. Screen sharing mode does not broadcast your screen.');
  note.className = 'muted';
  container.append(panel, note);
  const library = sharedView === 'movies-tv';
  let type = sharedView;
  const toggle = node('button', 'Show TV totals');
  if (library) {
    container.prepend(toggle);
    toggle.onclick = () => {
      type = type === 'tv' ? 'movies-tv' : 'tv';
      toggle.textContent = type === 'tv' ? 'Show movie totals' : 'Show TV totals';
      load();
    };
  }
  async function load() {
    toggle.disabled = true;
    panel.replaceChildren(node('p', 'Reading totals…'));
    const result = await readShare(type, signal);
    if (signal.aborted) return;
    display(panel, result, signal);
    toggle.disabled = false;
    return result ? 'Totals received.' : 'Totals unavailable.';
  }
  return load();
}
