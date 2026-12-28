import test from 'node:test';
import assert from 'node:assert/strict';
import { adminAccess, findViews, resolveView } from '../web/app.mjs';
import {
  matches, baseline, submission, originChanged, rangeBounds, readahead, applyEngine, engineSaveMessage,
  restartCore, saveStatus, previewChanges, effectiveSettings,
} from '../web/settings.mjs';

const config = {
  read_ahead_budget_mb: 256, master_concurrency_limit: 20, streaming_threshold_kb: 128,
  physical_source_path: '', fuse_mount_path: '', hide_embedded_subtitles: true,
  persist_subtitle_plans: false, prepare_subtitle_plans_on_add: false, gostorm_url: '',
  metrics_port: 9080, log_level: 'INFO', warm_catchup_evict_never_played: true, disk_warmup_quota_gb: 15,
  plex: { url: 'https://example.com', token: '', library_id: 0, tv_library_id: 2, extra: true },
  plex_token_source: 'file', api_token: '', auth_tokens_file: '', future: [true, false],
};
const engine = {
  CacheSize: 128 * 1048576 + 8, ReaderReadAHead: 75, UseDisk: true, TorrentsSavePath: '/cache/warmup',
  DownloadRateLimit: 50, UploadRateLimit: 0, ConnectionsLimit: 20, PeersListenPort: 0,
  TorrentDisconnectTimeout: 40, RetrackersMode: 0, ResponsiveMode: true, AdaptiveShield: true,
  EnableIPv6: false, DisableDHT: true, DisablePEX: false, DisableTCP: false,
  DisableUTP: true, DisableUpload: true, ForceEncrypt: true, EnableDebug: false,
};

test('viewer never discovers admin settings unless configured and explicitly authorized', async () => {
  assert.deepEqual(findViews('settings'), []);
  assert.equal(resolveView('#settings').id, 'overview');
  let calls = 0;
  const allow = async (path, opts) => {
    calls++;
    assert.equal(path, '/api/admin/access');
    assert.equal(opts.redirect, 'error');
    assert.equal(opts.credentials, 'same-origin');
    assert.equal(opts.mode, 'same-origin');
    assert.equal(opts.cache, 'no-store');
    return new Response(null, { status: 204 });
  };
  assert.equal(await adminAccess(false, allow), false);
  assert.equal(calls, 0);
  assert.equal(await adminAccess(true, allow), true);
  assert.equal(calls, 1);
  for (const status of [200, 401, 403, 404, 502]) {
    assert.equal(await adminAccess(true, async () => new Response(null, { status })), false);
  }
  assert.equal(await adminAccess(true, async () => { throw Error(); }), false);
});

test('search finds settings by label, section and key across modes, never by loaded value', () => {
  assert.deepEqual(matches('  NETWORK   PeersListenPort ').map(f => f.name), ['peersListenPort']);
  assert.ok(matches('retrackers')[0].advanced);
  assert.equal(matches('plex.token')[0].name, 'plex_token');
  assert.equal(matches('ssd quota')[0].form, 'config');
  for (const query of ['example.com', 'metadata_cache_size_mb', '  ', '.*']) assert.deepEqual(matches(query), []);
});

test('both baselines reject malformed data and unexpected credentials', () => {
  for (const value of [null, [], {}, { ...config, read_ahead_budget_mb: '1' },
    { ...config, plex: null }, { ...config, api_token: 'unexpected' }, { ...config, auth_tokens_file: 'unexpected' },
    { ...config, plex: { ...config.plex, token: 'unexpected' } }, { ...config, auth_jwt: {} }]) {
    assert.throws(() => baseline('config', value));
  }
  for (const value of [null, {}, [], { ...engine, CacheSize: NaN }, { ...engine, ReaderReadAHead: null },
    { ...engine, Future: 1 }, { ...engine, SslKey: 'unexpected' }]) {
    assert.throws(() => baseline('engine', value));
  }
  for (const [form, data] of [['config', config], ['engine', engine]]) {
    for (const key of Object.keys(data).filter(key => key !== 'future')) {
      const partial = { ...data };
      delete partial[key];
      assert.throws(() => baseline(form, partial), 'missing ' + key);
    }
  }
});

test('Core updates preserve hidden fields and unknown options while keeping Plex write only', () => {
  const values = baseline('config', config);
  assert.equal(values.plex_token, '');
  const expected = { ...config };
  delete expected.plex_token_source;
  assert.deepEqual(submission('config', config, values), expected);
  values.plex_url = 'https://example.org';
  assert.throws(() => submission('config', config, values));
  values.plex_token = 'replacement';
  values.disk_warmup_quota_gb = '35';
  values.master_concurrency_limit = '';
  values.hide_embedded_subtitles = false;
  const result = submission('config', config, values);
  assert.deepEqual(result, { ...expected, disk_warmup_quota_gb: 35, hide_embedded_subtitles: false,
    plex: { ...config.plex, token: 'replacement', url: values.plex_url } });
  assert.equal(config.plex.token, '');
  assert.equal(originChanged('https://example.com:443/sub', config.plex.url), false);
  assert.equal(originChanged('http://example.com/', config.plex.url), true);
  assert.equal(originChanged('', config.plex.url), false);
});

test('engine preserves bytes, maps inverted toggles, applies unlimited rates and disables shield', () => {
  const values = baseline('engine', engine);
  assert.equal(values.disableDHT, false);
  assert.equal(values.disablePEX, true);
  assert.equal(values.cacheSize, '128');
  assert.deepEqual(submission('engine', engine, values), engine);
  values.cacheSize = '256';
  values.disableDHT = true;
  values.downloadRateLimit = '';
  values.connectionsLimit = '';
  values.responsiveMode = false;
  assert.deepEqual(submission('engine', engine, values), { ...engine, CacheSize: 256 * 1048576,
    DisableDHT: false, DownloadRateLimit: 0, ResponsiveMode: false, AdaptiveShield: false });
});

test('port controls and submissions reject invalid ports before any save or restart', () => {
  for (const [form, data, name, key, min] of [
    ['config', config, 'metrics_port', 'metrics_port', 1],
    ['engine', { ...engine, PeersListenPort: 4567 }, 'peersListenPort', 'PeersListenPort', 0],
  ]) {
    const port = matches(name)[0];
    assert.deepEqual([port.min, port.max], [min, 65535]);
    const values = baseline(form, data);
    for (const value of [String(min), '65535']) {
      assert.equal(submission(form, data, { ...values, [name]: value })[key], Number(value));
    }
    for (const value of [String(min - 1), '65536', '1.5']) {
      assert.throws(() => submission(form, data, { ...values, [name]: value }));
    }
  }
});

test('the metrics port explains how Dashboard reconnects after a Core restart', () => {
  assert.match(matches('metrics_port')[0].hint, /DASHBOARD_CORE_URL/);
});

test('both warmup controls explain Core startup timing and warmup_dir precedence', () => {
  for (const key of ['UseDisk', 'TorrentsSavePath']) {
    const { hint } = matches(key)[0];
    assert.match(hint, /Core .*startup/);
    assert.match(hint, /warmup_dir/);
  }
});

test('warmup requires a nonblank path only when enabled, including unchanged invalid paths', () => {
  for (const path of ['', '   ', '\t']) {
    const current = { ...engine, TorrentsSavePath: path };
    const values = baseline('engine', current);
    assert.throws(() => submission('engine', current, values), /dedicated cache directory/);
    assert.throws(() => submission('engine', engine, values), /dedicated cache directory/);
    assert.equal(submission('engine', current, { ...values, useDisk: false }).UseDisk, false);
    assert.equal(submission('engine', current, { ...values, torrentsSavePath: '/cache' }).TorrentsSavePath, '/cache');
  }
});

test('success confirms storage and flags either warmup change without assuming a restart', () => {
  for (const change of [{ UseDisk: false }, { TorrentsSavePath: '/cache' }]) {
    const message = engineSaveMessage(engine, { ...engine, ...change });
    assert.match(message, /Engine settings saved\. Restart Core.*unless warmup_dir is set/);
  }
  for (const change of [{ DisableDHT: false }, { CacheSize: 64 * 1048576 }]) {
    assert.equal(engineSaveMessage(engine, { ...engine, ...change }), 'Engine settings saved.');
  }
});

test('only an empty 200 confirms a write, ambiguous replies require a reload', async () => {
  assert.equal(await saveStatus(new Response(null, { status: 200 })), 200);
  for (const status of [400, 409, 413, 415]) {
    assert.equal(await saveStatus(new Response('private', { status })), status);
  }
  for (const status of [200, 201, 202, 408, 500, 502, 503, 504]) {
    await assert.rejects(saveStatus(new Response('private', { status })), /could not be confirmed.*Reload/);
  }
});

test('off-grid sliders keep stored values and coupled readahead warnings stay advisory', () => {
  assert.deepEqual(rangeBounds(63, 64, 2048, 16), { min: 63, max: 2048, step: 16 });
  assert.deepEqual(rangeBounds(2051, 64, 2048, 16), { min: 64, max: 2051, step: 1 });
  assert.deepEqual(rangeBounds(74, 10, 95, 5), { min: 10, max: 95, step: 1 });
  assert.deepEqual(readahead(256, 128, 75), { effective: 96, warning: '' });
  assert.match(readahead(128, 256, 75).warning, /exceeds/i);
  assert.match(readahead(128, 128, 95).warning, /headroom/i);
});

test('client changes and 409 each require explicit consent before force and never loop', async () => {
  const changed = { ...engine, DisableDHT: false };
  const writes = [];
  const save = async body => { writes.push(body); return 200; };
  assert.equal(await applyEngine(engine, changed, save, () => false), null);
  assert.equal(writes.length, 0);
  assert.equal(await applyEngine(engine, changed, save, message => {
    assert.match(message, /DisableDHT/);
    return true;
  }), 200);
  assert.deepEqual(writes.pop(), { action: 'set', sets: changed, force: true });
  assert.equal(await applyEngine(engine, engine, save, assert.fail), 200);
  assert.deepEqual(writes.pop(), { action: 'set', sets: engine });
  const busy = async body => { writes.push(body); return 409; };
  assert.equal(await applyEngine(engine, engine, busy, () => false), null);
  assert.deepEqual(writes.pop(), { action: 'set', sets: engine });
  assert.equal(await applyEngine(engine, engine, busy, () => true), 409);
  assert.deepEqual(writes.map(r => r.force), [undefined, true]);
  writes.length = 0;
  assert.equal(await applyEngine(engine, changed, busy, () => true), 409);
  assert.deepEqual(writes.map(r => r.force), [true]);
});

test('restart cancellation sends nothing, accepted restarts poll until ready, refusal stops', async () => {
  let polls = 0;
  const wait = async () => {};
  const poll = async () => ++polls === 2;
  assert.equal(await restartCore(() => false, assert.fail, poll, wait), 'cancelled');
  assert.equal(await restartCore(() => true, async () => 403, poll, wait), 'refused');
  assert.equal(polls, 0);
  assert.equal(await restartCore(() => true, async () => 200, poll, wait), 'ready');
  assert.equal(polls, 2);
  assert.equal(await restartCore(() => true, async () => 200, async () => false, wait), 'timeout');
  let attempts = 0;
  assert.equal(await restartCore(() => true, async () => {
    attempts++;
    throw Error('connection dropped');
  }, async () => true, wait), 'unconfirmed');
  assert.equal(attempts, 1);
  assert.equal(await restartCore(() => true, async () => 502, async () => true, wait), 'unconfirmed');
});

function preview(form, data, edits, core) {
  const submitted = submission(form, data, { ...baseline(form, data), ...edits });
  return previewChanges(form, data, submitted, core);
}

test('preview compares the exact independent submissions, including implicit changes and reversions', () => {
  for (const [form, data] of [['config', config], ['engine', engine]]) {
    assert.deepEqual(preview(form, data, baseline(form, data)).rows, []);
  }
  assert.deepEqual(preview('config', config, { metrics_port: '09080', plex_url: '' }).rows, []);
  assert.deepEqual(preview('engine', engine, { uploadRateLimit: '0', connectionsLimit: '' }).rows, []);
  const result = preview('engine', engine, { disableDHT: true, downloadRateLimit: '', responsiveMode: false });
  assert.equal(result.disruptive, true);
  assert.deepEqual(result.rows.map(row => [row.name, row.from, row.to]), [
    ['downloadRateLimit', '50', 'Unlimited'], ['disableDHT', 'Off', 'On'],
    ['responsiveMode', 'On', 'Off'], ['adaptiveShield', 'On', 'Off'],
  ]);
  assert.match(result.notes.join(' '), /drops active torrents/);
  assert.throws(() => preview('config', config, { metrics_port: '65536' }));
  assert.throws(() => preview('engine', engine, { torrentsSavePath: '' }));
});

test('preview reports activation boundaries, engine normalization and precise cache sizes', () => {
  const core = preview('config', config, { log_level: 'ERROR', metrics_port: '8081', streaming_threshold_kb: '512' });
  assert.deepEqual(core.rows.map(row => row.impact), ['On reload', 'Restart Core', 'On reload']);
  assert.match(core.notes.join(' '), /INFO/);
  const result = preview('engine', engine, {
    connectionsLimit: '0', torrentDisconnectTimeout: '-1', cacheSize: '256', retrackersMode: '2',
  });
  assert.deepEqual(result.rows.map(row => row.to), ['256 MB', '0 (uses 25)', '-1 (uses 30)', 'Remove']);
  assert.match(result.rows[0].from, /134217736 bytes/);
  assert.equal(result.rows[0].impact, 'New caches');
  assert.equal(result.rows[1].impact, 'Engine restart');
});

test('preview discloses no free text or unrecognized select values and explains overrides', () => {
  const marker = 'fixture-marker';
  const original = { ...config, log_level: marker, plex_token_source: 'env' };
  const draft = preview('config', original, { plex_token: marker, plex_url: 'https://example.org',
    physical_source_path: marker, gostorm_url: 'http://localhost/' + marker, log_level: 'DEBUG' });
  assert.equal(draft.rows.length, 5);
  assert.ok(!/fixture-marker|example\./.test(JSON.stringify(draft)));
  assert.match(draft.notes.join(' '), /environment token/);
  for (const [core, expected] of [[null, /precedence is unknown/], [{}, /precedence is unknown/],
    [{ warmup_dir: '' }, /Restart Core/], [{ warmup_dir: marker }, /takes precedence/]]) {
    const result = preview('engine', engine, { torrentsSavePath: marker }, core);
    assert.ok(!JSON.stringify(result).includes(marker));
    assert.equal(result.disruptive, false);
    assert.match(result.notes.join(' '), expected);
    assert.match(result.notes.join(' '), /delete files/);
  }
});

test('engine default matching the loaded client still prompts without predicting a rebuild', () => {
  const result = preview('engine', { ...engine, ConnectionsLimit: 25 }, { connectionsLimit: '0' });
  assert.equal(result.rows[0].to, '0 (uses 25)');
  assert.equal(result.rows[0].impact, 'Same limit');
  assert.equal(result.disruptive, false);
  assert.match(result.notes.join(' '), /confirmation/i);
  assert.doesNotMatch(result.notes.join(' '), /drops active torrents/);
});

test('Plex address and credential changes can reach an active poll before a library restart', () => {
  const marker = 'fixture-marker';
  const original = { ...config, plex_token_source: 'env' };
  const draft = preview('config', original, { plex_url: 'https://example.org', plex_token: marker,
    plex_library_id: '3', plex_tv_library_id: '4', log_level: 'DEBUG' });
  assert.deepEqual(draft.rows.map(row => row.impact), [
    'On reload', 'Next active poll', 'Next active poll', 'Restart Core', 'Restart Core',
  ]);
  assert.match(draft.notes[0], /effective token.*changed destination.*next active poll.*before.*restart/i);
  assert.match(draft.notes[0], /environment token/);
  assert.match(draft.notes[0], /address.*environment|environment.*address/i);
  assert.match(draft.notes[0], /library.*restart/i);
  assert.ok(!/fixture-marker|example\./.test(JSON.stringify(draft)));
  for (const edit of [{ plex_url: config.plex.url + '/alternate' }, { plex_token: marker }]) {
    const single = preview('config', original, edit);
    assert.match(single.notes[0], /next active poll/);
    assert.ok(!/alternate|fixture-marker|example\./.test(JSON.stringify(single)));
  }
  assert.deepEqual(preview('config', config, { plex_library_id: '2' }).notes, []);
  assert.deepEqual(preview('config', config, { plex_url: '', plex_token: '' }).notes, []);
});

test('GoStorm edits keep the loopback boundary, never expose addresses and distinguish startup', () => {
  const running = { ...config, gostorm_url: 'http://127.0.0.1:8090' };
  const blank = preview('config', running, { gostorm_url: '' });
  assert.deepEqual(blank.rows, []);
  assert.deepEqual(blank.notes, []);
  assert.match(matches('gostorm_url')[0].hint, /blank.*running/i);
  for (const address of ['http://localhost:8091', 'https://127.255.0.1:8080', 'http://[::1]',
    'http://[0:0:0:0:0:0:0:1]', 'http://[::ffff:127.0.0.2]/fixture-marker']) {
    const draft = preview('config', running, { gostorm_url: address });
    assert.equal(draft.rows[0].impact, 'Next health check');
    assert.match(draft.notes[0], /health check.*fail.*before.*restart/i);
    assert.match(draft.notes[0], /library.*restart/i);
    assert.ok(!/https?:|fixture-marker|localhost|127\./.test(JSON.stringify(draft)));
  }
  for (const address of ['invalid', ' ', 'http://example.org', 'http://localhost.example.org',
    'http://127.1', 'http://128.0.0.1', 'http://[::2]', 'http://[::ffff:128.0.0.1]']) {
    assert.throws(() => preview('config', running, { gostorm_url: address }), /loopback/);
  }
});

test('mixed activation keeps both immediate risks and the fixed startup concurrency visible', () => {
  const draft = preview('config', config, { gostorm_url: 'http://localhost:8090',
    master_concurrency_limit: '31', plex_url: config.plex.url + '/alternate' });
  assert.deepEqual(draft.rows.map(row => row.impact), ['Cache priority and restart', 'Next health check', 'Next active poll']);
  const notes = draft.notes.join(' ');
  assert.match(notes, /aggressive cache.*priority/i);
  assert.match(notes, /FUSE.*restart/);
  assert.match(notes, /health check.*fail/i);
  assert.match(notes, /next active poll/);
});

test('GoStorm path escapes require two hexadecimal digits and preserve encoded bytes', () => {
  for (const path of ['/%zz', '/end%', '/end%a', '/%20%2x', '/bad%/next']) {
    assert.throws(() => preview('config', config, { gostorm_url: 'http://localhost' + path }), /loopback/);
  }
  for (const path of ['/two%20words', '/%2f%25%AF', '/%E2%82%AC']) {
    const address = 'http://localhost' + path;
    assert.equal(submission('config', config, { ...baseline('config', config), gostorm_url: address }).gostorm_url, address);
  }
});

test('effective settings compare the last load, separate startup from reload and never echo metadata', () => {
  const data = { ...config, effective_settings: {
    fields: {
      read_ahead_budget_mb: { saved: 128, saved_source: 'file', running: 256, source: 'env' },
      master_concurrency_limit: { saved: 20, saved_source: 'file', running: 25, source: 'default' },
      disk_warmup_quota_gb: { saved: 15, saved_source: 'file', running: 10, source: 'file' },
      hide_embedded_subtitles: { saved: true, saved_source: 'file', running: false, source: 'default' },
      warm_catchup_evict_never_played: { saved: true, saved_source: 'file', running: true, source: 'file' },
      'plex.library_id': { saved: 0, saved_source: 'default', running: 0, source: 'default' },
      log_level: { saved: 'ERROR', saved_source: 'file', running: 'INFO', source: 'file' },
    }, gostorm_url_env: true, plex_url_env: false,
  } };
  const summary = effectiveSettings(data);
  assert.equal(summary.pending, 3);
  assert.equal(summary.overrides, 2);
  assert.match(summary.fields.read_ahead_budget_mb.text, /Saved 128 MB .*Running 256 MB/);
  assert.match(summary.fields.master_concurrency_limit.text, /Slots 25 .*Priority 20/);
  assert.match(summary.fields.disk_warmup_quota_gb.text, /Saved 15 GB .*Startup 10 GB/);
  assert.match(summary.fields.hide_embedded_subtitles.text, /Saved On .*Startup Off/);
  assert.match(summary.fields.hide_embedded_subtitles.note, /Pending restart .*Startup from default/);
  assert.match(summary.fields.plex_library_id.text, /Default 0 .*Startup 0/);
  assert.match(summary.fields.log_level.text, /Saved ERROR .*Running INFO/);
  assert.match(summary.fields.gostorm_url.note, /Environment/);
  assert.doesNotMatch(JSON.stringify(summary), /example|private|token/);
  const values = baseline('config', data);
  values.disk_warmup_quota_gb = '25';
  const submitted = submission('config', data, values);
  assert.ok(!('effective_settings' in submitted));
  const preview = previewChanges('config', data, submitted);
  assert.match(preview.notes[0], /environment.*file/);
  assert.ok(preview.warningCount > 0);
});

test('older servers and malformed comparison metadata do not invent running settings', () => {
  assert.equal(effectiveSettings(config), null);
  const invalid = {
    fields: { metrics_port: { saved: 9080, saved_source: 'file', running: 9081, source: 'env' } },
    gostorm_url_env: false, plex_url_env: false,
  };
  assert.equal(effectiveSettings({ ...config, effective_settings: invalid }), null);
  const row = { saved: 128, saved_source: 'file', running: 256, source: 'env' };
  for (const change of [{ source: 'private' }, { running: 'private' }, { saved: false }, { running: 2 ** 54 },
    { saved_source: 'env' }, { source: null }]) {
    const data = { ...config, effective_settings: {
      fields: { read_ahead_budget_mb: { ...row, ...change } }, gostorm_url_env: false, plex_url_env: false,
    } };
    assert.equal(effectiveSettings(data), null);
    assert.ok(!('effective_settings' in submission('config', data, baseline('config', data))));
  }
});

test('subtitle preparation can be disabled and restored on reload only with startup support', () => {
  const key = 'prepare_subtitle_plans_on_add';
  const loaded = (startup, current) => ({ ...config, [key]: current, effective_settings: {
    fields: { [key]: { saved: current, saved_source: 'file', running: startup, source: 'file' } },
    gostorm_url_env: false, plex_url_env: false,
  } });
  const toggle = data => preview('config', data, { [key]: !data[key] });
  const disabled = effectiveSettings(loaded(true, false));
  assert.equal(disabled.pending, 0);
  assert.match(disabled.fields[key].text, /Saved Off .*Startup On .*Switch Off/);
  assert.doesNotMatch(disabled.fields[key].note, /Pending restart|Adjusted/);
  assert.equal(toggle(loaded(true, true)).rows[0].impact, 'On reload');
  const restore = toggle(loaded(true, false));
  assert.equal(restore.rows[0].impact, 'On reload');
  assert.match(restore.notes.join(' '), /warm on add.*persistent subtitle/i);
  assert.match(effectiveSettings(loaded(true, true)).fields[key].text, /Startup On .*Switch On/);
  assert.equal(toggle(loaded(false, false)).rows[0].impact, 'Restart Core');
  const enabled = effectiveSettings(loaded(false, true));
  assert.equal(enabled.pending, 1);
  assert.match(enabled.fields[key].text, /Saved On .*Startup Off .*Switch Off/);
  assert.equal(toggle(config).rows[0].impact, 'May need restart');
});
