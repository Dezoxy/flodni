# Dashboard storage and Usenet summaries

The [Core summary](core.md) at `GET /api/dashboard/v1` has two optional
top-level objects, `cache` and `usenet`. Core reads existing in-memory state.
A refresh never samples the filesystem, queues work or contacts a provider.
The objects contain no paths, identifiers, connection details or error text.

Core omits `cache` if the allocation guard is busy and `usenet` if the catalog
is busy. Both may be absent from one response. Treat a missing object as
temporarily unavailable. A disabled component still reports `enabled: false`.
The next refresh tries each snapshot independently.

Fields are integers except the named booleans, nested objects, maintenance
labels and nullable values. Limits and sizes use bytes. Unknown usage is `null`.
Treat activity counts as unavailable when their component is disabled or
unready. Event counters cover the current process lifetime. Measurements
can change independently while Core builds the response.

## Disk cache and warmup

- `cache.enabled`, `ready` and `degraded` are booleans. The cache is enabled
  if running or requested by a warmup directory, an allocation guard or
  the legacy engine’s `UseDisk` setting at startup.
  A configured cache without a running instance is degraded. Readiness
  means the instance exists, without checking current mount health.
- `tracked_bytes` estimates allocated disk cache bytes against `limit_bytes`.
  It is null without a running cache. The existing eviction walk reconciles
  this estimate. `heads` counts files reaching the 1 MiB head floor and
  `tails` counts complete tails. A file can count in both.
- `evicted_heads`, `evicted_tails`, `unverified_drops` and
  `write_queue_drops` count evictions and discarded work.
- `queued` counts files waiting for the background warmer. `paused` is a
  boolean. `warmed` is an integer count of successful fill attempts.
  `failed` and `no_room` count those specific outcomes. Repeated attempts
  can count more than once for the same file.
- `volume.enabled` and `volume.startup_verified` are booleans. The latter
  records only the allocation guard's initial mount check.
  `volume.used_bytes` is always null.
  `volume.limit_bytes` is the guard's shared ceiling. `volume.reserved_bytes`
  includes active and pending allocations, checkpoint space and slack.
  `volume.refusals` counts guard refusals.
- The optional `cache.filesystem` object describes the whole dedicated ext4
  filesystem, including space used by other files. `capacity_bytes` is its
  total size. `free_bytes` includes reserved blocks. `available_bytes` is
  the free space available to an unprivileged user. Cache writes still
  depend on the guard and cache quotas.
- `filesystem.age_seconds` measures time since the sample began. Core samples
  the verified cache directory in the background every 30 seconds. It omits
  `filesystem` before the first sample, after a failed check, when the
  sample is over 90 seconds old or without a verified allocation guard.

## Usenet

- `usenet.enabled`, `ready` and `degraded` are booleans. An open library is
  ready and can still be degraded by startup or catalog problems. Provider
  health is unknown. `connections` is the configured connection limit, zero
  if unknown. Each window component reports its own readiness.
- `catalog.usage_known` is a boolean. `used_bytes` is null when usage is
  unknown. `limit_bytes` is the catalog quota. `releases`, `invalid`, `locked`,
  `unloaded` and `remnants` describe the current catalog.
- `window_cache.enabled` and `ready` are booleans. `used_bytes` is null
  unless ready. `limit_bytes` is the window quota. Event counts are `hits`,
  `misses`, `writes`, `refusals`, `evictions` and `corrupt`.
- `window_warmup.enabled`, `ready`, `inflight` and `paused` are booleans.
  `queued` is the current queue length. `enqueued`, `dropped`, `completed`,
  `skipped`, `failed`, `pauses`, `canceled` and `fetch_starts` count events
  during warmup of new imports. `estimated_bytes` uses manifest estimates
  for attempted fetches. `fetched_bytes` counts decoded payload bytes.

### Catalog maintenance

**Implemented in source.** The optional `usenet.retirement` object comes
from the aggregate report loaded at Core startup. An unavailable library
or an absent, invalid or future-dated report omits this object. Older Core
versions can omit it.
See [Dashboard interpretation](usenet.md#catalog-maintenance).

- `age_seconds` measures time since the report at refresh. `mode` is
  `apply`, `restore` or `rebind`. `status` is `ok`, `deferred` or `failed`.
- Only `ok` includes `stats`. Its `grace_days` and `quota_bytes` describe
  the maintenance run. Each of `active`, `referenced`, `unlinked`,
  `eligible`, `quarantined`, `moved` and `restored` has a `count` and
  `bytes`. The last two measure changes during the pass. The others
  describe the resulting inventory.
- `stats.growth_bytes_per_day` is a signed net rate or `null` without
  enough history. `stats.days_to_quota` is a whole-day estimate for
  positive growth and `null` otherwise. The estimate uses the report's
  quota and active bytes.

Dashboard drops an inconsistent report independently of the live catalog.
The response includes no manifest names, IDs, links or paths.
