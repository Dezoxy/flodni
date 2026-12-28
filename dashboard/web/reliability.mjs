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

function addCounts(total, counts) {
  for (const key of fields) total[key] = total[key] === undefined ? counts[key] : total[key] + counts[key];
}

function level(counts) {
  if (counts.failedStart || counts.interrupted) return 'failure';
  if (counts.recovered || counts.stalled) return 'warning';
  return counts.served ? 'served' : 'short';
}

const phases = { early: 'Early', playback: 'During playback', after_seek: 'After seek', unknown: 'Phase unknown' };

function timedIncident(timing, incident) {
  if (timing === null) return true;
  if (!Array.isArray(timing) || timing.length !== 4) return false;
  const [first, last, phase, recovery] = timing;
  return incident[3] > 0 && millis(first) && millis(last) && first <= last &&
    (incident[3] > 1 || first === last) && typeof phase === 'string' && Object.hasOwn(phases, phase) &&
    (phase === 'after_seek' || (phase === 'early' ? first <= 15000 : first >= 15000)) &&
    (recovery === null || (incident[2] === 'served' && millis(recovery)));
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
  const releases = new Map(), remaining = new Map(), days = new Map();
  const totals = {};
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
    // Keep the daily evidence independent of the bounded incident list.
    remaining.set(previous, counts);
    const bucket = days.get(day) ?? { day, releases: [] };
    bucket.releases.push(release);
    addCounts(bucket, counts);
    days.set(day, bucket);
    const total = releases.get(release) ?? { release, days: 0 };
    total.days++;
    total.last = day;
    addCounts(total, counts);
    releases.set(release, total);
    addCounts(totals, counts);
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
  // Join by position before reversing or filtering, even for equal minutes.
  const timing = body.playback_failure_timing;
  if (timing?.schema === 1 && Object.keys(timing).length === 2 && Array.isArray(timing.incidents) &&
      timing.incidents.length === incidents.length && timing.incidents.every((t, i) => timedIncident(t, incidents[i]))) {
    timing.incidents.forEach((t, i) => { if (t) incidents[i].push([...t]); });
  }
  const calendar = Array.from({ length: 30 }, (_, i) => {
    const day = date(start + i * dayMs);
    const bucket = days.get(day);
    return bucket ? { ...bucket, level: level(bucket) } : { day, level: 'gap' };
  });
  return { today: h.today, start, days: days.size, observed: new Set(days.keys()), calendar,
    totals: days.size ? totals : null, degraded: h.degraded, truncated: h.truncated,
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

const levels = {
  failure: ['!', 'Failed start or interruption'],
  warning: ['~', 'Stall or recovery'],
  served: ['✓', 'Served without a recorded issue'],
  short: ['·', 'Short only'],
  gap: ['–', 'No observations'],
};

function outcomesSummary(totals) {
  const list = el('dl', 'rel-totals');
  for (const [label, value, tone] of [
    ['Attempts', number(totals.attempts)], ['Served', number(totals.served), 'served'],
    ['Short', number(totals.short)], ['Failed starts', number(totals.failedStart), totals.failedStart && 'failure'],
    ['Interrupted', number(totals.interrupted), totals.interrupted && 'failure'],
    ['Stalled / eligible', share(totals.stalled, totals.eligible), totals.stalled && 'warning'],
  ]) {
    const item = el('div');
    if (tone) item.dataset.level = tone;
    item.append(el('dt', '', label), el('dd', '', value));
    list.append(item);
  }
  return list;
}

const utcLabel = (day, today) => day + ' UTC' + (day === today ? ' · Partial day' : '');

function heatmap(data, investigate) {
  const coverage = el('div', 'rel-coverage');
  const heading = el('div', 'rel-coverage-head');
  heading.append(el('strong', '', data.days + ' of 30 days observed'),
    el('span', 'muted', (30 - data.days) + ' without observations · Today is partial'));
  const strip = el('div', 'rel-days');
  strip.setAttribute('role', 'group');
  strip.setAttribute('aria-label', 'Observed UTC dates include ' + [...data.observed].join(', '));
  const detail = el('div', 'rel-day-detail');
  const facts = el('div', 'rel-day-facts');
  facts.setAttribute('role', 'status');
  const action = el('button', 'rel-investigate', 'Investigate this day');
  action.type = 'button';
  action.setAttribute('aria-controls', 'rel-incidents');
  action.setAttribute('aria-describedby', 'rel-selected-date');
  detail.append(facts, action);
  const legend = el('div', 'rel-legend');
  for (const [key, [symbol, label]] of Object.entries(levels)) {
    const entry = el('span');
    entry.dataset.level = key;
    entry.append(el('b', '', symbol), ' ' + label);
    legend.append(entry);
  }
  function select(index, focus) {
    const record = data.calendar[index];
    const label = levels[record.level][1];
    const day = el('strong', '', utcLabel(record.day, data.today));
    day.id = 'rel-selected-date';
    detail.dataset.level = record.level;
    facts.replaceChildren(day, el('span', 'rel-signal', label));
    action.hidden = record.level === 'gap';
    action.onclick = action.hidden ? null : () => investigate(record.day);
    if (record.level === 'gap') {
      facts.append(el('span', 'muted', 'No attempt count is available for this date.'));
    } else {
      const stalled = record.eligible ? share(record.stalled, record.eligible) + ' eligible plays stalled' :
        'No stall-eligible plays';
      facts.append(el('span', 'muted', record.releases.join(' · ')),
        el('span', 'rel-day-counts', [number(record.attempts) + (record.attempts === 1 ? ' attempt' : ' attempts'),
          number(record.served) + ' served', number(record.recovered) + ' recovered', number(record.short) + ' short',
          number(record.failedStart) + (record.failedStart === 1 ? ' failed start' : ' failed starts'),
          number(record.interrupted) + ' interrupted', stalled].join(' · ')));
    }
    for (const [i, button] of Array.from(strip.children).entries()) {
      button.setAttribute('aria-pressed', i === index);
      button.tabIndex = i === index ? 0 : -1;
    }
    if (focus) strip.children[index].focus();
  }
  for (const [i, record] of data.calendar.entries()) {
    const button = el('button');
    button.type = 'button';
    button.dataset.level = record.level;
    const [symbol, label] = levels[record.level];
    button.title = record.day + ' UTC · ' + label;
    button.setAttribute('aria-label', button.title);
    button.append(el('span', '', record.day.slice(-2)), el('b', '', symbol));
    button.onclick = () => select(i, false);
    button.onkeydown = event => {
      let next;
      switch (event.key) {
        case 'Home': next = 0; break;
        case 'End': next = 29; break;
        case 'ArrowLeft': case 'ArrowUp': next = Math.max(0, i - 1); break;
        case 'ArrowRight': case 'ArrowDown': next = Math.min(29, i + 1); break;
        default: return;
      }
      event.preventDefault();
      select(next, true);
    };
    strip.append(button);
  }
  select(data.calendar.findLastIndex(record => record.level !== 'gap'), false);
  coverage.append(heading, strip, legend, detail);
  return coverage;
}

function summary(data, investigate) {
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
  panel.append(outcomesSummary(data.totals), heatmap(data, investigate),
    note('Daily counts include all retained releases for this date. ' +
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
      if (typeof value === 'string') cell.textContent = value;
      else cell.append(value);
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

function incidentOutcome(outcome, reads) {
  const failed = outcome === 'failed_start' || outcome === 'interrupted';
  const label = outcome === 'served' && reads ? 'Served · Recovered' : outcomes[outcome];
  const signal = el('span', 'rel-signal', label);
  signal.dataset.level = failed ? 'failure' : 'warning';
  return signal;
}

export function retainedIncidents(incidents, day = '', release = '') {
  return incidents.filter(([minute, version]) =>
    (!day || minute.slice(0, 10) === day) && (!release || version === release));
}

function failureTiming(timing, reads) {
  if (!timing) return reads ? 'Unavailable' : '—';
  const [first, last, phase, recovery] = timing;
  const cell = el('div', 'rel-timing');
  cell.append(el('strong', '', phases[phase]),
    el('span', '', (reads > 1 ? 'First ' : 'At ') + duration(BigInt(first))));
  if (reads > 1) cell.append(el('span', '', 'Last ' + duration(BigInt(last))));
  cell.append(el('span', 'muted', recovery === null ? 'Recovery unknown' : 'Recovery ' + duration(BigInt(recovery))));
  return cell;
}

function recent(data) {
  // The committed date stays independent of the heatmap's moving selection.
  let day = '';
  const controls = el('div', 'rel-controls');
  const scope = el('div', 'rel-day-filter');
  const label = el('strong');
  label.id = 'rel-incident-date';
  const clear = el('button', '', 'Clear day');
  clear.type = 'button';
  scope.append(label, clear);
  const filter = el('select', 'rel-filter');
  filter.setAttribute('aria-label', 'Incident release');
  filter.add(new Option('All releases', ''));
  for (const { release } of data.releases) filter.add(new Option(release, release));
  controls.append(scope, filter);
  const panel = section('Recent incidents', 'rel-incidents', controls);
  panel.id = 'rel-incidents';
  const heading = panel.querySelector('h2');
  heading.tabIndex = -1;
  heading.setAttribute('aria-describedby', label.id);
  const content = el('div');
  const status = el('p', 'rel-note muted');
  status.setAttribute('role', 'status');
  function display() {
    const rows = retainedIncidents(data.incidents, day, filter.value);
    scope.hidden = !day;
    label.textContent = day ? utcLabel(day, data.today) : '';
    const summary = rows.length ? 'Showing ' + rows.length + ' of ' + data.incidents.length +
      ' retained incidents, newest first.' : 'No retained incidents for this selection.';
    status.textContent = summary + (data.truncated || data.degraded ? ' History may be incomplete.' : '');
    content.replaceChildren();
    if (rows.length) content.append(table('Anonymous incidents',
      ['Minute (UTC)', 'Release', 'Outcome', 'Failed reads', 'Stalls', 'Stall time', 'Failure timing'],
      rows.map(([minute, release, outcome, reads, stalls, ms, timing]) =>
        [minute.slice(0, 16).replace('T', ' '), release, incidentOutcome(outcome, reads), number(reads),
          stalls === null ? 'Ineligible' : number(stalls), ms === null ? '—' : duration(BigInt(ms)), failureTiming(timing, reads)])));
  }
  function investigate(selected) {
    day = selected;
    display();
    panel.scrollIntoView({ block: 'start' });
    heading.focus({ preventScroll: true });
  }
  clear.onclick = () => {
    day = '';
    display();
    filter.focus();
  };
  filter.onchange = display;
  panel.append(status, content,
    note('Failure times start at open. Recovery measures progress after the last failure. ' +
      'Core retains up to 32 examples. An empty list cannot rule out issues. Served plays can include failed reads or stalls.'));
  display();
  return { panel, investigate };
}

async function render(container, { signal }) {
  if (signal.aborted) return;
  container.classList.add('rel-view');
  container.replaceChildren(note('Checking Core history…'));
  const data = await readReliability(signal);
  if (!data || signal.aborted) return;
  const incidents = data.days ? recent(data) : null;
  container.replaceChildren(summary(data, incidents?.investigate));
  if (incidents) container.append(comparison(data.releases), incidents.panel);
  return data.error || 'Reliability refreshed. ' + data.days + ' of 30 days observed.';
}
