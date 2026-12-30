# Core summary for Flodni Dashboard

Core serves `GET /api/dashboard/v1` on its control port. The response is a
compact JSON summary with `Cache-Control: no-store`. The handler reads
in-memory counters, the existing swarm snapshot and, for authenticated
readers, open session and buffer state. It never wakes a torrent, probes a
tracker, contacts a provider or reads a media file.

Use a dedicated
[`read` token](../deploy/authentication.md#scoped-tokens-auth_tokens_file)
on the Dashboard server. Send it as a bearer token over a private connection.
The scope also allows other Core reads, including individual sessions and
library data. Keep the token and the Core control port out of the browser.
The viewer login is separate. Core's authentication settings apply to the
summary. If Core authentication is off, anyone who can reach the control
port can read the aggregate data.

## Response

This synthetic excerpt omits storage and [traffic](traffic.md) fields.
It shows an open control port with two open torrents and one session.
Without Core authentication, readers see the session count but no
individual rows.

```json
{
  "version": "dev",
  "uptime_seconds": 7200,
  "swarm": {
    "active": 2,
    "peers": 6,
    "seeders": null,
    "rate_bps": 1048576,
    "age_seconds": 9
  },
  "memory": {
    "used_bytes": 33554432,
    "active_bytes": 16777216,
    "budget_bytes": 268435456,
    "entries": 2
  },
  "open_sessions": 1,
  "sessions_visible": false,
  "sessions": []
}
```

- Core returns the `version` embedded in its binary unchanged. Release
  builds use `vYYYY.M.N`. Dashboard's [projection](projection.md#core)
  also accepts `core-vYYYY.M.N` and removes the `core-` prefix.
- `uptime_seconds` counts whole seconds since Core started.
- [Traffic observations](traffic.md) include aggregate process totals and
  connection gauges in `io`, plus recent rates and history in `traffic`.
  Both fields are optional.
- `swarm` is null until the first sample. Core samples open torrents at
  startup and normally every 15 seconds. `age_seconds` counts whole seconds
  since sampling began. A slow or stopped sampler can leave an older
  snapshot. Refreshing this endpoint never refreshes that sample.
- `active` counts open torrents. `peers` and `seeders` sum connections across
  them. One peer can count on multiple torrents. If any seeder count is
  unknown, the total is null. A sampled empty swarm has zero counts and rate.
- `rate_bps` sums useful download **bytes per second**. Core truncates each
  torrent's last engine rate to whole bytes per second before summing.
- `memory` describes the RAM read-ahead cache. `used_bytes` counts cached
  payload. `active_bytes` counts payload bytes in chunks accessed within
  the last 120 seconds. `budget_bytes` is the effective cache limit and
  `entries` counts chunks.
- [Storage summaries](storage-api.md) cover disk cache and warmup in
  `cache` and local catalog and window state in `usenet`. Core omits
  `cache` when the allocation guard is busy and `usenet` when the catalog
  is busy. An absent section means unavailable. Optional
  `cache.filesystem` reports capacity, free and available space on a
  verified filesystem. Connection counts and downloads cannot establish
  current provider health.
- `open_sessions` counts torrent file sessions and individual open Usenet
  handles. Scans can contribute to both counts.
- `sessions_visible` says whether the authenticated reader can see the
  [playback observations](playback-api.md) in `sessions`. The array holds
  up to 64 rows. It is empty on an open listener. Each visible row can
  include [delivery rates and recent stalls](activity.md).
- With the same read access, the optional
  [playback window](playback-api.md#live-playback-window) aligns live
  reader observations with the visible sessions in this response.

These measurements can change independently while Core builds the summary.
The response contains no paths, hashes, addresses or session IDs.

## Playback cache

**Implemented in Core.** Two optional summary groups require authenticated
`read` access. They report process-wide values without file or viewer
identifiers. The [Cache view](cache.md#reading-the-bars) can show each
group independently. All byte counts measure payload.

| Group | Fields | Meaning |
|---|---|---|
| `playback_protection` | `positions` | Distinct active playback offsets on cached paths. |
| | `protected_bytes`, `additional_bytes` | Contiguous unread RAM protected at those positions, counting overlap once, and the rest of the RAM payload. |
| | `protected_evictions`, `secondary_fills`, `stops_preserved` | Chunks evicted despite protection, published fills for secondary positions and stop events that kept playback active. |
| `rolling_cache` | `enabled`, `ready` | Whether the startup configuration requests the store and whether Core opened it. |
| | `writes_blocked` | Optional. A write history failure stopped new saves. The open store stays readable and keeps reporting counters. |
| | `limit_bytes`, `file_limit_bytes`, `write_limit_bytes_24h` | Shared, per-file and 24-hour write limits. |
| | `used_bytes`, `pending_bytes`, `written_bytes_24h` | Published payload, pending work and write charges retained across restarts. |
| | `hit_bytes`, `misses` | Verified bytes read from the store and unsuccessful read attempts. |
| | `saved_bytes`, `skipped_bytes`, `errors` | Bytes published, offered bytes skipped and store error count. |

Event counts and cumulative byte counters start at zero on restart.
The [write ledger](../operations/metrics.md#rolling-cache-accounting)
uses a separate 24-hour window. A ready store can skip writes when it
reaches a limit or has too little free space.

## Usenet article transfers

**Implemented in Core.** The optional `usenet_body` group requires a
reader with the `read` scope and an enabled, ready Usenet library backed by
the configured NNTP provider. A busy catalog omits both Usenet groups.
Older Core versions can omit this group independently.

The provider retains the last 64 completed BODY fetch outcomes across
playback, admission and background work in memory. Restarting Core resets
the window. One pool fetch counts once, including internal retries. An
explicit retry that starts another fetch counts again. Cache hits, STAT
checks, waiting for another caller, cancellation before transfer and
in-flight fetches add no outcome.

| Field | Meaning |
|---|---|
| `samples` | Number of retained outcomes, from 0 to 64 |
| `verified` | Decoded article passed CRC, length and span checks |
| `missing` | Definitive article miss |
| `timeout` | Transfer timed out, including local deadlines and pool timeouts |
| `canceled` | Canceled transfer, including preemption of background work |
| `invalid` | Explicit CRC failure or encoding, length or span rejected after fetching the payload |
| `unconfirmed` | Any remaining fetch error, including an inconclusive miss |
| `latest` | One of the six outcome names, or `none` before the first completion |
| `age_seconds` | Whole seconds since the latest completion, or null before the first |
| `verified_age_seconds` | Whole seconds since the last verified fetch, including a success before the window. Null if none has ever completed |

Ages refer to the snapshot. A zero age means less than one second.
Neither a timeout nor a canceled fetch establishes a provider fault.
The window has no identifiers, error text or absolute times. The request
performs no probe.

## Integrity and torrent warmup

Two optional groups report process totals for authenticated callers with
`read`. Older releases omit them. Neither establishes file readiness.

- `integrity` reports [piece failures](../operations/metrics.md#piece-failures).
  `failures` includes `repeats`. The subset `failures_after_completion`
  follows a passing check since the previous failure.
  `completions_after_failure` counts first passing checks in RAM after
  failure. `file_spans` can exceed failures when a piece crosses a file
  boundary. `unmapped` counts callbacks without a file mapping.
  `fuse_read_overlaps` counts overlapping in-flight requests observed at
  the first asynchronous cleanup pass. `incomplete_scans` counts discarded
  request scans. `pump_invalidations` counts signals to active pump reads
  on that pass. Their ranges include 1 MiB of stream read-ahead, and
  several failures can signal the same read. `ram_chunks_dropped` counts
  cleanup on both passes. None of these observations establishes what
  reached a player.
- `warmup_outcomes` requires a running disk cache and a torrent warmer.
  Across worker triggers it reports `timeouts`, `wake_errors`, `lost`,
  `write_failed`, `index_mismatch`, `no_room` and `dropped_queue_full`.
  `lost` means a window disappeared without a recorded quota eviction.
  `retries_scheduled`, `retries_started` and `retries_exhausted` describe
  [automatic backoff](../operations/metrics.md#automatic-warmup-retries).
  A retry can itself increase a failure count.

## Engine memory, waits and reader history

Core includes `engine_health` only for authenticated readers with the `read`
scope. Older versions omit it. The background sampler runs at startup and
every 15 seconds. `age_ms` is the elapsed time since sampling began. Core
omits the section if that exceeds 45 seconds or a gauge falls outside the
nonnegative safe integer range. Reloading the page does not trigger a scan.

- `memory` separates read-ahead payload, active payload and backing capacity
  from pooled and temporary copy buffers. Complete and partial piece byte
  counts are accounted writes, capped per piece. Overlapping writes can
  count twice. Compare each with its backing capacity. Free buffers still
  consume memory. Stranded partial bytes are outside reader windows.
- The memory sample also includes warmup writes and demand, pump and
  prefetch buffer loans. Transfers of ownership can overlap a sample.
  These numbers exclude idle sync pools and allocator overhead. They
  cannot establish the process's total resident memory.
- A zero piece budget disables trimming. `piece_pressure` is 1 when capacity
  remains at or above the shared budget after trimming. The trimmed byte
  counter accumulates since startup.
- `fetch` reports in-flight ahead, direct and subtitle demand calls. Initial
  and retry counters count calls when they begin, including probes.
- `data_slot` and `wake_lifecycle` report current waiters, completed
  contended waits by outcome and their combined elapsed milliseconds.
  Acquisition, cancellation and timeout counts describe admission only.
  All fields ending in `_total` reset when Core restarts.

`history` holds at most 60 in-memory observations from the last hour, oldest
first, sampled about once per minute. Each row has seven positions.

| Index | Measurement |
|---|---|
| 0 | Age of this observation in milliseconds |
| 1 | Milliseconds since the previous observation, or null at a break |
| 2 | Measured active torrent readers, including readers in their first minute |
| 3 | Minimum contiguous bytes ahead among measured active readers at least 60 seconds old, or null when none qualify |
| 4 | Measured active readers with a missing byte before the pump cursor |
| 5 | Pump gap repair attempts during the interval |
| 6 | Successful repair publications during the interval |

Coverage uses the same successful FUSE replies and active playback evidence
as the buffer warnings, up to 1 GiB per reader. Zero bytes means a measured
gap. If even one eligible reader has unknown coverage, Core leaves all three
reader metrics null. An idle reader or one at EOF does not qualify. An
incomplete census also leaves these metrics null, even with a fresh Plex
sample. A complete census with no eligible readers reports zero readers,
zero gaps and a null minimum.

The sampler checks at most 64 sessions and 128 entries per handle or pending
read registry. It uses existing Plex observations without polling Plex.
The Plex census must map every open handle and fit within 64 live opens.
Released handles still count toward the sampler's 128-entry scan limit.
A complete empty census proves idle even after Plex clears its last sample.
With live torrent opens, missing or stale Plex evidence leaves the metrics
null. A new or reopened handle needs a fresh poll, even at the same path.
A change of open handles between the sampler's two checks also leaves the
metrics null. A match for a file with multiple opens cannot establish
reader coverage and leaves these metrics null. Paused and unmatched opens
present at the poll stay excluded.

The first row, a counter reset or more than 90 seconds between observations
leaves the interval and both repair counts null. Break the chart there.
A fill can publish in the minute after its attempt. Publication shows that
the cache accepted the bytes, without proving that the player used them.
The history contains no reader identifiers and starts empty on restart.

## Anonymous playback history

**Implemented in Core.** Optional `playback_history` requires an authenticated
caller with the `read` scope. The open listener omits the field. The summary
reads process memory without accessing the sidecar. Core records a confirmed
torrent play once at its end, even if it failed before delivering a byte.
Scans without confirmation and Usenet opens contribute no observations.

Schema 1 uses the UTC date in `today` and covers that date plus the previous
29 days. Empty arrays mean no retained observations. A missing day gives
no evidence about attempts on that day. `truncated` indicates that a row
limit or counter bound excluded data in the retained period. `degraded`
means persistence or clock validation failed. In-memory observations can
still be available. Neither flag can rule out a lost update after a crash.

If a clock correction puts retained events in the future, Core hides the
current and later dates together with their totals until the clock catches
up. It refuses out-of-order attempts, flags the omission as truncated and
reports degraded history. It preserves the previous checkpoint during
the correction.

- `daily` holds at most 40 rows ordered by date and release, one per pair.
  The first two fields are the UTC date (`YYYY-MM-DD`) when the play ended
  and the Core release (`vYYYY.M.N` or `dev`). The remaining fields in order
  are attempts, failed starts, interruptions, served plays, short plays,
  recoveries, stall-eligible plays, stalled plays, failed reads, stalls
  and cumulative stall milliseconds.
- Attempts count confirmed torrent plays, including failed starts. The
  first four outcome counts sum to attempts. Recoveries are served plays
  with failed reads. Use stall-eligible plays as the denominator for
  stalled plays. A confirmed attempt can end before any session qualifies
  for the existing stall metrics.
- `incidents` holds the latest 32 retained plays with failed reads or
  stalls, oldest first. Each row contains the UTC minute
  (`YYYY-MM-DDTHH:MMZ`), release, outcome (`failed_start`, `interrupted`,
  `served` or `short`), failed reads, stalls and stall milliseconds.
  Ineligible plays have nulls in the last two positions. Identical rows
  can describe distinct plays in the same minute.
- Counts are bounded at 4,294,967,295. Milliseconds use nonnegative safe
  integers. If an event would exceed a bound, the whole event is omitted
  to keep the counts and denominators consistent.

With the same read access, Core can also return a top-level
`playback_failure_timing` object. Its `schema` is 1. Its `incidents` array
matches the visible history incidents by position, including duplicates.
Core omits the object if no timing is available. Each entry is null for
unknown timing or `[first_ms, last_ms, phase, recovery_ms]`.

- The first two times measure elapsed milliseconds from the earliest
  contributing open to the first and last failed FUSE replies. A replay
  on an open session starts at its new confirmation. Pauses count. A
  failed refill counts once. Late worker evidence uses the reply time.
  Unmatched evidence or unreliable ordering can leave the row unknown.
  Additional opens before the first byte can refresh the session's
  first-byte measurement without resetting this origin. Elapsed timing
  uses the process monotonic clock when available. The existing replay
  boundary uses wall time, so clock corrections can still affect which
  requests count toward a replay.
- The phase estimates when the first failure happened. `after_seek` takes
  precedence within 15 seconds of a successful body read that jumped
  beyond the read-ahead budget in that interval. Otherwise `early` means
  within 15 seconds of the start. Later failures use `playback` if a
  single interval showed qualifying progress before the failure. If only
  the combined reads across intervals meet that threshold, the outcome
  can show an interruption while the phase stays `unknown`. File reads
  can include multiple handles. They cannot establish a viewer's intent.
- For a served play, recovery measures milliseconds from the last failure
  to fresh progress in successful RAM, rolling SSD or engine replies.
  This takes at least 1 MiB of body reads or over 64 KiB at offsets of
  8 MiB or more.
  Warmup and tail probes do not count. A null means no measured recovery.
  A served outcome can still have a null if earlier bytes were needed to
  qualify or if a threshold crossing spans partial sessions. Zero means
  a measured interval shorter than one millisecond.

The state directory holds `playback-history.json`, a private 0600 file
limited to 32 KiB. Only the time, release and numeric outcome evidence
above are retained, without paths, identities, titles or byte totals.
The background writer coalesces updates, replaces the file atomically and
prunes expired rows even without another attempt. Graceful shutdown drains
pending updates after closing plays and saving state, within the existing
shutdown deadline. External unmount also flushes confirmed plays without
issuing new session verdicts. A forced exit can lose pending updates.
The directory must belong to the Core user and refuse group and public
writes. Unsafe, damaged, incompatible or externally changed files stop
disk writes for the process. Core leaves the existing file in place. Check
the directory permissions and sidecar before restarting Core.

Core saves the relative times separately in
`playback-failure-timing.json` (0600, up to 8 KiB). It checks a SHA-256
digest of the entire history file before pairing the rows. A crash
between writes or a rollback can leave a stale companion. Core withholds
all stale timings, then saves only fresh evidence and nulls on a later
checkpoint. Missing, unsafe or damaged timing data never invalidates
the original history. Core leaves unsafe, malformed and externally
changed companions untouched. The history's `degraded` flag concerns
the original checkpoint and clock only. The companion writer runs
independently during playback. An external unmount waits for both writers
without the eight-second deadline that applies to signal shutdown.

## Optional player labels

Only `FLODNI_DASHBOARD_PLAYER_LABELS=1` on Core enables `player_label`.
The default is off. All Core callers with `read` access and all connected
Dashboard viewers can see these names. A player title can identify a room
or person.

Core takes a screened `Player.title` from an authenticated Plex play or
resume webhook that uniquely matches an already open torrent session.
Only a visible, confirmed session can show a label. A stop, a close, a
reopen or a new matching event without a safe title clears it. Core
rechecks the match and live playback before returning a label.

Core stores labels only in RAM. It stops returning a label 30 minutes
after the event even if playback continues. The next session sweep
clears the expired label from memory unless a summary read clears it
first. Webhook labels alone need no extra Plex requests.

## Optional Plex sessions

Set `FLODNI_DASHBOARD_PLEX_SESSIONS=1` on Core and restart to enable
[background Plex observations](playback-api.md#optional-plex-sessions).
Core uses the configured Plex URL and token. Authenticated readers can
see matched playback details and screened titles for torrent and Usenet
rows. One exact Plex session can match several stable opens of the same
torrent file for display only. Player names still require the separate
label setting. Remove the variable and restart to return to webhook-only
operation.

[Viewer names](playback-api.md#optional-plex-viewers) require polling
and a separate opt-in on Core. Review reader access before enabling it.

With polling and control authentication enabled, set
`FLODNI_DASHBOARD_PLEX_ARTWORK=1` on Core and restart to prepare
[Plex artwork](playback-api.md#optional-plex-artwork) for files matched
to a single open handle.
The summary can then include a temporary `plex.artwork_key`. The JPEG
uses a separate authenticated request. Artwork is off by default and
independent of viewer names.
