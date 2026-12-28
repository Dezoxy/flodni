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
const group = { app: 'sonarr', protocol: 'torrent', stage: 'staged', reason: 'none', outcome: 'unknown', count: 1 };
const held = { ...group, stage: 'on_hold', reason: 'readiness' };
const status = { sampled_at: 1798859045, usenet: 'enabled', history_checks: true,
  groups: [group, { ...group, app: 'radarr', protocol: 'usenet', stage: 'failed' }] };

test('full journal groups include jobs past the title limit and discard unexpected fields', async () => {
  const groups = [{ ...group, count: 200 }, { ...held, count: 31 }];
  const partial = { ...snapshot, truncated: true, total_jobs: 231, jobs: Array(200).fill(show) };
  const result = await load({ ...partial, status: { ...status, title: 'private',
    groups: groups.map(row => ({ ...row, message: 'private' })) } });
  assert.deepEqual(result, { ...partial, status: { ...status, groups } });
  assert.equal(jobCount(result, 200), '200 of 231 jobs loaded');
  for (const usenet of ['disabled', 'unavailable']) {
    const empty = { ...snapshot, jobs: [], total_jobs: 0, status: { ...status, usenet, history_checks: false, groups: [] } };
    assert.deepEqual(await load(empty), empty);
  }
});

test('torrent readiness holds remain distinct from Usenet holds in both lists', async () => {
  const job = { ...show, stage: 'on_hold', reason: 'readiness' };
  const data = { ...snapshot, jobs: [job, film], status: { ...status, groups: [held, status.groups[1]] } };
  assert.deepEqual(await load(data), data);
  assert.deepEqual(filterJobs(data.jobs, { group: 'held' }), [job]);
  assert.match(jobStatus(job).note, /readiness unconfirmed/i);
  for (const patch of [{ reason: 'unknown' }, { reason: 'temporary' }, { protocol: 'usenet' },
    { detail: 'private' }, { outcome: 'imported' }]) {
    assert.deepEqual(await load({ ...snapshot, jobs: [{ ...job, ...patch }, film] }), { error: 'Invalid Bridge response' });
  }
  for (const reason of ['temporary', 'interrupted', 'unknown']) {
    const groups = [held, { ...held, protocol: 'usenet', app: 'unknown', reason }];
    const jobs = [job, { ...film, stage: 'on_hold', reason, detail: '' }];
    const result = await load({ ...snapshot, jobs, status: { ...status, groups } });
    assert.deepEqual(result.status.groups, groups);
  }
});

test('invalid optional status is discarded without hiding usable jobs', async () => {
  const invalidGroups = [
    { stage: 'constructor' }, { app: 'toString' }, { protocol: 'private' }, { app: ['sonarr'] },
    { reason: 'rejected' }, { outcome: 'private' }, { stage: 'failed', outcome: 'imported' },
    { stage: 'on_hold', reason: 'temporary' }, { stage: 'on_hold', reason: 'readiness', protocol: 'usenet' },
    { app: 'unknown', outcome: 'failed' }, { count: 0 }, { count: 1.5 }, { count: '1' }, { count: 2 ** 53 },
  ].map(patch => ({ groups: [{ ...group, ...patch }, status.groups[1]] }));
  for (const patch of [
    { sampled_at: 0 }, { sampled_at: 253402300800 }, { sampled_at: '1' }, { usenet: 'private' },
    { history_checks: 'yes' }, { groups: null }, { groups: [group] }, { groups: [group, group] },
    { groups: [null, group] }, { usenet: 'disabled' }, { usenet: 'unavailable' },
    { history_checks: false, groups: [{ ...group, outcome: 'mixed' }, status.groups[1]] }, ...invalidGroups,
  ]) {
    assert.deepEqual(await load({ ...snapshot, status: { ...status, ...patch } }), snapshot);
  }
});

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

test('queue reasons stay separate from the history outcome and never copy client text', async () => {
  const match = { ...show, import_evidence: { targets: 3, imported: 0, failed: 0, ignored: 0 } };
  const expected = { ...snapshot, jobs: [match, film] };
  for (const [queue_reason, note] of [['import_blocked', 'Import blocked'], ['import_pending', 'Import pending']]) {
    const job = { ...match, queue_reason };
    const result = await load({ ...snapshot, jobs: [{ ...job, statusMessages: ['private'] }, film] });
    assert.deepEqual(result.jobs[0], job);
    assert.equal(jobStatus(result.jobs[0]).outcome, 'Unconfirmed');
    assert.equal(jobStatus(result.jobs[0]).queue, 'Sonarr queue · ' + note);
    assert.deepEqual(filterJobs(result.jobs, { queue: true, group: 'unresolved' }), [job]);
    assert.deepEqual(filterJobs(result.jobs, { queue: true, ignored: true }), []);
    assert.deepEqual(await load({ ...snapshot, jobs: [{ ...show, queue_reason }, { ...film, queue_reason }] }), snapshot);
    const partial = { ...match, outcome: 'partial', import_evidence: { ...match.import_evidence, imported: 1 } };
    assert.deepEqual((await load({ ...snapshot, jobs: [{ ...partial, queue_reason }, film] })).jobs[0], partial);
  }
  for (const queue_reason of ['private', 'constructor', '__proto__', ['import_pending'], {}, null, true]) {
    assert.deepEqual(await load({ ...snapshot, jobs: [{ ...match, queue_reason }, film] }), expected);
  }
});

test('ignored events narrow any group without changing the client outcome', () => {
  const unknown = { ...show, import_evidence: { targets: 3, imported: 0, failed: 0, ignored: 2 } };
  const clean = { ...show, import_evidence: { ...unknown.import_evidence, ignored: 0 } };
  const success = { ...show, outcome: 'imported', import_evidence: { ...unknown.import_evidence, imported: 3 } };
  const jobs = [show, clean, success, unknown, film];
  assert.deepEqual(filterJobs(jobs, { ignored: true }), [unknown, success]);
  assert.deepEqual(filterJobs(jobs, { ignored: true, group: 'unresolved' }), [unknown]);
  assert.deepEqual(filterJobs(jobs, { ignored: true, outcome: 'imported' }), [success]);
  assert.deepEqual(filterJobs(jobs, { ignored: true, protocol: 'usenet' }), []);
});

test('oldest first keeps zero ahead of unknown ages and preserves ties in Bridge order', () => {
  const newest = { ...show, age_seconds: 0 };
  const old = { ...show, age_seconds: 90000, outcome: 'imported' };
  const tied = { ...show, age_seconds: 90000 };
  const jobs = [film, newest, show, old, tied];
  assert.deepEqual(filterJobs(jobs, { oldest: true }), [old, tied, newest, film, show]);
  assert.deepEqual(filterJobs(jobs, { oldest: true, group: 'unresolved' }), [tied, newest, show]);
  assert.deepEqual(jobs, [film, newest, show, old, tied]);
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

test('job age distinguishes missing, invalid and fresh observations', async () => {
  for (const [seconds, age] of [[undefined, 'Age unknown'], [0, 'Age 0s'], [70, 'Age 1m'], [90000, 'Age 1d']]) {
    const jobs = snapshot.jobs.map(job => seconds === undefined ? job : { ...job, age_seconds: seconds });
    const result = await load({ ...snapshot, jobs });
    assert.deepEqual(result.jobs, jobs);
    for (const job of result.jobs) assert.equal(jobStatus(job).age, age);
  }
  for (const age_seconds of [-1, null, false, 1.1, 'private', 253402300800]) {
    const jobs = snapshot.jobs.map(job => ({ ...job, age_seconds, admitted_at: 123 }));
    assert.deepEqual(await load({ ...snapshot, jobs }), snapshot);
  }
});

test('target imports, explicit failures and ignored events stay distinct in each job', async () => {
  for (const [outcome, imported, failed] of [['unknown', 0, 0], ['imported', 3, 0], ['failed', 0, 3],
    ['partial', 1, 0], ['partial', 0, 1], ['mixed', 1, 1]]) {
    const job = { ...show, outcome, import_evidence: { targets: 3, imported, failed, ignored: 2 } };
    const body = { ...snapshot, jobs: [job, film] };
    assert.deepEqual(await load(body), body);
    const status = jobStatus(job);
    assert.ok(status.note.includes(imported + ' of 3 episodes imported'));
    assert.match(status.note, /2 ignored events/);
    if (failed) assert.ok(status.note.includes(failed + ' failed'));
    if (outcome === 'unknown') assert.equal(status.outcome, 'Unconfirmed');
  }
  const row = { ...show, outcome: 'partial' };
  const expected = { ...snapshot, jobs: [row, film] };
  for (const bad of [{ targets: 1 }, { ignored: -1 }, { ignored: 249 }, { ignored: true }, { ignored: 'private' },
    { failed: 1 }, { imported: -1 }, { imported: 0 }, { imported: 0.5 }, { private: 'private' }]) {
    const import_evidence = { targets: 3, imported: 1, failed: 0, ignored: 0, ...bad };
    assert.deepEqual(await load({ ...snapshot, jobs: [{ ...row, import_evidence }, film] }), expected);
  }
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

test('process observations and removals are optional, independent and bounded', async () => {
  const removals = { torrent_before_staging: 5, usenet_before_staging: 0 };
  const mounted_activity = { pending: 5, delayed: 1, limit: 8, delay_seconds: 60, refused: 0, followup_skipped: 0,
    first_attempts: 5, first_sampled: 2, first_busy: 1, first_timeout: 1, first_unavailable: 0, first_mismatch: 0,
    followup_attempts: 1, followup_sampled: 0, followup_busy: 0, followup_timeout: 0,
    followup_unavailable: 0, followup_mismatch: 0 };
  const body = { ...snapshot, status, removals, mounted_activity };
  assert.deepEqual(await load(body), body);
  assert.deepEqual((await load({ ...body, removals: { torrent_before_staging: 2 } })).removals,
    { torrent_before_staging: 2 });
  for (const bad of [null, {}, { torrent_before_staging: -1 }, { usenet_before_staging: false },
    { ...removals, private: 'private' }, { torrent_before_staging: 2 ** 53 }]) {
    assert.deepEqual(await load({ ...body, removals: bad }), { ...snapshot, status, mounted_activity });
  }
  for (const bad of [{ pending: 9 }, { delayed: 5 }, { delayed: 2 }, { delay_seconds: 10 },
    { first_busy: 4 }, { followup_sampled: 2 }, { first_busy: null }, { first_timeout: 1.5 },
    { refused: -1 }, { followup_skipped: 1 }, { private: 'private' }]) {
    assert.deepEqual(await load({ ...body, mounted_activity: { ...mounted_activity, ...bad } }),
      { ...snapshot, status, removals });
  }
  assert.deepEqual(await load({ ...body, version: 'unsupported' }), { error: 'Invalid Bridge response' });
});

test('mounted details require valid totals and cannot inflate unavailable or completed checks', async () => {
  const mounted_activity = { pending: 0, delayed: 0, limit: 8, delay_seconds: 60, refused: 0, followup_skipped: 0,
    first_attempts: 2, first_sampled: 0, first_busy: 0, first_timeout: 0, first_unavailable: 2, first_mismatch: 0,
    followup_attempts: 1, followup_sampled: 0, followup_busy: 0, followup_timeout: 0,
    followup_unavailable: 1, followup_mismatch: 0 };
  const mounted_details = { first_playback_guard: 1, first_missing_header: 1, first_helper_failure: 0, first_discarded: 4,
    followup_playback_guard: 0, followup_missing_header: 0, followup_helper_failure: 1, followup_discarded: 1 };
  const base = { ...snapshot, mounted_activity };
  assert.deepEqual(await load({ ...base, mounted_details }), { ...base, mounted_details });
  assert.deepEqual(await load({ ...snapshot, mounted_details }), snapshot);
  for (const bad of [{ private: 'private' }, { first_helper_failure: 1 }, { followup_missing_header: 1 },
    { followup_discarded: 2 }, { first_discarded: -1 }, { first_missing_header: 'private' },
    { first_discarded: 2 ** 53 }, { followup_discarded: 0.5 }, { first_playback_guard: null }]) {
    assert.deepEqual(await load({ ...base, mounted_details: { ...mounted_details, ...bad } }), base);
  }
});

test('stage timing separates waits and observed results, including a measured zero', async () => {
  const { stageTimes } = await import('../web/imports.mjs');
  const base = { admission: 0, staging: 1234 };
  const counts = { targets: 2, imported: 0, failed: 0, ignored: 0 };
  const waiting = { ...show, import_evidence: counts, timing_ms: { ...base, waiting: 62000 } };
  const read = async job => (await load({ ...snapshot, jobs: [job, film] })).jobs[0];
  assert.deepEqual(await read(waiting), waiting);
  assert.deepEqual(stageTimes(waiting), ['0 ms', '1.2 s', 'Waiting 1m 2s']);
  assert.deepEqual(stageTimes(show), ['Unknown', 'Unknown', 'Unknown']);
  assert.deepEqual(stageTimes(film), ['Unknown', 'Failed', 'Not staged']);
  assert.deepEqual(stageTimes({ ...show, stage: 'on_hold' }), ['Unknown', 'Held', 'Not staged']);
  assert.deepEqual(stageTimes({ ...show, stage: 'in_progress', timing_ms: base }), ['0 ms', '1.2 s so far', 'Not staged']);
  for (const outcome of ['imported', 'failed']) {
    const job = { ...show, outcome, import_evidence: { ...counts, [outcome]: 2 }, timing_ms: { ...base, confirmation: 0 } };
    assert.deepEqual(await read(job), job);
    assert.deepEqual(stageTimes(job), ['0 ms', '1.2 s', '0 ms']);
    assert.equal((await read({ ...job, timing_ms: waiting.timing_ms })).timing_ms, undefined);
  }
  for (const timing_ms of [null, [], { ...base, path: 0 }, { ...base, confirmation: 1 }, { ...base, waiting: 10 },
    { admission: 0 }, ...[1.2, false, -1, 'private', 2 ** 53, null].map(staging => ({ ...base, staging }))]) {
    assert.deepEqual(await read({ ...show, timing_ms }), show);
  }
});

test('all pages form one screened backlog, including equal titles and a last-page-only match', async () => {
  const { loadBacklog } = await import('../web/imports.mjs');
  const batch = 'ab'.repeat(16);
  const pages = Array.from({ length: 3 }, (_, page) => ({
    schema: 1, total_jobs: 401, version: snapshot.version, page, batch,
    jobs: page < 2 ? Array(200).fill({ ...show, private: 'discard' }) : [{ ...film, age_seconds: 90000, timing_ms: { admission: 0 } }],
    ...(page ? {} : { status: { ...status, groups: [{ ...group, count: 400 }, status.groups[1]] } }),
  }));
  const signal = new AbortController().signal;
  const progress = [];
  let next = 0;
  const all = await loadBacklog(signal, (...counts) => progress.push(counts), async (path, options) => {
    assert.equal(path, '/api/bridge/imports');
    assert.equal(options.cache, 'no-store');
    assert.equal(options.credentials, 'same-origin');
    assert.equal(options.mode, 'same-origin');
    assert.equal(options.redirect, 'error');
    assert.deepEqual(options.headers, { 'X-Flodni-Page': String(next), ...(next ? { 'X-Flodni-Batch': batch } : {}) });
    return Response.json(pages[next++]);
  });
  assert.equal(next, 3);
  assert.equal(all.jobs.length, 401);
  assert.deepEqual(all.jobs.at(-1).timing_ms, { admission: 0 });
  assert.equal(all.truncated, false);
  assert.equal(all.status.groups[0].count, 400);
  assert.equal(filterJobs(all.jobs, { query: 'series', app: 'sonarr' }).length, 400);
  assert.deepEqual(filterJobs(all.jobs, { query: 'film', protocol: 'usenet', group: 'failed' }), [all.jobs.at(-1)]);
  assert.equal(filterJobs(all.jobs, { oldest: true })[0].title, film.title);
  assert.doesNotMatch(JSON.stringify(all), /discard|abababab/);
  assert.deepEqual(progress.slice(0, 2), [[200, 401], [400, 401]]);
  for (const patch of [{ page: 0 }, { batch: 'cd'.repeat(16) }, { total_jobs: 402 }, { schema: 2 },
    { version: '2027.1.1' }, { jobs: [show] }, { jobs: Array(200).fill(film) }, { jobs: Array(200).fill({ ...show, title: '/private' }) }]) {
    let calls = 0;
    const rejected = await loadBacklog(signal, () => {}, async () => Response.json(calls++ ? { ...pages[1], ...patch } : pages[0]));
    assert.equal(calls, 2);
    assert.ok(rejected.error);
    assert.equal(rejected.jobs, undefined);
  }
  for (const code of [404, 409, 502]) {
    let calls = 0;
    const rejected = await loadBacklog(signal, () => {}, async () =>
      calls++ ? new Response('private', { status: code }) : Response.json(pages[0]));
    assert.equal(calls, 2);
    assert.equal(rejected.jobs, undefined);
    if (code === 409) assert.match(rejected.error, /expired/);
    assert.ok(rejected.error);
    assert.doesNotMatch(rejected.error, /private/);
  }
  const controller = new AbortController();
  const stopped = await loadBacklog(controller.signal, () => controller.abort(), async () => Response.json(pages[0]));
  assert.equal(stopped, undefined);
});

test('a late import page cannot publish after navigation or when the new snapshot is inconsistent', async () => {
  const { loadBacklog } = await import('../web/imports.mjs');
  const first = { schema: 1, total_jobs: 2, version: snapshot.version, page: 0, batch: 'ab'.repeat(16),
    jobs: [show, film], status };
  const nav = new AbortController();
  const stopped = await loadBacklog(nav.signal, () => {}, async (_, { signal }) => {
    nav.abort();
    assert.ok(signal.aborted);
    return Response.json(first);
  });
  assert.equal(stopped, undefined);
  const load = data => loadBacklog(new AbortController().signal, () => {}, async () => Response.json(data));
  assert.deepEqual(await load(first), { ...snapshot, status });
  for (const patch of [{ status: null }, { page: 1 }, { jobs: [film, film] }, { batch: 'unknown' },
    { total_jobs: 200001 }, { version: null }, { schema: '1' }]) {
    assert.ok((await load({ ...first, ...patch })).error);
  }
  assert.deepEqual((await load({ ...first, jobs: [], total_jobs: 0, status: { ...status, groups: [] } })).jobs, []);
});

test('both reads screen optional attempt tags independently of timing or unknown labels', async () => {
  const { loadBacklog } = await import('../web/imports.mjs');
  const attempt = 'ac'.repeat(16);
  for (const [extra, expected] of [
    [{ attempt }, attempt], [{ attempt, Attempt: attempt }, undefined],
    [{ attempt, title: 'Hidden title' }, undefined],
    [{ attempt: [attempt] }, undefined], [{ attempt: 9 }, undefined],
    [{ attempt: 'a'.repeat(31) }, undefined], [{ attempt: attempt.toUpperCase() }, undefined],
    [{ attempt: attempt + 'b' }, undefined],
  ]) {
    const data = { ...snapshot, jobs: [{ ...show, ...extra }, film] };
    const sampled = await load(data);
    assert.equal(sampled.jobs[0].attempt, expected);
    const all = await loadBacklog(new AbortController().signal, () => {},
      async () => Response.json({ ...data, status, schema: 1, page: 0, batch: 'fb'.repeat(16) }));
    assert.equal(all.jobs[0].attempt, expected);
  }
  const unknown = { ...show, attempt, stage: 'unknown', reason: 'unknown' };
  assert.equal((await load({ ...snapshot, jobs: [unknown, film] })).jobs[0].attempt, undefined);
});

test('selection and outcome changes require unique attempts on both sides before filtering', async () => {
  const { reviewJobs } = await import('../web/imports.mjs');
  const a = { ...show, attempt: 'ab'.repeat(16) };
  const b = { ...show, attempt: 'cd'.repeat(16) };
  const before = reviewJobs([a, b]);
  const prior = { attempts: before.attempts, selected: a.attempt };
  const newer = { ...a, outcome: 'imported' };
  const result = reviewJobs([b, newer], prior);
  assert.equal(result.selected, newer);
  assert.equal(result.changed.get(newer), 'Unconfirmed');
  assert.equal(result.changed.size, 1);
  assert.equal(result.matched, 2);
  assert.equal(reviewJobs([b, a], prior).changed.size, 0);
  for (const current of [[], [b], [{ ...newer, attempt: undefined }], [newer, { ...a, title: 'Other' }],
    [{ ...newer, app: 'radarr' }], [{ ...newer, protocol: 'usenet' }], [{ ...newer, title: 'Other' }]]) {
    const review = reviewJobs(current, prior);
    assert.equal(review.selected, undefined);
    assert.equal(review.changed.size, 0);
  }
  const duplicate = reviewJobs([a, { ...a }]);
  assert.ok(!duplicate.attempts.get(a.attempt));
  const ambiguous = reviewJobs([newer], { attempts: duplicate.attempts, selected: a.attempt });
  assert.equal(ambiguous.selected, undefined);
  assert.equal(ambiguous.changed.size, 0);
  const sameSecond = { ...a, age_seconds: 4 };
  const replacement = { ...sameSecond, attempt: b.attempt, outcome: 'failed' };
  assert.equal(reviewJobs([replacement], { attempts: reviewJobs([sameSecond]).attempts, selected: a.attempt }).selected, undefined);
});
