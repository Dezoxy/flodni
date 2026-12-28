import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { view, readLibrary, project, filterItems, pageOf, episodeTag, libraryLayout, seasonRows, libraryScans } from '../web/movies-tv.mjs';

const movie = { title: 'River’s Edge (2024)', size_bytes: 9876543210, season: 0, episode: 0,
  linked: true, warm_policy: 'normal' };
const episode = { ...movie, title: 'Téli út S03E05 A tó', season: 3, episode: 5, linked: null, warm_policy: 'cold' };
const snapshot = { items: [movie], truncated: false };

test('layout switches change only the display of the current list and start in List mode', () => {
  function button() {
    return { setAttribute(key, value) { this[key] = String(value); } };
  }
  const list = button(), grid = button();
  const results = { children: [movie, episode] };
  const page = results.children;
  libraryLayout(results, list, grid);
  assert.equal(results.className, 'mv-list');
  assert.equal(list['aria-pressed'], 'true');
  assert.equal(grid['aria-pressed'], 'false');
  grid.onclick();
  assert.equal(results.className, 'mv-grid');
  assert.equal(grid['aria-pressed'], 'true');
  assert.equal(list['aria-pressed'], 'false');
  list.onclick();
  assert.equal(results.className, 'mv-list');
  assert.equal(results.children, page);
});

test('Seasons uses exact screened labels, numeric order and only supplied episodes', () => {
  const tv = (show, season, episode) => ({ ...movie, title: show + ' ' + episodeTag({ season, episode }), season, episode });
  const source = [
    tv('Été (2024)', 10, 1), tv('Été (2024)', 2, 101), tv('Été (2024)', 2, 2),
    tv('Ete (2024)', 2, 2), tv('Été (2023)', 2, 2), tv('été (2024)', 2, 2),
    tv('Été (2024)', 2, 9999),
  ];
  const { items } = project({ items: source, truncated: true });
  const rows = seasonRows(items);
  assert.deepEqual(rows.map(row => [row.show, row.tag]), [
    ['Ete (2024)', 'S02E02'], ['Été (2023)', 'S02E02'], ['Été (2024)', 'S02E02'],
    ['Été (2024)', 'S02E101'], ['Été (2024)', 'S02E9999'], ['Été (2024)', 'S10E01'],
    ['été (2024)', 'S02E02'],
  ]);
  assert.equal(items[0].season, 10, 'List and Grid keep the incoming order');
  assert.equal(filterItems(rows, 'ete (2024)').length, 6);
  assert.equal(filterItems(rows, '.*').length, 0);
});

test('ambiguous and hidden stubs stay separate without guessing from the title', () => {
  const base = { ...episode, title: 'Winter Atlas S03E05' };
  const rows = seasonRows(project({ truncated: false, items: [
    episode, { ...base, title: 'Winter Atlas' }, { ...base, title: 'Winter Atlas S02E05' },
    { ...base, title: 'Winter Atlas S03E04 S03E05' }, { ...base, title: 'Hidden title S03E05' },
    { ...base, title: 'Hidden title' }, { ...base, title: 'private/path S03E05' },
    { ...base, season: 0, title: 'Winter Atlas S00E05' }, { ...base, episode: 0 },
    { ...base, episode: Number.MAX_SAFE_INTEGER }, { ...base, title: 'S03E05' },
  ] }).items);
  assert.equal(rows.length, 11);
  assert.ok(rows.every(row => !row.show));
  assert.equal(new Set(rows.map(row => row.ordinal)).size, rows.length);
  assert.equal(rows[7].tag, 'E05');
  assert.equal(rows[9].tag, 'S03E9007199254740991');
  assert.doesNotMatch(JSON.stringify(rows), /private/);
});

test('Core fallback labels never imply a shared show or duplicate episode', () => {
  const labels = ['untitled', 'untitled', 'Untitled', 'UNTITLED', 'Untitled Project'];
  const items = labels.map(label => ({ ...episode, title: label + ' S03E05' }));
  const rows = seasonRows(project({ items, truncated: false }).items);
  assert.deepEqual(rows.map(row => row.show), ['Untitled Project', '', '', '', '']);
  assert.ok(rows.slice(1).every(row => row.copies === undefined));
  assert.deepEqual(rows.slice(1).map(row => row.ordinal), [2, 3, 4, 5]);
});

test('duplicate numbers retain independent evidence and snapshot ordinals across filters and pages', () => {
  const base = { ...episode, title: 'Winter Atlas S03E05', windows: 'partial' };
  const items = Array(50000).fill(base);
  items[24] = { ...base, linked: true, windows: 'complete' };
  const rows = seasonRows(project({ items, truncated: true }).items);
  assert.equal(pageOf(rows, 1).items.length, 24);
  assert.equal(pageOf(rows, 2).items[0].ordinal, 25);
  assert.equal(pageOf(rows, 2084).items.length, 8);
  assert.deepEqual(filterItems(rows, 's03e05', 'linked', 'cold', 'complete'), [rows[24]]);
  assert.equal(rows[0].windows, 'partial');
  assert.equal(rows.at(-1).ordinal, 50000);
  assert.equal(rows[0].copies, 50000);
});

test('only the selected local endpoint is read, and only on demand', async () => {
  assert.deepEqual([view.id, view.group, view.title], ['movies-tv', 'Library', 'Movies and TV']);
  const calls = [];
  const controller = new AbortController();
  const request = async (path, opts) => {
    calls.push(path);
    assert.equal(opts.method ?? 'GET', 'GET');
    assert.equal(opts.mode, 'same-origin');
    assert.equal(opts.credentials, 'same-origin');
    assert.equal(opts.redirect, 'error');
    assert.equal(opts.cache, 'no-store');
    assert.ok(opts.signal instanceof AbortSignal);
    return Response.json(snapshot);
  };
  await readLibrary('movies', controller.signal, request);
  assert.deepEqual(calls, ['/api/movies']);
  await readLibrary('tv', controller.signal, request);
  for (const invalid of ['constructor', '/other', 'movies?x']) {
    assert.ok((await readLibrary(invalid, controller.signal, request)).error);
  }
  assert.deepEqual(calls, ['/api/movies', '/api/tv']);
  controller.abort();
  assert.equal(await readLibrary('tv', controller.signal, request), undefined);
  assert.equal(calls.length, 2);
});

test('late responses from another media type or route are discarded', async () => {
  const controller = new AbortController();
  assert.equal(await readLibrary('tv', controller.signal, async (_, { signal }) => {
    controller.abort();
    assert.ok(signal.aborted);
    return Response.json(snapshot);
  }), undefined);
});

test('titles stay readable within the UTF-8 limit and private strings never enter search', () => {
  for (const title of [movie.title, episode.title, 'é'.repeat(80), "River's Edge (2001)"]) {
    assert.equal(project({ items: [{ ...movie, title }], truncated: false }).items[0].title, title);
  }
  for (const title of ['é'.repeat(81), ' ', '/private/media.mkv', 'C:\\private', '<b>private</b>',
    '192.0.2.1', '192 0 2 1', 'https://example.invalid/', 'Title DEADBEEF', 'Title 123456789',
    'S01E02-1234abcd', 'x'.repeat(40), 'magnet', 'Token hidden', 'tmdb 123', 'tt1234567']) {
    const data = project({ items: [{ ...movie, title, raw: 'private' }], truncated: true, error: 'private' });
    assert.equal(data.items[0].title, 'Hidden title');
    assert.equal(data.truncated, true);
    assert.doesNotMatch(JSON.stringify(data), /private/);
  }
});

test('malformed snapshots fail safely while missing link knowledge and truncation survive', () => {
  assert.equal(project({ items: [], truncated: false }).items.length, 0);
  assert.equal(project({ items: [episode], truncated: true }).items[0].linked, null);
  for (const bad of [null, {}, { items: [] }, { items: null, truncated: false },
    ...[null, { ...movie, title: 12 }, { ...movie, size_bytes: 2 ** 53 }, { ...movie, linked: 'true' },
      { ...movie, season: -1 }, { ...movie, episode: 1.5 }, { ...movie, warm_policy: 'always' },
      { ...movie, warm_policy: 'constructor' }].map(item => ({ items: [item], truncated: false }))]) {
    assert.match(project(bad).error, /Invalid/);
  }
});

test('50,000 rows page locally without a blank final page or an unbounded page size', () => {
  const rows = Array(50000).fill(movie);
  const items = project({ items: rows, truncated: true }).items;
  const first = pageOf(items, -1);
  assert.equal(first.page, 1);
  assert.equal(first.items.length, 24);
  const last = pageOf(items, 50000);
  assert.equal(last.page, 2084);
  assert.equal(last.items.length, 8);
  assert.equal(pageOf(items.slice(0, 48), 3).page, 2);
  assert.equal(pageOf([], 1).items.length, 0);
  assert.match(project({ items: [...rows, movie], truncated: true }).error, /Invalid/);
});

test('search combines safe names and available episode tags with tri-state filters', () => {
  const other = { ...movie, title: 'Another Movie', linked: false, warm_policy: 'unknown' };
  const items = project({ items: [movie, episode, other], truncated: false }).items;
  assert.equal(filterItems(items, 'TELI UT', 'unknown', 'cold')[0].title, episode.title);
  assert.equal(filterItems(items, 's03e05').length, 1);
  assert.equal(filterItems(items, 'movie', 'unlinked', 'unknown').length, 1);
  assert.equal(filterItems(items, '', 'linked', 'normal').length, 1);
  assert.equal(filterItems(items, '', 'unknown', 'normal').length, 0);
  assert.equal(episodeTag(movie), '');
  assert.equal(episodeTag(episode), 'S03E05');
  assert.equal(episodeTag({ season: 0, episode: 101 }), 'E101');
  assert.equal(episodeTag({ season: 9, episode: 0 }), 'S09');
});

test('disabled, denied and unreachable are distinct from empty without passing response text through', async () => {
  for (const [status, message] of [[401, /Sign in/], [403, /denied/], [404, /disabled/], [502, /unavailable/]]) {
    const result = await readLibrary('tv', new AbortController().signal,
      async () => new Response('private', { status }));
    assert.match(result.error, message);
    assert.doesNotMatch(result.error, /private/);
  }
  const result = await readLibrary('movies', new AbortController().signal,
    async () => { throw new Error('private'); });
  assert.match(result.error, /unavailable/);
  assert.doesNotMatch(result.error, /private/);
});

test('local covers use no remote images, timers or raw HTML', async () => {
  const [js, css] = await Promise.all(['mjs', 'css'].map(ext =>
    readFile(new URL('../web/movies-tv.' + ext, import.meta.url), 'utf8')));
  assert.doesNotMatch(js, /innerHTML|insertAdjacentHTML|setInterval|localStorage|new Image|createElement\(['"]img/);
  assert.doesNotMatch(css, /url\(|@import/);
});

test('file evidence stays allowlisted, age-qualified and independent of link and policy', () => {
  const rows = [
    { ...movie, windows: 'complete', readability: 'warmed', read_age: 'older' },
    { ...episode, windows: 'partial', readability: 'failed', read_age: 'under_day' },
    { ...episode, windows: 'size_mismatch', readability: 'warmed', read_age: 'under_day' },
    { ...movie, readability: 'present', read_age: 'older' },
    { ...movie, windows: 'constructor', readability: ['failed'], read_age: 'private' },
    { ...movie, size_bytes: 0, windows: 'complete', readability: 'warmed' },
    movie,
  ];
  const { items } = project({ items: rows, truncated: false });
  assert.deepEqual(items.map(i => [i.windows, i.readability, i.age]), [
    ['complete', 'warmed', 'older'], ['partial', 'failed', 'under_day'],
    ['size_mismatch', 'unknown', 'unknown'], ['unknown', 'present', 'unknown'],
    ...Array(3).fill(['unknown', 'unknown', 'unknown']),
  ]);
  assert.doesNotMatch(JSON.stringify(items), /constructor|private/);
  assert.deepEqual(filterItems(items, 'TELI UT', 'unknown', 'cold', 'failed'), [items[1]]);
  assert.deepEqual(filterItems(items, '', '', '', 'older'), [items[0]]);
  assert.deepEqual(filterItems(items, '', '', '', 'size_mismatch'), [items[2]]);
  assert.deepEqual(filterItems(items, '', '', '', 'unknown'), items.slice(4));
  assert.deepEqual(filterItems(items, '', '', '', 'complete'), [items[0]]);
});

const scan = (rows, truncated = false) => project({ items: rows, truncated });
const warm = { ...movie, windows: 'complete' };
const cool = { ...warm, windows: 'partial', linked: false };
const series = { ...warm, title: 'Winter Atlas S03E05', season: 3, episode: 5 };

test('only consecutive successful observations of the selected type contribute changes', () => {
  const scans = libraryScans();
  const first = scan([warm]);
  assert.equal(scans.record('movies', first).comparison.state, 'first');
  assert.equal(scans.record('tv', scan([series])).comparison.state, 'first');
  assert.deepEqual(scans.record('movies', { error: 'unavailable' }), { error: 'unavailable' });
  const result = scans.record('movies', scan([cool]));
  assert.deepEqual(result.comparison, { state: 'compared', links: 1, coverage: 1, changed: 1 });
  assert.deepEqual(result.items[0].changes, ['Linked → Unlinked', 'Windows complete → partial']);
  const reversed = scans.record('movies', first);
  assert.deepEqual(reversed.items[0].changes, ['Unlinked → Linked', 'Windows partial → complete']);
  assert.equal(first.items[0].changes, undefined);
  const same = scans.record('movies', scan([{ ...warm, warm_policy: 'cold', readability: 'failed' }]));
  assert.equal(same.comparison.changed, 0);
  assert.equal(same.items[0].changes, undefined);
  const tv = scans.record('tv', scan([{ ...series, linked: false }]));
  assert.deepEqual(seasonRows(tv.items)[0].changes, ['Linked → Unlinked']);
  scans.clear();
  assert.equal(scans.record('tv', scan([series])).comparison.state, 'first');
  assert.equal(scans.record('movies', first).comparison.state, 'first');
});

test('both scans must have a unique screened title and matching positive size and episode evidence', () => {
  for (const [type, row] of [
    ['movies', { ...warm, title: 'untitled 2024' }], ['movies', { ...warm, title: 'Hidden title' }],
    ['movies', { ...warm, title: 'private/path' }], ['movies', { ...warm, season: 2 }],
    ['movies', { ...warm, size_bytes: 0 }], ['tv', { ...series, title: 'Untitled (2024) S03E05' }],
    ['tv', { ...series, episode: 0 }], ['tv', { ...series, season: 2 }], ['tv', episode],
    ['tv', { ...series, title: 'Winter S02E03 Atlas S03E05' }],
  ]) {
    const scans = libraryScans();
    scans.record(type, scan([row]));
    const next = scans.record(type, scan([{ ...row, linked: false, windows: 'partial' }]));
    assert.deepEqual(next.comparison, { state: 'compared', links: 0, coverage: 0, changed: 0 });
  }
  for (const [before, after] of [
    [[warm], [{ ...cool, size_bytes: warm.size_bytes + 1 }]],
    [[warm], [{ ...cool, title: cool.title.toLowerCase() }]],
    [[warm, warm], [cool]], [[warm], [cool, { ...warm, size_bytes: 1 }]],
    [[warm, { ...warm, size_bytes: 0 }], [cool]],
  ]) {
    const scans = libraryScans();
    scans.record('movies', scan(before));
    assert.equal(scans.record('movies', scan(after)).comparison.links, 0);
  }
  const scans = libraryScans();
  scans.record('tv', scan([series, { ...series, title: 'Winter Atlas S003E005' }]));
  assert.equal(scans.record('tv', scan([{ ...series, linked: false }])).comparison.links, 0);
});

test('unknown link or cache evidence is never a transition and does not suppress the other field', () => {
  for (const window of [undefined, 'unknown', 'size_mismatch']) {
    const scans = libraryScans();
    scans.record('movies', scan([{ ...warm, windows: window }]));
    const a = scans.record('movies', scan([cool]));
    assert.deepEqual(a.comparison, { state: 'compared', links: 1, coverage: 0, changed: 1 });
    assert.deepEqual(a.items[0].changes, ['Linked → Unlinked']);
    const b = scans.record('movies', scan([{ ...warm, linked: null }]));
    assert.deepEqual(b.comparison, { state: 'compared', links: 0, coverage: 1, changed: 1 });
    assert.deepEqual(b.items[0].changes, ['Windows partial → complete']);
    const c = scans.record('movies', scan([{ ...cool, windows: window }]));
    assert.deepEqual(c.comparison, { state: 'compared', links: 0, coverage: 0, changed: 0 });
  }
});

test('truncated or empty scans never imply a removal or allow comparison across a gap', () => {
  const scans = libraryScans();
  scans.record('movies', scan([warm]));
  const partial = scans.record('movies', scan([cool], true));
  assert.equal(partial.comparison.state, 'partial');
  assert.equal(partial.items[0].changes, undefined);
  const prior = scans.record('movies', scan([warm]));
  assert.equal(prior.comparison.state, 'previous-partial');
  assert.equal(prior.items[0].changes, undefined);
  assert.equal(scans.record('movies', scan([cool])).comparison.changed, 1);
  assert.equal(scans.record('movies', scan([])).comparison.changed, 0);
  assert.equal(scans.record('movies', scan([warm])).comparison.links, 0);
});

test('comparisons cover the full loaded list before paging, filtering or ordering', () => {
  const scans = libraryScans();
  const other = { ...warm, title: 'One More' };
  const rows = [warm, ...Array(49997).fill({ ...warm, title: 'Duplicate' }), other, { ...warm, linked: null }];
  scans.record('movies', scan(rows));
  const result = scans.record('movies', scan([{ ...other, linked: false }, cool]));
  assert.deepEqual(result.comparison, { state: 'compared', links: 1, coverage: 1, changed: 1 });
  assert.deepEqual(filterItems(result.items, '', '', '', '', true), [result.items[0]]);
  assert.deepEqual(filterItems(result.items, 'river', '', '', '', true), []);
});
