export const view = { id: 'imports', title: 'Imports', group: 'Library', icon: 'imports', render };

const apps = { sonarr: 'Sonarr', radarr: 'Radarr' };
const protocols = { torrent: 'Torrent', usenet: 'Usenet' };
const stages = {
  in_progress: 'In progress', staged: 'Staged', on_hold: 'On hold', failed: 'Failed', unknown: 'Unknown',
};
const outcomes = {
  imported: 'Imported', failed: 'Failed', partial: 'Partial', mixed: 'Mixed',
  unknown: 'Unconfirmed', unavailable: 'Unavailable',
};
const labels = { ...outcomes, pending: 'Pending', unstaged: 'Not staged' };
const queueReasons = { import_blocked: 'Import blocked', import_pending: 'Import pending' };
const holdReasons = {
  readiness: 'Readiness unconfirmed', temporary: 'Temporary Core or staging failure',
  interrupted: 'Interrupted by restart', unknown: 'Reason unavailable',
};
const quickFilters = {
  all: 'All', failed: 'Failed or mixed', held: 'On hold', active: 'In progress',
  unresolved: 'Unresolved', imported: 'Imported',
};
const priority = Object.keys(quickFilters);
const filters = [
  ['app', 'All apps', apps], ['protocol', 'All protocols', protocols],
  ['stage', 'All stages', stages], ['outcome', 'All outcomes', labels],
];

// A fallback rejection cannot establish article loss. Match the entire code.
const rejections = {
  nzb_body_unreadable: 'Core could not read the NZB upload.',
  nzb_invalid: 'Check the NZB structure and metadata.',
  nzb_segment_gap: 'The NZB skips a segment number.',
  manifest_layout: 'The file layout cannot form a valid manifest.',
  nzb_too_large: 'The NZB exceeds the upload limit.',
  nzb_subject_unsupported: 'No supported filename in the NZB subject.',
  nzb_no_supported_video: 'No supported video or archive set.',
  'nzb_no_supported_video.samples_only': 'Only sample videos were recognized.',
  'nzb_no_supported_video.sidecars_only': 'Only sidecar files were recognized.',
  'nzb_no_supported_video.unknown_suffix': 'Check the file extension.',
  'nzb_no_supported_video.opaque_or_ambiguous': 'Filenames are opaque or ambiguous.',
  nzb_password_layout: 'Unsupported password metadata or layout.',
  nzb_mixed_layout: 'The NZB mixes incompatible file layouts.',
  nzb_archive_volumes: 'Check archive volume numbering.',
  boundary_geometry: 'Article boundaries disagree with the file layout.',
  boundary_video_signature: 'Core could not verify the video signature.',
  plaintext_video_unverified: 'Core could not verify the plaintext video.',
  archive_header: 'Core could not verify the archive headers.',
  'archive_header.signature': 'Unrecognized RAR signature.',
  'archive_header.truncated': 'Incomplete RAR header.',
  'archive_header.checksum': 'RAR header checksum failed.',
  'archive_header.unsupported_flags': 'Unsupported RAR header flags.',
  'archive_header.volume_mismatch': 'Check the RAR volume order.',
  archive_member: 'Unsupported video layout in the archive.',
  archive_compression: 'Unsupported archive compression.',
  archive_span: 'Core could not verify archive byte ranges.',
  archive_tail: 'Core could not verify the archive ending.',
  archive_encryption: 'Unsupported archive encryption.',
  archive_password_unavailable: 'Check the archive password or recovery key.',
  archive_password_unverified: 'Core could not verify the archive password.',
  archive_kdf_limit: 'Key derivation exceeds the resource limit.',
  article_missing: 'The provider confirmed a required article is missing.',
};
const issues = {
  'Sign-in required': 'Reload the page and sign in as viewer.',
  'Access denied': 'Check the Dashboard proxy and origin settings.',
  'Bridge disabled': 'Configure the optional Bridge connection to see import jobs.',
  'Bridge unavailable': 'Check the Bridge connection, then refresh this view.',
  'Bridge timed out': 'No response within 8 seconds. Refresh this view to try again.',
  'Invalid Bridge response': 'Check that Dashboard and Bridge support the same snapshot format.',
};

function validHold(protocol, reason) {
  return protocol === 'torrent' ? reason === 'readiness' : ['temporary', 'interrupted', 'unknown'].includes(reason);
}

function validJob(job) {
  if (!job || ![job.app, job.protocol, job.stage, job.outcome, job.title, job.detail]
    .every(value => typeof value === 'string')) return false;
  if (!Object.hasOwn(apps, job.app) || !Object.hasOwn(protocols, job.protocol) ||
      !Object.hasOwn(stages, job.stage) || !Object.hasOwn(outcomes, job.outcome)) return false;
  if (!/^[\p{L}\p{N} ()+\[\]'-]+$/u.test(job.title) || !job.title.trim() ||
      new TextEncoder().encode(job.title).length > 160 || /[a-f0-9]{16}/i.test(job.title) ||
      /[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}/i.test(job.title)) return false;
  if (job.stage !== 'staged' && job.outcome !== 'unknown') return false;
  if (job.reason === 'rejected') {
    return job.protocol === 'usenet' && job.stage === 'failed' && /^[a-z_.]{0,80}$/.test(job.detail);
  }
  if (job.detail !== '') return false;
  if (job.stage === 'on_hold') return validHold(job.protocol, job.reason);
  return job.reason === (['in_progress', 'staged'].includes(job.stage) ? 'none' : 'unknown');
}

function importJob(row) {
  const job = screenedJob(row);
  if (typeof row.attempt === 'string' && /^[a-f0-9]{32}$/.test(row.attempt) &&
      job.stage !== 'unknown' && job.title !== 'Hidden title' &&
      !Object.keys(row).some(key => key !== 'attempt' && key.toLowerCase() === 'attempt')) {
    job.attempt = row.attempt;
  }
  if (!row.timing_ms || job.stage === 'unknown') return job;
  const keys = ['admission'];
  if (['staged', 'in_progress'].includes(job.stage)) keys.push('staging');
  if (job.import_evidence) {
    if (job.outcome === 'unknown' && Object.hasOwn(row.timing_ms, 'waiting')) keys.push('waiting');
    if (['imported', 'failed'].includes(job.outcome) && Object.hasOwn(row.timing_ms, 'confirmation')) keys.push('confirmation');
  }
  const timing = processCounts(row.timing_ms, keys);
  if (timing) job.timing_ms = timing;
  return job;
}

function screenedJob({ title, app, protocol, stage, outcome, reason, detail, age_seconds, import_evidence, queue_reason }) {
  const job = { title, app, protocol, stage, outcome, reason, detail };
  if (Number.isSafeInteger(age_seconds) && age_seconds >= 0 && age_seconds < 253402300800) {
    job.age_seconds = age_seconds;
  }
  const counts = processCounts(import_evidence, ['targets', 'imported', 'failed', 'ignored']);
  if (stage !== 'staged' || !counts) return job;
  const { targets, imported, failed, ignored } = counts;
  if (!targets || imported + failed > targets || targets + imported + failed + ignored > 250 ||
      (app === 'radarr' && targets !== 1)) return job;
  const expected = imported === targets ? 'imported' : failed === targets ? 'failed' :
    imported && failed ? 'mixed' : imported || failed ? 'partial' : 'unknown';
  if (expected !== outcome) return job;
  job.import_evidence = counts;
  if (outcome === 'unknown' && typeof queue_reason === 'string' && Object.hasOwn(queueReasons, queue_reason)) {
    job.queue_reason = queue_reason;
  }
  return job;
}

// Keep optional journal totals independent of the capped list of titles.
// The fixed combinations in projection_status.go allow at most 56 groups.
function journalStatus(status, remaining) {
  if (!status || !Array.isArray(status.groups) || status.groups.length > 56) return;
  const { sampled_at, usenet, history_checks } = status;
  if (!Number.isSafeInteger(sampled_at) || sampled_at < 1 || sampled_at > 253402300799 ||
      !['enabled', 'disabled', 'unavailable'].includes(usenet) || typeof history_checks !== 'boolean') return;
  const seen = new Set();
  const groups = [];
  for (const row of status.groups) {
    if (!row) return;
    const { app, protocol, stage, reason, outcome, count } = row;
    const fields = [app, protocol, stage, reason, outcome];
    if (!fields.every(field => typeof field === 'string') ||
        !(app === 'unknown' || Object.hasOwn(apps, app)) || !Object.hasOwn(protocols, protocol) ||
        (protocol === 'usenet' && usenet !== 'enabled') || !Object.hasOwn(stages, stage) ||
        (stage === 'on_hold' ? !validHold(protocol, reason) : reason !== 'none') ||
        (outcome !== 'unknown' && (!history_checks || app === 'unknown' || stage !== 'staged' || !Object.hasOwn(outcomes, outcome))) ||
        !Number.isSafeInteger(count) || count < 1 || count > remaining) return;
    const key = fields.join('/');
    if (seen.has(key)) return;
    seen.add(key);
    remaining -= count;
    groups.push({ app, protocol, stage, reason, outcome, count });
  }
  if (!remaining) return { sampled_at, usenet, history_checks, groups };
}

const passResults = {
  sampled: 'Sampled', busy: 'Busy', timeout: 'Timed out', unavailable: 'Unavailable', mismatch: 'Mismatch',
};

function processCounts(value, fields) {
  if (!value || !fields.length || Object.keys(value).length !== fields.length ||
      fields.some(key => !Number.isSafeInteger(value[key]) || value[key] < 0)) return;
  return Object.fromEntries(fields.map(key => [key, value[key]]));
}

function completed(c, phase) {
  return Object.keys(passResults).reduce((n, key) => n + c[phase + '_' + key], 0);
}

function mountedActivity(value) {
  const keys = ['pending', 'delayed', 'limit', 'delay_seconds', 'refused', 'followup_skipped'];
  for (const phase of ['first', 'followup']) {
    for (const field of ['attempts', ...Object.keys(passResults)]) keys.push(phase + '_' + field);
  }
  const c = processCounts(value, keys);
  if (!c || c.limit !== 8 || c.delay_seconds !== 60 || c.pending > c.limit || c.delayed > Math.min(4, c.pending) ||
      completed(c, 'first') > c.first_attempts || completed(c, 'followup') > c.followup_attempts ||
      c.followup_attempts + c.followup_skipped + c.delayed > c.first_busy + c.first_timeout + c.first_unavailable) return;
  return c;
}

const unavailableReasons = {
  playback_guard: 'Playback guard', missing_header: 'Missing verified header', helper_failure: 'Helper failure',
};

function explained(c, phase) {
  return Object.keys(unavailableReasons).reduce((n, key) => n + c[phase + '_' + key], 0);
}

function mountedDetails(value, passes) {
  const keys = ['first', 'followup'].flatMap(phase =>
    [...Object.keys(unavailableReasons), 'discarded'].map(key => phase + '_' + key));
  const c = processCounts(value, keys);
  if (!c || explained(c, 'first') > passes.first_unavailable || explained(c, 'followup') > passes.followup_unavailable ||
      c.followup_discarded + completed(passes, 'followup') + passes.delayed + passes.followup_skipped >
        passes.first_busy + passes.first_timeout + passes.first_unavailable) return;
  return c;
}

function validVersion(version) {
  return typeof version === 'string' && /^\d{4}\.([1-9]|1[0-2])\.\d{1,10}$/.test(version);
}

function validSnapshot(data) {
  return validVersion(data?.version) && Number.isSafeInteger(data.total_jobs) && Array.isArray(data.jobs) &&
    data.jobs.length === Math.min(data.total_jobs, 200) && data.truncated === (data.total_jobs > 200) &&
    data.jobs.every(validJob);
}

export async function loadImports(signal, request = fetch) {
  if (signal.aborted) return;
  try {
    const response = await request('/api/bridge', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (signal.aborted) return;
    if (response.status === 401) return { error: 'Sign-in required' };
    if (response.status === 403) return { error: 'Access denied' };
    if (response.status === 404) return { error: 'Bridge disabled' };
    if (!response.ok) return { error: 'Bridge unavailable' };
    const data = await response.json();
    if (signal.aborted) return;
    if (!validSnapshot(data)) return { error: 'Invalid Bridge response' };
    return snapshotDetails(data, data.jobs.map(importJob), data.truncated);
  } catch (error) {
    if (signal.aborted) return;
    if (error.name === 'TimeoutError') return { error: 'Bridge timed out' };
    if (error.name === 'SyntaxError') return { error: 'Invalid Bridge response' };
    return { error: 'Bridge unavailable' };
  }
}

function snapshotDetails(data, jobs, truncated) {
  const { version, total_jobs } = data;
  const result = { version, total_jobs, truncated, jobs };
  const status = journalStatus(data.status, total_jobs);
  if (status) result.status = status;
  const removals = processCounts(data.removals, ['torrent_before_staging', 'usenet_before_staging']
    .filter(key => Object.hasOwn(data.removals ?? {}, key)));
  if (removals) result.removals = removals;
  const mounted = mountedActivity(data.mounted_activity);
  if (mounted) {
    result.mounted_activity = mounted;
    const details = mountedDetails(data.mounted_details, mounted);
    if (details) result.mounted_details = details;
  }
  return result;
}

function groupKey({ app, protocol, stage, reason, outcome }) {
  return [app, protocol, stage, stage === 'on_hold' ? reason : 'none', outcome].join('/');
}

// Only publish a complete snapshot. Count each row, even when titles match.
export async function loadBacklog(signal, progress = () => {}, request = fetch) {
  const failed = { error: 'Could not load all jobs. Check Bridge compatibility or try again.' };
  const jobs = [];
  let batch, snapshot, remaining;
  try {
    for (let page = 0; !signal.aborted; page++) {
      const headers = { 'X-Flodni-Page': String(page) };
      if (page) headers['X-Flodni-Batch'] = batch;
      const response = await request('/api/bridge/imports', {
        headers, mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
        signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
      });
      if (signal.aborted) return;
      if (response.status === 401) return { error: 'Sign-in required' };
      if (response.status === 403) return { error: 'Access denied' };
      if (response.status === 409) return { error: 'This snapshot expired or another load replaced it. Try again.' };
      if (!response.ok) return failed;
      const data = await response.json();
      if (signal.aborted) return;
      if (data?.schema !== 1 || data.page !== page || typeof data.batch !== 'string' ||
          !/^[0-9a-f]{32}$/.test(data.batch) || !Array.isArray(data.jobs)) return failed;
      if (!page) {
        if (!Number.isSafeInteger(data.total_jobs) || data.total_jobs < 0 || data.total_jobs > 200000 ||
            !validVersion(data.version)) return failed;
        batch = data.batch;
        snapshot = snapshotDetails(data, jobs, false);
        if (!snapshot.status) return failed;
        remaining = new Map(snapshot.status.groups.map(row => [groupKey(row), row.count]));
      }
      if (data.batch !== batch || data.total_jobs !== snapshot.total_jobs || data.version !== snapshot.version ||
          data.jobs.length !== Math.min(200, snapshot.total_jobs - jobs.length)) return failed;
      for (const row of data.jobs) {
        if (!validJob(row)) return failed;
        const key = groupKey(row);
        const count = remaining.get(key);
        if (!count) return failed;
        remaining.set(key, count - 1);
        jobs.push(importJob(row));
      }
      if (jobs.length === snapshot.total_jobs) return snapshot;
      progress(jobs.length, snapshot.total_jobs);
    }
  } catch {
    if (!signal.aborted) return failed;
  }
}

function outcomeKey(job) {
  if (job.stage === 'in_progress') return 'pending';
  if (job.stage === 'on_hold' || job.stage === 'failed') return 'unstaged';
  return job.outcome;
}

const historyNotes = {
  imported: 'Client history confirms import.',
  failed: 'Check the failure in client history.',
  mixed: 'Some targets imported and others failed.',
  partial: 'Only some targets have a result.',
  unavailable: 'Client history could not be checked.',
  unknown: 'Links ready. No confirmed import yet.',
};

function jobAge(seconds) {
  if (seconds === undefined) return 'Age unknown';
  for (const [unit, scale] of [['d', 86400], ['h', 3600], ['m', 60], ['s', 1]]) {
    if (seconds >= scale || scale === 1) return 'Age ' + Math.floor(seconds / scale).toLocaleString() + unit;
  }
}

function importNote(job) {
  if (!job.import_evidence) return historyNotes[job.outcome];
  const { targets, imported, failed, ignored } = job.import_evidence;
  const unit = job.app === 'radarr' ? 'movie' : targets === 1 ? 'episode' : 'episodes';
  const parts = [imported + ' of ' + targets + ' ' + unit + ' imported'];
  if (failed) parts.push(failed + ' failed');
  const unresolved = targets - imported - failed;
  if (unresolved) parts.push(unresolved + ' unconfirmed');
  parts.push(ignored + (ignored === 1 ? ' ignored event' : ' ignored events'));
  return parts.join(' · ');
}

export function jobStatus(job) {
  const outcome = labels[outcomeKey(job)];
  let note = 'No further information.';
  if (job.stage === 'in_progress') note = 'Bridge is preparing the release.';
  if (job.stage === 'staged') note = importNote(job);
  if (job.stage === 'failed') {
    note = job.reason !== 'rejected' ? 'Check the job in the download client.'
      : Object.hasOwn(rejections, job.detail) ? rejections[job.detail] : 'NZB rejected. No detail available.';
  }
  if (job.stage === 'on_hold') {
    if (job.reason === 'readiness') note = 'Readiness unconfirmed. Review this torrent in the client queue.';
    else if (job.reason === 'temporary') note = 'Temporary failure. Check Core and staging.';
    else if (job.reason === 'interrupted') note = 'Interrupted by a restart. Review the held job.';
    else note = 'Hold reason unavailable. Check the client queue.';
  }
  const status = { outcome, note, age: jobAge(job.age_seconds) };
  if (job.queue_reason) status.queue = apps[job.app] + ' queue · ' + queueReasons[job.queue_reason];
  return status;
}

function jobGroup(job) {
  if (job.stage === 'failed' || job.outcome === 'failed' || job.outcome === 'mixed') return 'failed';
  if (job.stage === 'on_hold') return 'held';
  if (job.stage === 'in_progress') return 'active';
  return job.outcome === 'imported' ? 'imported' : 'unresolved';
}

export function filterJobs(jobs, selected) {
  const term = (selected.query ?? '').trim().toLowerCase();
  const group = selected.group || 'all';
  const matches = jobs.filter(job => (group === 'all' || group === jobGroup(job)) &&
    (!selected.ignored || job.import_evidence?.ignored > 0) &&
    (!selected.queue || job.queue_reason) &&
    job.title.toLowerCase().includes(term) && filters.every(([key]) =>
      !selected[key] || selected[key] === (key === 'outcome' ? outcomeKey(job) : job[key])));
  if (selected.oldest) return matches.sort((a, b) => (b.age_seconds ?? -1) - (a.age_seconds ?? -1));
  return matches.sort((a, b) => priority.indexOf(jobGroup(a)) - priority.indexOf(jobGroup(b)));
}

export function jobCount(snapshot, matches) {
  const count = snapshot.jobs.length;
  const total = snapshot.truncated ? count + ' of ' + snapshot.total_jobs + ' jobs loaded'
    : count + (count === 1 ? ' job' : ' jobs');
  return matches === count ? total : matches + (matches === 1 ? ' match' : ' matches') + ' · ' + total;
}

function element(tag, className = '', text = '') {
  const node = document.createElement(tag);
  node.className = className;
  node.textContent = text;
  return node;
}

// The adjacent text carries every value, including any unconfirmed remainder.
function track(total, parts) {
  const bar = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  bar.setAttribute('class', 'import-track');
  bar.setAttribute('aria-hidden', 'true');
  let start = 0;
  for (const [key, count] of Object.entries(parts)) {
    if (!count) continue;
    const rect = document.createElementNS(bar.namespaceURI, 'rect');
    rect.dataset.part = key;
    rect.setAttribute('x', 100 * start / total + '%');
    rect.setAttribute('width', 100 * count / total + '%');
    rect.setAttribute('height', '100%');
    bar.append(rect);
    start += count;
  }
  return bar;
}

function evidenceGroup(label, pairs) {
  const group = element('div');
  const list = element('dl');
  for (const [name, value] of pairs) {
    const item = element('div');
    item.append(element('dt', 'muted', name), element('dd', '', value));
    list.append(item);
  }
  group.append(element('h3', '', label), list);
  return group;
}

function passDetails(c, counts) {
  const details = element('details', 'import-passes');
  const table = element('table');
  const header = table.createTHead().insertRow();
  for (const name of ['Mounted checks', 'First', 'Follow-up']) {
    const th = element('th', '', name);
    th.scope = 'col';
    header.append(th);
  }
  let body = table.createTBody();
  function addRow(label, read) {
    const row = body.insertRow();
    const th = element('th', '', label);
    th.scope = 'row';
    row.append(th);
    for (const phase of ['first', 'followup']) row.insertCell().textContent = read(phase).toLocaleString();
  }
  for (const [key, label] of Object.entries({ attempts: 'Started', ...passResults })) {
    addRow(label, phase => c[phase + '_' + key]);
  }
  if (counts) {
    addRow('Discarded', phase => counts[phase + '_discarded']);
    body = table.createTBody();
    const heading = element('th', '', 'Unavailable by reason');
    heading.colSpan = 3;
    heading.scope = 'rowgroup';
    body.insertRow().append(heading);
    for (const [key, label] of Object.entries(unavailableReasons)) {
      addRow(label, phase => counts[phase + '_' + key]);
    }
    addRow('Unclassified', phase => c[phase + '_unavailable'] - explained(counts, phase));
  }
  details.append(element('summary', '', 'Mounted checks and capacity'), table,
    element('p', 'muted', 'Bridge refused ' + c.refused.toLocaleString() +
      ' initial checks and skipped ' + c.followup_skipped.toLocaleString() + ' follow-ups.'),
    element('p', 'muted', 'Only busy, timed out or unavailable checks qualify for one follow-up after at least ' +
      c.delay_seconds + ' seconds. Sampling cannot confirm an import.'));
  if (counts) details.append(element('p', 'muted',
    'Bridge discards waiting, queued or running checks when jobs are removed or replaced. These checks have no result.'));
  return details;
}

function evidencePanel({ removals, mounted_activity: c, mounted_details }) {
  const panel = element('section', 'panel import-evidence');
  const head = element('header', 'panel-head');
  head.append(element('h2', '', 'Since Bridge started'));
  const groups = element('div', 'import-figures');
  if (removals) {
    const pairs = [];
    for (const [key, label] of Object.entries(protocols)) {
      const n = removals[key + '_before_staging'];
      if (n !== undefined) pairs.push([label, n.toLocaleString()]);
    }
    groups.append(evidenceGroup('Removed before staging', pairs));
  }
  if (c) {
    function sampled(phase) {
      const results = completed(c, phase);
      return results ? c[phase + '_sampled'].toLocaleString() + ' of ' + results.toLocaleString() : 'No results';
    }
    groups.append(evidenceGroup('Mounted checks sampled',
      [['First pass', sampled('first')], ['Follow-up', sampled('followup')]]));
  }
  panel.append(head, groups);
  if (c) {
    const slots = element('div', 'import-slots');
    const meter = element('span', 'import-meter');
    meter.setAttribute('aria-hidden', 'true');
    for (let i = 0; i < c.limit; i++) meter.append(element('span', i < c.pending ? 'occupied' : ''));
    slots.append(meter, element('span', '', c.pending + ' of ' + c.limit + ' slots occupied, including ' +
      c.delayed + ' waiting'));
    panel.append(slots, passDetails(c, mounted_details));
  }
  return panel;
}

function statusTable(groups) {
  const table = element('table', 'import-breakdown');
  table.setAttribute('aria-label', 'All Bridge jobs by application, protocol, stage and import outcome');
  const headings = ['Application', 'Protocol', 'Job stage', 'Hold reason', 'Library import', 'Jobs'];
  const header = table.createTHead().insertRow();
  for (const text of headings) header.append(element('th', '', text));
  const body = table.createTBody();
  for (const group of groups) {
    const row = body.insertRow();
    const app = element('th', '', apps[group.app] ?? 'Unknown');
    app.scope = 'row';
    row.append(app);
    const fields = [protocols[group.protocol], stages[group.stage], holdReasons[group.reason] ?? '—',
      group.outcome === 'unknown' ? 'Unknown' : outcomes[group.outcome], group.count.toLocaleString()];
    fields.forEach((value, i) => {
      const cell = row.insertCell();
      cell.dataset.label = headings[i + 1];
      cell.textContent = value;
    });
  }
  return table;
}

function journalPanel({ status, total_jobs }) {
  const panel = element('section', 'panel import-status');
  const head = element('header', 'panel-head');
  const iso = new Date(status.sampled_at * 1000).toISOString();
  const time = element('time', 'muted', iso.slice(0, 19).replace('T', ' ') + ' UTC');
  time.dateTime = iso;
  head.append(element('h2', '', 'All Bridge jobs'), time);
  const totals = element('dl', 'import-totals');
  const counts = { total: total_jobs, in_progress: 0, staged: 0, on_hold: 0, failed: 0 };
  for (const group of status.groups) counts[group.stage] = (counts[group.stage] ?? 0) + group.count;
  for (const [stage, count] of Object.entries(counts)) {
    const item = element('div');
    item.dataset.stage = stage;
    item.append(element('dt', '', stages[stage] ?? 'Total jobs'), element('dd', '', count.toLocaleString()));
    totals.append(item);
  }
  const flags = element('div', 'import-flags');
  const trends = element('a', '', '30-day import trends');
  trends.href = '#trends';
  flags.append(element('span', '', 'Usenet ' + status.usenet),
    element('span', '', 'History checks ' + (status.history_checks ? 'on' : 'off')), trends);
  panel.append(head, totals);
  if (total_jobs) {
    const { in_progress, staged, on_hold, failed, unknown } = counts;
    panel.append(track(total_jobs, { in_progress, staged, on_hold, failed, unknown }));
  }
  panel.append(flags);
  if (status.groups.length) {
    const details = element('details', 'import-journal-details');
    const evidence = status.history_checks ? 'Library import reflects recent client history.' :
      'Library import stays unknown while history checks are off.';
    details.append(element('summary', '', 'Job breakdown'),
      element('p', 'muted', 'Staged means links are ready. ' + evidence), statusTable(status.groups));
    panel.append(details);
  }
  return panel;
}

function elapsed(ms) {
  if (ms === undefined) return 'Unknown';
  if (ms < 1000) return ms + ' ms';
  const seconds = Math.floor(ms / 1000);
  if (seconds < 60) return Math.floor(ms / 100) / 10 + ' s';
  if (seconds < 3600) return Math.floor(seconds / 60) + 'm ' + seconds % 60 + 's';
  if (seconds < 86400) return Math.floor(seconds / 3600) + 'h ' + Math.floor(seconds / 60) % 60 + 'm';
  return Math.floor(seconds / 86400).toLocaleString() + 'd ' + Math.floor(seconds / 3600) % 24 + 'h';
}

export function stageTimes(job) {
  const { admission, staging, confirmation, waiting } = job.timing_ms || {};
  let work = elapsed(staging);
  if (job.stage === 'on_hold') work = 'Held';
  if (job.stage === 'failed') work = 'Failed';
  if (job.stage === 'in_progress' && staging !== undefined) work += ' so far';
  let client = elapsed(confirmation);
  if (waiting !== undefined) client = 'Waiting ' + elapsed(waiting);
  if (['in_progress', 'on_hold', 'failed'].includes(job.stage)) client = 'Not staged';
  return [elapsed(admission), work, client];
}

// Build the index before filtering or paging. Never match an ambiguous tag,
// even if only one of its rows satisfies the current filters.
export function reviewJobs(jobs, previous) {
  const attempts = new Map(), changed = new Map();
  for (const job of jobs) {
    if (job.attempt) attempts.set(job.attempt, attempts.has(job.attempt) ? null : job);
  }
  let matched = 0, selected, anchor;
  for (const [tag, job] of attempts) {
    const before = previous?.attempts?.get(tag);
    if (!job || !before || before.title !== job.title || before.app !== job.app || before.protocol !== job.protocol) continue;
    matched++;
    if (previous.selected === tag) selected = job;
    if (previous.anchor === tag) anchor = job;
    if (outcomeKey(before) !== outcomeKey(job)) changed.set(job, labels[outcomeKey(before)]);
  }
  return { attempts, selected, matched, changed, anchor };
}

function jobRow(job, review, select) {
  const row = element('tr');
  row.dataset.group = jobGroup(job);
  const release = element('th');
  release.scope = 'row';
  const name = element('div', 'import-name');
  const icon = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  icon.setAttribute('viewBox', '0 0 24 24');
  icon.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS(icon.namespaceURI, 'path');
  path.setAttribute('d', job.app === 'sonarr'
    ? 'M3 4h18v13H3zM8 21h8m-4-4v4'
    : 'M3 3h18v18H3zM7 3v18M17 3v18M3 9h4M3 15h4M17 9h4M17 15h4M7 12h10');
  icon.append(path);
  const title = element('div');
  if (review.attempts.get(job.attempt) === job) {
    const button = element('button', 'import-select', job.title);
    button.type = 'button';
    button.setAttribute('aria-label', 'Select ' + job.title);
    button.setAttribute('aria-pressed', String(review.selected === job));
    button.onclick = () => select(review.selected === job ? undefined : job);
    title.append(button);
  } else title.textContent = job.title;
  const { outcome, note, age, queue } = jobStatus(job);
  title.append(element('span', 'muted', apps[job.app] + ' · ' + protocols[job.protocol] + ' · ' + age));
  name.append(icon, title);
  release.append(name);
  row.append(release);
  const stage = element('span', 'state', stages[job.stage]);
  stage.dataset.stage = job.stage;
  const result = element('span', '', outcome);
  result.dataset.outcome = outcomeKey(job);
  for (const [label, value] of [['Bridge stage', stage], ['Client import', result]]) {
    const caption = element('span', 'import-label muted', label);
    caption.setAttribute('aria-hidden', 'true');
    row.insertCell().append(caption, value);
  }
  if (review.changed.has(job)) {
    row.cells[2].append(element('strong', 'import-change', 'Was ' + review.changed.get(job)));
  }
  const detail = row.insertCell();
  if (queue) detail.append(element('strong', 'import-queue', queue));
  detail.append(element('span', 'muted', note));
  if (job.import_evidence?.targets > 1) {
    const { targets, imported, failed } = job.import_evidence;
    detail.append(track(targets, { imported, failed, unconfirmed: targets - imported - failed }));
  }
  const times = element('dl', 'import-times');
  const labels = ['Admission', 'Staging', 'Confirmation'];
  for (const [i, value] of stageTimes(job).entries()) {
    const pair = element('div');
    pair.append(element('dt', 'muted', labels[i]), element('dd', '', value));
    times.append(pair);
  }
  detail.append(times);
  return row;
}

function backlogControls(signal, complete, failed) {
  const panel = element('div', 'import-limit');
  const message = 'Search and filters cover only the 200 loaded jobs.';
  const note = element('span', 'muted', message);
  note.setAttribute('role', 'status');
  const load = element('button', '', 'Load all jobs');
  load.type = 'button';
  let active;
  load.onclick = async () => {
    if (active) {
      active.abort();
      return;
    }
    active = new AbortController();
    const focused = document.activeElement;
    load.textContent = 'Cancel';
    note.textContent = 'Reading a fresh snapshot…';
    const result = await loadBacklog(AbortSignal.any([signal, active.signal]), (loaded, total) => {
      note.textContent = 'Loading ' + loaded.toLocaleString() + ' of ' + total.toLocaleString() + ' jobs…';
    });
    if (signal.aborted) return;
    active = undefined;
    if (result && !result.error) {
      complete(result, focused === document.activeElement);
      return;
    }
    failed(result);
    note.textContent = (result?.error || 'Load cancelled.') + ' ' + message;
    load.textContent = 'Load all jobs';
  };
  panel.append(note, load);
  return panel;
}

function showJobs(panel, snapshot, top, count, signal, place, replace) {
  const selected = place?.filters || {};
  const review = reviewJobs(snapshot.jobs, place);
  // Keep the new index only. The previous map can contain the full backlog.
  if (place) place.attempts = undefined;
  let lostSelection = place?.selected && !review.selected;
  let group = selected.group || 'all';
  let full = Boolean(place?.full);
  const reviewBar = element('div', 'import-review');
  const summary = element('span', 'muted');
  summary.setAttribute('role', 'status');
  const deselect = element('button', '', 'Clear selection');
  deselect.type = 'button';
  reviewBar.append(summary, deselect);
  if (snapshot.truncated) {
    panel.append(backlogControls(signal, (result, focus) => replace(result, { ...capture(), full: true }, focus), result => {
      if (['Sign-in required', 'Access denied'].includes(result?.error)) {
        replace(result);
        return;
      }
      // A failed expansion can leave the sample visible, never its comparison.
      review.attempts.clear();
      review.changed.clear();
      review.matched = 0;
      review.selected = undefined;
      lostSelection = false;
      toggles.changed?.remove();
      delete toggles.changed;
      update();
    }));
  } else if (full) {
    const limit = element('div', 'import-limit');
    const sample = element('button', '', 'Use sample');
    sample.type = 'button';
    sample.onclick = () => {
      full = false;
      document.getElementById('refresh').click();
    };
    limit.append(element('span', '', 'Refresh checks all jobs. Use the sample for a single request.'), sample);
    panel.append(limit);
  }
  const quick = element('div', 'import-quick');
  quick.setAttribute('role', 'group');
  quick.setAttribute('aria-label', 'Quick filters for loaded jobs');
  for (const [key, label] of Object.entries(quickFilters)) {
    const button = element('button', '', label);
    button.type = 'button';
    button.value = key;
    const total = key === 'all' ? snapshot.jobs.length : snapshot.jobs.filter(job => jobGroup(job) === key).length;
    button.append(element('span', '', String(total)));
    button.onclick = () => {
      group = key;
      update();
    };
    quick.append(button);
  }
  const focus = element('div', 'import-focus');
  const toggles = {};
  function toggle(key, label) {
    const button = element('button', '', label);
    button.type = 'button';
    button.setAttribute('aria-pressed', Boolean(selected[key]));
    button.onclick = () => {
      button.setAttribute('aria-pressed', button.getAttribute('aria-pressed') !== 'true');
      update();
    };
    toggles[key] = button;
    focus.append(button);
    return button;
  }
  const waiting = snapshot.jobs.filter(job => job.queue_reason).length;
  if (waiting || selected.queue) toggle('queue', 'With queue reasons').append(element('span', '', String(waiting)));
  if (selected.ignored || snapshot.jobs.some(job => job.import_evidence)) {
    const ignored = toggle('ignored', 'With ignored events');
    const matches = snapshot.jobs.filter(job => job.import_evidence?.ignored > 0).length;
    ignored.append(element('span', '', String(matches)));
    ignored.disabled = !matches && !selected.ignored;
  }
  if (selected.oldest || snapshot.jobs.some(job => job.age_seconds !== undefined)) toggle('oldest', 'Oldest first');
  if (review.changed.size || selected.changed) toggle('changed', 'Changes only').append(element('span', '', String(review.changed.size)));
  if (focus.childElementCount) top.append(focus);
  const toolbar = element('div', 'import-filters');
  const search = element('input');
  search.type = 'search';
  search.placeholder = 'Search titles…';
  search.setAttribute('aria-label', 'Search titles');
  search.autocomplete = 'off';
  search.spellcheck = false;
  toolbar.append(search);
  const controls = { query: search };
  for (const [key, label, options] of filters) {
    const menu = element('select');
    menu.setAttribute('aria-label', 'Filter by ' + key);
    menu.add(new Option(label, ''));
    for (const [value, text] of Object.entries(options)) menu.add(new Option(text, value));
    toolbar.append(menu);
    controls[key] = menu;
  }
  for (const [key, control] of Object.entries(controls)) control.value = selected[key] || '';
  const clear = element('button', 'import-clear', 'Reset');
  clear.type = 'button';
  toolbar.append(clear);
  const bar = element('div', 'import-refresh');
  const refresh = element('button', '', 'Refresh jobs');
  refresh.type = 'button';
  refresh.setAttribute('aria-keyshortcuts', 'Control+Enter Meta+Enter');
  refresh.title = 'Refresh jobs (Ctrl or Cmd + Enter)';
  refresh.onclick = () => document.getElementById('refresh').click();
  panel.onkeydown = event => {
    if (event.key !== 'Enter' || !(event.ctrlKey || event.metaKey) ||
        event.altKey || event.shiftKey || event.isComposing || event.repeat) return;
    event.preventDefault();
    refresh.click();
  };
  bar.append(count, refresh);
  const table = element('table', 'import-list');
  table.setAttribute('aria-label', 'Current Bridge jobs');
  const header = table.createTHead().insertRow();
  for (const text of ['Release', 'Bridge stage', 'Client import', 'Details']) {
    header.append(element('th', '', text));
  }
  const body = table.createTBody();
  const empty = element('p', 'import-message muted', snapshot.jobs.length
    ? 'No matching jobs. Reset the filters to see all loaded jobs.'
    : 'Bridge has no current jobs.');
  const pages = element('nav', 'import-pages');
  pages.setAttribute('aria-label', 'Matching jobs');
  const range = element('span', 'muted');
  range.setAttribute('role', 'status');
  const previous = element('button', '', 'Previous');
  const next = element('button', '', 'Next');
  previous.type = next.type = 'button';
  pages.append(range, previous, next);
  // Keep the original table for the initial sample. Bound larger results.
  const size = snapshot.jobs.length > 200 ? 50 : 200;
  const focusTargets = { ...controls, ...toggles, previous, next, clear, deselect, refresh };
  for (const button of quick.children) focusTargets['group-' + button.value] = button;
  let jobs, offset;
  function capture() {
    const active = document.activeElement;
    const target = Object.keys(focusTargets).find(key => focusTargets[key] === active);
    const edge = bar.getBoundingClientRect();
    const inset = edge.top <= 0 ? Math.max(0, edge.bottom) : 0;
    const focused = body.contains(active) && active.closest('tr');
    const row = focused || Array.from(body.rows).find(item => {
      const box = item.getBoundingClientRect();
      // Narrow layouts leave a small gap between cards.
      return box.top <= inset + 12 && box.bottom > inset;
    });
    const job = row && jobs[offset + row.sectionRowIndex];
    const open = Array.from(panel.parentElement.querySelectorAll('details[open]'), item => item.className);
    return { full, filters: selection(), open, offset, top: window.scrollY, target, rowFocus: !!focused,
      caret: active === search ? [search.selectionStart, search.selectionEnd] : null,
      anchor: job?.attempt, sticky: inset > 0, rowTop: row && row.getBoundingClientRect().top - inset,
      attempts: review.attempts, selected: review.selected?.attempt };
  }
  function restore() {
    if (!place || signal.aborted) return;
    for (const item of panel.parentElement.querySelectorAll('details')) item.open = place.open.includes(item.className);
    const position = review.anchor ? jobs.indexOf(review.anchor) : -1;
    const row = position >= offset ? body.rows[position - offset] : null;
    const target = place.rowFocus ? row?.querySelector('.import-select') : focusTargets[place.target];
    target?.focus({ preventScroll: true });
    if (place.caret) search.setSelectionRange(...place.caret);
    const inset = place.sticky ? bar.getBoundingClientRect().height : 0;
    if (row) window.scrollBy(0, row.getBoundingClientRect().top - inset - place.rowTop);
    else window.scrollTo(0, place.top);
  }
  function describe() {
    const info = [];
    if (review.matched) {
      const n = review.changed.size;
      info.push(n + (n === 1 ? ' outcome changed' : ' outcomes changed') +
        ' across ' + review.matched + (review.matched === 1 ? ' matched job' : ' matched jobs'));
    }
    if (review.selected) info.push('Selected ' + review.selected.title + ' · ' + labels[outcomeKey(review.selected)]);
    else if (lostSelection) info.push('Selection cleared. No unique match.');
    else if (!info.length && body.querySelector('.import-select')) info.push('Select a release to follow it on refresh.');
    reviewBar.hidden = !info.length;
    summary.textContent = info.join(' · ');
    deselect.hidden = !review.selected;
  }
  function select(job) {
    lostSelection = false;
    review.selected = job;
    for (const row of body.rows) {
      row.querySelector('.import-select')?.setAttribute('aria-pressed', String(jobs[offset + row.sectionRowIndex] === job));
    }
    describe();
  }
  deselect.onclick = () => {
    const current = body.querySelector('.import-select[aria-pressed=true]');
    select();
    (current || search).focus();
  };
  function showPage(start) {
    offset = start;
    const end = Math.min(start + size, jobs.length);
    pages.hidden = jobs.length <= size;
    range.textContent = pages.hidden ? '' :
      (start + 1) + '–' + end + ' of ' + jobs.length + ' · ' + (jobs.length - end) + ' remaining';
    previous.setAttribute('aria-disabled', start === 0);
    next.setAttribute('aria-disabled', end === jobs.length);
    body.replaceChildren(...jobs.slice(start, end).map(job => jobRow(job, review, select)));
  }
  previous.onclick = () => { if (offset >= size) showPage(offset - size); };
  next.onclick = () => { if (offset + size < jobs.length) showPage(offset + size); };
  function selection() {
    const values = Object.fromEntries(Object.entries(controls).map(([key, control]) => [key, control.value]));
    for (const [key, button] of Object.entries(toggles)) values[key] = button.getAttribute('aria-pressed') === 'true';
    return { ...values, group };
  }
  function update(initial = false) {
    const values = selection();
    jobs = filterJobs(snapshot.jobs, values);
    if (values.changed) jobs = jobs.filter(job => review.changed.has(job));
    for (const button of quick.children) button.setAttribute('aria-pressed', button.value === group);
    clear.disabled = group === 'all' && !Object.keys(values).some(key => key !== 'group' && values[key]);
    count.textContent = jobCount(snapshot, jobs.length);
    table.hidden = jobs.length === 0;
    empty.hidden = !table.hidden;
    let start = 0;
    if (initial && place) {
      const index = review.anchor ? jobs.indexOf(review.anchor) : -1;
      start = index >= 0 ? index : Math.min(place.offset, Math.max(0, jobs.length - 1));
    }
    showPage(Math.floor(start / size) * size);
    describe();
  }
  toolbar.oninput = () => update();
  clear.onclick = () => {
    group = 'all';
    for (const control of Object.values(controls)) control.value = '';
    for (const button of Object.values(toggles)) button.setAttribute('aria-pressed', 'false');
    update();
    search.focus();
  };
  const timing = element('p', 'import-clock muted',
    'Times cover submission to acceptance, then staging, then the first result Bridge saw in client history. ' +
    'Confirmation includes polling delay. Refresh to update waits.');
  panel.append(quick, toolbar, reviewBar, timing, pages, bar, table, empty);
  update(true);
  return { capture, restore };
}

async function render(container, { signal, previous, onRefresh }) {
  if (signal.aborted) return;
  const notice = element('div', 'panel panel-head muted', 'Reading Bridge jobs…');
  container.append(notice);
  const focused = document.activeElement;
  let snapshot;
  if (previous?.full) {
    const cancel = new AbortController();
    const button = element('button', '', 'Cancel');
    button.type = 'button';
    button.onclick = () => cancel.abort();
    const status = element('span', '', 'Refreshing all jobs…');
    status.setAttribute('role', 'status');
    notice.className = 'import-limit';
    notice.replaceChildren(status, button);
    snapshot = await loadBacklog(AbortSignal.any([signal, cancel.signal]), (loaded, total) => {
      status.textContent = 'Loading ' + loaded.toLocaleString() + ' of ' + total.toLocaleString() + ' jobs…';
    });
    if (!snapshot) snapshot = { error: 'Load cancelled.' };
  } else snapshot = await loadImports(signal);
  if (!snapshot || signal.aborted) return;
  const restore = focused === document.activeElement;
  function draw(data, place, expanded) {
    const result = drawImports(container, signal, data, place, draw);
    onRefresh(result.capture);
    if (expanded) {
      const target = container.querySelector('.import-filters input') || container.querySelector('.import-message');
      if (target) {
        if (!data.jobs?.length) target.tabIndex = -1;
        target.focus();
      }
    } else if (expanded === undefined && restore) result.restore?.();
    return result.message;
  }
  return draw(snapshot, previous);
}

function drawImports(container, signal, snapshot, place, replace) {
  const panel = element('section', 'panel imports');
  const top = element('header', 'panel-head');
  const count = element('span', 'import-count muted');
  count.setAttribute('role', 'status');
  top.append(element('h2', '', snapshot.status ? 'Loaded jobs' : 'Current jobs'), count);
  panel.append(top);
  let message, jobs;
  if (snapshot.error) {
    const guidance = issues[snapshot.error];
    message = guidance ? snapshot.error + '. ' + guidance : snapshot.error + ' Refresh to read the sample.';
    panel.append(element('p', 'import-message', message));
  } else {
    if (snapshot.jobs.length || place) jobs = showJobs(panel, snapshot, top, count, signal, place, replace);
    else panel.append(element('p', 'import-message muted', 'Bridge has no current jobs.'));
    const info = element('div', 'import-foot muted');
    info.append(element('span', '', 'Bridge ' + snapshot.version));
    panel.append(info);
    message = 'Bridge. ' + jobCount(snapshot, snapshot.jobs.length) + '.';
  }
  const panels = [];
  if (snapshot.status) panels.push(journalPanel(snapshot));
  if (snapshot.removals || snapshot.mounted_activity) panels.push(evidencePanel(snapshot));
  if (panels.length === 2) {
    const summary = element('div', 'import-summary');
    summary.append(...panels);
    container.replaceChildren(summary, panel);
  } else container.replaceChildren(...panels, panel);
  return { message, ...jobs };
}
