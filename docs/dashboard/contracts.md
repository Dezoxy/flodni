# Flodni Dashboard contracts

[Dashboard](../../dashboard/README.md) · [Documentation](../README.md)

**Implemented in source.** [Flodni Dashboard](../../dashboard/README.md)
serves the [interface](interface.md) independently of Core and
Bridge. Either source can be configured alone or both can be omitted.
[Decision 22](../architecture/decisions/0022-separate-dashboard.md)
defines the service boundary.

## Access and requests

Give Dashboard a dedicated
[private HTTPS origin](install.md#private-listener-and-login).
Forward HTTP Basic credentials only to Dashboard over an isolated hop.
Sign in as `viewer`. Disable proxy caching and request logging. Keep secret
files outside the repository and use distinct credentials for each role.
[Administration](administration.md) additionally requires an identity
verified by Core and included in its nonempty email allowlist.

| Dashboard setting | Purpose |
|---|---|
| `DASHBOARD_LISTEN` | Defaults to `127.0.0.1:8091`. Restrict any other bind to the private proxy network. |
| `DASHBOARD_PASSWORD_FILE` | Viewer password for Dashboard alone. |
| `DASHBOARD_CORE_URL`, `DASHBOARD_CORE_TOKEN_FILE` | Optional pair for the Core control origin and dedicated bearer token with only the [`read` scope](../deploy/authentication.md#the-scopes). |
| `DASHBOARD_BRIDGE_URL`, `DASHBOARD_BRIDGE_TOKEN_FILE` | Optional pair for the private Bridge Dashboard API origin and its separate dashboard bearer token. |

## HTTP contract

| Request | Access | Response |
| --- | --- | --- |
| `GET /healthz` | No login | `200` with `ok` and a newline, for process liveness only |
| `GET /` | Viewer | Dashboard shell |
| `GET /style.css`, `GET /app.mjs` | Viewer | Shared stylesheet and module |
| `GET /share.mjs` | Viewer | Screen sharing summaries |
| `GET /overview.css`, `GET /overview.mjs` | Viewer | Overview assets |
| `GET /live-network.css`, `GET /live-network.mjs` | Viewer | Live network assets |
| `GET /playback.css`, `GET /playback.mjs` | Viewer | Playback assets |
| `GET /reliability.css`, `GET /reliability.mjs` | Viewer | Reliability assets |
| `GET /cache.css`, `GET /cache.mjs` | Viewer | Cache assets |
| `GET /usenet.css`, `GET /usenet.mjs` | Viewer | Usenet assets |
| `GET /trends.css`, `GET /trends.mjs` | Viewer | Import trends assets |
| `GET /movies-tv.css`, `GET /movies-tv.mjs` | Viewer | Movies and TV assets |
| `GET /imports.css`, `GET /imports.mjs` | Viewer | Imports assets |
| `GET /settings.css`, `GET /settings.mjs` | Viewer | Static Settings assets without configuration data |
| `GET /api/version` | Viewer | `200` with JSON such as `{"version":"2026.12.10"}` |
| `GET /api/core` | Viewer | Core version, uptime, session count, swarm, memory and optional traffic, playback, cache, engine health and Usenet details |
| `GET /api/artwork` | Viewer | Optional JPEG for a current `plex.artwork_key` supplied in the `X-Flodni-Artwork` header |
| `GET /api/bridge` | Viewer | Bridge version, job count, truncation flag, up to 200 current jobs, optional grouped totals, process counters, daily events and submission outcomes |
| `GET /api/bridge/imports` | Viewer | One screened page of up to 200 jobs from an explicit full import snapshot |
| `GET /api/movies` | Viewer | Movie stubs from Core `GET /api/library/list?type=movies` |
| `GET /api/tv` | Viewer | Episode stubs from Core `GET /api/library/list?type=tv` |

The [shell](interface.md) serves embedded HTML and loads each view's
local styles and modules on demand.
Navigation fragments stay in the browser. Serve all asset paths through
the same authenticated HTTPS origin. There is no fallback page for
unrecognized paths.

Outside [admin routes](administration.md#enable-settings), methods
other than GET return `405`, including HEAD. Browser requests
marked cross-site or same-site return `403`. When supplied, `Sec-Fetch-Site`
must be `same-origin` or `none`. Origin and Referer must match the dedicated
HTTPS origin. Duplicate origin headers are rejected. Clients without
browser metadata can connect, so keep the proxy boundary in place.

Only the exact `GET /healthz` skips login. It contacts neither source.
Every other GET requires exactly one valid Basic login or returns `401`.
After login, unknown paths, encoded variants and queries return `404`.
Responses prohibit caching, framing and referrer disclosure. The content
security policy permits scripts, styles and connections only from the same
origin. Only browser object URLs can supply images (`img-src blob:`).
Dashboard omits HTTP request logs and raw server diagnostics.

The header, read, write and idle timeouts are 5, 10, 15 and 60 seconds
respectively. SIGINT and SIGTERM allow up to 20 seconds to finish requests.

## Source requests

Dashboard requests only fixed paths on the
[configured origins](install.md#optional-sources). The monitoring
routes use dedicated read tokens. Only admin operations forward the
configured proxy assertion. The viewer password stays at Dashboard.

Dashboard sends a fresh bearer-authenticated `GET /api/dashboard/v1` for
each Core or Bridge summary. Each source allows four concurrent summary
requests and up to four connections to its host. The summary body limit
is 256 KiB. Movies and TV use a separate shared slot for one Core list
request at a time. The [library API](library-api.md) limits the list
body to 32 MiB and each stub to 64 KiB. It validates the full list and
returns at most 50,000 entries with a truncation flag.

With Bridge configured, `GET /api/bridge/imports` uses the same slots,
body limit, credentials and health window as the Bridge summary.
Dashboard forwards only validated page and batch headers alongside its
own bearer token to [Bridge](../bridge/dashboard.md#full-import-pages).
The viewer route follows that paging contract and returns screened job
fields. A malformed page request returns `400`. A stale continuation
returns `409`. Older Bridge builds return no pages and Dashboard reports
`502`. The usual `GET /api/bridge` remains independent.

With Core configured, `GET /api/artwork` accepts exactly one
`X-Flodni-Artwork` header with 32 lowercase hexadecimal characters.
Dashboard sends the validated handle to Core's fixed
[`GET /api/dashboard/artwork`](playback-api.md#optional-plex-artwork)
with its read token. Two separate slots limit concurrent artwork
requests. Dashboard checks the JPEG type, dimensions and decoding
before returning up to 256 KiB. Invalid or missing handles and expired
images return `404`. Busy or invalid upstream responses return `502`.

All source requests use a five-second timeout, including separate
two-second limits on dialing and the TLS handshake. Response headers
are limited to 16 KiB. Dashboard builds fresh request headers and avoids
environment proxies, redirects and compressed responses. Unconfigured
routes return `404`.
Busy, incompatible or unavailable sources return a fixed `502` response.
Check that the configured source supports the endpoint and accepts its
token. The other source remains available independently.

Dashboard rebuilds JSON from [allowed fields](projection.md) and uses
`Cache-Control: no-store`. Raw responses, upstream errors, credentials,
tracker URLs, file paths, hashes, job IDs and addresses stay private.

## Service health

The [Service health view](interface.md#using-the-page) sends exactly one
`X-Flodni-Health: 1` header on its authenticated `GET /api/version`.
Without that exact opt-in the response contains only `version`. Older
servers and proxies that remove the header still support browser checks.

With the header, `routes` contains one object per configured timing window.
Core enables `core`, `movies`, `tv` and `artwork`. Bridge enables `bridge`,
which combines summary requests and individual import page requests.
Each page contributes its own latency and result. A full load can fill
the entire window. An empty object means neither source is configured.
Each window reports the following fields.

- `samples` counts the latest 0 to 64 attempts across viewers.
  `p95_ms` is the nearest-rank 95th percentile of their elapsed whole
  milliseconds, or null before the first attempt. It includes failures
  and immediate admission refusals. Zero can mean less than a millisecond.
- `last_success_unix` gives the last successful validation time in Unix
  seconds since the epoch. It can predate the window. Null means no
  success since Dashboard started.
- `history` groups those attempts oldest first into blocks of eight.
  Only the newest block can be partial. Each block contains `samples`
  and positive failure counts by class. Omitted classes have zero failures.
  The difference between samples and failures counts successes.

| Failure class | Evidence |
| --- | --- |
| `timeout` | A request or transport deadline expired. |
| `busy` | All local slots for that operation were occupied. |
| `invalid` | The content type, encoding, payload or projection was invalid. |
| `too_large` | The response exceeded its byte limit, a library row exceeded 64 KiB or artwork exceeded its dimension limit. |
| `upstream` | The source returned a status other than 200, including expired artwork and HTTP 409 for a stale import snapshot. |
| `transport` | Another network or response read error occurred. |
| `canceled` | Dashboard observed request cancellation while loading a source. |

Dashboard measures from admission through validation and projection,
before writing the browser response. No extra source requests run.
The snapshot can precede concurrent Core and Bridge checks. It excludes
invalid artwork handles, rejected viewer requests, assets, administration,
version checks and liveness probes. Windows live in memory and reset on
Dashboard restart. The history contains no per-request timestamps, handles,
client identifiers, paths, headers, titles or error messages.

## Core summary

- `version` identifies the Core build. `uptime_seconds` counts whole seconds
  since startup. `open_sessions` counts torrent sessions and individual
  Usenet handles, including possible scans. Playback needs separate
  confirmation.
- [Core](core.md) reports `sessions_visible` and up to 64 individual
  [playback observations](playback-api.md) in `sessions`. Without Core
  authentication the array stays empty. Older summaries may omit both
  fields. By default Usenet rows have hidden titles and stay unconfirmed.
- [Aggregate traffic](traffic.md) includes process totals and connection
  counts in `io`, plus rates and up to an hour of in-memory history in
  `traffic`. Both groups are optional. API rates use bytes per second.
- Visible sessions can include [delivery and recent stalls](activity.md).
  Estimated buffer duration requires a known amount of data ahead.
  Older Core versions can omit the traffic and activity groups added by
  the [measurement update](install.md#release-pairing).
- [Reliability](reliability.md) reads optional `playback_history` only
  with explicit session visibility. Anonymous observations cover ended
  confirmed torrent plays. They are separate from open session counts.
- With [Plex sessions](playback-api.md#optional-plex-sessions) enabled,
  an exact match adds a `plex` object and confirms the displayed row for
  either source. A screened Plex title can replace `Hidden title`.
- With player labels enabled, a confirmed torrent row can include
  `player_label`, a screened Plex player title of up to 64 UTF-8 bytes.
  Missing, malformed and unsafe labels are omitted.
- `swarm` is null before the first sample. `active` counts open torrents.
  `peers` and `seeders` sum connections across them. Unknown seeder totals
  remain null. `rate_bps` measures useful download **bytes per second**.
  `age_seconds` measures time since sampling began. Core normally samples
  every 15 seconds. Mark a sample stale after 45 seconds, even if the HTTP
  request just succeeded.
- `memory` describes RAM read-ahead. `used_bytes` counts cached payload,
  `active_bytes` the payload in chunks accessed in the last 120 seconds
  and `budget_bytes` the effective limit. `entries` counts chunks.
- Optional [playback cache groups](core.md#playback-cache) describe
  protected RAM and rolling SSD activity. Both require authenticated
  Core read access.
- Optional `engine_health` carries aggregate memory, fetch and admission
  samples plus up to an hour of [reader observations](cache.md). It
  requires authenticated Core read access. Dashboard exposes only the
  [validated numeric fields](projection.md) to viewers.
- Optional [storage fields](storage-api.md) describe disk cache and warmup
  in `cache` and local catalog and window state in `usenet`. A verified
  volume can also provide `cache.filesystem` independently of the managed
  cache quota. The [projection](projection.md) can omit each block
  independently. Missing data cannot establish that a component is
  disabled.

## Bridge snapshot

Dashboard reads the [private Bridge API](../bridge/dashboard.md) using
its dedicated bearer token. All Dashboard viewers can see release titles.
Review [migration guidance](../bridge/status.md) before replacing the
former counts-only page.

`version` identifies the Bridge build. `total_jobs` counts current jobs.
Show when `truncated` is true. The `jobs` array holds at most 200 rows.

| Job field | Allowed values |
|---|---|
| `app`, `protocol` | `sonarr` or `radarr`, and `torrent` or `usenet`. |
| `title` | Sanitized release text up to 160 UTF-8 bytes, with `Hidden title` for unsafe names. |
| `stage` | `in_progress`, `on_hold`, `staged`, `failed`, `unknown`. |
| `outcome` | `imported`, `failed`, `mixed`, `partial`, `unknown`, `unavailable`. |
| `reason` | `none`, `readiness`, `temporary`, `interrupted`, `rejected`, `unknown`. |
| `detail` | A fixed NZB rejection code, optionally followed by a dot and a matching detail code. Empty when absent or inapplicable. |

An optional `attempt` field carries a random 32-character lowercase
hexadecimal marker for matching one live job on
[refresh](imports.md#keep-your-place). It works across both job lists.
It cannot be used to request a job or access another endpoint.

Both the summary and full import pages can include
[optional stage times](../bridge/dashboard.md#import-stage-times).
The `timing_ms` object records elapsed milliseconds for the current attempt.

Staging prepares links. Only fresh
[client history](../bridge/history.md#client-history-checks) for the same
staged job can establish an import outcome. Keep job counts separate from
submission totals and individual episode history rows.

Optional [journal status](../bridge/dashboard.md#current-journal-status)
provides the full grouped counts independently of the title limit.
Only a torrent on hold can have the `readiness` reason.

The optional [process counters](projection.md#bridge) for mounted
observations, removals and Usenet activity reset on Bridge restart.
They are independent of the current list and UTC history.

Optional [history](../bridge/dashboard.md#dashboard-history) includes
up to 120 daily rows by application and protocol across 30 UTC dates,
including today. Only `ok` history supports [Import trends](trends.md)
event totals. Busy, degraded or missing history leaves current jobs
usable. The separate optional
[submission counts](../bridge/dashboard.md#jobs-by-submission-date)
follow accepted jobs on their original UTC claim day. Historical counters
contain no detailed rejection codes.

## Viewing and privacy

[Overview](overview.md) opens by default. Overview, Live network,
Playback, Cache and Usenet poll Core every two seconds while visible
unless [updates are paused](interface.md#pause-updates) or
[screen sharing](interface.md#screen-sharing) is active. **Update once**
checks Core and, on Usenet, Bridge. The other views load on demand.
Screen sharing uses manual snapshots from existing viewer routes.
It changes rendering only. Authentication, API responses and access
to service data remain unchanged.
A missing source or measurement is distinct from a measured zero.
Dashboard never falls back to probing a service or scraping its operator
pages when a version lacks a compatible endpoint.

Viewers can see sensitive media titles. The [library](movies-tv.md) uses
recognized stored labels and episode numbers without looking up richer
episode names. Unsafe names appear as `Hidden title`. Illustrations are
local placeholders.

[Optional Plex matching](playback-api.md#optional-plex-sessions) runs on
Core. Dashboard needs no Plex credential. Review viewer access before
enabling playback details or player names.

[Player labels](playback-api.md) are off by default. Enabling them on Core
can disclose a person or room to every Core caller with `read` access and
every connected Dashboard viewer. The optional `plex.player_label` shares
the short lifetime of its Plex sample. Core stops returning a webhook
label 30 minutes after its event. It clears the
expired label from RAM at the next session sweep or sooner if a summary
reads it. Playback, [featured sessions](overview.md#featured-sessions)
and [Live network](live-network.md) reader circles prefer a matched Plex
player label. Featured sessions and reader circles fall back to a confirmed
torrent's webhook label, then a recognized Plex client. The Readers
detail lists distinct webhook labels from confirmed torrent sessions.

With a separate [viewer opt-in](playback-api.md#optional-plex-viewers),
`plex.viewer_label` identifies the displayed account or profile on
a matched row. `plex.torrent_shared` flags a shared torrent rate.

When one Plex session matches several stable opens of one torrent file,
`file_playback` replaces `plex` and uses the same label settings.
Dashboard skips the webhook label and artwork for these rows. Read rates
combine all opens of the file. Two Plex sessions matching the same path
supply no viewer name.

Dashboard performs no background collection, media reads, torrent
wakes, tracker or provider probes, LAN discovery or public IP lookups.
It uses no analytics or CDN. Optional artwork comes only from Core.
Plex may contact its providers independently.
