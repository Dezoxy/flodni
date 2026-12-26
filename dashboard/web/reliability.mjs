export const view = { id: 'reliability', title: 'Reliability', group: 'Monitor', icon: 'reliability', render };

const outcomes = { failed_start: 'Failed start', interrupted: 'Interrupted', served: 'Served', short: 'Short' };
const fields = ['attempts', 'failedStart', 'interrupted', 'served', 'short', 'recovered',
  'eligible', 'stalled', 'failedReads', 'stalls', 'stallMs'];
const unavailable = () => ({ error: 'Playback history unavailable. Check the Core version and history settings.' });
const count = n => Number.isInteger(n) && n >= 0 && n <= 4294967295;
const millis = n => Number.isSafeInteger(n) && n >= 0;
const dayMs = 86400000;

function midnight(day) {
  if (typeof day !== 'string' || !/^\d{4}-\d\d-\d\d$/.test(day) || day.startsWith('0000')) return NaN;
  const time = Date.parse(day + 'T00:00:00Z');
  return Number.isFinite(time) && new Date(time).toISOString().startsWith(day) ? time : NaN;
}

function validCounts({ attempts, failedStart, interrupted, served, short, recovered, eligible,
  stalled, failedReads, stalls, stallMs }) {
  const failures = failedStart + interrupted + recovered;
  return attempts > 0 && attempts === failedStart + interrupted + served + short && recovered <= served &&
    failures <= failedReads && Boolean(failures) === Boolean(failedReads) && eligible <= attempts &&
    stalled <= eligible && stalled <= stalls && Boolean(stalled) === Boolean(stalls) && (stalls > 0 || !stallMs);
}

function dailyCounts(values) {
  if (!values.slice(0, -1).every(count) || !millis(values.at(-1))) return;
  const counts = Object.fromEntries(fields.map((key, i) => [key, key === 'stallMs' ? BigInt(values[i]) : values[i]]));
  if (validCounts(counts)) return counts;
}

// Identical incidents are possible. Check each against what remains in its
// day and release, without treating the bounded list as a complete history.
function takeIncident(remaining, row) {
  if (!Array.isArray(row) || row.length !== 6) return false;
  const [minute, release, outcome, reads, stalls, ms] = row;
  if (typeof minute !== 'string' || !/^\d{4}-\d\d-\d\dT(?:[01]\d|2[0-3]):[0-5]\dZ$/.test(minute) ||
      typeof release !== 'string' || typeof outcome !== 'string' || !Object.hasOwn(outcomes, outcome) ||
      !count(reads) || (stalls === null ? ms !== null : !count(stalls) || !millis(ms)) ||
      (!stalls && (ms || !reads)) || (outcome === 'short' && reads) ||
      (outcome !== 'served' && outcome !== 'short' && !reads)) return false;
  const r = remaining.get(minute.slice(0, 10) + release);
  if (!r) return false;
  r.attempts--;
  r[outcome === 'failed_start' ? 'failedStart' : outcome]--;
  if (outcome === 'served' && reads) r.recovered--;
  r.failedReads -= reads;
  if (stalls !== null) {
    r.eligible--;
    if (stalls) r.stalled--;
    r.stalls -= stalls;
    r.stallMs -= BigInt(ms);
  }
  return fields.every(key => r[key] >= 0);
}

export function reliability(body) {
  if (body?.sessions_visible === false) return { error: 'Session visibility is restricted. History is hidden.' };
  const h = body?.playback_history;
  if (body?.sessions_visible !== true || h?.schema !== 1 || Object.keys(h).length !== 6 ||
      typeof h.degraded !== 'boolean' || typeof h.truncated !== 'boolean' || !Number.isFinite(midnight(h.today)) ||
      !Array.isArray(h.daily) || h.daily.length > 40 || !Array.isArray(h.incidents) || h.incidents.length > 32) {
    return unavailable();
  }
  const start = midnight(h.today) - 29 * dayMs;
  const releases = new Map(), remaining = new Map(), observed = new Set();
  let previous = '';
  for (const row of h.daily) {
    if (!Array.isArray(row) || row.length !== 13) return unavailable();
    const [day, release, ...values] = row;
    const counts = dailyCounts(values);
    if (!counts || !(midnight(day) >= start) || day > h.today || typeof release !== 'string' ||
        !/^(?:dev|v\d{4}\.(?:[1-9]|1[0-2])\.(?:0|[1-9]\d{0,9}))$/.test(release) || day + release <= previous) {
      return unavailable();
    }
    previous = day + release;
    observed.add(day);
    remaining.set(previous, counts);
    const total = releases.get(release);
    if (!total) releases.set(release, { release, days: 1, last: day, ...counts });
    else {
      total.days++;
      total.last = day;
      for (const key of fields) total[key] += counts[key];
    }
  }
  const incidents = [];
  previous = '';
  for (const row of h.incidents) {
    if (!takeIncident(remaining, row) || row[0] < previous) return unavailable();
    previous = row[0];
    incidents.push([...row]);
  }
  for (const rest of remaining.values()) {
    if (fields.some(key => rest[key]) && !validCounts(rest)) return unavailable();
    if (!h.truncated && !h.degraded && (rest.failedReads || rest.stalls)) return unavailable();
  }
  return { today: h.today, start, days: observed.size, observed, degraded: h.degraded, truncated: h.truncated,
    releases: [...releases.values()].sort((a, b) => b.last.localeCompare(a.last)), incidents: incidents.reverse() };
}

export async function readReliability(signal, request = fetch) {
  if (signal.aborted) return null;
  try {
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (signal.aborted) return null;
    if (response.status === 401) return { error: 'Sign in again to check Core.' };
    if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
    if (response.status === 404) return { error: 'Core disabled. Check Dashboard settings.' };
    if (response.ok) {
      const body = await response.json();
      return signal.aborted ? null : reliability(body);
    }
  } catch (error) {
    if (signal.aborted) return null;
    if (error?.name === 'TimeoutError') return { error: 'Core timed out. Refresh to try again.' };
    if (error?.name === 'SyntaxError') return unavailable();
  }
  return { error: 'Core unavailable. Check the connection.' };
}

export function duration(ms) {
  if (ms < 1000n) return ms + ' ms';
  if (ms < 60000n) return Number(ms) / 1000 + ' s';
  if (ms < 3600000n) return ms / 60000n + ' min ' + ms / 1000n % 60n + ' s';
  return (ms / 3600000n).toLocaleString() + ' h ' + ms / 60000n % 60n + ' min';
}

function el(tag, cls = '', text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

function section(title, cls, aside) {
  const panel = el('section', 'panel ' + cls);
  const header = el('header', 'panel-head');
  header.append(el('h2', '', title));
  if (aside) header.append(aside);
  panel.append(header);
  return panel;
}

const note = text => el('p', 'rel-note muted', text);
const number = n => n.toLocaleString();
const share = (n, denominator) => denominator ? number(n) + ' of ' + number(denominator) : '—';
const date = ms => new Date(ms).toISOString().slice(0, 10);

function summary(data) {
  const range = data.error ? null : el('span', 'muted', date(data.start) + ' – ' + data.today + ' UTC');
  const panel = section('Confirmed torrent plays', 'rel-summary', range);
  if (data.error) {
    panel.append(note(data.error));
    return panel;
  }
  if (data.degraded) panel.append(el('p', 'rel-warning', 'History degraded. Results kept in memory may be lost on restart.'));
  if (data.truncated) panel.append(el('p', 'rel-warning', 'History truncated. Some days or incidents may be missing.'));
  if (!data.days) {
    panel.append(note('No confirmed torrent plays recorded in these 30 UTC days.'));
    return panel;
  }
  const coverage = el('div', 'rel-coverage');
  coverage.append(el('strong', '', data.days + ' of 30 days observed'));
  const strip = el('div', 'rel-days');
  strip.setAttribute('role', 'img');
  strip.setAttribute('aria-label', 'Observed UTC dates include ' + [...data.observed].join(', '));
  for (let i = 0; i < 30; i++) {
    const day = date(data.start + i * dayMs);
    const seen = data.observed.has(day);
    const mark = el('span', seen ? 'rel-seen' : '');
    mark.title = day + (seen ? ' · Observed' : ' · No observations');
    strip.append(mark);
  }
  coverage.append(strip);
  panel.append(coverage, note('Filled days have observations. Gaps are unknown. Today is partial. ' +
    'Core records finished attempts and cannot verify what reached the player.'));
  return panel;
}

function table(label, columns, rows, cls = '') {
  const grid = el('table', 'rel-table ' + cls);
  grid.setAttribute('aria-label', label);
  const head = grid.createTHead().insertRow();
  for (const column of columns) {
    const th = el('th', '', column);
    th.scope = 'col';
    head.append(th);
  }
  const body = grid.createTBody();
  for (const [title, ...values] of rows) {
    const row = body.insertRow();
    const th = el('th', '', title);
    th.scope = 'row';
    row.append(th);
    values.forEach((value, i) => {
      const cell = row.insertCell();
      cell.dataset.label = columns[i + 1];
      cell.textContent = value;
    });
  }
  return grid;
}

function comparison(releases) {
  const panel = section('Core releases', 'rel-comparison', el('span', 'muted', 'Most recently observed first'));
  panel.append(table('Outcomes by Core release',
    ['Release', 'Days', 'Attempts', 'Failed starts', 'Interrupted', 'Served', 'Short', 'Recovered', 'Stalled'],
    releases.map(r => [r.release, number(r.days), number(r.attempts), number(r.failedStart), number(r.interrupted),
      number(r.served), number(r.short), share(r.recovered, r.served), share(r.stalled, r.eligible)]), 'rel-releases'),
    note('Recovered counts served attempts with failed reads. Stalled counts plays with stalls among eligible attempts. ' +
      'A dash means no eligible observations.'));
  const details = el('details', 'rel-counts');
  details.append(el('summary', '', 'Read counts and stall time'), table('Read measurements by Core release',
    ['Release', 'Last seen (UTC)', 'Failed reads', 'Eligible plays', 'Stalls', 'Stall time'],
    releases.map(r => [r.release, r.last, number(r.failedReads), number(r.eligible),
      r.eligible ? number(r.stalls) : '—', r.eligible ? duration(r.stallMs) : '—'])));
  panel.append(details);
  return panel;
}

function recent(data) {
  const filter = el('select', 'rel-filter');
  filter.setAttribute('aria-label', 'Incident release');
  filter.add(new Option('All releases', ''));
  for (const { release } of data.releases) filter.add(new Option(release, release));
  const panel = section('Recent incidents', 'rel-incidents', filter);
  const content = el('div');
  const status = el('p', 'rel-note muted');
  status.setAttribute('role', 'status');
  function display() {
    const rows = data.incidents.filter(row => !filter.value || row[1] === filter.value);
    status.textContent = rows.length ? 'Showing ' + rows.length + ' of ' + data.incidents.length +
      ' retained incidents. Newest first. A failed read or stall can occur during a served attempt.' :
      'No retained incidents for this selection.';
    content.replaceChildren();
    if (rows.length) content.append(table('Anonymous incidents',
      ['Minute (UTC)', 'Release', 'Outcome', 'Failed reads', 'Stalls', 'Stall time'],
      rows.map(([minute, release, outcome, reads, stalls, ms]) =>
        [minute.slice(0, 16).replace('T', ' '), release, outcomes[outcome], number(reads),
          stalls === null ? 'Ineligible' : number(stalls), ms === null ? '—' : duration(BigInt(ms))])));
  }
  filter.onchange = display;
  panel.append(status, content);
  display();
  return panel;
}

async function render(container, { signal }) {
  if (signal.aborted) return;
  container.classList.add('rel-view');
  container.replaceChildren(note('Checking Core history…'));
  const data = await readReliability(signal);
  if (!data || signal.aborted) return;
  container.replaceChildren(summary(data));
  if (data.days) container.append(comparison(data.releases), recent(data));
  return data.error || 'Reliability refreshed. ' + data.days + ' of 30 days observed.';
}
