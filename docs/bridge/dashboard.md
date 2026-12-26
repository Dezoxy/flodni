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

## Current journal status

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
