# Usenet

**Implemented in source.** Open `/#usenet` in the
[Dashboard](interface.md). The
[Usenet module](../../dashboard/web/usenet.mjs) requests `GET /api/core`
and `GET /api/bridge` on entry and manual refresh. Core alone repeats
every two seconds while visible unless
[updates are paused](interface.md#pause-updates). The requests run
independently and time out after eight seconds. Hiding the tab cancels
pending requests. While updating, returning checks Core and retries
an interrupted initial Bridge request. A completed Bridge response stays
until manual refresh or leaving the view. While paused, **Update once**
checks both sources and preserves the chart selection and open sections.
The toolbar time applies to Core. Bridge has its own receipt time.

## Reading Core

**Provider activity** separates verified payload from outstanding
requests, intervals without payload and missing rates. The library
status describes local readiness. The panel flags invalid, locked
or unloaded catalog entries,
remnants, reached quotas, unavailable enabled components and paused
warmup. A pause can be intentional. Earlier failures and drops stay
in the counters because they cannot establish a current problem.

Expand **Storage & warmup** for the catalog, window cache and warmup
queue. Expand **Library reads** when Core reports read measurements.

- **Local readiness** means the library opened. Startup or catalog issues
  can leave it degraded while ready. The connection limit is configured.
  Zero means unknown. This view makes no provider requests and cannot
  confirm article availability or successful playback.
- **Provider download** measures verified, decoded article bytes across
  all lanes, excluding protocol overhead. **FUSE delivery** counts bytes
  in successful file replies, including scans and rereads. Rates are in
  bits per second for the interval at refresh. Byte and article counters
  accumulate since Core started.
- **Connected sockets** includes idle authenticated connections across
  both pools. **Active transfers** counts outstanding article requests,
  including connection setup. Either value can change independently.
  Core may report these gauges before the first rate sample.
- Rates and socket gauges expire after six seconds including request
  time, even while the next response is pending. A dash means missing
  data. A measured idle rate shows zero. Older Core versions can omit
  these measurements.
- **Usenet library reads** includes partial reads that FUSE may discard.
  Bars show the share of bytes from disk, RAM, network and unattributed
  reads. Shared transfers and encrypted reads can lack a single source.
- **Disk windows** counts playback lookups. **Article RAM** counts
  immediate cache hits and submissions for transfer. Joining an existing
  download adds no miss. Each hit percentage uses its own hits and
  misses. With no lookups there is no percentage.
- **Catalog** compares known manifest and temporary file bytes with the
  configured quota, up to 2 GiB. **Space left** is the remaining quota
  for new manifests. **Window cache** has a separate limit for playback
  data. Unknown usage has no bar. Counters stay hidden for components that
  are disabled or unavailable.
- **Warmup** shows the current queue, in-flight work and pause state.
  Estimated bytes cover attempted fetches. Fetched bytes count returned
  decoded payloads. The cache and warmup event counters accumulate since
  Core started. Expand **More warmup counters** for additional outcomes.

### Catalog maintenance

**Implemented in source.** Expand **Storage & warmup** for the most
recent [offline maintenance](../deploy/usenet.md#offline-catalog-maintenance)
report that Core loaded at startup.
The [report](storage-api.md#catalog-maintenance) shows the age at refresh.
**Overdue** means the check is more than 36 hours old. **Deferred** and
**Failed** show no inventory. No report can mean an older Core, a missing
file or an invalid report. Dashboard cannot move, restore or delete files.

Each inventory row gives a manifest count and size at the end of the run.
The live catalog above can change between checks.

- **Referenced** counts manifests protected by a detected reference.
  **Unlinked** includes **Eligible**, the subset that passed the configured
  grace period of at least 14 days. The eligible size previews how much
  catalog space could be recovered. A future pass rechecks references
  and can move fewer files under its daily limits.
- **Quarantined** files can be restored. They still consume disk space
  outside the active quota. **Moved this run** and **Restored this run**
  count only changes made during that pass.
- **Net growth per day** compares active bytes over up to seven days of
  checks. It can be negative. Fewer than 23 hours of history leaves it
  unknown. **Estimated time to quota** uses the space left at that check
  and positive growth, rounded up to whole days. An overdue report or
  changed quota hides the estimate.

### Article transfers

The [Core transfer window](core.md#usenet-article-transfers) shows up to
64 completed BODY fetches. The panel reports the latest outcome and the
last verified payload separately. A verified transfer may predate the
window. Each bar shows that outcome’s share of the displayed sample.

- **Missing** requires a confirmed article miss. **Invalid** means Core
  received explicit evidence of a bad payload. **Unconfirmed** includes
  inconclusive misses and other failures.
- **Timeouts** include local deadlines. **Canceled** includes preempted
  background work. Neither identifies a provider outage.
- **Past activity** marks a latest completion at least five minutes old
  at refresh. It labels the age of the evidence only. A zero age means a
  completion within the last second.
- **No completed transfers** means the window is empty. **Transfer history
  unavailable** means the group was omitted or invalid. Older Core versions
  and listeners without authenticated session visibility can omit it.

The window uses the existing Core refresh. It sends no test request and
cannot establish that another article will be available.

## Reading Bridge

### Bridge admission

**Bridge admission** shows process counters since Bridge started.
**Admission events** and **Recent probes** show an independent
[admission window](../bridge/dashboard.md#usenet-admission-window).
All three refresh manually with Bridge history. A missing group does
not erase other groups. A busy lock or older Bridge can leave gaps.
Counts cover operations and attempts. Separate events can overlap on one
job. Do not sum causes to derive a failed job count.

- **Job slots** includes workers waiting for the single probe, staging
  or saving. **Peak slots** shows the highest simultaneous use of the
  two slots. Upload capacity is separate.
- **Mean wait** runs from reserving a slot to starting the probe,
  including the initial save and queue time. **Mean probe** includes
  submitting the NZB to Core and checking its reply. Each divides its
  total milliseconds by its completed count, including errors. Bridge
  records both together. Neither mean appears before the first result.
- **Retries** counts new claims with a matching saved failure still
  present. **Refusals** precede acceptance and can include upload,
  worker start or journal failures. A duplicate is not a retry.
- Expand **Refusals and failure causes** for admission, Core and Bridge
  details. A missing article requires an explicit Core reason. Provider
  causes require an explicit signal on HTTP 502 or 504. Older Core
  versions can leave those errors under generic Core responses.
- **Conflict or storage full** combines manifest conflicts and storage
  failures. A conflict alone cannot prove a full disk. Bridge space and
  quota errors are a subset of staging, cleanup and journal failures.
  Transport errors include local timeouts.

### Admission events and recent probes

**Admission events** covers the 30 UTC dates ending on Bridge's partial
current day, across both applications. Retained counters can have gaps.
A degraded store supplies no totals. A zero is a recorded counter value.

- **New jobs** excludes retries in this panel. Together they describe
  committed claims. **Duplicate posts** returned an existing live job.
- **Refused retries** counts job slot refusals with evidence of a saved
  failure. An upload refused before reading its body cannot be classified
  this way. A refusal precedes acceptance.
- The summary surfaces upload and job slot refusals and explicit provider
  errors. Expand the causes for every category, including Core replies
  and Bridge operations. Historical errors cannot establish current
  provider availability.

**Recent probes** uses the latest 256 completed probes at most, including
errors, from this Bridge process. The displayed count is the sample size.
For each duration, p95 and p99 use the nearest rank rounded up. Small
samples can put both percentiles on one observation. Bars use the largest
p99 as a shared scale. Zero milliseconds is measured. With no probes,
timings are unavailable. Timing survives degraded retained counts and
resets on Bridge restart.

### Daily Bridge history

Choose today, seven days or thirty days. All windows include the current
partial day according to Bridge's UTC date. Seven days is the default.
Choose a category to see daily counts for Sonarr and Radarr combined.
Expand **Daily counts** for exact figures under a chart.

The five categories have different units. NZB rejections and holds count
saved transitions. Admission failures count failed submissions. Failed
client jobs count final failed outcomes separately from mixed and partial
results. A single job can generate several failed history rows. Do not
add these categories together.

A zero means no observations recorded for that event. Client checks can
be disabled and counters can have gaps. Missing, busy or degraded history
has no totals. Daily records contain no rejection reasons. A rejection
alone cannot establish that an article is missing.

From the repository root, run
`node --test dashboard/web-test/{usenet,cache-traffic}.test.mjs` to
exercise the [synthetic tests](../../dashboard/web-test/usenet.test.mjs).
