# Cache

**Implemented in source.** Open `/#cache` in the
[Dashboard](interface.md). The
[Cache module](../../dashboard/web/cache.mjs) reads `GET /api/core` on
entry, on manual refresh and every two seconds while visible unless
[updates are paused](interface.md#pause-updates). Pausing freezes the
engine sample and keeps diagnostics available. Hiding or leaving the
view cancels the request. The timeout is eight seconds. An
older Core can still supply RAM statistics without the disk section.

## Reading the bars

Current conditions appear above the bars. These include reaching the RAM
budget or estimated disk quota, no available filesystem space, paused
warmup and an unverified volume guard. **Piece pressure after trim** uses
the recent engine sample. It refers to retained piece buffer capacity,
independent of read-ahead RAM. Historical drops and failed checks alone
do not establish current pressure.

- The first RAM bar shows read-ahead memory in use against its budget.
  The second uses the same budget for buffers accessed in the last
  two minutes. These figures can change during sampling. The entry
  count covers buffers across all shards.
- With [playback cache data](core.md#playback-cache), **Protected** counts
  consecutive unread RAM at active playback positions. A gap ends a run.
  Overlaps count once. **Additional** is the remaining payload. **Positions**
  can include more than one offset per file. Core prefers to keep up to
  128 MiB at each position, limited by its equal share of the RAM budget.
  Delivery rate and estimated playback seconds have no effect.
- **Rolling SSD** shows whether the
  [optional store](../playback/read-ahead.md#rolling-cache) opened.
  **Saved and pending** combines published payload with work in flight.
  **Writes charged** tracks the 24-hour allowance across restarts. A full
  allowance or unavailable store leaves ordinary reads in service.
  **Read-only** means a
  [write history failure](../operations/metrics.md#rolling-cache-accounting)
  blocked new saves. Core can still serve and count existing hits.
- The disk bar shows approximate tracked bytes against the cache quota.
  A warm head has reached the ready threshold. A warm tail has full
  coverage. One file can count in both groups.
- The **Filesystem** bar shows space available to an unprivileged user
  as a share of the entire filesystem capacity. **Free** includes reserved
  blocks. **Volume use** is capacity minus free space, including other
  files on the same filesystem.
- Each bar shows rounded units and the percentage of its own limit.
  Choose **Exact bytes** on narrow screens to reveal the raw counts.
  A dash means no ratio is available and the bar is omitted. The bars
  stop at 100%. The percentage and byte totals can still show overages.

Expand **Cache diagnostics** for available delivery measurements, disk
activity and volume guard details. The section stays open across polls.
**Playback cache** shows protected evictions, secondary fills and stops
that kept playback active. The rolling counters distinguish bytes saved
from bytes reused, skipped offers, read misses and errors. A saved range
may never be read. Store hits can include a read later discarded by FUSE.

![Cache allocation, paused warmup, piece checks and an hour of read-ahead and pump gaps](../screenshots/dashboard-cache.png)

*In this synthetic example, the cache tracks 184 GiB against a 256 GiB
quota. The filesystem has 195 GiB available. The two piece failures
include one repeat. The latest sample shows no reader with a gap.*

## Integrity and warmup

The [optional Core counters](core.md#integrity-and-torrent-warmup)
cover the current Core process. Select a group with a tap, click, or
Tab followed by Enter or Space. Automatic checks preserve the selection
and keyboard focus. A disappearing focused control returns focus to
**Refresh view**. An unavailable group supplies no counts. A zero is
a measured counter value.

- **Piece checks** shows failure events, including repeats on a piece
  in the same open torrent cache. **Failed after passing** counts the
  repeats that followed a passing check. **Passed after failure** counts
  the first subsequent successful verification in RAM. One piece can
  cross several file spans. Mapping can lag and some failures have no
  mapping. A pass cannot verify a whole file, a disk copy or bytes a
  reader already received.
- **Read overlap** reports in-flight FUSE requests overlapping a failed
  span on the first asynchronous cleanup pass. Kernel read-ahead and
  probes can contribute. An incomplete scan discards its overlap sample.
  A request can end before the scan or overlap several failed pieces.
  **Pump signals** counts invalidations of active pump reads, including
  1 MiB of stream read-ahead. Several signals can reach one read.
  RAM chunks dropped cover both cleanup passes. These observations
  cannot establish active viewer counts or playback damage.
- **Warmup** lists worker outcomes, including lost windows without a
  recorded quota eviction. Automatic retries for warm on add and
  catch-up can wait 10 minutes, one hour and six hours. A timer may be
  cancelled, refused or merged. A start counts once at the worker.
  A further eligible failure after the last delay counts as exhausted.
  A retry can itself produce a failure. The counters cannot establish
  queue depth or current readiness.

See [piece failures](../operations/metrics.md#piece-failures) and
[automatic warmup retries](../operations/metrics.md#automatic-warmup-retries)
for the measurement boundaries.

## Read-ahead and pump gaps

Core samples the engine in the background. When a recent sample is
available, the chart below the gauges shows up to 60 observations from
the last hour. Each row has its own vertical scale and shows its latest
value beside the label. Dots on the baseline are measured zeros. Blanks
and dashes mark missing observations. A single sample gives a reading
without a trend. **Samples from the last hour** lists the observations
and interval lengths in text, newest first.

- **Minimum ahead** measures contiguous bytes available to active torrent
  readers at least 60 seconds old. It combines RAM, rolling SSD and
  verified pieces up to 1 GiB per reader. A reader at this ceiling may
  have more buffered. Zero means a measured gap.
- **Readers with gaps** counts active readers with a missing byte before
  the pump cursor. This count and the active reader total include readers
  in their first minute. A complete idle sample shows zero for both and
  leaves the minimum unknown. Incomplete evidence leaves all three blank.
- **Repair attempts** and **Publications** count events since the previous
  sample. A publication means the cache accepted bytes. It can follow an
  attempt from an earlier interval and cannot establish successful playback.
  The first sample after startup, a counter reset or a gap over 90 seconds
  establishes a new baseline without repair counts.

## Engine memory and waits

Expand **Engine memory & waits** to see a sample taken about every 15
seconds. The panel and chart disappear when the sample exceeds 45 seconds
or Core omits it. The RAM and disk panels remain available. Automatic
polling and manual refresh preserve the open sections.

- Compare active read-ahead payload with its budget and all cached payload
  with backing capacity. The pool, temporary copies, warmup writes and
  demand, pump and prefetch loans are separate. Ownership can change
  during sampling. The figures exclude allocator overhead and other
  process memory, so summing them cannot establish RSS.
- Compare complete and partial piece writes with their buffer capacities.
  Accounting caps writes per piece but can count overlapping writes twice.
  Free buffers still consume memory. Stranded partial bytes are outside
  protected reader windows. Pressure means retained capacity remains at
  or above the shared budget after trimming. A zero budget turns trimming
  off.
- **Demand fetches** separates current calls in flight from initial calls
  and retries started since Core launched, including probes. Trimmed bytes,
  call counts and wait totals reset on restart.
- **Data slots** and **Wake lifecycle** show how many callers are waiting
  now. The mean divides total time spent in completed contended waits by
  all acquisitions, cancellations and timeouts in those waits. Without a
  completed wait the mean stays blank. Outcomes describe admission only.

## Torrent delivery

**FUSE total** counts successful torrent file reads since Core started,
including scans and rereads. Each bar shows a share of that byte total.
RAM covers read-ahead buffers. Disk cache covers warmup windows and rolling SSD.
Engine fetch can include hits in the engine cache. Unattributed bytes
have no known answering path.

Rates describe the interval at refresh. Core reports bytes per second
and the view converts to bits per second. A zero is a measured idle
interval. A dash means the rate is unavailable. The view drops rates
over six seconds old at refresh and keeps any available byte totals.
Core does not supply an unattributed rate.

## Disk activity

The queue and pause flag describe warmup at the time of the request.
The three selected fill outcomes, eviction and drop counters accumulate
since Core started. The same file can have several attempts. Unavailable
or disabled disk caching hides its activity counters.

The volume guard verifies storage at startup. Its reservation includes
pending work and safety margins. Cache writes still depend on both the
managed quota and the guard limit. The filesystem bar requires a
separate verified sample no more than 90 seconds old at refresh. Without
one the guard panel labels volume use unobserved. Older Core versions
can omit both delivery and filesystem measurements.

From the repository root, run
`node --test dashboard/web-test/cache*.test.mjs` to exercise the
[synthetic tests](../../dashboard/web-test/cache.test.mjs).
