import test from 'node:test';
import assert from 'node:assert/strict';
import { view, historyData, series, readHistory, groups, sourceTotals } from '../web/trends.mjs';

const today = '2028-03-01';
const row = { day: today, app: 'sonarr', protocol: 'usenet', counts: {
  jobs: 5, retries: 1, staged: 4, client_imported_jobs: 1, client_imported_rows: 12,
  client_unknown_jobs: 2, client_overflow_jobs: 1, client_unavailable_jobs: 1,
} };
const history = { status: 'ok', today, rows: [
  row, { ...row, app: 'radarr', counts: { jobs: 7 } },
  { ...row, protocol: 'torrent', day: '2028-02-29', counts: { jobs: 9, failed: 1 } },
  { ...row, day: '2028-02-24', counts: { jobs: 10 } },
  { ...row, day: '2028-02-23', counts: { jobs: 20 } },
  { ...row, day: '2028-02-01', counts: { jobs: 30 } },
] };
const data = historyData({ history });

test('chart source totals and the expanded breakdown share the same UTC window and gaps', () => {
  assert.deepEqual(sourceTotals(data, 7, 'jobs'), {
    all: 31n, 'sonarr-torrent': 9n, 'sonarr-usenet': 15n, 'radarr-torrent': null, 'radarr-usenet': 7n,
  });
  assert.deepEqual(sourceTotals(data, 1, 'client_imported_rows'), {
    all: 12n, 'sonarr-torrent': null, 'sonarr-usenet': 12n, 'radarr-torrent': null, 'radarr-usenet': null,
  });
});

test('Monitor navigation and independent metrics', () => {
  assert.deepEqual([view.id, view.group, view.title], ['trends', 'Monitor', 'Import trends']);
  assert.ok(groups.Jobs.client_imported_jobs);
  assert.ok(groups.Rows.client_imported_rows);
  assert.ok(groups.Stages.staged);
  for (const [key, total] of Object.entries({ jobs: 12, retries: 1, staged: 4,
    client_imported_jobs: 1, client_imported_rows: 12, client_unknown_jobs: 2,
    client_unavailable_jobs: 1, client_overflow_jobs: 1 })) {
    assert.equal(series(data, 1, key).total, BigInt(total));
  }
});

test('one, seven and thirty UTC days include today and handle leap days', () => {
  const week = series(data, 7, 'jobs');
  assert.equal(week.days[0].day, '2028-02-24');
  assert.equal(week.days.at(-1).day, today);
  assert.equal(week.days.at(-2).count, 9n);
  assert.equal(week.days[1].count, null);
  assert.equal(week.total, 31n);
  assert.equal(series(data, 30, 'jobs').total, 81n);
  assert.equal(series(data, 1, 'jobs', 'sonarr-usenet').total, 5n);
  assert.equal(series(data, 7, 'jobs', 'sonarr-torrent').total, 9n);
  assert.equal(series(data, 1, 'jobs', 'radarr-torrent').total, null);
  assert.equal(series(data, 1, 'client_failed_rows').total, null);
  assert.equal(series(historyData({ history: { ...history, rows: [] } }), 30, 'jobs').total, null);
});

test('large combined totals preserve exact observations', () => {
  const rows = history.rows.slice(0, 2).map(r => ({ ...r, counts: { jobs: Number.MAX_SAFE_INTEGER } }));
  assert.equal(series(historyData({ history: { ...history, rows } }), 1, 'jobs').total, 18014398509481982n);
});

test('reject bad source, date, duplicate and unsupported counts without exposing payload', () => {
  for (const invalid of [
    { ...history, today: '2028-02-30' }, { ...history, rows: [row, row] },
    { ...history, rows: Array(121).fill(row) }, { ...history, rows: null },
    ...[{ app: 'private' }, { protocol: 'private' }, { day: '2028-01-31' }, { day: '2028-03-02' },
      { day: '2028-02-30' }, { counts: { jobs: 0 } }, { counts: { jobs: -1 } },
      { counts: { jobs: Number.MAX_SAFE_INTEGER + 1 } }, { counts: { failed: 1 } },
      { protocol: 'torrent', counts: { held: 1 } }, { counts: { private: 1 } },
    ].map(fields => ({ ...history, rows: [{ ...row, ...fields }] })),
  ]) {
    const result = historyData({ history: invalid });
    assert.match(result.error, /Invalid/);
    assert.doesNotMatch(JSON.stringify(result), /private/);
  }
  const clean = historyData({ jobs: ['private'], history: { ...history, error: 'private',
    rows: [{ ...row, title: 'private' }] } });
  assert.equal(clean.error, undefined);
  assert.doesNotMatch(JSON.stringify([clean, ...clean.rows]), /private/);
});

test('absent, busy and degraded snapshots remain distinct from readable empty history', () => {
  assert.match(historyData({ jobs: [] }).error, /not available/);
  for (const status of ['busy', 'degraded']) {
    assert.match(historyData({ history: { status, today, rows: [] } }).error, new RegExp(status));
  }
  assert.equal(historyData({ history: { status: 'ok', today, rows: [] } }).error, undefined);
});

test('same-origin request honors cancellation and keeps errors private', async () => {
  const controller = new AbortController();
  const result = await readHistory(controller.signal, async (path, opts) => {
    assert.equal(path, '/api/bridge');
    assert.equal(opts.redirect, 'error');
    assert.equal(opts.mode, 'same-origin');
    assert.equal(opts.cache, 'no-store');
    return Response.json({ history });
  });
  assert.deepEqual(result, data);
  for (const [status, message] of [[404, /disabled/], [502, /unavailable/], [401, /Sign in/]]) {
    const failure = await readHistory(controller.signal, async () => new Response('private', { status }));
    assert.match(failure.error, message);
    assert.doesNotMatch(failure.error, /private/);
  }
  controller.abort();
  const cancelled = await readHistory(controller.signal, () => assert.fail('Cancelled view requested data'));
  assert.equal(cancelled, null);
});

test('the UTC comparison pairs independent observations without inventing matching cohorts', async () => {
  const { comparison } = await import('../web/trends.mjs');
  const source = historyData({ history: { ...history, rows: [
    row, { ...row, day: '2028-02-29', counts: { client_imported_jobs: 10, client_imported_rows: 13 } },
    { ...row, app: 'radarr', day: '2028-02-27', counts: { staged: Number.MAX_SAFE_INTEGER } },
  ] } });
  const result = comparison(source, 7, 'all');
  assert.deepEqual(result.days.slice(-3), [
    { day: '2028-02-28', staged: null, confirmed: null },
    { day: '2028-02-29', staged: null, confirmed: 10n },
    { day: today, staged: 4n, confirmed: 1n },
  ]);
  assert.equal(result.staged, BigInt(Number.MAX_SAFE_INTEGER) + 4n);
  assert.equal(result.confirmed, 11n);
  assert.equal(comparison(source, 1, 'radarr-usenet').staged, null);
  assert.equal(comparison(source, 30, 'sonarr-usenet').staged, 4n);
  assert.equal(comparison(source, 30, 'radarr-usenet').confirmed, null);
});

test('submission days preserve denominators and withhold rates when outcomes or coverage are incomplete', async () => {
  const { submissionSeries } = await import('../web/trends.mjs');
  const counts = { accepted: 5, pending: 0, imported: 4, failed: 1, partial: 0, mixed: 0, unknown: 0 };
  const make = rows => historyData({ history, submissions: { today, rows } });
  const clean = make([{ ...row, counts }]);
  const one = submissionSeries(clean, 1, 'sonarr-usenet');
  assert.equal(one.total.accepted, 5n);
  assert.equal(one.total.unknown, 0n);
  assert.equal(one.rate, '80%');
  const gap = submissionSeries(clean, 7, 'all');
  assert.equal(gap.gap, true);
  assert.equal(gap.rate, null);
  assert.equal(gap.days[0].counts, null);
  assert.equal(submissionSeries(clean, 1, 'radarr-torrent').total, null);
  for (const key of ['pending', 'mixed', 'partial', 'unknown']) {
    const partial = make([{ ...row, counts: { ...counts, imported: 3, [key]: 1 } }]);
    assert.equal(submissionSeries(partial, 1, 'sonarr-usenet').rate, null);
  }
  assert.equal(submissionSeries(data, 7, 'all'), null);
  for (const bad of [{...counts, pending: null}, {...counts, unknown: 1}, {...counts, private: 0}]) {
    const suspect = make([{ ...row, counts: bad }]);
    assert.equal(submissionSeries(suspect, 1, 'all'), null);
    assert.equal(series(suspect, 1, 'jobs').total, 12n);
  }
});

test('unavailable event history cannot establish a disagreement or an import rate', async () => {
  const { submissionSeries } = await import('../web/trends.mjs');
  const counts = { accepted: 5, pending: 0, imported: 5, failed: 0, partial: 0, mixed: 0, unknown: 0 };
  const submissions = { today, rows: [{ ...row, counts }] };
  for (const events of [undefined, { status: 'busy' }, { status: 'degraded' }]) {
    const sample = submissionSeries(historyData({ history: events, submissions }), 1, 'sonarr-usenet');
    assert.equal(sample.gap, false);
    assert.equal(sample.unavailable, true);
    assert.equal(sample.days[0].gap, false);
    assert.equal(sample.rate, null);
    assert.equal(sample.days[0].rate, null);
    assert.equal(sample.total.imported, 5n);
  }
  const mismatch = submissionSeries(historyData({ history: { ...history, rows: [] }, submissions }), 1, 'all');
  assert.equal(mismatch.gap, true);
  assert.equal(mismatch.unavailable, false);
  assert.equal(mismatch.rate, null);
});
