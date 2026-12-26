# Usenet

**Implemented in source.** Open `/#usenet` in the
[Dashboard](interface.md). The
[Usenet module](../../dashboard/web/usenet.mjs) requests `GET /api/core`
and `GET /api/bridge` on entry and manual refresh. Core alone repeats
every two seconds while visible. The requests run independently and
time out after eight seconds. Hiding the tab cancels pending requests.
Returning checks Core and retries an interrupted Bridge request. A
completed Bridge response stays until manual refresh or leaving the view.
Core updates preserve the selected chart and expanded sections.

## Reading Core

The first panel shows local readiness, available rates and current
conditions. It flags invalid, locked or unloaded catalog entries,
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
- At refresh, rates older than six seconds are unavailable. A dash means
  missing data. A measured idle rate shows zero. Older Core versions can
  omit these measurements.
- **Usenet library reads** includes partial reads that FUSE may discard.
  Bars show the share of bytes from disk, RAM, network and unattributed
  reads. Shared transfers and encrypted reads can lack a single source.
- **Disk windows** counts playback lookups. **Article RAM** counts
  immediate cache hits and submissions for transfer. Joining an existing
  download adds no miss. Each hit percentage uses its own hits and
  misses. With no lookups there is no percentage.
- **Catalog** compares known manifest and temporary file bytes with the
  configured quota. **Window cache** compares allocations with its own
  limit. Unknown usage has no bar. Counters stay hidden for components
  that are disabled or unavailable.
- **Warmup** shows the current queue, in-flight work and pause state.
  Estimated bytes cover attempted fetches. Fetched bytes count returned
  decoded payloads. The cache and warmup event counters accumulate since
  Core started. Expand **More warmup counters** for additional outcomes.

## Reading Bridge

### Bridge admission

The optional **Bridge admission** panel resets on Bridge restart. It
refreshes with Bridge history but stays available if history is missing.
Its counts cover operations and attempts. Separate events can overlap
on one job. Do not sum causes to derive a failed job count.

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
