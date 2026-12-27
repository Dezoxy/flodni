export const view = { id: 'trends', title: 'Import trends', group: 'Monitor', icon: 'trends', render };

export const groups = {
  Jobs: {
    jobs: 'New jobs', retries: 'Retries', client_imported_jobs: 'Confirmed imports',
    client_failed_jobs: 'Failed jobs', client_mixed_jobs: 'Mixed results',
    client_partial_jobs: 'Partial results', client_unknown_jobs: 'Unknown results',
    client_unavailable_jobs: 'Checks unavailable', client_overflow_jobs: 'Queue overflow',
  },
  Stages: {
    staged: 'Staged', interrupted: 'Interrupted', failed: 'Torrent failures',
    held: 'Usenet holds', rejected: 'NZB rejections', posts: 'Submissions', items: 'Submitted items',
    deduplicated_posts: 'Duplicate submissions', deduplicated_items: 'Duplicate items',
    saturated: 'Capacity refusals', admission_failed: 'Admission errors',
  },
  Rows: { client_imported_rows: 'Imported rows', client_grabbed_rows: 'Grabbed rows', client_failed_rows: 'Failed rows' },
};

const notes = {
  Jobs: 'New jobs include retries. Final checks run after removal. Confirmed imports require every target.',
  Stages: 'Staging prepares links. Only client history can confirm an import. One job can have several events.',
  Rows: 'A single job can produce several episode rows. These counts cannot establish how many jobs imported.',
};
const sources = {
  'sonarr-torrent': 'Sonarr · Torrent', 'sonarr-usenet': 'Sonarr · Usenet',
  'radarr-torrent': 'Radarr · Torrent', 'radarr-usenet': 'Radarr · Usenet',
};
const columns = { all: 'All sources', ...sources };
const events = new Set(Object.values(groups).flatMap(group => Object.keys(group)));
const dayMS = 86400000;
const invalid = () => ({ error: 'Invalid Bridge history. Check the Dashboard version.' });

function midnight(day) {
  if (typeof day !== 'string' || !/^\d{4}-\d\d-\d\d$/.test(day)) return NaN;
  const time = Date.parse(day + 'T00:00:00Z');
  return Number.isFinite(time) && new Date(time).toISOString().startsWith(day) ? time : NaN;
}

export function historyData(body) {
  if (!body || typeof body !== 'object' || Array.isArray(body)) return invalid();
  const history = body.history;
  if (history === undefined && Array.isArray(body.jobs)) {
    return { error: 'History is not available. Check the Bridge version and counter store.' };
  }
  if (history?.status === 'busy') return { error: 'History is busy. Refresh to try again.' };
  if (history?.status === 'degraded') return { error: 'History is degraded. Check the Bridge counter store.' };
  const today = midnight(history?.today);
  if (!Number.isFinite(today) || history.status !== 'ok' || !Array.isArray(history.rows) ||
      history.rows.length > 120) return invalid();
  const rows = new Map();
  for (const row of history.rows) {
    const time = midnight(row?.day);
    if (!Number.isFinite(time) || time > today || time < today - 29 * dayMS ||
        !['sonarr', 'radarr'].includes(row.app) || !['torrent', 'usenet'].includes(row.protocol) ||
        !row.counts || typeof row.counts !== 'object' || Array.isArray(row.counts)) return invalid();
    const key = row.day + '/' + row.app + '-' + row.protocol;
    if (rows.has(key) || !Object.keys(row.counts).length) return invalid();
    const counts = {};
    for (const [event, n] of Object.entries(row.counts)) {
      if (!events.has(event) || !Number.isSafeInteger(n) || n <= 0 ||
          (row.protocol === 'torrent' && ['held', 'rejected'].includes(event)) ||
          (row.protocol === 'usenet' && event === 'failed')) return invalid();
      counts[event] = n;
    }
    rows.set(key, counts);
  }
  return { today, rows };
}

// An absent count means no recorded observation. It cannot establish
// continuous coverage. Summing individually safe integers can exceed 2^53.
export function series(data, span, metric, source = 'all') {
  const keys = source === 'all' ? Object.keys(sources) : [source];
  let total = null;
  const days = Array.from({ length: span }, (_, i) => {
    const day = new Date(data.today - (span - 1 - i) * dayMS).toISOString().slice(0, 10);
    let count = null;
    for (const key of keys) {
      const n = data.rows.get(day + '/' + key)?.[metric];
      if (n !== undefined) count = (count ?? 0n) + BigInt(n);
    }
    if (count !== null) total = (total ?? 0n) + count;
    return { day, count };
  });
  return { total, days };
}

// These events can describe different jobs, including checks for earlier stages.
export function comparison(data, span, source) {
  const stages = series(data, span, 'staged', source);
  const checks = series(data, span, 'client_imported_jobs', source);
  const days = stages.days.map(({ day, count }, i) => ({ day, staged: count, confirmed: checks.days[i].count }));
  return { days, staged: stages.total, confirmed: checks.total };
}

export function sourceTotals(data, span, metric) {
  return Object.fromEntries(Object.keys(columns).map(key => [key, series(data, span, metric, key).total]));
}

export async function readHistory(signal, request = fetch) {
  if (signal.aborted) return null;
  try {
    const response = await request('/api/bridge', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 401) return { error: 'Sign in again to check Bridge.' };
    if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
    if (response.status === 404) return { error: 'Bridge disabled. Check Dashboard settings.' };
    if (response.ok) return historyData(await response.json());
  } catch (error) {
    if (signal.aborted) return null;
    if (error?.name === 'TimeoutError') return { error: 'Bridge timed out. Refresh to try again.' };
    if (error?.name === 'SyntaxError') return invalid();
  }
  return { error: 'Bridge unavailable. Check the connection.' };
}

const format = count => count === null ? '—' : count.toLocaleString();
const shortDate = new Intl.DateTimeFormat('en-GB', { day: 'numeric', month: 'short', timeZone: 'UTC' });

function el(tag, cls = '', text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

function bar(value, max, horizontal = false) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 100 100');
  svg.setAttribute('preserveAspectRatio', 'none');
  svg.setAttribute('aria-hidden', 'true');
  if (value !== null) {
    const pct = 100 * Number(value) / Number(max);
    const rect = document.createElementNS(ns, 'rect');
    rect.setAttribute('width', horizontal ? pct : 100);
    rect.setAttribute('height', horizontal ? 100 : pct);
    rect.setAttribute('y', horizontal ? 0 : 100 - pct);
    svg.append(rect);
  }
  return svg;
}

function compareChart(container, { days, staged, confirmed }) {
  const peak = days.reduce((max, row) => [row.staged, row.confirmed].reduce((n, value) =>
    value > n ? value : n, max), 0n);
  const totals = el('dl', 'tr-pair-totals');
  for (const [label, count] of [['Staging events', staged], ['Confirmed imports', confirmed]]) {
    const pair = el('div');
    pair.append(el('dt', '', label), el('dd', '', format(count)));
    totals.append(pair);
  }
  const note = el('p', 'muted', 'Staging prepares links. Client checks confirm every target after removal, ' +
    'sometimes on a later day. These counts can describe different jobs. A dash means no recorded event.');
  if (!peak) {
    container.replaceChildren(totals, el('p', 'tr-empty muted', 'No staging or final import observations for this selection.'), note);
    return;
  }
  const strip = el('div', 'tr-pairs');
  strip.setAttribute('role', 'group');
  strip.setAttribute('aria-label', 'Staging events and confirmed imports by UTC date');
  const inspection = el('div', 'tr-inspect');
  inspection.setAttribute('role', 'status');
  const chart = el('div', 'tr-compare-chart');
  const axis = el('div', 'tr-axis');
  axis.setAttribute('aria-hidden', 'true');
  axis.append(el('span', '', format(peak)), el('span', '', '0'));
  function choose(i, focus) {
    const row = days[i];
    for (const [j, button] of Array.from(strip.children).entries()) {
      button.setAttribute('aria-pressed', i === j);
      button.tabIndex = i === j ? 0 : -1;
    }
    inspection.replaceChildren(el('strong', '', row.day + ' UTC' + (i === days.length - 1 ? ' · Partial' : '')),
      el('span', '', 'Staged · ' + format(row.staged)), el('span', '', 'Confirmed · ' + format(row.confirmed)));
    if (focus) strip.children[i].focus();
  }
  days.forEach((row, i) => {
    const button = el('button', 'tr-pair');
    button.type = 'button';
    const value = n => n === null ? 'unobserved' : format(n);
    button.setAttribute('aria-label', row.day + ' UTC · Staged ' + value(row.staged) + ' · Confirmed ' + value(row.confirmed));
    const bars = el('span', 'tr-twin');
    for (const n of [row.staged, row.confirmed]) {
      bars.append(n === null ? el('span', 'tr-unobserved', '–') : bar(n, peak));
    }
    button.append(bars, el('span', 'tr-day', days.length === 30 ? row.day.slice(-2) : shortDate.format(midnight(row.day))));
    button.onclick = () => choose(i, false);
    button.onkeydown = event => {
      let next;
      switch (event.key) {
        case 'Home': next = 0; break;
        case 'End': next = days.length - 1; break;
        case 'ArrowLeft': next = Math.max(0, i - 1); break;
        case 'ArrowRight': next = Math.min(days.length - 1, i + 1); break;
        default: return;
      }
      event.preventDefault();
      choose(next, true);
    };
    strip.append(button);
  });
  chart.append(axis, strip);
  choose(days.length - 1, false);
  container.replaceChildren(totals, chart, inspection, note);
  strip.scrollLeft = strip.scrollWidth;
}

function chart(container, days) {
  const peak = days.reduce((max, day) => day.count > max ? day.count : max, 0n);
  if (!peak) {
    container.replaceChildren(el('p', 'tr-empty muted', 'No observations recorded for this selection.'));
    return;
  }
  const graph = el('ol', 'tr-bars');
  graph.dataset.span = days.length;
  graph.dataset.peak = 'Peak ' + format(peak);
  graph.setAttribute('aria-label', 'Daily observations in UTC');
  for (const { day, count } of days) {
    const item = el('li');
    const date = shortDate.format(midnight(day));
    item.title = day + ' UTC · ' + (count === null ? 'No observations' : format(count));
    item.append(el('span', 'tr-value', format(count)), bar(count, peak), el('span', 'tr-date', date));
    graph.append(item);
  }
  const details = el('details', 'tr-days');
  details.append(el('summary', '', 'Daily values'));
  const list = el('dl');
  for (const { day, count } of days) {
    const pair = el('div');
    pair.append(el('dt', '', day), el('dd', '', format(count)));
    list.append(pair);
  }
  details.append(list);
  container.replaceChildren(graph, details);
}

function breakdown(container, data, span, group, source, metric) {
  const table = el('table', 'tr-table');
  table.setAttribute('aria-label', group + ' by source');
  const head = table.createTHead().insertRow();
  head.append(el('th', '', 'Recorded event'));
  for (const [key, title] of Object.entries(columns)) {
    const th = el('th', key === source ? 'tr-selected' : '', title);
    th.scope = 'col';
    head.append(th);
  }
  const rows = table.createTBody();
  for (const [event, title] of Object.entries(groups[group])) {
    const totals = sourceTotals(data, span, event);
    const row = rows.insertRow();
    const th = el('th', '', title);
    th.scope = 'row';
    row.append(th);
    if (event === metric) row.className = 'tr-current';
    for (const [key, label] of Object.entries(columns)) {
      const cell = row.insertCell();
      cell.append(el('span', 'tr-label', label), el('span', '', format(totals[key])));
      if (key === source) cell.className = 'tr-selected';
    }
  }
  container.replaceChildren(table);
}

function choices(label, options, selected, change) {
  const group = el('div', 'tr-choices');
  group.setAttribute('role', 'group');
  group.setAttribute('aria-label', label);
  for (const [key, name] of Object.entries(options)) {
    const button = el('button', '', name);
    button.type = 'button';
    button.setAttribute('aria-pressed', key === selected);
    button.onclick = () => {
      for (const other of group.children) other.setAttribute('aria-pressed', other === button);
      change(key);
    };
    group.append(button);
  }
  return group;
}

function panel(title, control) {
  const node = el('section', 'panel');
  const header = el('header', 'panel-head');
  header.append(el('h2', '', title));
  if (control) header.append(control);
  const body = el('div', 'tr-body');
  node.append(header, body);
  return { node, body };
}

async function render(container, { signal }) {
  container.replaceChildren(el('p', 'panel tr-note muted', 'Checking Bridge history…'));
  const data = await readHistory(signal);
  if (signal.aborted) return;
  if (data.error) {
    container.replaceChildren(el('p', 'panel issue', data.error));
    return data.error;
  }
  let span = 7, group = 'Jobs', metric = 'jobs', source = 'all';
  const controls = el('div', 'tr-controls');
  const range = el('span', 'muted');
  const selector = el('select', 'tr-select');
  selector.setAttribute('aria-label', 'Recorded event');
  selector.onchange = () => { metric = selector.value; display(); };
  function resetMetric() {
    selector.replaceChildren(...Object.entries(groups[group]).map(([key, title]) => new Option(title, key)));
    metric = selector.value;
  }
  resetMetric();
  const sourceSelect = el('select', 'tr-select');
  sourceSelect.setAttribute('aria-label', 'Source for both charts');
  sourceSelect.append(...Object.entries(columns).map(([key, title]) => new Option(title, key)));
  sourceSelect.onchange = () => { source = sourceSelect.value; display(); };
  const comparisonPanel = panel('Staging and confirmed imports', sourceSelect);
  comparisonPanel.node.classList.add('tr-comparison');
  const eventGroup = choices('Event group', { Jobs: 'Jobs', Stages: 'Stages', Rows: 'Rows' }, group, key => {
    group = key;
    resetMetric();
    display();
  });
  controls.append(range, choices('UTC days', { 1: 'Today', 7: '7 days', 30: '30 days' }, String(span), key => {
    span = Number(key);
    display();
  }));
  const main = el('div', 'tr-main');
  const plot = panel('Daily trend', selector);
  plot.node.firstChild.insertBefore(eventGroup, selector);
  const headline = el('div', 'tr-total');
  headline.setAttribute('role', 'status');
  const drawing = el('div', 'tr-drawing');
  plot.body.append(headline, drawing);
  const filter = panel('By source');
  filter.body.setAttribute('role', 'group');
  filter.body.setAttribute('aria-label', 'Chart source');
  const buttons = new Map();
  for (const [key, name] of Object.entries(columns)) {
    const button = el('button', 'tr-source');
    button.type = 'button';
    button.onclick = () => { source = key; display(); };
    button.append(el('span', '', name), el('span', 'tr-number'));
    buttons.set(key, button);
    filter.body.append(button);
  }
  main.append(plot.node, filter.node);
  const table = el('div');
  const note = el('p', 'tr-note muted');
  const detail = el('details', 'panel tr-breakdown');
  plot.node.append(note);
  detail.append(el('summary', '', 'Breakdown'), table);
  function showBreakdown() {
    if (detail.open) breakdown(table, data, span, group, source, metric);
  }
  detail.ontoggle = showBreakdown;

  let previousSpan, previousSource;
  function display() {
    if (span !== previousSpan || source !== previousSource) {
      sourceSelect.value = source;
      compareChart(comparisonPanel.body, comparison(data, span, source));
      previousSpan = span;
      previousSource = source;
    }
    const totals = sourceTotals(data, span, metric);
    const { total, days } = series(data, span, metric, source);
    range.textContent = (span === 1 ? '' : shortDate.format(midnight(days[0].day)) + ' – ') +
      shortDate.format(data.today) + ' ' + new Date(data.today).getUTCFullYear() + ' UTC · Today so far';
    headline.replaceChildren(el('strong', '', format(total)), el('span', 'muted',
      groups[group][metric] + ' · ' + (sources[source] || 'All sources')));
    chart(drawing, days);
    for (const [key, button] of buttons) {
      const count = totals[key];
      button.setAttribute('aria-pressed', key === source);
      button.children[1].textContent = format(count);
      button.querySelector('svg')?.remove();
      button.append(bar(count, totals.all, true));
    }
    note.textContent = notes[group] + ' A dash means no observations. Restarts or disabled checks can leave gaps.';
    showBreakdown();
  }
  container.classList.add('tr-view');
  container.replaceChildren(controls, comparisonPanel.node, main, detail);
  display();
  return data.rows.size ? 'Import trends refreshed. Seven UTC days, including today so far.' :
    'No events recorded in the last 30 UTC days.';
}
