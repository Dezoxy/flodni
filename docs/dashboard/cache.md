# Cache

**Implemented in source.** Open `/#cache` in the
[Dashboard](interface.md). The
[Cache module](../../dashboard/web/cache.mjs) reads `GET /api/core` on
entry, on manual refresh and every two seconds while visible. Hiding or
leaving the view cancels the request. The timeout is eight seconds. An
older Core can still supply RAM statistics without the disk section.

## Reading the bars

- The first RAM bar shows read-ahead memory in use against its budget.
  The second uses the same budget for buffers accessed in the last
  two minutes. These figures can change during sampling. The entry
  count covers buffers across all shards.
- The disk bar shows approximate tracked bytes against the cache quota.
  A warm head has reached the ready threshold. A warm tail has full
  coverage. One file can count in both groups.
- The **Filesystem** bar shows space available to an unprivileged user
  as a share of the entire filesystem capacity. **Free** includes reserved
  blocks. **Volume use** is capacity minus free space, including other
  files on the same filesystem.
- Each bar shows the reported byte counts alongside rounded units. A dash
  means no ratio is available and the bar is omitted. The bars stop at
  100%. The percentage and byte totals can still show overages.

Expand **Cache diagnostics** for available delivery measurements, disk
activity and volume guard details. The section stays open across polls.

![Expanded Cache diagnostics showing torrent delivery, warmup, evictions and the volume guard](../screenshots/dashboard-cache.png)

*Synthetic data in the previous layout. Core serves 24 Mbps from RAM
and warm disk together while the engine fetch rate is zero. The disk
cache tracks 172 GiB on a filesystem with 120 GiB available.*

## Read-ahead and pump gaps

Core samples the engine in the background. When a recent sample is
available, the chart below the gauges shows up to 60 observations from
the last hour. Each row has its own vertical scale and shows its latest
value beside the label. Dots on the baseline are measured zeros. Blanks
and dashes mark missing observations. A single sample gives a reading
without a trend. **Samples from the last hour** lists the observations
and interval lengths in text, newest first.

- **Minimum ahead** measures contiguous bytes available to active torrent
  readers at least 60 seconds old. It stops at 1 GiB per reader. A reader
  at this ceiling may have more buffered. Zero means a measured gap.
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
RAM covers read-ahead buffers. Warm disk covers cached head and tail
windows. Engine fetch can include hits in the engine cache. Unattributed
bytes have no known answering path.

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
