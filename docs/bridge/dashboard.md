# Dashboard API

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

The separate [Flodni Dashboard](../../dashboard/README.md) service can read
a Bridge snapshot. Both the service and the connection are optional.
See [compatibility](compatibility.md) and the
[status page migration guide](status.md).

**Dashboard viewers can see release titles.** Give Dashboard its own
viewer password and private HTTPS origin. Restrict the Bridge listener
to Dashboard. Keep the port unpublished and the raw Bridge response
and bearer token out of browsers and logs.

1. Mount a dedicated random token at `KEY_DIR/bridge-dashboard-token`.
   Use 32 to 4096 printable ASCII characters without spaces, optionally
   followed by a single LF. Bridge rejects a token matching the download
   password, SAB key, mounted application keys or Flodni token.
2. Set `BRIDGE_DASHBOARD_API=1` and `BRIDGE_UI_PORT` to a separate port,
   for example `8081`. The default `BRIDGE_UI_BIND=127.0.0.1` works only
   within the same network namespace. For a separate container, use
   Bridge's private IPv4 address on the shared network. Use `0.0.0.0`
   only when every interface is isolated from untrusted clients.
   Invalid settings, a missing token or a bind failure stop startup.
3. In [Dashboard](../dashboard/install.md#optional-bridge), set
   `DASHBOARD_BRIDGE_URL` to the private API origin, including the port.
   Point `DASHBOARD_BRIDGE_TOKEN_FILE` at a read-only mount of the token.
   Leave both unset to omit Bridge.
4. Dashboard sends `GET /api/dashboard/v1` with exactly one
   `Authorization: Bearer <token>` header and no query. Bridge rejects
   requests with `Origin` or `Sec-Fetch-Site`. The listener provides no
   HTML page or HTTP Basic login.

When `BRIDGE_DASHBOARD_API` is unset or `0`, Bridge ignores the two
`BRIDGE_UI_*` settings, skips the dashboard token and opens no Dashboard
listener. The download API remains independent.

A successful JSON response contains the Bridge build `version`,
`total_jobs` across the two journals, a boolean `truncated` and a `jobs`
array of at most 200 current rows. Each protocol gets up to 100 places
first and can use spare places from the other. Rows follow reverse
journal order within each protocol. Each row has these string fields.

| Field | Values |
|---|---|
| `app` | `sonarr`, `radarr` |
| `protocol` | `torrent`, `usenet` |
| `title` | Display text up to 160 UTF-8 bytes. Dots become spaces. Unsafe or ambiguous names can appear as `Hidden title`. Treat titles as untrusted text. |
| `stage` | `in_progress`, `on_hold`, `staged`, `failed`, `unknown` |
| `outcome` | `imported`, `failed`, `mixed`, `partial`, `unknown`, `unavailable`. Only staged jobs with fresh cached client evidence can differ from `unknown`. |
| `reason` | `none`, `temporary`, `interrupted`, `rejected`, `unknown` |
| `detail` | For rejected NZBs, a fixed reason code such as `article_missing` or a matched pair such as `archive_header.checksum`. Empty otherwise, including after restart. |

Optional fields add context to individual jobs. Older Bridge versions
can omit any of them. An absent value means unknown.

- `age_seconds` measures whole seconds from admission to
  `status.sampled_at`. Zero means admission in the snapshot second.
  Torrents use their journaled admission time. For Usenet, Bridge keeps
  the time in memory after a successful journal save. A newly admitted
  retry gets its own age. A duplicate keeps the original job’s age.
  Removal clears the time once saved. Restarted Bridge instances have
  no age for restored Usenet jobs. Missing, invalid and future admission
  times leave the field absent.
- `attempt` is a random 32-character lowercase hexadecimal marker for
  comparing the same live job across snapshots. It contains no journal
  or client ID. A duplicate keeps the same marker through readiness,
  staging and client checks. An accepted retry gets a new marker.
  Bridge keeps it in memory only. Restored jobs, hidden titles, unknown
  stages and jobs without a reliable marker omit it.
- [`timing_ms`](#import-stage-times) separates admission, staging and
  client confirmation for the current attempt.
- `import_evidence` contains four nonnegative counts from a fresh,
  unambiguous [history check](history.md#client-history-checks) on a
  staged job. `targets` counts grabbed movies or episodes. `imported`
  and `failed` count targets with matching terminal results. `ignored`
  counts matching events, which may repeat for a target. The snapshot
  includes no client history IDs, event text or timestamps for the rows.
- `queue_reason` can be `import_blocked` or `import_pending` for a staged
  job with matching targets and an unknown outcome. This optional
  [queue observation](history.md#live-queue-reasons) expires after
  60 seconds. It supplies no raw client messages or identifiers.

Enabling the snapshot leaves
[client history checks](history.md#client-history-checks)
off by default. Set `BRIDGE_CLIENT_HISTORY=1` separately to collect import
evidence. Staging alone cannot confirm a library import.

The endpoint samples each journal separately in memory. Reads add no
counts, write no state and contact no upstream service. All responses
use `Cache-Control: no-store`. A busy journal returns HTTP 503. Unknown
targets, including `GET /`, return 404. Missing or invalid credentials
return 401, browser headers return 403 and unsupported methods return 405.
[Loopback tests](../../bridge/tests/test_dashboard_api.py) use synthetic jobs.

## Import stage times

Both job lists can include `timing_ms`. Durations use a monotonic clock,
rounded down to whole milliseconds. Zero is a measurement. Missing
intervals are unknown.

- `admission` starts when Bridge handles the POST after reading its
  headers. It includes receiving the body and validating the request.
  It stops when the journal has saved the new claim durably, before any
  delay in replying. All new jobs in one torrent batch share this time.
- `staging` starts at that commit. It includes queueing, filing and any
  readiness checks. For `in_progress` jobs it runs to the snapshot. For
  `staged` jobs it ends at the durable save of the staged links' record.
  A held or failed job has no successful staging interval.
- `waiting` runs from staging to the snapshot when fresh client history
  matches the targets but has no terminal result yet. A queue label alone
  cannot establish a wait.
- `confirmation` stops at the first whole-job import or failure observed
  by Bridge after staging. It includes polling delay. Bridge shows that
  fixed interval only while fresh evidence agrees with the result and
  target count. Partial, mixed, ambiguous, stale or disabled checks leave
  both client intervals absent.

These measurements belong to a live job only. Duplicates keep the same
clock and newly accepted retries start over. Removal and restart discard
the measurements. No timing fields enter either journal and no extra
client lookup runs. The [Imports view](../dashboard/imports.md) shows a
snapshot, including for a paged read.

## Removal counters

The optional top-level `removals` object reports jobs
[removed before staging](history.md#removed-before-staging) since Bridge
started. `torrent_before_staging` and `usenet_before_staging` are separate
nonnegative integers capped at 2^53 − 1. Each journal supplies its own
counter under its existing lock. A missing backend omits its field.
Older versions omit the object. Missing evidence is unknown.

Only an explicit removal saved for an eligible live claim counts. These
totals reset on restart and do not depend on daily counters or client
history checks. They cannot confirm import, failure or intent.

## Full import pages

**Implemented in source.** [Imports](../dashboard/imports.md) can request
`GET /api/dashboard/v1/imports` explicitly. The listener, bearer check,
origin restrictions and `no-store` policy are the same as for the summary.
Use no query. Search text stays in the browser.

Send exactly one `X-Flodni-Page` header, starting at `0` with no batch
header. Continue in order using decimal page numbers through `999` without
leading zeros. After page zero, send exactly one `X-Flodni-Batch` header
with the returned `batch` value. These random 32 lowercase hexadecimal
characters link pages of one snapshot. They grant no access by themselves.

Each page includes `schema` equal to `1`, `batch`, `page`, `version`,
`total_jobs` and `jobs`. Page zero also includes full journal `status` and
the usual process observations when present. Rows use the same fields and
title screening as the summary. Torrents come first, then Usenet, each in
reverse journal order. Pages hold 200 rows except for the final remainder.
An empty snapshot has one empty page. Stop after receiving `total_jobs`
rows. Jobs can share titles and each still counts separately.

Bridge captures each journal once under its own lock, then screens titles
outside that lock. Later journal changes do not move rows between pages.
The two captures can observe different instants. A new page zero replaces
the one in-memory batch for this listener. Bridge releases sent pages and
clears any remainder after 60 seconds idle or when credentials change.
Ordinary summary requests leave this batch alone.

Bridge allows up to 200,000 jobs, 64 MiB of encoded job arrays and 256 KiB
per response. The full read has four seconds to build the snapshot, with a
250 ms wait and a 250 ms capture budget per journal. Temporary row copies
also use memory during capture. Malformed page headers return HTTP 400.
An expired, replaced or out-of-order continuation returns HTTP 409. A busy
journal, invalid job or exhausted budget returns HTTP 503. Discard partial
reads and start at page zero to try again.

## Current journal status

When [journal writes are paused](operations.md#job-journal-durability),
a successful authenticated response includes the
`X-Flodni-Paused-Journals` header with `torrent`, `usenet` or
`torrent, usenet`. The header is absent otherwise and on older builds.
This diagnostic is available on the Bridge listener. It does not change
the JSON snapshot.

The optional `status` object summarizes **all** current jobs, including
those outside the 200 titles. Older releases omit it. Each journal is
sampled under its own lock. The timestamp does not imply a transaction
across the two stores.

- `sampled_at` is the Bridge snapshot time in Unix seconds.
- `usenet` is `enabled`, `unavailable` or `disabled` on Bridge.
- `history_checks` reports whether client history checks are enabled.
- `groups` contains a positive `count` for each observed combination of
  `app`, `protocol`, `stage`, `reason` and `outcome`. The counts sum to
  `total_jobs`. Unknown applications can appear as `unknown`.
  Only held groups have a reason other than `none`. Torrent holds use
  `readiness`. Usenet holds use `temporary`, `interrupted` or `unknown`.

A torrent awaiting readiness confirmation carries `readiness_hold: true`
in the title list. Its base stage and reason stay `unknown` so older
Dashboard releases can still read the snapshot.

## Mounted activity

With [mounted observations](readiness.md#mounted-torrent-observations)
running, the authenticated snapshot includes a top-level
`mounted_activity` object. Other modes and older versions omit it.
An absent object means no evidence. These process-only counters reset
on restart, saturate at 2^53 − 1 and never enter the daily history.

| Field | Meaning |
|---|---|
| `pending`, `limit` | Occupied job slots, including running, queued and delayed observations, and their shared limit of eight. |
| `delayed`, `delay_seconds` | Subset waiting for a follow-up, at most four, and the minimum delay of 60 seconds. |
| `refused`, `followup_skipped` | Initial observations refused at capacity and eligible follow-ups skipped because all four waiting slots were occupied. Staging is unaffected. |
| `first_attempts`, `followup_attempts` | Passes started. A pack counts once per pass when its first physical file starts. |
| `first_sampled`, `first_busy`, `first_timeout`, `first_unavailable`, `first_mismatch` | Initial results for jobs still current at the end of the pass. A full pass must succeed for `sampled`. |
| `followup_sampled`, `followup_busy`, `followup_timeout`, `followup_unavailable`, `followup_mismatch` | Results of the single delayed pass, using the same definitions. |

An optional sibling `mounted_details` uses each of the following suffixes
with both `first_` and `followup_`. It has the same lifetime and bounds.
Older Dashboard versions can keep reading `mounted_activity` alone.

- `playback_guard`, `missing_header` and `helper_failure` count subsets
  of that pass's `unavailable` results with a known
  [reason](readiness.md#mounted-torrent-observations). Any remainder
  has no known reason.
- `discarded` counts a scheduled pass once if Bridge removes or replaces
  the job while the pass is waiting, queued or in flight. A discarded
  pass can precede its first read, so discards can exceed starts. Late
  results contribute neither an outcome nor a reason. A skipped or
  refused pass was never scheduled and cannot count as discarded.

A mapping that fails validation never starts a pass. In-flight and
cancelled passes can leave more attempts than results. Compare delayed
successes with completed follow-ups. This subset excludes removed jobs
and can miss busy periods when capacity runs out. It cannot establish
the readiness of all staged jobs.

## Dashboard history

The optional `history` object reads existing
[daily counts](history.md#daily-bridge-counts) in memory. An older Bridge or an
offline counter store can omit it. Current jobs remain usable independently.

- `today` is the Bridge UTC date in `YYYY-MM-DD` form. The window includes
  today so far and the previous 29 UTC calendar days. Daily counters
  cannot establish an exact rolling 24-hour total.
- `status` is `ok`, `busy` if the lock timed out or `degraded` for unusable
  counters. Only `ok` allows interpreting an empty `rows` array as no
  recorded events. Both error states return an empty array.
- `rows` contains up to 120 entries, newest date first. Each has a UTC
  `day`, the same `app` and `protocol` labels as current jobs and a `counts`
  object. Only positive observations appear. An omitted counter records
  no observations. Checks can be off and restarts can leave gaps.

| Group | Allowed counters |
|---|---|
| Submissions | `posts`, `items`, `deduplicated_posts`, `deduplicated_items`, `jobs`, `retries`, `saturated`, `admission_failed` |
| Saved transitions | `staged`, `interrupted`, torrent `failed`, Usenet `held` and `rejected` |
| Final client checks | `client_imported_jobs`, `client_failed_jobs`, `client_mixed_jobs`, `client_partial_jobs`, `client_unknown_jobs`, `client_unavailable_jobs`, `client_overflow_jobs` |
| Matching client history | `client_grabbed_rows`, `client_imported_rows`, `client_failed_rows` |

Retries are a subset of jobs. Overflow is part of unavailable checks.
One final job can have several matching episode rows. The daily store
records only a total for rejected NZBs. Detailed reasons are available
only on current jobs while retained in memory.
[History tests](../../bridge/tests/test_dashboard_history.py) exercise the UTC
boundary, counter failures and the combined response limit with synthetic data.

## Jobs by submission date

The optional top-level `submissions` object is independent of `history`.
It has `today` and up to 120 `rows` over the same 30 UTC dates. Each row
uses `day`, `app`, `protocol` and `counts`. Rows run newest first. The
positive `accepted` count equals the sum of `pending`, `imported`, `failed`,
`mixed`, `partial` and `unknown`. Every field is present, including real
zeros. An absent row means no recorded claims for that source and date.
An older Bridge, busy lock or unusable store can omit the whole object.

Only aggregate counts leave Bridge. See
[submission outcomes and retention](history.md#jobs-by-submission-date).

## Usenet activity

The optional top-level `usenet_activity` object shows activity since Bridge
started. Older versions, a missing Usenet backend or a busy activity lock
can leave it out. Treat absence as unknown. Each value is a nonnegative
integer capped at 2^53 − 1. Counters reset on restart. The separate
[admission window](#usenet-admission-window) retains selected events.
Sample both independently of job state.

| Field | What Bridge measures |
|---|---|
| `slots_active`, `slots_peak`, `slots_limit` | Current and peak occupied job slots and the limit (two). Includes workers waiting for the single probe, staging and saving. Upload slots are separate. |
| `wait_ms`, `wait_count` | Total wait from slot reservation to probe start, including journal commit, worker dispatch and queue time, and number of waits. |
| `probe_ms`, `probe_count` | Total time spent submitting NZBs to Core and validating replies, and number of completed attempts, including errors. |
| `retries` | New jobs saved for a matching category and digest with an earlier saved failure still present. A duplicate returning an existing job does not count. |
| `refusals` | Authenticated addfile requests in supported categories refused before acceptance, including upload, worker start and initial journal failures. |
| `admission_unavailable`, `invalid_upload` | Readiness check failed before upload, or the size, body or form was invalid. |
| `upload_busy`, `slots_busy` | No upload slot or no job slot available. Both are refusals. |
| `admission_rejected`, `article_missing` | Terminal Core errors (400, 413, 422). Only a 422 with a single matching `X-Flodni-NZB-Reason: article_missing` counts under the second field instead of the first. |
| `core_busy`, `core_storage` | Core returned 429, or reported a manifest conflict (409) or insufficient storage (507). A conflict alone does not prove a full disk. |
| `core_timeout`, `core_failure` | Core returned 504 or another unexpected status, including 502, without a more specific cause. |
| `provider_timeout`, `provider_other` | On 502 or 504 only, one `X-Flodni-NZB-Failure` header equal to the respective field name replaces the generic Core cause. Missing, unknown or duplicate values leave the generic count, including with older Core versions. |
| `core_malformed` | Bridge could not parse or validate a 201 reply, including invalid framing, more than 128 KiB, incomplete data, invalid UTF-8, duplicate JSON fields or nonfinite numbers. |
| `transport_failure`, `worker_failure` | Upload or Core transport errors, including local timeouts, or worker startup and unexpected probe failures. |
| `staging_failure`, `journal_failure` | Failed link staging or cleanup operations and failed Usenet journal writes. |
| `bridge_storage` | Subset of staging and journal failures reporting no space or an exhausted quota. |

Bridge records both timings when a probe ends. It uses a monotonic clock
and rounds down each duration to whole milliseconds. Divide the change in
each sum by the change in its count within one process lifetime. A zero
count gives no average. A worker removed before probing contributes no
timing. An in-flight probe still counts when it ends after removal.

These are attempts and operations. One job can have a probe error and a
failed journal write. A refusal before acceptance does not create a failed
job. Use the journals and daily counts for saved transitions. Temporary
errors still hold the job and Bridge does not replay NZBs automatically.

## Usenet admission window

The optional top-level `usenet_admission` object combines two windows.
Older versions, a missing backend or a busy activity lock can omit it.
An absent object supplies no evidence.

- `today` gives the UTC date in `YYYY-MM-DD` form. `days` is 30, including
  today. With `status: ok`, `counts` gives
  [retained event totals](history.md#usenet-admission-counts) including
  zeros, capped at 2^53 − 1. With `status: degraded`, `counts`
  is empty and the totals are unknown. Neither state guarantees complete
  observation of every day.
- `counts` includes the same retries, refusals and individual causes as
  [Usenet activity](#usenet-activity), excluding slots in use, peak, limit
  and all timing fields. `new_jobs` counts committed jobs without a known
  prior failure. Add `retries` for all committed claims. A matching live
  job returned without a new claim increments `deduplicated_posts`.
  `refused_retries` is the part of `slots_busy` with evidence of a prior
  saved failure. An upload refused before reading its body cannot be
  classified that way. These counts cannot establish distinct titles.
- `window` is 256. `samples` counts the most recent completed probes kept
  in this process, up to that limit. `wait_p95_ms`, `wait_p99_ms`,
  `probe_p95_ms` and `probe_p99_ms` use the timing definitions above.
  Each percentile takes the nearest rank, rounding its one-based position
  up. With no samples all four fields are `null`. Zero milliseconds is
  a measurement. These fields remain available when counts degrade.

The [controlled replay](../../bridge/TESTING.md#usenet-admission-burst)
uses synthetic probes to compare backlog limits without changing live
admission policy.
