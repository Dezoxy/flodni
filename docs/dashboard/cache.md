# Cache

**Implemented in source.** Open `/#cache` in the
[Dashboard](interface.md). The
[Cache module](../../dashboard/web/cache.mjs) reads `GET /api/core` on
entry, on manual refresh and every two seconds while visible. Hiding or
leaving the view cancels the request. The timeout is eight seconds. An
older Core can still supply RAM statistics without the disk section.

## Reading the gauges

- The outer RAM ring shows read-ahead memory in use against its budget.
  The inner ring uses the same budget for buffers accessed in the last
  two minutes. These figures can change during sampling. The entry
  count covers buffers across all shards.
- The disk ring shows approximate tracked bytes against the cache quota.
  A warm head has reached the ready threshold. A warm tail has full
  coverage. One file can count in both groups.
- A dash means no ratio is available. The rings stop at a full circle.
  The percentage and byte totals can still show overages.

## Disk activity

The queue and pause flag describe warmup at the time of the request.
The three selected fill outcomes, eviction and drop counters accumulate
since Core started. The same file can have several attempts. Unavailable
or disabled disk caching hides its activity counters.

The volume guard verifies storage at startup. Its reservation includes
pending work and safety margins. Core does not provide passive volume
usage, so the view labels it unobserved. Neither the cache quota nor
the guard limit tells you how much disk space is free.

From the repository root, run
`node --test dashboard/web-test/cache.test.mjs` to exercise the
[synthetic tests](../../dashboard/web-test/cache.test.mjs).
