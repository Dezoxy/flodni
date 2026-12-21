import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { view, loadImports, filterJobs, jobStatus, jobCount } from '../web/imports.mjs';

const show = {
  title: 'Series S01E02', app: 'sonarr', protocol: 'torrent',
  stage: 'staged', outcome: 'unknown', reason: 'none', detail: '',
};
const film = {
  title: 'Film (2024)', app: 'radarr', protocol: 'usenet', stage: 'failed',
  outcome: 'unknown', reason: 'rejected', detail: 'archive_header.checksum',
};
const snapshot = { version: '2026.12.1', jobs: [show, film], truncated: false, total_jobs: 2 };
const load = data => loadImports(new AbortController().signal, async () => Response.json(data));

test('Imports registers under Library and requests one private snapshot per render', async () => {
  assert.deepEqual([view.id, view.group, view.title], ['imports', 'Library', 'Imports']);
  assert.equal(typeof view.render, 'function');
  let calls = 0;
  let received;
  const controller = new AbortController();
  const result = await loadImports(controller.signal, async (path, options) => {
    calls++;
    received = { path, options };
    return Response.json(snapshot);
  });
  assert.equal(calls, 1);
  assert.equal(received.path, '/api/bridge');
  const options = received.options;
  assert.equal(options.method ?? 'GET', 'GET');
  assert.equal(options.cache, 'no-store');
  assert.equal(options.mode, 'same-origin');
  assert.equal(options.credentials, 'same-origin');
  assert.equal(options.redirect, 'error');
  assert.ok(options.signal instanceof AbortSignal);
  assert.deepEqual(result, snapshot);
});

test('unexpected success fields cannot supply an error label or private job text', async () => {
  const result = await load({
    ...snapshot, error: 'private upstream error', jobs: [{ ...show, message: 'private details' }, film],
  });
  assert.deepEqual(result, snapshot);
  assert.equal(result.error, undefined);
});

test('navigation cancels the request and a late success cannot replace the next view', async () => {
  const controller = new AbortController();
  const result = await loadImports(controller.signal, async (_, { signal }) => {
    controller.abort();
    assert.ok(signal.aborted);
    return Response.json(snapshot);
  });
  assert.equal(result, undefined);
});

test('disabled and unavailable differ from an empty successful snapshot', async () => {
  const empty = { ...snapshot, jobs: [], total_jobs: 0 };
  assert.deepEqual(await load(empty), empty);
  for (const [status, error] of [
    [401, 'Sign-in required'], [403, 'Access denied'], [404, 'Bridge disabled'],
    [502, 'Bridge unavailable'], [503, 'Bridge unavailable'],
  ]) {
    const result = await loadImports(new AbortController().signal,
      async () => new Response('private failure', { status }));
    assert.deepEqual(result, { error });
  }
  for (const [failure, error] of [
    [new Error('private'), 'Bridge unavailable'],
    [new DOMException('private', 'TimeoutError'), 'Bridge timed out'],
    [new SyntaxError('private'), 'Invalid Bridge response'],
  ]) {
    assert.deepEqual(await loadImports(new AbortController().signal, async () => { throw failure; }), { error });
  }
});

test('inconsistent counts, unsafe titles, impossible states and malformed rows fail closed', async () => {
  for (const invalid of [
    null, {}, { ...snapshot, version: 'private' }, { ...snapshot, total_jobs: 3 },
    { ...snapshot, total_jobs: -1 }, { ...snapshot, truncated: true },
    { ...snapshot, total_jobs: 201, jobs: Array(201).fill(show) },
    ...[null, { ...show, app: 'constructor' }, { ...show, stage: 'private' },
      { ...show, title: '<script>private</script>' }, { ...show, title: 'é'.repeat(81) },
      { ...show, title: '/private/path' }, { ...show, title: 'a'.repeat(40) },
      { ...show, title: 'Film [abcd1234-dead-beef-abcd-deadbeefabcd]' },
      { ...show, app: { toString: 'private' } },
      { ...film, outcome: 'imported' }, { ...film, reason: 'none' },
      { ...film, detail: 'private error text' },
    ].map(row => ({ ...snapshot, jobs: [show, row] })),
  ]) {
    assert.deepEqual(await load(invalid), { error: 'Invalid Bridge response' });
  }
});

test('counts distinguish filtered results from an incomplete snapshot', async () => {
  const partial = { ...snapshot, total_jobs: 231, truncated: true, jobs: Array(200).fill(show) };
  assert.deepEqual(await load(partial), partial);
  assert.equal(jobCount(partial, 5), '5 matches · 200 of 231 jobs loaded');
  assert.equal(jobCount(partial, 200), '200 of 231 jobs loaded');
  assert.equal(jobCount(snapshot, 2), '2 jobs');
  assert.equal(jobCount(snapshot, 1), '1 match · 2 jobs');
});

test('search is literal and combines with all four independent filters', () => {
  const imported = { ...show, outcome: 'imported' };
  const jobs = [show, imported, film];
  assert.deepEqual(filterJobs(jobs, { query: '  sERies S01 ' }), [show, imported]);
  assert.deepEqual(filterJobs(jobs, { query: '.*' }), []);
  assert.deepEqual(filterJobs(jobs, { query: '(2024)' }), [film]);
  assert.deepEqual(filterJobs(jobs, { app: 'radarr' }), [film]);
  assert.deepEqual(filterJobs(jobs, { protocol: 'torrent' }), [show, imported]);
  assert.deepEqual(filterJobs(jobs, { stage: 'failed' }), [film]);
  assert.deepEqual(filterJobs(jobs, { outcome: 'imported' }), [imported]);
  assert.deepEqual(filterJobs(jobs, { app: 'sonarr', protocol: 'usenet' }), []);
  assert.deepEqual(filterJobs(jobs, {
    app: 'sonarr', protocol: 'torrent', stage: 'staged', outcome: 'imported', query: 'S01',
  }), [imported]);
});

test('quick filters use both Bridge and client outcomes without reordering the snapshot', () => {
  const active = { ...show, stage: 'in_progress' };
  const held = { ...film, stage: 'on_hold', reason: 'temporary', detail: '' };
  const imported = { ...show, outcome: 'imported' };
  const mixed = { ...show, outcome: 'mixed' };
  const failed = { ...show, outcome: 'failed' };
  const unknown = { ...show, stage: 'unknown', reason: 'unknown' };
  const unavailable = { ...show, outcome: 'unavailable' };
  const partial = { ...show, outcome: 'partial' };
  const jobs = Object.freeze([imported, show, held, mixed, active, unknown, film, unavailable, partial, failed]);
  const groups = {
    failed: [mixed, film, failed], held: [held], active: [active],
    unresolved: [show, unknown, unavailable, partial], imported: [imported],
  };
  assert.deepEqual(filterJobs(jobs, { group: 'all' }), Object.values(groups).flat());
  for (const [group, expected] of Object.entries(groups)) {
    assert.deepEqual(filterJobs(jobs, { group }), expected);
  }
  assert.deepEqual(filterJobs(jobs, { group: 'failed', stage: 'staged' }), [mixed, failed]);
  assert.deepEqual(filterJobs(jobs, { group: 'held', outcome: 'unstaged' }), [held]);
  assert.deepEqual(filterJobs(jobs, { group: 'unresolved', query: 'film' }), []);
});

test('staging cannot confirm import and a hold cannot identify a missing article', () => {
  assert.equal(jobStatus(show).outcome, 'Unconfirmed');
  assert.equal(jobStatus({ ...show, stage: 'in_progress' }).outcome, 'Pending');
  assert.equal(jobStatus({ ...show, outcome: 'imported' }).outcome, 'Imported');
  for (const outcome of ['partial', 'mixed', 'failed', 'unavailable']) {
    assert.notEqual(jobStatus({ ...show, outcome }).outcome, 'Imported');
  }
  const held = { ...film, stage: 'on_hold', reason: 'temporary', detail: '' };
  assert.match(jobStatus(held).note, /temporary/i);
  assert.match(jobStatus({ ...held, reason: 'interrupted' }).note, /restart/i);
  assert.match(jobStatus(film).note, /checksum/i);
  assert.match(jobStatus({ ...film, detail: 'article_missing' }).note, /missing/i);
  for (const detail of ['', 'archive_header.samples_only', 'constructor', 'private']) {
    assert.doesNotMatch(jobStatus({ ...film, detail }).note, /missing|sample|constructor|private/i);
  }
});

test('titles and filters stay local text without HTML injection, logging or storage', async () => {
  const source = await readFile(new URL('../web/imports.mjs', import.meta.url), 'utf8');
  assert.doesNotMatch(source, /innerHTML|outerHTML|insertAdjacentHTML|localStorage|sessionStorage|console\.|setInterval/);
});
