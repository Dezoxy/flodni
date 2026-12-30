# Optional Dashboard fields

[Dashboard](../../dashboard/README.md) · [Documentation](../README.md)

**Implemented in the Dashboard source client.** The
[projection](../../dashboard/sources_projection.go) rebuilds the response
from allowed fields. It accepts older snapshots without these additions.
Unknown object fields stay private. Required snapshot validation and the
256 KiB source response limit still apply.

## Core

Dashboard 2026.12.2 accepts a Core Git tag in the source `version` field
and returns the [binary version](core.md) through `GET /api/core`. For
example, `core-v2026.12.30` becomes `v2026.12.30` before Overview and
Service health read it. Existing `vYYYY.M.N` and `YYYY.M.N` versions pass
through unchanged. Development builds report `dev` without a revision
hash. Malformed tags and other product prefixes fail validation. Bridge
continues to require an unprefixed version.

Unknown swarm samples and seeder counts stay null. Optional session data
requires both `sessions_visible` and `sessions`. The array can contain up to
64 rows and cannot exceed `open_sessions`. A hidden list must be empty even
when the total is positive. Unsafe titles become `Hidden title`.

The [engine projection](../../dashboard/projection_engine.go) accepts
`engine_health` only with `sessions_visible: true` and a sample age of
at most 45 seconds. It rebuilds the memory, fetch, data slot and wake
lifecycle groups from nonnegative safe integers. Piece pressure is 0 or 1.

The [integrity and warmup](core.md#integrity-and-torrent-warmup) groups
`integrity` and `warmup_outcomes` also require `sessions_visible: true`.
Each group accepts only its ten named nonnegative safe integer counts.
An invalid or missing group leaves the other summaries available. Unknown
fields are discarded.

The [playback cache](core.md#playback-cache) groups also require
`sessions_visible: true`. Dashboard validates `playback_protection` and
`rolling_cache` independently. Only named counts and readiness flags pass
through. The per-file limit cannot exceed the shared limit. Published
plus pending bytes must fit the shared limit. Write charges must fit the
24-hour allowance.

The [Cache history](cache.md#read-ahead-and-pump-gaps) accepts up to 60
seven-value rows in chronological order within the last hour. Each row
holds age and interval in milliseconds, active readers, minimum bytes
ahead, readers with gaps, attempts and publications. The reader count
is at most 64 and the minimum at most 1 GiB. Unknown reader counts and
gaps must be null together. Missing intervals require null repair counts.
Measured intervals must match adjacent ages within millisecond truncation
and span at most 90 seconds. A malformed group or row drops the engine
section independently of storage, traffic and sessions.

The [history projection](../../dashboard/projection_playback_history.go)
requires `sessions_visible: true`. Schema 1 of `playback_history` accepts
up to 40 daily tuples and 32 incident tuples, UTC dates within Core's
30-day window, release labels (`vYYYY.M.N` or `dev`) and fixed outcomes.
Counts fit unsigned 32-bit integers. Milliseconds must be nonnegative
safe integers. Dashboard checks ordering, unique day and release pairs,
outcome totals and incident counts against their daily rows. It omits
an invalid group without losing the current sessions. See
[Reliability](reliability.md) for missing data and denominators.

The [timing projection](../../dashboard/projection_window.go) validates
each optional schema 1 extension separately. It requires exact lengths
and order from the same visible snapshot. A malformed tuple drops its
extension without discarding the underlying sessions or history.

- [Live playback](playback-api.md#live-playback-window) becomes a
  `timeline` on each matched row. It carries nullable `pending_ms`,
  `seek_age_ms`, `failure_age_ms` and `plex_age_ms`, boolean `buffering`
  and `ambiguous`, and optional `shared_history`. Buffering requires a
  confirmed Plex observation. No player age means no single-handle report.
- [Failure timing](core.md#anonymous-playback-history) stays in
  `playback_failure_timing`. Dashboard checks phase, relative times,
  failure count and recovery eligibility before associating the tuples
  by position. Sorting and filters run after that association.

The [traffic projection](../../dashboard/projection_traffic.go) accepts
[process counters and connection counts](traffic.md) in `io` independently
of `traffic`. Rates require a sample no more than six seconds old and a
matching final history row. Invalid history drops the rate group. A
baseline can still carry counters before any rate is known.

The optional [route history](traffic.md#route-history) must match the
base history in length and sample times. A malformed extension value
leaves the original rates and history available. Duplicate keys still
invalidate their containing object.

The [full import reader](../../dashboard/import_pages.go) applies the
same job checks to [each page](../bridge/dashboard.md#full-import-pages).
It requires valid first-page status and checks the page number, batch
format, schema, version and row count. The browser checks that the batch,
version and total stay fixed and that all rows together match the initial
group counts. A failed expansion leaves the initial sample intact
unless access is denied. A failed full refresh discards the old list.

The [activity projection](../../dashboard/projection_activity.go) checks
[delivery rates and recent stalls](activity.md) independently for each
visible row. It accepts [Plex details](playback-api.md#optional-plex-sessions)
only on confirmed torrent and Usenet rows. A malformed optional group
leaves the other groups and the rest of the session available. For
torrents, `last_read_end` requires a known start and both offsets inside
the file, including its exclusive end.

On a confirmed torrent row, `file_playback` uses the same checks for
playback details, stream decisions and labels as `plex`. Dashboard omits
both if they occur together. It drops the webhook player label and any
artwork key for a file match. If Core includes a playback window, the
corresponding row must report multiple opens with all three times null.
Otherwise Dashboard withholds the file match. A valid file match can
stand alone when Core omits the window.
An ambiguous timeline also rules out a webhook label without a file match.

For [Plex stream decisions](playback-api.md#plex-stream-decisions),
Dashboard checks the five values together. The viewer receives optional
`plex.video_decision`, `plex.audio_decision` and `plex.subtitle_decision`
strings. The choices are `directplay`, `copy` and `transcode`, plus `burn`
for subtitles. `plex.speed` is a number from 0 to 1000 with up to three
decimal places. `plex.throttled` is a boolean. Unknown values are omitted.
A malformed tuple drops these additions without losing playback time or
the overall decision. Raw tracks and session keys are never forwarded.

With opt-in support in Core, a visible, confirmed torrent session can
include a `player_label` string of up to 64 UTF-8 bytes. Dashboard applies
the session title character and privacy rules and rejects configured
credentials. A missing, malformed or unsafe label is omitted from the row.
[Playback](playback.md) and [Live network](live-network.md) use the current
sample only. Dashboard makes no additional request and saves no label
history. Anyone with viewer access to `GET /api/core` can see these labels.

The separate [Plex viewer option](playback-api.md#optional-plex-viewers)
allows a screened `plex.viewer_label` on a matched torrent or Usenet row.
Only a named torrent row can carry `plex.torrent_shared`. A missing name
leaves playback times available.

An optional [artwork handle](playback-api.md#optional-plex-artwork)
must be 32 lowercase hexadecimal characters and pass credential checks.
Dashboard omits a malformed handle without losing Plex playback details.
Image bytes travel separately from the summary.

The [storage projection](../../dashboard/projection_storage.go) adds
`cache` and `usenet` independently to `GET /api/core`. A malformed block
is omitted without hiding valid RAM, swarm, session or other storage
data. A missing block cannot establish that a component is disabled.

- `cache` reports disk quota, warm heads and tails, fill outcomes,
  evictions, drops and the volume guard. Tracked bytes require a ready
  cache. The guard's `volume.used_bytes` remains null. A separate
  [filesystem sample](storage-api.md) reports capacity, free and available
  bytes when startup verification succeeded and the sample is no more
  than 90 seconds old.
- `usenet` reports local readiness, the configured connection limit,
  catalog, window cache and warmup. A ready library can also be degraded.
  Catalog usage requires `usage_known`. Window usage requires a ready
  cache. Unknown byte counts remain null and measured zeros stay zero.
- [`usenet_body`](core.md#usenet-article-transfers) requires
  `sessions_visible: true` and an enabled, ready `usenet` block. The six
  counts must sum to `samples` and fit the 64-transfer window. A nonempty
  window requires a counted latest outcome and age. A verified transfer
  requires a verified age at least as old as the latest outcome. With no
  verified transfer in the window, only a full window can retain a prior
  verified age. Neither age can exceed Core’s uptime in the same snapshot.
  Invalid or extra fields omit this group alone.

## Bridge

Dashboard accepts an optional nonnegative whole-second `age_seconds`
on both torrent and Usenet jobs. Restored Usenet jobs lack this field.
An absent or invalid age stays unknown. For staged jobs the optional
`import_evidence` counts must fit a single 250-row page and agree with
the job outcome. Radarr can have only one target. Ignored events cannot
satisfy a target. Only a staged job with valid target counts and an
unknown outcome can carry `queue_reason`. Dashboard accepts only
`import_blocked` and `import_pending`. Invalid optional evidence leaves
the existing job and age available.
See the [Bridge job fields](../bridge/dashboard.md).

Both job lists screen the optional `attempt` field. Only a lowercase
32-digit hexadecimal string can pass. Hidden titles, unknown stages,
conflicting field names and credential matches omit the marker.
The browser compares only unique matches across the full loaded list
before applying filters. The marker stays out of displayed text,
attributes, URLs and browser storage.

Both job lists accept optional
[stage times](../bridge/dashboard.md#import-stage-times). Each `timing_ms`
value must be a nonnegative integer up to 2^53 − 1. Admission is required
and staging is required only for active and staged jobs. Only a staged
job with valid target counts can carry one client interval. An unknown
outcome allows `waiting`. Imported and failed outcomes allow
`confirmation`. Contradictory, invalid or extra fields discard the
timing object alone.

The optional [journal status](../bridge/dashboard.md#current-journal-status)
covers both complete journals. Dashboard validates fixed labels and
counts against the total before displaying the groups. Invalid status
leaves individual jobs available. A torrent readiness hold becomes
`on_hold` with reason `readiness` in the projected list.

The [activity projection](../../dashboard/projection_bridge_activity.go)
accepts five optional groups. Counters are nonnegative integers up to
2^53 − 1. Unexpected fields, duplicate keys or inconsistent counts omit
the affected group. Only `mounted_details` depends on another group.
Older Bridge versions can omit all five. No additional request fills a gap.

- [Imports](imports.md#since-bridge-started) accepts `removals` with
  `torrent_before_staging`, `usenet_before_staging` or both. Its
  `mounted_activity` group requires eight slots, at most four delayed
  checks and a 60-second minimum delay. Results cannot exceed attempts,
  and only transient first results can lead to follow-ups. Optional
  `mounted_details` requires valid `mounted_activity`. Known reasons
  cannot exceed unavailable results in either pass. Completed, delayed,
  skipped and discarded follow-ups together cannot exceed eligible
  first results. Invalid details leave the original totals visible.
- [Usenet](usenet.md#bridge-admission) accepts `usenet_activity` with
  two job slots, a peak no lower than active use and paired wait and
  probe counts. Core responses cannot exceed completed probes. Bridge
  storage errors must fit within staging and journal failures.
- The [admission window](../bridge/dashboard.md#usenet-admission-window)
  in `usenet_admission` requires a valid UTC date, 30 days and a 256-probe
  window. Only `ok` accepts fixed event totals. A degraded store requires
  empty counts. Refused retries cannot exceed job slot refusals.
  Wait and probe percentiles are null only for zero samples. Each p95
  must be at most its p99, with equality at identical nearest ranks.

The [history projection](../../dashboard/projection_history.go) adds
optional [Bridge history](../bridge/dashboard.md#dashboard-history) to
`GET /api/bridge`. It accepts at most 120 rows across 30 UTC dates ending
on Bridge's `today`. Rows run newest first, with one per date, application
and protocol. Each counter must be positive, valid for that protocol
and exactly representable as a JavaScript safe integer.

Only `ok` history can report observations. A malformed history object with
a valid date produces `degraded` with no rows. Without a valid date the
object is omitted. Either way, current jobs remain available. An empty
`busy` or `degraded` result cannot establish that no events occurred.

The same date, ordering and uniqueness limits apply independently to
[submission counts](../bridge/dashboard.md#jobs-by-submission-date).
Every `submissions` row requires the seven exact nonnegative safe integer
counts. The six outcomes must sum to a positive accepted count. Malformed
rows omit the entire section while preserving event history and jobs.

The [tests](../../dashboard/projection_test.go) use synthetic responses
for both sources. Run `go test -race ./...` from `dashboard/`.
