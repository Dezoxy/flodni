export const view = { id: 'settings', title: 'Settings', group: 'System', icon: 'settings', render };

const mib = 1024 * 1024;
const warmupPathRequired = 'Enter a dedicated cache directory for warmup files.';
const clientKeys = [
  'ConnectionsLimit', 'DisableDHT', 'DisablePEX', 'DisableTCP',
  'DisableUTP', 'DisableUpload', 'DownloadRateLimit', 'EnableDebug',
  'EnableIPv6', 'ForceEncrypt', 'PeersListenPort', 'UploadRateLimit',
];
const negative = ['DisableDHT', 'DisablePEX', 'DisableTCP', 'DisableUTP', 'DisableUpload'];
const advanced = { advanced: true };
const port = { ...advanced, min: 0, max: 65535 };
const unlimited = { min: 0, unlimited: true };
const fields = [];
function section(form, section, items) {
  for (const [key, label, type, hint, options] of items) {
    const name = form === 'engine' ? key[0].toLowerCase() + key.slice(1) : key.replace('.', '_');
    fields.push({ form, section, name, key, label, type, hint, ...options });
  }
}

section('config', 'Core & Streaming', [
  ['read_ahead_budget_mb', 'FUSE Cache Budget (MB)', 'range', 'Allow 256 MB for the pre-read buffer.',
    { min: 128, max: 2048, step: 32 }],
  ['master_concurrency_limit', 'Master Concurrency', 'number', 'Concurrent data requests across all streams.',
    { min: 5, max: 100, warnBelow: 10, warnAbove: 50 }],
  ['streaming_threshold_kb', 'Streaming Threshold (KB)', 'number', 'Minimum request size to activate stream mode.'],
]);
section('config', 'Paths', [
  ['physical_source_path', 'Physical Source Path', 'text', 'Folder containing the media files. Command-line paths take precedence.'],
  ['fuse_mount_path', 'FUSE Mount Path', 'text', 'Virtual mount for Plex or Samba. Command-line paths take precedence.'],
  ['hide_embedded_subtitles', 'Hide embedded subtitles', 'checkbox', 'Hide Matroska subtitles and supported MP4 MOV_TEXT tracks in the mount.'],
  ['persist_subtitle_plans', 'Keep subtitle plans across restarts', 'checkbox', 'Requires subtitle hiding and a writable warmup_dir.'],
  ['prepare_subtitle_plans_on_add', 'Prepare subtitle plans during warm on add', 'checkbox', 'Use verified local data. Requires warm on add and persistent subtitle plans.'],
]);
section('config', 'Connectivity & Rescue', [
  ['gostorm_url', 'GoStorm URL', 'text',
    'Use a loopback address. Leave blank to keep the running value. A bad address can break health checks immediately.', advanced],
  ['metrics_port', 'Metrics Port', 'number',
    'If you change this port, update DASHBOARD_CORE_URL and restart Dashboard after restarting Core.',
    { ...port, min: 1 }],
  ['log_level', 'Log Level', 'select', '', { ...advanced, choices: ['INFO', 'DEBUG', 'ERROR'] }],
]);
section('config', 'Cache Catch-up', [
  ['disk_warmup_quota_gb', 'SSD Quota (GB)', 'number', 'Disk space for the warmup cache.'],
  ['warm_catchup_evict_never_played', 'Evict never-played files during catch-up', 'checkbox', 'Allow background catch-up to free space by evicting cached windows of files without a recorded play.'],
]);
section('config', 'Media Server', [
  ['plex.url', 'Media Server URL', 'text', 'Plex base URL for library refreshes and analysis after subtitle changes.'],
  ['plex.token', 'Media Server Token', 'password', 'Leave blank to keep the stored Plex token. Enter a new token to replace it. To remove it, delete plex.token from config.json.'],
  ['plex.library_id', 'Movies Library ID', 'number', 'Plex movies section. Use 0 to skip.'],
  ['plex.tv_library_id', 'Series TV Library ID', 'number', 'Plex TV section. Use 0 to skip.'],
]);
section('engine', 'Cache & Data', [
  ['CacheSize', 'Cache Size (MB)', 'range', 'Allow 128 MB for the GoStorm piece buffer.', { min: 64, max: 2048, step: 16 }],
  ['ReaderReadAHead', 'Readahead Cache (%)', 'range', 'Reserve about 75% of the cache for readahead.', { min: 10, max: 95, step: 5 }],
]);
section('engine', 'Warmup & SSD', [
  ['UseDisk', 'Use Warmup Cache', 'checkbox',
    'Core reads this switch at startup only if warmup_dir is unset. Set the SSD quota in Core settings.'],
  ['TorrentsSavePath', 'Warmup files path', 'text',
    'Use a dedicated cache directory. GoStorm can delete files here even when warmup_dir takes precedence for Core at startup.'],
]);
section('engine', 'Swarm Limits', [
  ['ConnectionsLimit', 'Connections Limit', 'number', 'Maximum peers per torrent.', { warnAbove: 50 }],
  ['DownloadRateLimit', 'DL Rate (KB/s)', 'number', 'Use 0 for unlimited downloads.', unlimited],
  ['UploadRateLimit', 'UP Rate (KB/s)', 'number', 'Use 0 for unlimited uploads.', unlimited],
  ['TorrentDisconnectTimeout', 'Disconnect Timeout (s)', 'number', 'Idle time before disconnecting a torrent.', advanced],
]);
section('engine', 'Network & Protocol', [
  ['PeersListenPort', 'Listen Port', 'number', 'Use 0 for a random peer port.', port],
  ['RetrackersMode', 'Retrackers Mode', 'select', 'Manage retrackers in torrents.',
    { ...advanced, choices: ["Don't add", 'Add', 'Remove', 'Replace'] }],
  ['EnableIPv6', 'Enable IPv6', 'checkbox', 'Allow IPv6 connections.'],
  ['DisableDHT', 'Enable DHT', 'checkbox', 'Discover peers without a tracker.'],
  ['DisablePEX', 'Enable PEX', 'checkbox', 'Exchange peers between clients.'],
  ['DisableTCP', 'Enable TCP', 'checkbox', 'Allow TCP peer connections.'],
  ['DisableUTP', 'Enable uTP', 'checkbox', 'Allow uTP over UDP.'],
  ['DisableUpload', 'Enable Upload', 'checkbox', 'Send data to peers.'],
  ['ForceEncrypt', 'Force Encrypt', 'checkbox', 'Require encrypted connections.'],
]);
section('engine', 'Behaviors', [
  ['ResponsiveMode', 'Smart Responsive Mode', 'checkbox', 'Serve data before full piece verification. Pair with Adaptive Shield to protect against corruption.'],
  ['AdaptiveShield', 'Adaptive Shield', 'checkbox', 'Experimental. Switch to strict mode on corruption. Requires Smart Responsive Mode.'],
  ['EnableDebug', 'Debug Log', 'checkbox', 'Enable detailed server logging.', advanced],
]);

// Only static labels and keys are searchable.
export function matches(query) {
  if (!query.trim()) return [];
  const terms = query.toLowerCase().trim().split(/\s+/);
  return fields.filter(({ name, key, label, section }) => {
    const text = [name, key, label, section].join(' ').toLowerCase();
    return terms.every(term => text.includes(term));
  });
}

export function originChanged(next, original) {
  function origin(url) {
    try { return new URL(url).origin; } catch { return url.trim().replace(/\/+$/, ''); }
  }
  return !!next.trim() && origin(next) !== origin(original);
}

// Require all editable fields before enabling a full-object save. Config
// responses contain blank credentials and a separate, read-only source label.
export function baseline(form, data) {
  if (form === 'config' && (data.api_token !== '' || data.auth_tokens_file !== '' || 'auth_jwt' in data ||
      data.plex?.token !== '' || !['', 'file', 'env'].includes(data.plex_token_source))) {
    throw Error('Invalid config');
  }
  const values = {};
  for (const { form: owner, name, key, type, unlimited } of fields) {
    if (owner !== form) continue;
    const value = key.startsWith('plex.') ? data.plex[key.slice(5)] : data[key];
    if (type === 'checkbox') {
      if (typeof value !== 'boolean') throw Error('Invalid switch');
      values[name] = negative.includes(key) ? !value : value;
    } else if (type === 'text' || type === 'password' || key === 'log_level') {
      if (typeof value !== 'string') throw Error('Invalid text');
      values[name] = value;
    } else {
      if (!Number.isSafeInteger(value)) throw Error('Invalid number');
      values[name] = unlimited && value === 0 ? '' : String(key === 'CacheSize' ? Math.round(value / mib) : value);
    }
  }
  // The engine API is restricted to the editable fields. Do not retain
  // or echo metadata from a different version of that API.
  if (form === 'engine' && Object.keys(data).length !== Object.keys(values).length) {
    throw Error('Unexpected engine settings');
  }
  return values;
}

// Core checks the host again on save. Require the full IPv4 literal here
// because browsers also resolve short forms that Go rejects as non-loopback.
function engineAddressError(value, original) {
  if (!value || value === original) return '';
  const authority = /^https?:\/\/([^/?#]+)/i.exec(value)?.[1];
  // Check escapes before the browser normalizes away any dot segments.
  const malformedEscape = /%(?![0-9a-f]{2})/i.test(value.split(/[?#]/, 1)[0]);
  if (authority && !malformedEscape && URL.canParse(value)) {
    const { hostname } = new URL(value);
    const host = authority.replace(/:\d+$/, '');
    if (host === hostname && (host === 'localhost' || /^127\.\d+\.\d+\.\d+$/.test(host))) return '';
    if (host.startsWith('[') && host.endsWith(']') &&
        (hostname === '[::1]' || /^\[::ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}\]$/.test(hostname))) return '';
  }
  return 'Enter an HTTP or HTTPS loopback address or leave this field blank.';
}

export function submission(form, data, values) {
  const previous = baseline(form, data);
  const updated = { ...data };
  if (form === 'config') {
    const error = engineAddressError(values.gostorm_url, data.gostorm_url);
    if (error) throw Error(error);
    delete updated.plex_token_source;
    delete updated.effective_settings;
    updated.plex = { ...data.plex };
    if (originChanged(values.plex_url, data.plex.url) && !values.plex_token.trim()) {
      throw Error('Re-enter the Plex token');
    }
  }
  for (const { form: owner, name, key, type, unlimited, min, max } of fields) {
    if (owner !== form || previous[name] === values[name]) continue;
    let value = values[name];
    if (value === '' && !unlimited && key !== 'TorrentsSavePath') continue;
    if (type === 'number' || type === 'range' || key === 'RetrackersMode') {
      value = Number(value) * (key === 'CacheSize' ? mib : 1);
      if (!Number.isSafeInteger(value)) throw Error('Invalid number');
      if (type === 'number' && (value < min || value > max)) throw Error('Number outside limits');
    }
    if (negative.includes(key)) value = !value;
    if (key.startsWith('plex.')) updated.plex[key.slice(5)] = value;
    else updated[key] = value;
  }
  if (form === 'engine') {
    if (updated.UseDisk && !updated.TorrentsSavePath.trim()) throw Error(warmupPathRequired);
    if (!updated.ResponsiveMode) updated.AdaptiveShield = false;
  }
  return updated;
}

// GoStorm applies these defaults to nonpositive inputs before comparing
// settings. Keep the submitted values and existing confirmation checks intact.
const engineDefaults = { ConnectionsLimit: 25, TorrentDisconnectTimeout: 30 };
const privateRule = 'Private torrents still exclude DHT, PEX and public tracker fallback.';

// Mirror Core's reload boundary and GoStorm's field classes. These describe
// what a successful save can affect, not an observation of the running service.
function impact({ form, key }, original, after) {
  if (form === 'config') {
    if (key === 'prepare_subtitle_plans_on_add' && original) {
      const startup = original.effective_settings?.fields?.[key]?.running;
      if (!after || startup === true) return 'On reload';
      return startup === false ? 'Restart Core' : 'May need restart';
    }
    if (key === 'gostorm_url') return 'Next health check';
    if (key === 'master_concurrency_limit') return 'Cache priority and restart';
    if (key === 'plex.url' || key === 'plex.token') return 'Next active poll';
    return ['read_ahead_budget_mb', 'streaming_threshold_kb', 'log_level', 'warm_catchup_evict_never_played'].includes(key)
      ? 'On reload' : 'Restart Core';
  }
  if (clientKeys.includes(key)) return 'Engine restart';
  return ({
    CacheSize: 'New caches', ReaderReadAHead: 'Next calculation', ResponsiveMode: 'New readers',
    AdaptiveShield: 'Next piece', RetrackersMode: 'New torrents', TorrentDisconnectTimeout: 'Next idle timer',
    UseDisk: 'Engine cleanup', TorrentsSavePath: 'Engine cleanup',
  })[key] || 'Unknown';
}

const overrideWarning = 'Saving the full form can copy environment overrides into the file, even for unchanged fields. Blank token fields preserve stored credentials.';

// Compare the last successful load, never the draft. Only Core reports
// startup values. Engine snapshots describe the stored settings alone.
export function effectiveSettings(data) {
  const compared = data?.effective_settings;
  if (!compared?.fields || typeof compared.gostorm_url_env !== 'boolean' ||
      typeof compared.plex_url_env !== 'boolean') return null;
  const summary = { fields: {}, pending: 0, overrides: 0 };
  for (const field of fields) {
    const { form, name, key, type } = field;
    if (form !== 'config' || type === 'password') continue;
    if (type === 'text') {
      if ((key === 'gostorm_url' && compared.gostorm_url_env) || (key === 'plex.url' && compared.plex_url_env)) {
        summary.fields[name] = { note: 'Environment override' };
        summary.overrides++;
      }
      continue;
    }
    const row = compared.fields[key];
    if (!row) continue;
    const { saved, saved_source, running, source } = row;
    const valid = value => type === 'checkbox' ? typeof value === 'boolean'
      : key === 'log_level' ? ['INFO', 'DEBUG', 'WARN', 'ERROR', 'Other'].includes(value) : Number.isSafeInteger(value);
    if (!valid(saved) || !valid(running) || !['file', 'default'].includes(saved_source) ||
        !['file', 'default', 'env'].includes(source)) return null;
    const slots = key === 'master_concurrency_limit';
    const startup = impact(field) === 'Restart Core';
    const override = source === 'env';
    if (override && !slots && key !== 'log_level' && key !== 'read_ahead_budget_mb') return null;
    if (key === 'log_level' && !['INFO', 'DEBUG'].includes(running)) return null;
    if (slots && !Number.isSafeInteger(data[key])) return null;
    // The mount keeps its startup switch, but every preparation attempt
    // also checks the latest loaded value. Other prerequisites still apply.
    const preparation = key === 'prepare_subtitle_plans_on_add';
    if (preparation && typeof data[key] !== 'boolean') return null;
    const pending = slots ? running !== data[key] : preparation ? data[key] && !running : startup && saved !== running;
    if (override) summary.overrides++;
    if (pending) summary.pending++;
    const unit = key.endsWith('_mb') ? ' MB' : key.endsWith('_kb') ? ' KB' : key.endsWith('_gb') ? ' GB' : '';
    const display = value => type === 'checkbox' ? (value ? 'On' : 'Off') : value + unit;
    const left = saved_source === 'file' ? 'Saved ' : 'Default ';
    const right = slots ? 'Slots ' : startup ? 'Startup ' : 'Running ';
    const extra = slots ? ' · Priority ' + data[key] : preparation ? ' · Switch ' + display(running && data[key]) : '';
    const text = left + display(saved) + ' · ' + right + display(running) + extra;
    const notes = [];
    if (pending) notes.push('Pending restart');
    if (override) notes.push('Environment override');
    else if (source !== saved_source) notes.push('Startup from ' + source);
    else if (!pending && !preparation && saved !== running) notes.push('Adjusted by Core');
    summary.fields[name] = { text, note: notes.join(' · ') };
  }
  return Object.keys(summary.fields).length ? summary : null;
}

// Only numbers, switches and known choices may be echoed. Even a path can
// contain credentials. Never carry the original field value into a DOM node.
function previewValue({ key, type, choices, unlimited }, value, next) {
  if (type === 'password') return next ? 'Replace' : 'Hidden';
  if (type === 'text') return !value ? 'Empty' : next ? 'New value hidden' : 'Hidden';
  if (type === 'checkbox') return (negative.includes(key) ? !value : value) ? 'On' : 'Off';
  if (key === 'log_level') return choices.includes(value) ? value : 'Other';
  if (key === 'RetrackersMode') return choices[value] ?? 'Other';
  if (key === 'CacheSize') return value % mib ? value + ' bytes' : value / mib + ' MB';
  if (key === 'ReaderReadAHead') return value + '%';
  if (unlimited && !value) return 'Unlimited';
  if (key === 'PeersListenPort' && !value) return 'Random';
  if (next && value <= 0 && engineDefaults[key]) return value + ' (uses ' + engineDefaults[key] + ')';
  return String(value);
}

function plexWarning(original, url, token) {
  const changed = url && url !== original.plex.url;
  if (!changed && !token) return '';
  const destination = changed ? 'a changed destination' : 'the configured server';
  const override = original.plex_token_source === 'env'
    ? 'The environment token takes precedence. The environment can also override the address.'
    : 'Environment settings can override the address and token.';
  return 'After saving, Core can send the effective token to ' + destination +
    ' on the next active poll, before any restart. ' + override +
    ' The library client keeps its startup settings until Core restarts.';
}

export function previewChanges(kind, original, submitted, core) {
  const rows = [];
  const notes = [];
  const warnings = [];
  let disruptive = false;
  let warmup = false;
  for (const field of fields) {
    const { form, key, label, name } = field;
    if (form !== kind) continue;
    const read = data => key.startsWith('plex.') ? data.plex[key.slice(5)] : data[key];
    const before = read(original);
    const after = read(submitted);
    if (before === after) continue;
    const unchanged = typeof after === 'number' && after <= 0 && engineDefaults[key] === before;
    rows.push({ name, label, from: previewValue(field, before, false),
      to: previewValue(field, after, true), impact: unchanged ? 'Same limit' : impact(field, original, after) });
    if (key === 'prepare_subtitle_plans_on_add' && after) {
      notes.push('Preparation still requires warm on add and a working persistent subtitle cache on this mount.');
    }
    if (unchanged && key === 'ConnectionsLimit') {
      notes.push('The default matches the loaded limit. Changing the submitted value still requires confirmation.');
    }
    disruptive ||= !unchanged && clientKeys.includes(key);
    warmup ||= key === 'UseDisk' || key === 'TorrentsSavePath';
    if (key === 'log_level' && after === 'ERROR') notes.push('Core treats ERROR as INFO.');
    if (key === 'gostorm_url') {
      warnings.push('The next health check can fail immediately after saving, before a restart. The library keeps its startup address until Core restarts.');
    }
    if (key === 'master_concurrency_limit') {
      notes.push('New aggressive cache priority decisions can use the reloaded limit. Request slots and FUSE concurrency stay fixed until Core restarts.');
    }
    if (key === 'metrics_port') notes.push('Update DASHBOARD_CORE_URL and restart Dashboard after Core.');
    if (['DisableDHT', 'DisablePEX', 'RetrackersMode'].includes(key)) {
      if (!notes.includes(privateRule)) notes.push(privateRule);
    }
  }
  if (kind === 'config' && effectiveSettings(original)?.overrides) warnings.push(overrideWarning);
  const pollWarning = kind === 'config' && plexWarning(original, submitted.plex.url, submitted.plex.token);
  if (pollWarning) warnings.push(pollWarning);
  if (disruptive) warnings.push('An engine restart drops active torrents and interrupts playback. Confirmation required.');
  if (warmup) {
    notes.push(typeof core?.warmup_dir !== 'string'
      ? 'Core warmup precedence is unknown. Check warmup_dir before restarting.'
      : core.warmup_dir ? 'Core reports warmup_dir. It takes precedence over both engine controls at startup.'
      : 'Restart Core to read these warmup settings. The running Core cache stays unchanged.');
    notes.push('GoStorm can delete files in the engine warmup directory. Use a dedicated cache directory.');
  }
  return { rows, notes: [...warnings, ...notes], disruptive, warningCount: warnings.length };
}

export function rangeBounds(value, min, max, step) {
  min = Math.min(value, min);
  return { min, max: Math.max(value, max), step: (value - min) % step ? 1 : step };
}

export function readahead(budget, cache, percent) {
  const effective = Math.round(cache * percent / 100);
  const warning = effective > budget ? 'Readahead exceeds the budget.'
    : effective < 64 ? 'Allow at least 64 MB for smooth streaming.'
    : budget - effective < 16 ? 'Less than 16 MB of headroom can cause stalls.'
    : percent > 75 ? 'The recommended maximum is 75%.'
    : percent < 50 ? 'The recommended minimum is 50%.'
    : cache > budget ? 'Cache size exceeds the budget and can waste RAM.'
    : budget >= cache * 4 ? 'The budget is large for this cache and can waste RAM.' : '';
  return { effective, warning };
}

const unconfirmed = 'Save could not be confirmed. Reload to check the settings before retrying.';

export async function saveStatus(response) {
  if ([400, 409, 413, 415].includes(response.status)) return response.status;
  if (response.status === 200 && await response.text() === '') return response.status;
  throw Error(unconfirmed);
}

export async function applyEngine(original, sets, send, confirm) {
  const changed = clientKeys.filter(key => original[key] !== sets[key]);
  const body = { action: 'set', sets };
  const warning = 'This restarts the engine and drops all active torrents. Playing streams will stall. Apply anyway?';
  if (changed.length) {
    if (!confirm('Changing ' + changed.join(', ') + '. ' + warning)) return null;
    body.force = true;
  }
  const status = await send(body);
  if (status === 409 && !body.force) {
    if (!confirm('Core reports active playback. ' + warning)) return null;
    return send({ ...body, force: true });
  }
  return status;
}

export function engineSaveMessage(original, saved) {
  // A successful write confirms storage. Force only permits an engine restart.
  if (original.UseDisk !== saved.UseDisk || original.TorrentsSavePath !== saved.TorrentsSavePath) {
    return 'Engine settings saved. Restart Core for warmup changes unless warmup_dir is set.';
  }
  return 'Engine settings saved.';
}

export async function restartCore(confirm, restart, ready, wait) {
  if (!confirm('Restart Core? Streams will be interrupted and unsaved changes will be lost.')) return 'cancelled';
  // A disconnect can obscure a successful restart. Only poll the read
  // endpoint and never replay the write or claim success without a reply.
  const status = await restart().catch(() => 0);
  if (status >= 400 && status < 500) return 'refused';
  for (let attempt = 0; attempt < 20; attempt++) {
    await wait();
    if (await ready()) return status === 200 ? 'ready' : 'unconfirmed';
  }
  return 'timeout';
}

function element(tag, className = '', text = '', id = '') {
  const node = document.createElement(tag);
  node.className = className;
  node.textContent = text;
  if (id) node.id = id;
  return node;
}

function button(label, id) {
  const node = element('button', '', label, id);
  node.type = 'button';
  return node;
}

function status(id) {
  const node = element('p', 'settings-status', '', id);
  node.setAttribute('role', 'status');
  return node;
}

function finder(container, showMode) {
  const box = element('div', '', '', 'settings-finder');
  box.setAttribute('role', 'search');
  box.setAttribute('aria-label', 'Settings');
  const label = element('label', '', 'Find a setting');
  const input = element('input', '', '', 'setting-search');
  label.htmlFor = input.id;
  Object.assign(input, { type: 'search', placeholder: 'Label, section or setting key',
    autocomplete: 'off', spellcheck: false, maxLength: 100 });
  input.setAttribute('aria-controls', 'search-results');
  input.setAttribute('aria-describedby', 'search-help');
  const clear = button('Clear', 'clear-search');
  clear.hidden = true;
  const results = element('div', '', '', 'search-results');
  const count = status('search-status');
  const bar = element('div', 'settings-bar');
  bar.append(input, clear);
  box.append(label, bar, element('p', 'muted', 'Use ↑ and ↓ to browse, Enter to jump and Esc to clear.', 'search-help'),
    count, results);
  function reset() {
    input.value = '';
    clear.hidden = true;
    results.replaceChildren();
    count.textContent = '';
    input.focus();
  }
  clear.onclick = reset;
  input.oninput = () => {
    clear.hidden = !input.value;
    const items = matches(input.value);
    count.textContent = !input.value.trim() ? '' : !items.length ? 'No matches. Try a label or setting key.'
      : items.length === 1 ? '1 match' : items.length + ' matches';
    results.replaceChildren(...items.map(field => {
      const match = button(field.label);
      match.append(element('small', 'muted', field.section + (field.advanced ? ' · Advanced' : '')));
      match.onclick = () => {
        if (field.advanced) showMode('advanced');
        reset();
        const control = container.querySelector('[name="' + field.name + '"]');
        const target = control.disabled ? control.closest('.settings-field') : control;
        if (control.disabled) {
          target.tabIndex = -1;
          count.textContent = field.label + ' is disabled.';
        }
        target.focus({ preventScroll: true });
        target.scrollIntoView({ block: 'center' });
      };
      return match;
    }));
  };
  box.onkeydown = event => {
    if (event.isComposing || event.altKey || event.ctrlKey || event.metaKey) return;
    if (event.key === 'Escape') reset();
    else if (event.key === 'Enter' && event.target === input) results.firstElementChild?.click();
    else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      const list = [input, ...results.children];
      const delta = event.key === 'ArrowDown' ? 1 : -1;
      list[(list.indexOf(event.target) + delta + list.length) % list.length].focus();
    } else return;
    event.preventDefault();
  };
  return box;
}

function makeField(field, showMode) {
  const { name, type, label, key, hint, choices, min, max, step, warnAbove, warnBelow } = field;
  const group = element('div', 'settings-field');
  if (field.advanced) group.classList.add('advanced');
  const input = element(type === 'select' ? 'select' : 'input', '', '', 'setting-' + name);
  input.name = name;
  input.disabled = true;
  if (key.startsWith('plex.')) input.dataset.nested = key;
  if (choices) {
    choices.forEach((text, index) => input.add(new Option(text, key === 'log_level' ? text : String(index))));
  } else {
    input.type = type;
    input.autocomplete = type === 'password' ? 'new-password' : 'off';
    input.spellcheck = false;
    if (min !== undefined) input.min = min;
    if (max !== undefined) input.max = max;
    if (step !== undefined) input.step = step;
    if (field.unlimited) input.placeholder = '0 = unlimited';
  }
  const caption = element('label', '', label);
  caption.htmlFor = input.id;
  const note = element('p', 'muted', hint, input.id + '-hint');
  const warning = element('p', 'settings-warning', '', input.id + '-warning');
  const error = element('p', 'settings-warning', '', input.id + '-error');
  input.setAttribute('aria-describedby', note.id + ' ' + warning.id);
  group.append(caption, input, note, warning, error);
  const output = element('span', 'range-val');
  if (type === 'range') caption.append(output);
  if (type === 'checkbox') group.classList.add('settings-switch');
  function clearError() {
    error.textContent = '';
    input.removeAttribute('aria-invalid');
    input.removeAttribute('aria-errormessage');
  }
  input.oninvalid = () => {
    if (field.advanced) showMode('advanced');
    if (key === 'gostorm_url') warning.textContent = '';
    error.textContent = input.validity.valueMissing ? 'This field is required.'
      : input.validity.rangeUnderflow ? 'Enter at least ' + input.min + '.'
      : input.validity.rangeOverflow ? 'Enter at most ' + input.max + '.'
      : input.validationMessage;
    input.setAttribute('aria-invalid', 'true');
    input.setAttribute('aria-errormessage', error.id);
  };
  input.oninput = () => {
    clearError();
    if (type === 'range') {
      output.textContent = input.value + (name === 'readerReadAHead' ? '%' : ' MB');
      input.setAttribute('aria-valuetext', output.textContent);
    }
    if (warnAbove || warnBelow) {
      warning.textContent = input.valueAsNumber > warnAbove ? 'Above the recommended maximum of ' + warnAbove + '.'
        : input.valueAsNumber < warnBelow ? 'Below the recommended minimum of ' + warnBelow + '.' : '';
    }
  };
  function populate(value, source) {
    if (type === 'checkbox') input.checked = value;
    else {
      if (type === 'range') {
        const bounds = rangeBounds(Number(value), min, max, step);
        Object.assign(input, bounds);
        warning.textContent = bounds.min !== min || bounds.max !== max || bounds.step !== step
          ? 'Outside the usual range. Kept as configured.' : '';
      }
      if (type === 'password') {
        input.placeholder = source === 'file' ? 'Token set in config.json'
          : source === 'env' ? 'Token set in the environment' : 'No token set';
      }
      if (choices && ![...input.options].some(option => option.value === value)) {
        input.add(new Option(value || 'Default', value));
      }
      input.value = value;
    }
    input.oninput();
  }
  let comparison;
  if (field.form === 'config' && type !== 'password') {
    comparison = element('p', 'settings-effective', '', input.id + '-effective');
    input.setAttribute('aria-describedby', input.getAttribute('aria-describedby') + ' ' + comparison.id);
    group.append(comparison);
  }
  return { group, input, populate, warning, clearError, comparison };
}

function formSubmission(panel) {
  const values = Object.fromEntries(Object.entries(panel.controls).map(([name, { input }]) =>
    [name, input.type === 'checkbox' ? input.checked : input.value]));
  return submission(panel.kind, panel.data, values);
}

function changePreview(id, config, controls, showMode) {
  const section = element('section', 'settings-preview', '', id + '-preview');
  const title = element('h3', '', config ? 'Core changes' : 'Engine changes', id + '-preview-title');
  section.tabIndex = -1;
  section.setAttribute('aria-labelledby', title.id);
  const review = button('Review changes', id + '-review');
  review.setAttribute('aria-controls', section.id);
  review.onclick = () => {
    section.focus({ preventScroll: true });
    section.scrollIntoView({ block: 'center' });
  };
  const count = status(id + '-summary');
  const list = element('ul');
  const details = element('div', 'settings-notes');
  section.append(title, count, list, details);

  function row({ label, name, from, to, impact }) {
    const item = element('li');
    const edit = button(label);
    const { input, group } = controls[name];
    if (impact === 'Engine restart' || impact === 'Restart Core') item.classList.add('needs-restart');
    edit.onclick = () => {
      if (group.hidden) showMode('advanced');
      const target = input.disabled ? group : input;
      if (input.disabled) group.tabIndex = -1;
      target.focus({ preventScroll: true });
      target.scrollIntoView({ block: 'center' });
    };
    const delta = element('span', 'settings-delta');
    delta.append(element('span', 'muted', from), element('span', '', ' → '), element('strong', '', to));
    item.append(edit, delta, element('small', '', impact));
    return item;
  }

  function update(panel, core) {
    let draft;
    if (panel.data && !panel.busy && !panel.save.disabled) {
      try {
        if (Object.values(controls).every(({ input }) => input.validity.valid)) {
          draft = previewChanges(panel.kind, panel.data, formSubmission(panel), core);
        }
      } catch {
        // Invalid drafts must never leave the last valid preview visible.
      }
    }
    const size = draft?.rows.length;
    if (config) panel.caution.hidden = !!size;
    const invalid = !panel.save.disabled && !draft;
    const summary = panel.save.disabled ? 'Preview unavailable' : invalid ? 'Check the form to preview changes.'
      : size ? size + (size === 1 ? ' change' : ' changes') : 'No changes';
    if (count.textContent !== summary) count.textContent = summary;
    count.classList.toggle('settings-warning', invalid);
    section.classList.toggle('has-changes', !!size);
    review.disabled = !size;
    list.replaceChildren(...(draft?.rows.map(row) ?? []));
    details.replaceChildren();
    if (!size) return;
    for (const [index, note] of draft.notes.entries()) {
      details.append(element('p', index < draft.warningCount ? 'settings-warning' : '', note));
    }
    details.append(element('p', 'muted', config
      ? 'Save writes the file and reloads Core configuration. Startup settings wait for a separate restart. Environment overrides still apply.'
      : 'Apply saves this form only. A successful save confirms storage. Activation depends on when the engine reads each setting.'));
  }
  return { section, review, update };
}

function showEffective(panel) {
  const summary = effectiveSettings(panel.data);
  const { effective, caution } = panel;
  effective.replaceChildren();
  caution.textContent = summary?.overrides ? overrideWarning : '';
  for (const [name, { comparison }] of Object.entries(panel.controls)) {
    if (!comparison) continue;
    const detail = summary?.fields[name];
    comparison.textContent = detail?.text ?? '';
    if (detail?.note) comparison.append(element('strong', '', detail.note));
  }
  if (!panel.data) return;
  if (!summary) {
    effective.textContent = 'Running values unavailable. Check Core before saving or restarting.';
    return;
  }
  const { pending, overrides } = summary;
  effective.append(element('strong', '', 'Last loaded by Core'));
  if (pending) effective.append(element('span', '', pending + ' pending restart'));
  if (overrides) effective.append(element('span', '', overrides + ' environment override' + (overrides === 1 ? '' : 's')));
  effective.append(element('p', 'muted', 'Startup values stay fixed until Core restarts. Running values follow reloads. Edits outside Core appear after it loads the file.'));
}

function makeForm(kind, showMode) {
  const config = kind === 'config';
  const id = config ? 'flodni' : 'gostorm';
  const form = element('form', 'panel', '', id + '-form');
  form.autocomplete = 'off';
  const heading = element('header', 'panel-head');
  const title = element('h2', '', config ? 'Core · Flodni FUSE' : 'GoStorm Engine', id + '-title');
  form.setAttribute('aria-labelledby', title.id);
  heading.append(title, element('p', 'muted', config ? 'Some changes take effect on save. Restart Core separately for startup settings.'
    : 'Some changes restart the engine. Core reads warmup settings at startup.'));
  form.append(heading);
  const effective = config && element('div', 'settings-comparison', '', 'flodni-effective');
  const caution = config && element('p', 'settings-caution', '', 'flodni-caution');
  if (config) {
    effective.setAttribute('role', 'status');
    form.append(effective);
  }
  const controls = {};
  const items = fields.filter(field => field.form === kind);
  for (const name of new Set(items.map(item => item.section))) {
    const group = element('section', 'settings-section');
    const members = items.filter(item => item.section === name);
    if (members.every(item => item.advanced)) group.classList.add('advanced');
    group.append(element('h3', '', name));
    for (const field of members) {
      const control = makeField(field, showMode);
      controls[field.name] = control;
      group.append(control.group);
    }
    if (name === 'Cache & Data') group.append(element('p', 'muted', '', 'readahead-metric'));
    form.append(group);
  }
  if (config) {
    const { plex_url: url, plex_token: token } = controls;
    url.warning.setAttribute('role', 'status');
    token.input.setAttribute('aria-describedby', token.input.getAttribute('aria-describedby') + ' ' + url.warning.id);
  }
  const preview = changePreview(id, config, controls, showMode);
  heading.append(preview.review);
  form.append(preview.section);
  const save = button(config ? 'Save Config' : 'Apply Settings');
  save.type = 'submit';
  save.setAttribute('aria-describedby', id + '-summary' + (config ? ' ' + caution.id : ''));
  save.disabled = true;
  const message = status(id + '-status');
  const actions = element('div', 'settings-actions');
  if (config) actions.append(caution);
  actions.append(save, message);
  form.append(actions);
  return { kind, form, controls, message, save, preview, effective, caution, busy: false, data: null };
}

function syncConfig(panel) {
  const { gostorm_url: engine, plex_url: url, plex_token: token } = panel.controls;
  const addressError = engineAddressError(engine.input.value, panel.data.gostorm_url);
  engine.input.setCustomValidity(addressError);
  if (!engine.input.hasAttribute('aria-invalid')) engine.warning.textContent = addressError;
  const warning = plexWarning(panel.data, url.input.value, token.input.value);
  if (url.warning.textContent !== warning) url.warning.textContent = warning;
  const changed = originChanged(url.input.value, panel.data.plex.url);
  token.input.required = changed;
  token.input.setCustomValidity(changed && token.input.value && !token.input.value.trim()
    ? 'Re-enter the Plex token.' : '');
  token.warning.textContent = changed ? 'The Plex server has changed. Re-enter the Plex token.' : '';
  if (!changed) token.clearError();
}

function syncEngine(panel) {
  const { useDisk, torrentsSavePath: path } = panel.controls;
  path.input.required = useDisk.input.checked;
  path.input.setCustomValidity(path.input.required && !path.input.value.trim() ? warmupPathRequired : '');
  if (!path.input.required) path.clearError();

  const { responsiveMode: mode, adaptiveShield: shield } = panel.controls;
  if (!mode.input.checked) shield.input.checked = false;
  shield.input.disabled = mode.input.disabled || !mode.input.checked;
}

function updateMetric(container, config, engine) {
  const metric = container.querySelector('#readahead-metric');
  if (!config.data || !engine.data) {
    metric.textContent = '';
    return;
  }
  const budget = config.controls.read_ahead_budget_mb.input.valueAsNumber;
  const { cacheSize, readerReadAHead } = engine.controls;
  const { effective, warning } = readahead(budget, cacheSize.input.valueAsNumber, readerReadAHead.input.valueAsNumber);
  metric.textContent = 'Effective readahead ' + effective + ' MB / ' + budget + ' MB budget. ' + warning;
  metric.classList.toggle('settings-warning', !!warning);
}

async function render(container, { signal, denySettings }) {
  container.classList.add('settings');
  const modes = element('div', 'settings-modes');
  modes.setAttribute('role', 'group');
  modes.setAttribute('aria-label', 'Settings mode');
  const modeKey = 'flodni-dashboard-settings-mode';
  function showMode(mode) {
    for (const choice of modes.children) {
      choice.setAttribute('aria-pressed', String(choice.dataset.mode === mode));
    }
    for (const item of container.querySelectorAll('.advanced')) item.hidden = mode !== 'advanced';
  }
  for (const title of ['Simple', 'Advanced']) {
    const choice = button(title);
    choice.dataset.mode = title.toLowerCase();
    choice.onclick = () => {
      showMode(choice.dataset.mode);
      try { localStorage.setItem(modeKey, choice.dataset.mode); } catch { /* Optional display preference. */ }
    };
    modes.append(choice);
  }
  const restart = button('Restart Core', 'btn-restart');
  const restartMessage = status('restart-status');
  const tools = element('div', 'panel settings-tools');
  tools.append(finder(container, showMode), modes, restart, restartMessage);
  const config = makeForm('config', showMode);
  const engine = makeForm('engine', showMode);
  const panels = [config, engine];
  const forms = element('div', 'settings-forms');
  forms.append(config.form, engine.form);
  container.append(tools, forms);
  let mode = 'simple';
  try { if (localStorage.getItem(modeKey) === 'advanced') mode = 'advanced'; } catch { /* Use simple mode. */ }
  showMode(mode);

  async function request(name, body, timeout = 10000) {
    signal.throwIfAborted();
    const options = {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(timeout)]),
    };
    if (name === 'config' && !body) options.headers = { 'X-Flodni-Settings': 'compare' };
    if (body) Object.assign(options, {
      method: 'POST', referrerPolicy: 'same-origin',
      headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    });
    const response = await fetch('/api/admin/' + name, options);
    signal.throwIfAborted();
    if (response.status === 401 || response.status === 403) {
      denySettings();
      throw Error('Access denied');
    }
    return response;
  }

  let restarting = false;
  function enableControls() {
    restart.disabled = restarting || panels.some(panel => panel.busy);
    for (const panel of panels) {
      const disabled = restarting || !panel.data || panel.busy;
      panel.save.disabled = disabled;
      for (const { input } of Object.values(panel.controls)) input.disabled = disabled;
    }
    syncEngine(engine);
    if (config.data) syncConfig(config);
    else showEffective(config);
    updateMetric(container, config, engine);
    for (const panel of panels) panel.preview.update(panel, config.data);
  }

  function report(message, text, failed = false) {
    message.textContent = text;
    message.classList.toggle('settings-warning', failed);
  }
  async function load(panel, success = '') {
    panel.busy = true;
    panel.data = null;
    enableControls();
    report(panel.message, success || 'Loading…');
    try {
      const response = await request(panel.kind, panel === engine ? { action: 'get' } : undefined);
      if (response.status !== 200) throw Error('Settings unavailable');
      const data = await response.json();
      signal.throwIfAborted();
      const values = baseline(panel.kind, data);
      for (const [name, control] of Object.entries(panel.controls)) {
        control.populate(values[name], data.plex_token_source);
      }
      panel.data = data;
      if (panel === config) {
        syncConfig(config);
        showEffective(config);
      }
      report(panel.message, success);
    } catch {
      if (!signal.aborted) {
        report(panel.message, (success ? success + ' ' : '') + 'Settings could not be loaded. Refresh before editing.', true);
      }
    } finally {
      panel.busy = false;
      if (!signal.aborted) enableControls();
    }
  }

  async function save(panel) {
    if (panel.save.disabled || signal.aborted) return;
    let data;
    try {
      data = formSubmission(panel);
    } catch {
      report(panel.message, 'Check the settings and enter valid values.', true);
      return;
    }
    panel.busy = true;
    enableControls();
    report(panel.message, 'Saving…');
    try {
      let result;
      if (panel === config) {
        // Never keep a replacement token in either the form or its baseline.
        config.controls.plex_token.input.value = '';
        result = await saveStatus(await request('config', data));
      } else {
        result = await applyEngine(panel.data, data, async body => saveStatus(await request('engine', body)),
          question => window.confirm(question));
      }
      if (signal.aborted) return;
      if (result === null) report(panel.message, 'Apply cancelled.');
      else if (result === 200) {
        await load(panel, panel === config ? 'Config saved. Restart Core for startup settings.' : engineSaveMessage(panel.data, data));
      } else report(panel.message, result === 409 && panel === config
        ? 'Config conflict. Check the file and re-enter the Plex token if the server changed.'
        : 'Save refused (HTTP ' + result + '). Check your settings.', true);
    } catch {
      if (!signal.aborted) {
        panel.data = null;
        report(panel.message, unconfirmed, true);
      }
    } finally {
      panel.busy = false;
      if (!signal.aborted) enableControls();
    }
  }

  signal.addEventListener('abort', () => {
    config.controls.plex_token.input.value = '';
    for (const panel of panels) panel.data = null;
    showEffective(config);
  }, { once: true });
  for (const panel of panels) {
    panel.form.oninput = () => {
      if (!panel.data || panel.busy) return;
      report(panel.message, '');
      if (panel === config) syncConfig(config);
      else syncEngine(engine);
      updateMetric(container, config, engine);
      panel.preview.update(panel, config.data);
    };
    panel.form.onsubmit = event => {
      event.preventDefault();
      save(panel);
    };
  }

  restart.onclick = async () => {
    if (restart.disabled) return;
    restarting = true;
    enableControls();
    try {
      const result = await restartCore(question => window.confirm(question), async () => {
        config.controls.plex_token.input.value = '';
        report(restartMessage, 'Restarting Core…');
        const response = await request('restart', {});
        if (response.status === 200 && (await response.json()).ok !== true) throw Error('Restart unconfirmed');
        return response.status;
      }, async () => {
        try {
          const response = await request('config', undefined, 2000);
          if (response.status !== 200) return false;
          baseline('config', await response.json());
          return true;
        } catch {
          signal.throwIfAborted();
          return false;
        }
      }, () => {
        signal.throwIfAborted();
        return new Promise(resolve => setTimeout(resolve, 1500));
      });
      if (result === 'ready' || result === 'unconfirmed') {
        if (result === 'ready') report(restartMessage, 'Core is back online.');
        else report(restartMessage, 'Core is online. The restart could not be confirmed.', true);
        await Promise.all(panels.map(panel => load(panel)));
      } else if (result === 'timeout') {
        for (const panel of panels) panel.data = null;
        report(restartMessage, 'Core has not returned yet. Refresh to check again.', true);
      } else if (result === 'refused') report(restartMessage, 'Restart refused. Check Core status and access.', true);
    } catch {
      if (!signal.aborted) report(restartMessage, 'Restart could not be confirmed. Refresh to check Core.', true);
    } finally {
      restarting = false;
      if (!signal.aborted) enableControls();
    }
  };

  await Promise.all(panels.map(panel => load(panel)));
  return panels.every(panel => panel.data) ? 'Settings loaded.' : 'Some settings are unavailable.';
}
