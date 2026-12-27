import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { view, readLibrary, project, filterItems, pageOf, episodeTag, libraryLayout } from '../web/movies-tv.mjs';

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
