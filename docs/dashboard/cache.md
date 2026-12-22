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
