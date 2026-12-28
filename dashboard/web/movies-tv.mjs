export const view = { id: 'movies-tv', title: 'Movies and TV', group: 'Library', icon: 'movies-tv', render };

const links = { linked: 'Linked', unlinked: 'Unlinked', unknown: 'Link unknown' };
const policies = { normal: 'Normal', cold: 'Cold', unknown: 'Unknown' };
const windows = { complete: 'Both windows indexed', partial: 'Partial coverage', size_mismatch: 'Size mismatch', unknown: 'Coverage unknown' };
const readings = { warmed: 'Swarm delivery recorded', present: 'Windows previously present', failed: 'Failed attempt recorded', unknown: 'No record available' };
const ages = { under_day: 'Under 24 hours', older: '24 hours or older', unknown: 'Age unknown' };
const evidenceFilters = {
  complete: 'Both windows indexed', partial: 'Partial coverage', size_mismatch: 'Size mismatch',
  failed: 'Failed attempt', older: 'Age 24 h or older', unknown: 'No evidence',
};
const known = (labels, value) => typeof value === 'string' && Object.hasOwn(labels, value) ? value : 'unknown';
const count = n => Number.isSafeInteger(n) && n >= 0;
const encoder = new TextEncoder();
const invalid = () => ({ error: 'Invalid library response. Check the Dashboard and Core versions.' });
const fold = text => text.normalize('NFD').replace(/\p{M}/gu, '').toLowerCase();
const pageSize = 24;

// Apply Core's display restrictions again before indexing or displaying a label.
function safeTitle(value) {
  if (!value.trim() || value.length > 160 || encoder.encode(value).length > 160 ||
      !/^[\p{L}0-9 ()+'’-]+$/u.test(value) ||
      /[a-z0-9]{24}|[a-f0-9]{8}|\d{1,3}(?:[ -]+\d{1,3}){3}/i.test(value) ||
      /\b(?:https?|udp|magnet|tracker|announce|password|passkey|secret|token|api[ -]*key|bearer|tmdb|imdb|tvdb|tt\d{7,})\b/i.test(value)) {
    return 'Hidden title';
  }
  return value;
}

export function episodeTag({ season, episode }) {
  const part = (label, n) => n ? label + String(n).padStart(2, '0') : '';
  return part('S', season) + part('E', episode);
}

export function project(data) {
  if (!Array.isArray(data?.items) || data.items.length > 50000 || typeof data.truncated !== 'boolean') return invalid();
  const items = [];
  for (const row of data.items) {
    if (typeof row?.title !== 'string' || !count(row.size_bytes) || !count(row.season) || !count(row.episode) ||
        ![null, true, false].includes(row.linked) || typeof row.warm_policy !== 'string' ||
        !Object.hasOwn(policies, row.warm_policy)) return invalid();
    const title = safeTitle(row.title);
    const tag = episodeTag(row);
    const coverage = row.size_bytes ? known(windows, row.windows) : 'unknown';
    const readability = row.size_bytes && coverage !== 'size_mismatch' ? known(readings, row.readability) : 'unknown';
    const age = ['warmed', 'failed'].includes(readability) ? known(ages, row.read_age) : 'unknown';
    items.push({ title, tag, season: row.season, episode: row.episode, windows: coverage, readability, age, size: row.size_bytes, linked: row.linked, policy: row.warm_policy,
      search: fold(title + ' ' + tag) });
  }
  return { items, truncated: data.truncated };
}

export async function readLibrary(type, signal, request = fetch) {
  if (signal.aborted) return;
  if (type !== 'movies' && type !== 'tv') return invalid();
  try {
    const response = await request(type === 'movies' ? '/api/movies' : '/api/tv', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (signal.aborted) return;
    if (response.status === 401) return { error: 'Sign in again to browse the library.' };
    if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
    if (response.status === 404) return { error: 'Library disabled. Check the Core connection settings.' };
    if (response.ok) {
      const data = await response.json();
      if (!signal.aborted) return project(data);
      return;
    }
  } catch (error) {
    if (signal.aborted) return;
    if (error?.name === 'TimeoutError') return { error: 'Library request timed out. Refresh to try again.' };
    if (error?.name === 'SyntaxError') return invalid();
  }
  return { error: 'Library unavailable. Check the Core connection and refresh.' };
}

const linkState = item => item.linked === null ? 'unknown' : item.linked ? 'linked' : 'unlinked';

function matchesEvidence(item, filter) {
  if (!filter) return true;
  if (filter === 'unknown') return item.windows === 'unknown' && item.readability === 'unknown';
  if (filter === 'failed') return item.readability === 'failed';
  if (filter === 'older') return item.age === 'older';
  return item.windows === filter;
}

export function filterItems(items, text, link = '', policy = '', evidence = '', changed = false) {
  const query = fold(text.trim());
  if (!query && !link && !policy && !evidence && !changed) return items;
  return items.filter(item => (!link || linkState(item) === link) && (!policy || item.policy === policy) &&
    item.search.includes(query) && matchesEvidence(item, evidence) && (!changed || item.changes));
}

// The screened suffix and the supplied numbers must agree. Group by the
// exact display label only. Search folding would merge distinct labels.
function showLabel({ title, season, episode }) {
  if (!season || !episode) return '';
  const match = /^(.+) S([0-9]{2,4})E([0-9]{2,4})$/.exec(title);
  if (!match || Number(match[2]) !== season || Number(match[3]) !== episode) return '';
  const label = match[1];
  if (label !== label.trim() || /^(?:hidden title|untitled)$/i.test(label) || /s\d+e\d+/i.test(label)) return '';
  return label;
}

// A repeated label is ambiguous even if filtering or a different size
// would leave one candidate. A nonstandard TV suffix also blocks its
// canonical episode number. Neither list order nor folded search is a key.
function scanIndex(type, items) {
  const index = new Map();
  const tv = type === 'tv';
  for (const item of items) {
    const label = tv ? showLabel(item) : item.title;
    const key = tv && label ? label + ' ' + item.tag : item.title;
    const valid = item.size > 0 && label && label.trim() === label &&
      !/^(?:hidden title|untitled)(?: (?:\d{4}|\(\d{4}\)))?$/i.test(label) &&
      (tv ? item.title === key : !item.season && !item.episode);
    index.set(key, valid && !index.has(key) ?
      { size: item.size, linked: item.linked, windows: item.windows } : null);
  }
  return index;
}

const comparable = value => value === 'complete' || value === 'partial';

export function libraryScans() {
  const latest = new Map();
  return {
    clear() { latest.clear(); },
    record(type, result) {
      if (result.error) return result;
      const previous = latest.get(type);
      // A partial list may omit a duplicate. Require two complete scans.
      const current = result.truncated ? null : scanIndex(type, result.items);
      latest.set(type, current);
      if (!current || !previous) {
        const state = !current ? 'partial' : previous === null ? 'previous-partial' : 'first';
        return { ...result, comparison: { state } };
      }
      const comparison = { state: 'compared', links: 0, coverage: 0, changed: 0 };
      const items = result.items.map(item => {
        const before = previous.get(item.title);
        if (!before || !current.get(item.title) || before.size !== item.size) return item;
        const changes = [];
        if (before.linked !== null && item.linked !== null) {
          comparison.links++;
          if (before.linked !== item.linked) changes.push(links[linkState(before)] + ' → ' + links[linkState(item)]);
        }
        if (comparable(before.windows) && comparable(item.windows)) {
          comparison.coverage++;
          if (before.windows !== item.windows) changes.push('Windows ' + before.windows + ' → ' + item.windows);
        }
        if (!changes.length) return item;
        comparison.changed++;
        return { ...item, changes };
      });
      return { ...result, items, comparison };
    },
  };
}

// Build once per TV snapshot. Assign duplicate ordinals before filtering
// and paging, without allocating anything for unobserved episode numbers.
export function seasonRows(items) {
  const rows = items.map(item => ({ ...item, show: showLabel(item) }));
  rows.sort((a, b) => {
    if (!a.show || !b.show) return Boolean(b.show) - Boolean(a.show);
    if (a.show !== b.show) return a.show < b.show ? -1 : 1;
    return a.season - b.season || a.episode - b.episode;
  });
  for (let first = 0; first < rows.length;) {
    const { show, season, episode } = rows[first];
    if (!show) {
      rows[first].ordinal = first + 1;
      first++;
      continue;
    }
    let end = first + 1;
    while (end < rows.length && rows[end].show === show &&
        rows[end].season === season && rows[end].episode === episode) end++;
    for (let i = first; i < end; i++) {
      rows[i].ordinal = i - first + 1;
      rows[i].copies = end - first;
    }
    first = end;
  }
  return rows;
}

export function pageOf(items, requested) {
  const pages = Math.max(1, Math.ceil(items.length / pageSize));
  const page = count(requested) ? Math.min(pages, Math.max(1, requested)) : 1;
  const start = (page - 1) * pageSize;
  return { page, pages, start, items: items.slice(start, start + pageSize) };
}

function size(bytes) {
  if (bytes < 1024) return bytes + ' B';
  const unit = Math.floor(Math.log2(bytes) / 10);
  return (bytes / 1024 ** unit).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

function el(tag, cls = '', text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

// Original cut-paper silhouettes. Every layer uses one of four local inks.
const scenes = [
  [
    'M128 25a33 33 0 1 1-.01 0M22 48q8-4 14 2 6-7 14-4-10-1-14 8-6-7-14-6',
    'M0 113 42 61 74 87 101 68 180 119V200H0Z',
    'M0 139 32 115 56 121 130 77 180 119V200H0Z',
    'M0 153 38 139 78 147Q124 120 180 131V200H0Z M38 156l-9-24h5l-7-15h5l-6-12 13-27 12 27h-5l7 12h-5l8 15h-6l-9 24Z',
  ],
  [
    'M68 29a44 44 0 1 1-.01 0',
    'M0 102Q50 77 95 104T180 96V200H0Z',
    'M0 112Q42 102 82 122T180 112V200H0Z',
    'M0 148Q50 156 87 135T180 150V200H0Z M122 111l-8-7h38l-8 7Z M131 100V58l-16 42Z M135 100V62l14 38Z',
  ],
  [
    'M29 163V78a61 61 0 0 1 122 0v85Z',
    'M46 164V83a44 44 0 0 1 88 0v81Z M0 164h180v36H0Z',
    'M65 165V88a25 25 0 0 1 50 0v77Z M15 200l50-36h50l50 36Z',
    'M0 136 89 105l91 31v64H0Z M83 105V88a7 7 0 0 1 14 0v17Z',
  ],
  [
    'M60 22a39 39 0 1 0 45 45A46 46 0 0 1 60 22M139 34l2 6 6 2-6 2-2 6-2-6-6-2 6-2Z',
    'M0 64 32 75 54 122 89 134 132 95 180 72V200H0Z',
    'M0 78 38 112 57 143 96 155 140 119 180 97V200H0Z',
    'M0 105 34 134 47 161 75 180 109 168 144 153 180 110V200H0Z',
  ],
  [
    'M91 33a45 45 0 1 1-.01 0',
    'M0 95h14V65h18v29h10v-9h19v35h12V88h16V69h23v28h10V59h16V40h3v19h15v35h24v106H0Z',
    'M0 104h21V83h14v22h15V68h6V55h3V37h2v18h3v13h9v39h25V91h27v33h32V81h23v119H0Z',
    'M0 127h45v-8h32v18h33v-29h27v22h43v70H0Z',
  ],
  [
    'M95 38a52 52 0 1 1-.01 0 M22 48l2 5 5 2-5 2-2 5-2-5-5-2 5-2Z M145 20h3v3h-3Z M156 31h2v2h-2Z',
    'M48 113Q125 111 134 56A52 52 0 0 1 48 113',
    'M0 139Q117 91 180 51V65Q103 115 0 144Z',
    'M0 182Q79 146 180 158V200H0Z M22 114a9 9 0 1 0 0-18 9 9 0 1 0 0 18',
  ],
];

function cover(item) {
  let index = 0;
  for (const char of item.title + item.tag) index = (index * 31 + char.codePointAt(0)) >>> 0;
  index = (index ^ (index >>> 16)) >>> 0;
  const ns = 'http://www.w3.org/2000/svg';
  const image = document.createElementNS(ns, 'svg');
  image.setAttribute('class', 'mv-art mv-ink-' + Math.floor(index / scenes.length) % 8);
  image.setAttribute('viewBox', '0 0 180 200');
  image.setAttribute('aria-hidden', 'true');
  for (const d of scenes[index % scenes.length]) {
    const path = document.createElementNS(ns, 'path');
    path.setAttribute('d', d);
    image.append(path);
  }
  return image;
}

function fileDetails(item, trigger, entry = '') {
  const dialog = el('dialog', 'mv-details');
  dialog.setAttribute('aria-labelledby', 'mv-detail-title');
  const top = el('div', 'mv-detail-bar');
  const close = button('Close', () => dialog.close());
  top.append(el('span', '', 'File details'), close);
  const hero = el('div', 'mv-detail-hero');
  const info = el('div');
  const heading = el('h3', '', item.title);
  heading.id = 'mv-detail-title';
  const tags = [item.tag, entry, size(item.size), links[linkState(item)]].filter(Boolean);
  info.append(heading, el('p', 'muted', tags.join(' · ')));
  hero.append(cover(item), info);
  const facts = el('dl', 'mv-detail-facts');
  function fact(label, value, note, state = '') {
    const row = el('div');
    const desc = el('dd', state, value);
    if (note) desc.append(el('span', 'muted', note));
    row.append(el('dt', '', label), desc);
    facts.append(row);
  }
  const conflict = item.windows === 'size_mismatch';
  const coverageNotes = {
    complete: 'The index covers the start and end of this file.',
    partial: 'The index covers some bytes, with gaps in one or both windows.',
    size_mismatch: 'Indexed and listed sizes differ. Read history is withheld.',
    unknown: 'No size-matched coverage is available for this entry.',
  };
  const readNotes = {
    warmed: 'The swarm delivered data for the warmup windows.',
    failed: 'A warmup attempt timed out. The last attempt may be a later check.',
    present: 'Core found the windows complete without a delivery time.',
    unknown: 'Core supplied no usable read history for this file.',
  };
  if (item.changes) fact('Since last scan', item.changes.join(' · '),
    'Matched by unique label and size. This does not confirm file identity.');
  fact('Warm policy', policies[item.policy]);
  fact('Warmup cache', windows[item.windows], coverageNotes[item.windows], 'mv-' + item.windows);
  fact('Read history', conflict ? 'Withheld' : readings[item.readability],
    conflict ? '' : readNotes[item.readability], 'mv-' + item.readability);
  if (item.readability === 'failed') fact('Last attempt', ages[item.age]);
  if (item.readability === 'warmed') fact('Last delivery', ages[item.age]);
  dialog.append(top, hero, facts, el('p', 'mv-note',
    'Snapshot at list load. No playback check was run. Indexed bytes and past reads cannot guarantee playback.'));
  dialog.onclose = () => dialog.remove();
  trigger.closest('.mv-results').append(dialog);
  trigger.focus({ preventScroll: true });
  dialog.showModal();
}

function addChanges(parent, item) {
  if (!item.changes) return;
  const labels = el('span', 'mv-changes');
  for (const change of item.changes) labels.append(el('span', '', change));
  parent.append(labels);
}

function card(item) {
  const node = el('li', 'mv-card');
  const poster = el('div', 'mv-poster');
  poster.append(cover(item));
  const state = linkState(item);
  const meta = el('div', 'mv-meta');
  meta.append(el('span', 'mv-' + state, links[state]), el('span', '', size(item.size)));
  const body = el('div', 'mv-caption');
  const coverage = el('span', 'mv-coverage mv-' + item.windows, windows[item.windows]);
  const details = button('Details', () => fileDetails(item, details));
  details.className = 'mv-open';
  details.setAttribute('aria-label', 'File details for ' + item.title);
  details.setAttribute('aria-haspopup', 'dialog');
  const heading = el('div', 'mv-title');
  heading.append(el('h3', '', item.title));
  addChanges(heading, item);
  body.append(heading, meta, el('p', 'muted', 'Warm policy · ' + policies[item.policy]), coverage);
  node.append(poster, body, details);
  if (item.tag) node.append(el('span', 'mv-tag', item.tag));
  return node;
}

function episodeButton(item) {
  const entry = !item.show ? 'Entry ' + item.ordinal.toLocaleString() : item.copies > 1 ?
    'Stub ' + item.ordinal.toLocaleString() + ' of ' + item.copies.toLocaleString() : '';
  const open = button('', () => fileDetails(item, open, entry));
  open.className = 'mv-episode';
  open.setAttribute('aria-haspopup', 'dialog');
  const label = item.show ? episodeTag({ episode: item.episode }) : item.title;
  open.append(el('strong', '', label));
  if (!item.show && item.tag) open.append(el('span', 'mv-tag', item.tag));
  if (entry) open.append(el('span', 'mv-ordinal', entry));
  const state = linkState(item);
  open.append(el('span', 'mv-link mv-' + state, links[state]),
    el('span', 'mv-coverage mv-' + item.windows, windows[item.windows]));
  addChanges(open, item);
  open.setAttribute('aria-label', ['File details for ' + item.title, !item.show && item.tag,
    entry, links[state], windows[item.windows], ...(item.changes ?? [])].filter(Boolean).join(' · '));
  return open;
}

function seasonGroups(items) {
  const groups = [];
  let group, strip, previous;
  for (const item of items) {
    if (item.show !== previous?.show) {
      group = el('li', 'mv-show');
      const heading = el('h3');
      if (item.show) heading.append(cover({ title: item.show, tag: '' }));
      heading.append(el('span', '', item.show || 'Ungrouped entries'));
      group.append(heading);
      if (!item.show) group.append(el('p', 'muted',
        'The title or episode numbers are hidden, incomplete or ambiguous.'));
      groups.push(group);
    }
    if (item.show !== previous?.show || (item.show && item.season !== previous.season)) {
      if (item.show) group.append(el('h4', '', 'Season ' + item.season));
      strip = el('div', item.show ? 'mv-strip' : 'mv-strip mv-ungrouped');
      group.append(strip);
    }
    strip.append(episodeButton(item));
    previous = item;
  }
  return groups;
}

function select(label, empty, values) {
  const node = el('select');
  node.setAttribute('aria-label', label);
  node.append(new Option(empty, ''));
  for (const [key, name] of Object.entries(values)) node.append(new Option(name, key));
  return node;
}

function button(name, action) {
  const node = el('button', '', name);
  node.type = 'button';
  node.onclick = action;
  return node;
}

export function libraryLayout(results, list, grid, seasons, onChange) {
  function choose(mode) {
    const wasGrouped = results.className === 'mv-seasons';
    results.className = 'mv-' + mode;
    list.setAttribute('aria-pressed', mode === 'list');
    grid.setAttribute('aria-pressed', mode === 'grid');
    seasons?.setAttribute('aria-pressed', mode === 'seasons');
    if (wasGrouped !== (mode === 'seasons')) onChange(mode === 'seasons');
  }
  list.onclick = () => choose('list');
  grid.onclick = () => choose('grid');
  if (seasons) seasons.onclick = () => choose('seasons');
  choose('list');
}

function scanSummary({ comparison, items }, toggle) {
  const box = el('div', 'mv-scan');
  const { state, changed, links, coverage } = comparison;
  if (state === 'first') {
    box.textContent = 'Refresh to compare links and cache coverage.';
  } else if (state !== 'compared') {
    box.classList.add('mv-incomplete');
    box.append(el('strong', '', state === 'partial' ? 'Partial list' : 'Previous list was partial'),
      el('span', '', 'Comparison needs two complete lists. Omitted entries may still exist.'));
  } else {
    const total = items.length.toLocaleString();
    const title = changed ? changed.toLocaleString() + (changed === 1 ? ' entry changed' : ' entries changed') :
      links || coverage ? 'No changes detected' : 'No comparable records';
    const copy = el('div');
    copy.append(el('strong', '', title + ' since last scan'),
      el('span', '', 'Compared ' + links.toLocaleString() + ' of ' + total + ' links · ' +
        coverage.toLocaleString() + ' of ' + total + ' cache records'));
    if (links < items.length || coverage < items.length) {
      copy.append(el('span', '', 'Skipped unmatched or unknown values.'));
    }
    box.append(copy);
    if (changed) box.append(toggle);
  }
  return box;
}

function browserPanel(result, type) {
  const panel = el('div', 'mv-results');
  const tools = el('div', 'mv-tools');
  const search = el('input');
  search.type = 'search';
  search.placeholder = 'Search titles';
  search.setAttribute('aria-label', 'Search titles or episodes');
  search.autocomplete = 'off';
  search.spellcheck = false;
  const link = select('Link state', 'All link states', links);
  const policy = select('Warm policy', 'All policies', policies);
  const evidence = select('File evidence', 'All evidence', evidenceFilters);
  const changed = button('Changes only', () => {
    changed.setAttribute('aria-pressed', changed.getAttribute('aria-pressed') !== 'true');
    filter();
  });
  changed.setAttribute('aria-pressed', 'false');
  const scan = scanSummary(result, changed);
  const reset = button('Reset', () => {
    changed.setAttribute('aria-pressed', 'false');
    search.value = link.value = policy.value = evidence.value = '';
    filter();
    search.focus();
  });
  tools.append(search, link, policy, evidence, reset);
  const list = el('ul');
  const layouts = el('div', 'mv-types mv-layouts');
  layouts.setAttribute('role', 'group');
  layouts.setAttribute('aria-label', 'Library layout');
  const rows = button('List');
  const grid = button('Grid');
  layouts.append(rows, grid);
  const seasons = type === 'tv' ? button('Seasons') : null;
  if (seasons) layouts.append(seasons);
  const note = el('p', 'muted mv-season-note',
    'Shows can share a label. Repeated numbers mark separate stubs in the loaded list. ' +
    'Gaps do not mean missing episodes. Indexed windows cannot guarantee playback.');
  note.hidden = true;
  const status = el('div', 'mv-summary');
  const count = el('span', 'muted');
  count.setAttribute('role', 'status');
  const paging = el('div', 'mv-paging');
  const prev = button('‹', () => show(page - 1));
  prev.setAttribute('aria-label', 'Previous page');
  const next = button('›', () => show(page + 1));
  next.setAttribute('aria-label', 'Next page');
  const field = el('input');
  field.type = 'number';
  field.min = '1';
  field.setAttribute('aria-label', 'Page number');
  field.onchange = () => show(field.valueAsNumber);
  field.onkeydown = event => {
    if (event.key === 'Enter') show(field.valueAsNumber);
  };
  const max = el('span');
  paging.append(prev, field, max, next);
  status.append(count, paging, layouts);
  const empty = el('p', 'panel mv-empty', 'No matching titles. Change the filters or reset.');
  const footer = el('div', 'mv-bottom');
  const back = button('Previous', () => advance(-1));
  const forward = button('Next', () => advance(1));
  back.setAttribute('aria-label', 'Previous page of titles');
  forward.setAttribute('aria-label', 'Next page of titles');
  footer.append(back, forward);
  panel.append(scan, tools, status, note, list, empty, footer);

  let matches, page, grouped = false, indexed;
  libraryLayout(list, rows, grid, seasons, active => {
    grouped = active;
    if (grouped) indexed ??= seasonRows(result.items);
    update(page);
  });
  function advance(delta) {
    show(page + delta);
    field.focus({ preventScroll: true });
    status.scrollIntoView({ block: 'start' });
  }
  function show(requested) {
    const resultPage = pageOf(matches, requested);
    page = resultPage.page;
    const { items, pages, start } = resultPage;
    const range = items.length ? (start + 1).toLocaleString() + '–' + (start + items.length).toLocaleString() + ' of ' : '';
    const loaded = result.items.length.toLocaleString();
    const unit = grouped ? 'stub' : type === 'movies' ? 'movie' : 'episode';
    const summary = range + matches.length.toLocaleString() + ' ' + unit + (matches.length === 1 ? '' : 's');
    const partial = matches.length === result.items.length ? ' · Partial list' : ' · Partial list (' + loaded + ' loaded)';
    count.textContent = summary + (result.truncated ? partial : '');
    paging.hidden = footer.hidden = pages === 1;
    prev.disabled = back.disabled = page === 1;
    next.disabled = forward.disabled = page === pages;
    field.max = pages;
    field.value = page;
    max.textContent = 'of ' + pages.toLocaleString();
    note.hidden = !grouped || !items.length;
    list.replaceChildren(...(grouped ? seasonGroups(items) : items.map(card)));
    list.hidden = !items.length;
    empty.hidden = Boolean(items.length);
  }
  function update(requested) {
    const onlyChanges = changed.getAttribute('aria-pressed') === 'true';
    matches = filterItems(grouped ? indexed : result.items, search.value, link.value, policy.value, evidence.value, onlyChanges);
    reset.disabled = !search.value && !link.value && !policy.value && !evidence.value && !onlyChanges;
    show(requested);
  }
  function filter() { update(1); }
  search.oninput = link.onchange = policy.onchange = evidence.onchange = filter;
  filter();
  return panel;
}

// Refresh replaces the view container. Keep only the two latest indexes
// across that replacement and discard them on navigation.
const scans = libraryScans();
let activeType = 'movies';

function render(container, { signal }) {
  signal.addEventListener('abort', () => {
    // Entering screen sharing or the page cache can leave the hash unchanged.
    if (signal.reason === 'discard' || location.hash !== '#' + view.id) scans.clear();
  }, { once: true });
  const header = el('div', 'mv-head');
  const types = el('div', 'mv-types');
  types.setAttribute('role', 'group');
  types.setAttribute('aria-label', 'Media type');
  const movies = button('Movies', () => choose('movies'));
  const tv = button('TV', () => choose('tv'));
  types.append(movies, tv);
  header.append(types, el('span', 'muted', 'Library entries · Local illustrations'));
  const content = el('div', 'mv-content');
  container.replaceChildren(header, content);

  let pending;
  async function choose(type) {
    if (signal.aborted || (pending && activeType === type)) return;
    pending?.abort();
    pending = new AbortController();
    const current = AbortSignal.any([signal, pending.signal]);
    activeType = type;
    movies.setAttribute('aria-pressed', type === 'movies');
    tv.setAttribute('aria-pressed', type === 'tv');
    const label = type === 'movies' ? 'movies' : 'TV episodes';
    const message = el('p', 'panel mv-empty', 'Loading ' + label + '…');
    message.setAttribute('role', 'status');
    content.replaceChildren(message);
    const response = await readLibrary(type, current);
    if (current.aborted) return;
    const result = scans.record(type, response);
    if (result.error || !result.items.length) {
      message.textContent = result.error || (result.truncated ?
        'Partial library. No entries loaded. Comparison needs two complete lists.' : 'No ' + label + ' in the library.');
      return message.textContent;
    }
    content.replaceChildren(browserPanel(result, type));
    return result.items.length.toLocaleString() + ' ' + label + ' loaded.' +
      (result.truncated ? ' Partial list.' : '') +
      (result.comparison.changed ? ' ' + result.comparison.changed.toLocaleString() +
        (result.comparison.changed === 1 ? ' entry changed.' : ' entries changed.') : '');
  }
  return choose(activeType);
}
