import { watchVisible } from './app.mjs';

export const view = { id: 'cache', title: 'Cache', group: 'Monitor', icon: 'cache', render };

const count = n => Number.isSafeInteger(n) && n >= 0;
const flag = b => typeof b === 'boolean';
const memoryFields = ['used_bytes', 'active_bytes', 'budget_bytes', 'entries'];
const diskFields = ['limit_bytes', 'heads', 'tails', 'evicted_heads', 'evicted_tails',
  'unverified_drops', 'write_queue_drops', 'queued', 'warmed', 'failed', 'no_room'];
const volumeFields = ['limit_bytes', 'reserved_bytes', 'refusals'];
const pick = (obj, keys) => Object.fromEntries(keys.map(key => [key, obj[key]]));

function readDelivery(result, { io, traffic }, elapsedMs) {
  const sources = ['torrent_delivery_bytes', 'ram_bytes', 'disk_bytes', 'fetch_bytes', 'unknown_bytes'];
  if (sources.every(key => count(io?.[key])) &&
      io.ram_bytes + io.disk_bytes + io.fetch_bytes + io.unknown_bytes === io.torrent_delivery_bytes) {
    result.io = pick(io, sources);
  }
  // Core rounds the rates independently. Never infer a fourth rate by subtraction.
  const rates = ['age_ms', 'interval_ms', 'torrent_delivery_bps', 'ram_bps', 'disk_bps', 'fetch_bps'];
  if (rates.every(key => count(traffic?.[key])) && traffic.age_ms + elapsedMs <= 6000 &&
      traffic.interval_ms > 0 && traffic.interval_ms <= 6000) {
    result.traffic = pick(traffic, rates);
  }
}

export function cacheSnapshot(core, elapsedMs = 0) {
  const memory = core?.memory;
  if (!memoryFields.every(key => count(memory?.[key]))) return null;
  const result = { memory: pick(memory, memoryFields) };
  readDelivery(result, core, elapsedMs);
  const disk = core.cache;
  if (disk === undefined) return result;
  const volume = disk?.volume;
  if (!disk || !volume || !diskFields.every(key => count(disk[key])) ||
      !volumeFields.every(key => count(volume[key])) ||
      ![disk.enabled, disk.ready, disk.degraded, disk.paused, volume.enabled, volume.startup_verified].every(flag) ||
      ![disk.tracked_bytes, volume.used_bytes].every(n => n === null || count(n))) return null;
  result.cache = {
    ...pick(disk, [...diskFields, 'enabled', 'ready', 'degraded', 'paused', 'tracked_bytes']),
    volume: pick(volume, [...volumeFields, 'enabled', 'startup_verified', 'used_bytes']),
  };
  const fs = disk.filesystem;
  const fields = ['capacity_bytes', 'available_bytes', 'free_bytes', 'age_seconds'];
  if (volume.enabled && volume.startup_verified && fields.every(key => count(fs?.[key])) &&
      fs.capacity_bytes > 0 && fs.available_bytes <= fs.free_bytes && fs.free_bytes <= fs.capacity_bytes) {
    const age_seconds = fs.age_seconds + Math.floor(elapsedMs / 1000);
    if (age_seconds <= 90) result.cache.filesystem = { ...pick(fs, fields), age_seconds };
  }
  return result;
}

const invalid = 'Invalid Core response. Check the Dashboard and Core versions.';
const unavailable = 'Core unavailable. Check the connection and refresh.';

export async function loadCache(signal, request = fetch) {
  if (signal.aborted) return;
  const started = Date.now();
  try {
    const response = await request('/api/core', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (signal.aborted) return;
    if (response.status === 401) return { error: 'Reload and sign in as viewer.' };
    if (response.status === 403) return { error: 'Access denied. Check the proxy settings.' };
    if (response.status === 404) return { error: 'Configure the Core connection to see cache usage.' };
    if (!response.ok) return { error: unavailable };
    const core = await response.json();
    if (!signal.aborted) return cacheSnapshot(core, Math.max(0, Date.now() - started)) ?? { error: invalid };
  } catch (error) {
    if (signal.aborted) return;
    if (error.name === 'TimeoutError') return { error: 'Core timed out. Refresh to try again.' };
    return { error: error.name === 'SyntaxError' ? invalid : unavailable };
  }
}

export function fraction(used, limit) {
  return used === null || !limit ? null : used / limit;
}

function bytes(n) {
  if (n === null) return 'Unobserved';
  if (n < 1024) return n + ' B';
  const unit = Math.floor(Math.log2(n) / 10);
  return (n / 1024 ** unit).toFixed(1) + ' ' + ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit];
}

function el(tag, cls, text = '') {
  const node = document.createElement(tag);
  node.className = cls;
  node.textContent = text;
  return node;
}

function panel(title, label, state) {
  const section = el('section', 'panel ca-panel');
  const head = el('div', 'panel-head');
  head.append(el('h2', '', title));
  if (label) {
    const status = el('span', state ? 'state' : 'muted', label);
    if (state) status.dataset.state = state;
    head.append(status);
  }
  section.append(head);
  return section;
}

function stats(rows) {
  const list = el('dl', 'ca-stats');
  for (const [label, value] of rows) {
    const pair = el('div', '');
    pair.append(el('dt', '', label), el('dd', '', value.toLocaleString()));
    list.append(pair);
  }
  return list;
}

export function gaugeReading(used, limit) {
  const ratio = fraction(used, limit);
  const exact = used === null ? '' : used.toLocaleString() + (limit ? ' of ' + limit.toLocaleString() : '') + ' bytes';
  if (ratio === null) return { value: null, percent: '—', exact };
  let percent = ratio > 9.99 ? '>999%' : Math.round(ratio * 100) + '%';
  if (ratio > 0 && ratio < 0.01) percent = '<1%';
  if (ratio > 1 && ratio < 1.01) percent = '>100%';
  return { value: Math.min(1, ratio), percent, exact };
}

function gauge(label, used, limit, unit, cls = 'ca-used') {
  const { value, percent, exact } = gaugeReading(used, limit);
  const body = el('div', 'ca-gauge');
  const legend = el('div', 'ca-legend');
  legend.append(el('span', 'muted', label), el('strong', '', bytes(used)),
    el('span', 'muted', limit ? 'of ' + bytes(limit) + ' ' + unit : 'No limit reported'));
  const readout = el('div', 'ca-readout');
  if (value !== null) {
    const bar = el('progress', cls);
    bar.max = 1;
    bar.value = value;
    bar.setAttribute('aria-hidden', 'true');
    readout.append(bar);
  }
  if (exact) readout.append(el('span', 'ca-exact', exact));
  const warning = unit === 'capacity' ? used === 0 : limit && used >= limit;
  body.append(legend, readout, el('span', warning ? 'ca-percent ca-warning' : 'ca-percent', percent));
  return body;
}

function ramPanel(m) {
  const ram = panel('Read-ahead RAM', 'Entries · ' + m.entries.toLocaleString());
  ram.append(gauge('In use', m.used_bytes, m.budget_bytes, 'budget'),
    gauge('Active', m.active_bytes, m.budget_bytes, 'budget', 'ca-active'),
    el('p', 'ca-note', 'Active buffers were accessed in the last two minutes.'));
  return ram;
}

function diskPanel(c) {
  const label = !c.enabled ? 'Disabled' : c.degraded ? 'Degraded' : c.ready ? 'Ready' : 'Unavailable';
  const disk = panel('Disk cache', label, !c.enabled ? 'off' : label === 'Ready' ? 'online' : 'error');
  if (c.ready) {
    disk.append(gauge('Tracked', c.tracked_bytes, c.limit_bytes, 'quota'),
      el('p', 'ca-note', 'Tracked space is estimated. Warmup ' + (c.paused ? 'paused' : 'not paused') +
        ' · ' + c.queued.toLocaleString() + ' queued'));
  } else {
    disk.append(el('p', 'ca-empty', c.enabled ?
      'Disk cache unavailable. Check Core storage settings.' : 'Disk caching is disabled in Core.'));
  }
  if (c.volume.enabled && !c.volume.startup_verified) {
    disk.append(el('p', 'ca-note ca-warning', 'Volume guard unverified at startup.'));
  }
  return disk;
}

function filesystemPanel(fs) {
  const panelFS = panel('Filesystem', 'Age at refresh · ' + fs.age_seconds + ' s');
  panelFS.classList.add('ca-filesystem');
  panelFS.append(gauge('Available', fs.available_bytes, fs.capacity_bytes, 'capacity'),
    el('p', 'ca-note', 'Space available to an unprivileged user on the entire filesystem.'));
  return panelFS;
}

function rate(value) {
  if (!count(value)) return '—';
  const bits = value * 8;
  if (bits < 1000) return bits + ' bps';
  return bits < 1000000 ? (bits / 1000).toFixed(1) + ' kbps' : (bits / 1000000).toFixed(1) + ' Mbps';
}

function deliveryPanel(io, traffic) {
  const section = panel('Torrent delivery', traffic ? 'At refresh · ' + traffic.interval_ms + ' ms sample' : 'Rates unavailable');
  const list = el('dl', 'ca-delivery');
  for (const [label, key] of [['FUSE total', 'torrent_delivery'], ['RAM', 'ram'], ['Warm disk', 'disk'],
    ['Engine fetch', 'fetch'], ['Unattributed', 'unknown']]) {
    const value = io?.[key + '_bytes'];
    const pair = el('div', key === 'torrent_delivery' ? 'ca-total' : 'ca-' + key);
    pair.append(el('dt', '', label), el('dd', '', io ? bytes(value) : '—'));
    if (key !== 'unknown') pair.append(el('dd', 'muted', rate(traffic?.[key + '_bps'])));
    if (io?.torrent_delivery_bytes && key !== 'torrent_delivery') {
      const meter = el('progress', '');
      meter.max = io.torrent_delivery_bytes;
      meter.value = value;
      meter.setAttribute('aria-hidden', 'true');
      pair.append(meter);
    }
    list.append(pair);
  }
  section.append(list, el('p', 'ca-note',
    'Successful file reads since Core started, including scans and rereads. Engine fetch can hit its own cache.'));
  return section;
}

function volumePanel(v, filesystem) {
  const volume = panel('Volume guard', !v.enabled ? 'Disabled' : v.startup_verified ? 'Verified' : 'Unverified',
    !v.enabled ? 'off' : v.startup_verified ? 'online' : 'error');
  if (!v.enabled) {
    volume.append(el('p', 'ca-empty', 'The volume guard is disabled. Free space is unknown.'));
    return volume;
  }
  const rows = [['Guard limit', bytes(v.limit_bytes)], ['Reserved', bytes(v.reserved_bytes)], ['Refusals', v.refusals]];
  if (filesystem) {
    rows.unshift(['Free', bytes(filesystem.free_bytes)], ['Volume use', bytes(filesystem.capacity_bytes - filesystem.free_bytes)]);
  } else rows.unshift(['Volume use', 'Unobserved']);
  volume.append(stats(rows), el('p', 'ca-note', filesystem ?
    'Free includes reserved blocks. Volume use includes other files. Reservations include pending work and safety margins.' :
    'Verification runs at startup. No recent filesystem sample.'));
  return volume;
}

export function watchCache(signal, receive, visibility = document, request = fetch) {
  return watchVisible(signal, visibility, {
    read: child => loadCache(child, request),
    pause: () => receive(null),
    receive,
  });
}

function render(container, { signal }) {
  container.replaceChildren(el('p', 'muted', 'Checking Core…'));
  let expanded = false;
  return watchCache(signal, data => {
    const previous = container.querySelector('.ca-extra');
    if (previous) expanded = previous.open;
    const focused = previous?.contains(document.activeElement);
    const message = display(container, data);
    const next = container.querySelector('.ca-extra');
    if (next) {
      next.open = expanded;
      if (focused) next.querySelector('summary').focus({ preventScroll: true });
    }
    return message;
  });
}

function display(container, data) {
  if (!data) {
    container.replaceChildren(el('p', 'muted', 'Checking Core…'));
    return 'Cache paused while hidden.';
  }
  if (data.error) {
    container.replaceChildren(el('p', 'panel issue', data.error));
    return data.error;
  }
  const { memory, cache } = data;
  const top = el('div', 'ca-main');
  top.append(ramPanel(memory));
  container.replaceChildren(top);
  const extra = el('details', 'ca-extra');
  extra.append(el('summary', 'panel', 'Cache diagnostics'));
  if (cache || data.io || data.traffic) container.append(extra);
  if (data.io || data.traffic) extra.append(deliveryPanel(data.io, data.traffic));
  if (!cache) {
    const note = 'Core omitted disk statistics. Check the Core version.';
    top.append(el('p', 'panel ca-empty', note));
    return 'RAM refreshed. ' + note;
  }
  top.append(diskPanel(cache));
  if (cache.filesystem) top.append(filesystemPanel(cache.filesystem));
  if (!cache.ready) {
    extra.append(volumePanel(cache.volume, cache.filesystem));
    return cache.enabled ? 'RAM refreshed. Disk cache unavailable. Check Core storage settings.' :
      'RAM refreshed. Disk cache disabled.';
  }
  const lower = el('div', 'ca-more');
  const warm = panel('Disk warmup', cache.paused ? 'Paused' : 'Not paused');
  warm.append(stats([['Warm heads', cache.heads], ['Warm tails', cache.tails],
    ['Queued now', cache.queued], ['Warmed', cache.warmed],
    ['Failed', cache.failed], ['No room', cache.no_room]]),
    el('p', 'ca-note', 'Fill outcomes count attempts since Core started.'));
  const losses = panel('Evictions & drops');
  losses.append(stats([['Heads evicted', cache.evicted_heads], ['Tails evicted', cache.evicted_tails],
    ['Unverified drops', cache.unverified_drops], ['Write queue drops', cache.write_queue_drops]]),
    el('p', 'ca-note', 'Counts since Core started.'));
  lower.append(warm, losses, volumePanel(cache.volume, cache.filesystem));
  extra.append(lower);
  return 'Cache refreshed. RAM in use ' + bytes(memory.used_bytes) + '. Disk tracked ' + bytes(cache.tracked_bytes) + '.';
}
