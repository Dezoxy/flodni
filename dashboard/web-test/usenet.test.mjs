import test from 'node:test';
import assert from 'node:assert/strict';
import { view, usenetSnapshot, currentIssues, historySnapshot, trend, watchUsenet } from '../web/usenet.mjs';

const catalog = { usage_known: false, used_bytes: null, limit_bytes: 4096,
  releases: 1, locked: 1, invalid: 0, unloaded: 2, remnants: 0 };
const window_cache = { enabled: true, ready: true, used_bytes: 0, limit_bytes: 32768,
  hits: 9, misses: 2, writes: 5, refusals: 0, evictions: 1, corrupt: 0 };
const window_warmup = { enabled: true, ready: true, queued: 1, inflight: true, paused: true,
  enqueued: 9, dropped: 2, completed: 3, skipped: 2, failed: 1, pauses: 1, canceled: 1,
  fetch_starts: 5, estimated_bytes: 2048, fetched_bytes: 1900 };
const usenet = { enabled: true, ready: true, degraded: true, connections: 8,
  catalog, window_cache, window_warmup };
const today = '2027-01-02';
const row = { day: today, app: 'sonarr', protocol: 'usenet', counts: {
  rejected: 2, held: 1, admission_failed: 3, client_failed_jobs: 1, client_failed_rows: 5,
  client_mixed_jobs: 6, staged: 4,
} };
const history = { status: 'ok', today, rows: [
  row, { ...row, app: 'radarr', counts: { rejected: 1 } },
  { ...row, protocol: 'torrent', counts: { client_failed_jobs: 12, failed: 3 } },
  { ...row, day: '2026-12-27' }, { ...row, day: '2026-12-26' }, { ...row, day: '2026-12-04' },
] };

test('the Usenet monitor keeps degraded readiness, unknown usage and known zero distinct', () => {
  assert.deepEqual([view.id,view.title,view.group,view.icon], ['usenet','Usenet','Monitor','usenet']);
  const data = usenetSnapshot({ usenet: { ...usenet, reason: 'private', catalog: { ...catalog, id: 'private' } } });
  assert.deepEqual(data, usenet);
  const local = { ...usenet, enabled: false, ready: false, connections: 0, degraded: false,
    window_cache: { ...window_cache, enabled: false, ready: false, used_bytes: null },
    window_warmup: { ...window_warmup, enabled: false, ready: false } };
  assert.deepEqual(usenetSnapshot({ usenet: local }), local);
  assert.match(usenetSnapshot({}).error, /version/i);
});

test('Usenet flags current conditions separately from cumulative failures, refusals and drops', () => {
  const local = { ...usenet, degraded: false, catalog: { ...catalog, invalid: 0, locked: 0, unloaded: 0, remnants: 0 },
    window_warmup: { ...window_warmup, paused: false }, window_cache: { ...window_cache, refusals: 1, corrupt: 3 } };
  assert.deepEqual(currentIssues(local), []);
  assert.deepEqual(currentIssues({ ...local, enabled: false }), []);
  assert.deepEqual(currentIssues({ ...local, catalog: { ...catalog, invalid: 3, remnants: 1 },
    window_cache: { ...window_cache, used_bytes: window_cache.limit_bytes }, window_warmup }),
    ['Invalid manifests · 3', 'Locked · 1', 'Unloaded · 2', 'Remnants · 1', 'Window cache at limit', 'Warmup paused']);
  assert.deepEqual(currentIssues({ ...usenet, ready: false, window_cache: { ...window_cache, ready: false },
    window_warmup: { ...window_warmup, ready: false } }), ['Window cache unavailable', 'Warmup unavailable']);
  assert.deepEqual(currentIssues({ ...local, window_cache: { ...window_cache, enabled: false, ready: false },
    window_warmup: { ...window_warmup, enabled: false, ready: false } }), []);
  assert.deepEqual(currentIssues({ ...local, catalog: { ...local.catalog, used_bytes: 4097, usage_known: true } }),
    ['Catalog at limit']);
});

test('bad fields never become measurements', () => {
  for (const bad of [null, { ...usenet, connections: -1 }, { ...usenet, ready: 'true' },
    { ...usenet, catalog: { ...catalog, used_bytes: 0 } },
    { ...usenet, window_cache: { ...window_cache, used_bytes: null } },
    { ...usenet, window_warmup: { ...window_warmup, queued: 1.1 } },
    { ...usenet, window_warmup: { ...window_warmup, paused: 1 } }]) {
    assert.match(usenetSnapshot({ usenet: bad }).error, /invalid/i);
  }
});

test('UTC calendar windows combine both apps and exclude torrent and mixed outcomes', () => {
  const snapshot = historySnapshot({ jobs: [{ title: 'private' }], history });
  const result = trend(snapshot, 1);
  assert.equal(result.days.length, 1);
  assert.deepEqual(result.totals, { rejected: 3n, held: 1n, admission_failed: 3n,
    client_failed_jobs: 1n, client_failed_rows: 5n });
  const week = trend(snapshot, 7);
  assert.equal(week.days[0].day, '2026-12-27');
  assert.equal(week.days.at(-1).day, today);
  assert.equal(week.totals.rejected, 5n);
  assert.equal(week.days[1].counts.held, 0n);
  const month = trend(snapshot, 30);
  assert.equal(month.days[0].day, '2026-12-04');
  assert.equal(month.totals.rejected, 9n);
  assert.equal(trend(snapshot, 31), undefined);
});

test('leap day and large totals remain exact', () => {
  const large = { ...row, day: '2028-02-29', counts: { held: Number.MAX_SAFE_INTEGER } };
  const data = historySnapshot({ history: { ...history, today: '2028-03-01',
    rows: [large, { ...large, app: 'radarr' }] } });
  const result = trend(data, 7);
  assert.equal(result.days.at(-2).day, large.day);
  assert.equal(result.totals.held, 18014398509481982n);
});

test('only healthy empty history means no observations', () => {
  assert.equal(trend(historySnapshot({ history: { ...history, rows: [] } }), 7).totals.held, 0n);
  for (const bad of [undefined, null, { ...history, status: 'busy', rows: [] },
    { ...history, status: 'degraded', rows: [] }, { ...history, status: 'private' },
    { ...history, today: '2027-02-29' }, { ...history, rows: [row,row] },
    { ...history, rows: Array(121).fill(row) }]) {
    const result = historySnapshot({ history: bad });
    assert.ok(result.error);
    assert.doesNotMatch(result.error, /private/);
  }
  for (const patch of [{ counts: { rejected: -1 } }, { counts: { held: 0 } },
    { counts: { held: 2 ** 53 } }, { day: '2026-12-03' }, { day: '2027-01-03' },
    { day: '2026-12-32' }, { app: 'private' }, { protocol: 'private' }, { counts: [] }]) {
    assert.match(historySnapshot({ history: { ...history, rows: [{ ...row, ...patch }] } }).error, /invalid/i);
  }
});

async function loadUsenet(signal, request) {
  const c = new AbortController();
  try {
    return await watchUsenet(AbortSignal.any([signal, c.signal]), data => data, data => data, new EventTarget(), request);
  } finally { c.abort(); }
}

test('one bounded request per source, independent failures and private results', async () => {
  const calls = [];
  const c = new AbortController();
  const result = await loadUsenet(c.signal, async (path, options) => {
    calls.push(path);
    assert.equal(options.credentials, 'same-origin');
    assert.equal(options.mode, 'same-origin');
    assert.equal(options.redirect, 'error');
    assert.equal(options.cache, 'no-store');
    assert.ok(options.signal instanceof AbortSignal);
    return path === '/api/core' ? Response.json({ usenet }) : new Response('private', { status: 404 });
  });
  assert.deepEqual(calls, ['/api/core','/api/bridge']);
  assert.deepEqual(result.core, usenet);
  assert.match(result.bridge.error, /configure/i);
  for (const [response, pattern] of [
    [new Response('private', { status: 401 }), /sign in/i],
    [new Response('private', { status: 403 }), /access denied/i],
    [new Response('private', { status: 502 }), /unavailable/i],
    [new Response('private'), /invalid/i], [new Error('private'), /unavailable/i],
    [new DOMException('private','TimeoutError'), /timed out/i],
  ]) {
    const data = await loadUsenet(c.signal, async path => {
      if (path === '/api/bridge') return Response.json({ history });
      if (response instanceof Error) throw response;
      return response;
    });
    assert.match(data.core.error, pattern);
    assert.doesNotMatch(data.core.error, /private/);
    assert.equal(trend(data.bridge, 1).totals.held, 1n);
  }
});

test('cancellation discards delayed results and skips new requests', async () => {
  const c = new AbortController();
  let calls = 0;
  const request = async path => {
    calls++;
    await Promise.resolve();
    c.abort();
    return Response.json(path === '/api/core' ? { usenet } : { history });
  };
  assert.equal(await loadUsenet(c.signal, request), undefined);
  assert.equal(await loadUsenet(c.signal, request), undefined);
  assert.equal(calls, 2);
});

test('a delayed Bridge never blocks Core polls and completed history stays manual', async t => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  const c = new AbortController();
  t.after(() => c.abort());
  const page = new EventTarget();
  function hide(hidden) {
    page.hidden = hidden;
    page.dispatchEvent(new Event('visibilitychange'));
  }
  const calls = [], local = [], reports = [];
  const request = (url, opts) => new Promise(resolve => calls.push({ url, opts, resolve }));
  const flush = () => new Promise(resolve => setImmediate(resolve));
  hide(true);
  await watchUsenet(c.signal, data => local.push(data), data => reports.push(data), page, request);
  t.mock.timers.tick(10000);
  assert.equal(calls.length, 0);
  hide(false);
  assert.deepEqual(calls.map(c => c.url), ['/api/core', '/api/bridge']);
  hide(true);
  assert.ok(calls.every(c => c.opts.signal.aborted));
  calls[0].resolve(Response.json({ usenet }));
  calls[1].resolve(Response.json({ history }));
  await flush();
  assert.ok(!local.at(-1));
  assert.equal(reports.length, 0);
  hide(false);
  calls[2].resolve(Response.json({ usenet }));
  await flush();
  assert.deepEqual(local.at(-1), usenet);
  t.mock.timers.tick(1999);
  assert.equal(calls.length, 4);
  t.mock.timers.tick(1);
  assert.equal(calls[4].url, '/api/core');
  calls[3].resolve(Response.json({ history }));
  await flush();
  assert.equal(reports.length, 1);
  t.mock.timers.tick(10000);
  assert.equal(calls.length, 5);
  hide(true);
  assert.ok(calls[4].opts.signal.aborted);
  hide(false);
  assert.deepEqual(calls.slice(5).map(c => c.url), ['/api/core']);
  c.abort();
  assert.ok(calls[5].opts.signal.aborted);
  hide(true);
  hide(false);
  t.mock.timers.tick(10000);
  assert.equal(calls.length, 6);
});

test('the initial announcement uses the latest Core panel when Bridge finishes', async t => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  const flush = () => new Promise(resolve => setImmediate(resolve));
  for (const hide of [false, true]) {
    const c = new AbortController();
    t.after(() => c.abort());
    const page = new EventTarget();
    const calls = [], displayed = [];
    const request = (url, opts) => new Promise(resolve => calls.push({ url, opts, resolve }));
    const result = watchUsenet(c.signal, data => {
      const message = !data ? 'Paused' : data.error || 'Ready';
      displayed.push(message);
      return message;
    }, () => 'History refreshed', page, request);
    calls[0].resolve(Response.json({ usenet }));
    await flush();
    t.mock.timers.tick(2000);
    calls[2].resolve(new Response(null, { status: 502 }));
    await flush();
    assert.equal(displayed[0], 'Ready');
    assert.match(displayed[1], /Core unavailable/);
    if (hide) {
      page.hidden = true;
      page.dispatchEvent(new Event('visibilitychange'));
      assert.ok(calls[1].opts.signal.aborted);
      assert.equal(displayed.at(-1), 'Paused');
    }
    calls[1].resolve(Response.json({ history }));
    assert.deepEqual(await result, { core: displayed.at(-1), bridge: hide ? undefined : 'History refreshed' });
    c.abort();
  }
});

test('Bridge probe activity is independent of the daily store, with bounded counts and no invented means', async () => {
  const activity = { slots_active: 1, slots_peak: 2, slots_limit: 2, wait_ms: 0, wait_count: 0,
    probe_ms: 0, probe_count: 0, retries: 0, refusals: 1, admission_unavailable: 0, invalid_upload: 0,
    upload_busy: 1, slots_busy: 0, admission_rejected: 0, article_missing: 0, core_busy: 0, core_timeout: 0,
    core_failure: 0, core_malformed: 0, core_storage: 0, provider_timeout: 0, provider_other: 0, staging_failure: 1,
    bridge_storage: 1, journal_failure: 0, worker_failure: 0, transport_failure: 0 };
  const read = async patch => (await loadUsenet(new AbortController().signal,
    async path => Response.json(path === '/api/core' ? { usenet } :
      { version: '2026.12.1', history, usenet_activity: activity, ...patch }))).bridge;
  const result = await read({ history: undefined });
  assert.match(result.history.error, /omitted/i);
  assert.deepEqual(result.activity, activity);
  const completed = { ...activity, wait_count: 2, wait_ms: 5, probe_count: 2, probe_ms: 500, core_busy: 2 };
  assert.deepEqual(await read({ usenet_activity: completed }), { history: historySnapshot({ history }), activity: completed });
  for (const bad of [{ private: 'private' }, { probe_ms: 1 }, { wait_ms: 1 }, { wait_count: 1 }, { probe_count: 1 },
    { slots_active: 3 }, { slots_peak: 3 }, { slots_limit: 3 }, { retries: 2 ** 53 }, { slots_busy: 1 },
    { provider_other: 1 }, { bridge_storage: 2 }, { probe_count: null }, { slots_busy: -1 }]) {
    assert.deepEqual(await read({ usenet_activity: { ...activity, ...bad } }), historySnapshot({ history }));
  }
  assert.deepEqual(await read({ usenet_activity: undefined }), historySnapshot({ history }));
  assert.deepEqual(await read({ version: 'unsupported' }), historySnapshot({ history }));
});

test('retained admission is independent of daily rows, process counters and recent samples', async () => {
  const counts = { new_jobs: 0, retries: 1, refused_retries: 1, deduplicated_posts: 2,
    refusals: 1, admission_unavailable: 0, invalid_upload: 0, upload_busy: 0, slots_busy: 1,
    admission_rejected: 0, article_missing: 0, core_busy: 0, core_timeout: 0, core_failure: 0,
    core_malformed: 0, core_storage: 0, provider_timeout: 2, provider_other: 0, staging_failure: 1,
    bridge_storage: 1, journal_failure: 0, worker_failure: 0, transport_failure: 0 };
  const full = { today, days: 30, status: 'ok', counts, samples: 256, window: 256,
    wait_p95_ms: 0, wait_p99_ms: 1, probe_p95_ms: 50, probe_p99_ms: Number.MAX_SAFE_INTEGER };
  const read = async (patch, extra = {}) => (await loadUsenet(new AbortController().signal,
    async path => Response.json(path === '/api/core' ? { usenet } :
      { version: '2026.12.1', usenet_admission: { ...full, ...patch }, ...extra }))).bridge;
  const valid = await read({});
  assert.deepEqual(valid.admission, full);
  assert.match(valid.history.error, /omitted/i);
  assert.equal(valid.activity, undefined);
  const degraded = { ...full, status: 'degraded', counts: {} };
  assert.deepEqual((await read(degraded)).admission, degraded);
  const empty = { ...full, samples: 0, wait_p95_ms: null, wait_p99_ms: null, probe_p95_ms: null, probe_p99_ms: null };
  assert.deepEqual((await read(empty)).admission, empty);
  const saturated = { ...counts, slots_busy: Number.MAX_SAFE_INTEGER, refusals: Number.MAX_SAFE_INTEGER, upload_busy: 5 };
  assert.deepEqual((await read({ counts: saturated })).admission.counts, saturated);
  for (const bad of [{ samples: 257 }, { samples: 1 }, { samples: 0 }, { ...empty, wait_p99_ms: 0 },
    { today: '2027-02-29' }, { window: 257 }, { days: 29 }, { private: 1 }, { status: 'busy' },
    { status: 'degraded' }, { counts: {} }, { status: 'degraded', counts: [] }, { wait_p95_ms: 3 },
    { probe_p99_ms: 2 ** 53 }, { probe_p95_ms: null }, { wait_p99_ms: -1 }, { samples: 1.5 },
    ...[{ new_jobs: 2 ** 53 }, { deduplicated_posts: -1 }, { private: 1 }, { refused_retries: 2 },
      { slots_busy: 2 }, { provider_timeout: undefined }, { bridge_storage: 2 }].map(patch => ({ counts: { ...counts, ...patch } }))]) {
    assert.deepEqual(await read(bad, { history }), historySnapshot({ history }));
  }
});

test('provider evidence separates active transfers, quiet intervals and unavailable rates', async () => {
  const { providerSignal } = await import('../web/usenet.mjs');
  const idle = { ...usenet, io: { connected_sockets: 8, active_transfers: 0 }, sampleUntil: 100,
    traffic: { usenet_bps: 0, usenet_delivery_bps: 400 } };
  assert.equal(providerSignal(idle, 99), 'No payload this interval');
  assert.equal(providerSignal({ ...idle, io: { active_transfers: 4 } }, 99), 'Requests outstanding');
  assert.equal(providerSignal({ ...idle, traffic: { usenet_bps: 2 } }, 99), 'Receiving payload');
  assert.equal(providerSignal({ ...idle, traffic: undefined }, 99), 'Rates unavailable');
  assert.equal(providerSignal(idle, 100), 'Rates unavailable');
});

test('BODY observations are optional, visibility gated and checked as a single bounded window', () => {
  const full = { samples: 64, verified: 0, missing: 60, timeout: 1, canceled: 1, invalid: 1, unconfirmed: 1,
    latest: 'missing', age_seconds: 0, verified_age_seconds: 400 };
  const idle = { samples: 0, verified: 0, missing: 0, timeout: 0, canceled: 0, invalid: 0, unconfirmed: 0,
    latest: 'none', age_seconds: null, verified_age_seconds: null };
  const first = { ...idle, samples: 1, latest: 'verified', verified: 1, age_seconds: 0, verified_age_seconds: 0 };
  const read = (body, extra = {}) => usenetSnapshot({ usenet, uptime_seconds: 500, sessions_visible: true, usenet_body: body, ...extra });
  for (const body of [idle, first, full, { ...full, verified_age_seconds: null }]) {
    assert.deepEqual(read(body).body, body);
  }
  for (const body of [null, {}, { ...full, latest: 'constructor' }, { ...full, latest: 'verified' },
    { ...full, latest: ['missing'] }, { ...full, latest: 'private' }, { ...full, timeout: -1 },
    { ...full, missing: 61, samples: 65 }, { ...full, timeout: 0.1 }, { ...full, age_seconds: 401 },
    { ...full, age_seconds: null }, { ...full, canceled: '0' }, { ...full, unconfirmed: 0 },
    { ...first, verified_age_seconds: null }, { ...first, verified_age_seconds: 1 },
    { ...idle, age_seconds: 0 }, { ...idle, verified_age_seconds: 1 }, { ...first, extra: 'private' }]) {
    assert.deepEqual(read(body), usenet);
  }
  for (const body of [full, { ...full, age_seconds: 400, verified_age_seconds: null }]) {
    for (const uptime_seconds of [400, 401]) assert.deepEqual(read(body, { uptime_seconds }).body, body);
    for (const uptime_seconds of [399, undefined, '400']) assert.deepEqual(read(body, { uptime_seconds }), usenet);
  }
  assert.deepEqual(read(first, { uptime_seconds: 0 }).body, first);
  assert.deepEqual(read(first, { sessions_visible: false }), usenet);
  assert.deepEqual(read(first, { sessions_visible: undefined }), usenet);
  assert.equal(read(first, { usenet: { ...usenet, ready: false } }).body, undefined);
});

test('catalog maintenance keeps safe totals separate from live usage and unknown growth', () => {
  const report = { age_seconds: 3600, mode: 'apply', status: 'ok', stats: {
    grace_days: 14, quota_bytes: 4096, growth_bytes_per_day: 100, days_to_quota: 11,
    active: { count: 10, bytes: 3072 }, referenced: { count: 6, bytes: 2048 },
    unlinked: { count: 4, bytes: 1024 }, eligible: { count: 3, bytes: 800 },
    quarantined: { count: 2, bytes: 600 }, moved: { count: 1, bytes: 300 }, restored: { count: 0, bytes: 0 },
  } };
  const read = retirement => usenetSnapshot({ usenet: { ...usenet, retirement } });
  assert.deepEqual(read(report).retirement, report);
  const zero = { count: 0, bytes: 0 };
  const rebind = { ...report, mode: 'rebind', stats: { ...report.stats, eligible: zero, moved: zero,
    growth_bytes_per_day: null, days_to_quota: null } };
  assert.deepEqual(read(rebind).retirement, rebind);
  const held = { ...rebind, stats: { ...rebind.stats, referenced: zero, unlinked: rebind.stats.active } };
  assert.deepEqual(read(held).retirement, held);
  assert.deepEqual(read({ ...held, mode: 'apply' }), usenet);
  assert.deepEqual(read({ ...held, stats: { ...held.stats, quarantined: zero } }), usenet);
  for (const patch of [{ eligible: report.stats.eligible }, { moved: report.stats.moved }, { growth_bytes_per_day: 0 }]) {
    assert.deepEqual(read({ ...rebind, stats: { ...rebind.stats, ...patch } }), usenet);
  }
  const upper = { ...report, stats: { ...report.stats, grace_days: 36500 } };
  assert.deepEqual(read(upper).retirement, upper);
  for (const status of ['deferred', 'failed']) {
    const incomplete = { age_seconds: 150000, mode: 'restore', status };
    assert.deepEqual(read(incomplete).retirement, incomplete);
    assert.deepEqual(read({ ...report, status }), usenet);
  }
  for (const rate of [null, 0, -23]) {
    const sparse = { ...report, stats: { ...report.stats, growth_bytes_per_day: rate, days_to_quota: null } };
    assert.deepEqual(read(sparse).retirement, sparse);
  }
  for (const patch of [{ age_seconds: -1 }, { id: 'private' }, { mode: 'private' }, { status: 'private' },
    { stats: undefined }]) assert.deepEqual(read({ ...report, ...patch }), usenet);
  for (const patch of [{ grace_days: 0 }, { grace_days: 1 }, { grace_days: 13 }, { grace_days: 36501 }, { quota_bytes: 2147483649 },
    { growth_bytes_per_day: true }, { days_to_quota: 10 }, { growth_bytes_per_day: null },
    { moved: { count: 20, bytes: 100 } }, { restored: { count: 0, bytes: 1 } },
    { eligible: { count: 3, bytes: 1025 } }, { active: { count: 10, bytes: 3073 } },
    { referenced: { ...report.stats.referenced, path: 'private' } }]) {
    assert.deepEqual(read({ ...report, stats: { ...report.stats, ...patch } }), usenet);
  }
});
