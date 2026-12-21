# Flodni Dashboard contracts

**Implemented in source.** [Flodni Dashboard](../../dashboard/README.md)
serves a [read-only interface](interface.md) independently of Core and
Bridge. Either source can be configured alone or both can be omitted.
[Decision 22](../architecture/decisions/0022-separate-dashboard.md)
defines the service boundary.

## Access and requests

Give Dashboard a dedicated [private HTTPS origin](install.md). Forward
HTTP Basic credentials only to Dashboard over an isolated hop. Sign in
as `viewer`. Disable proxy caching and request logging. Keep secret files
outside the repository and use distinct credentials for each role. Manage
settings separately in Core's
[`/control` panel](../deploy/authentication.md#finding-a-setting-in-the-control-panel).

| Dashboard setting | Purpose |
|---|---|
| `DASHBOARD_LISTEN` | Defaults to `127.0.0.1:8091`. Restrict any other bind to the private proxy network. |
| `DASHBOARD_PASSWORD_FILE` | Viewer password for Dashboard alone. |
| `DASHBOARD_CORE_URL`, `DASHBOARD_CORE_TOKEN_FILE` | Optional pair for the Core control origin and dedicated bearer token with only the [`read` scope](../deploy/authentication.md#the-scopes). |
| `DASHBOARD_BRIDGE_URL`, `DASHBOARD_BRIDGE_TOKEN_FILE` | Optional pair for the private Bridge status origin and its separate dashboard bearer token. |

| Request to Dashboard | Access | Result |
|---|---|---|
| `GET /healthz` | No login | Only `ok` and a newline. Checks Dashboard liveness without contacting either source. |
| `GET /` and [exact asset paths](../../dashboard/README.md#http-contract) | Viewer | HTML and embedded local styles and modules. |
| `GET /api/version` | Viewer | JSON object with Dashboard's own `version` string. |
| `GET /api/core` | Viewer | Core summary from a server-side `GET /api/dashboard/v1`. |
| `GET /api/bridge` | Viewer | Current jobs and optional daily history from Bridge `GET /api/dashboard/v1`. |
| `GET /api/movies`, `GET /api/tv` | Viewer | [Library entries](library-api.md) from Core's fixed movie or TV list request. |

Dashboard rejects viewer queries and writes. It requests only fixed paths
on configured origins and forwards no browser credentials or headers.
Each source permits four concurrent summaries of up to 256 KiB each.
The library routes share one separate request slot and a 32 MiB list
limit. All source requests time out after five seconds. Unconfigured
routes return `404`. Busy or failed requests return a fixed `502`.

Dashboard refuses redirects, rebuilds JSON from allowed fields and uses
`Cache-Control: no-store`. Raw responses, upstream errors, credentials,
tracker URLs, file paths, hashes, job IDs and addresses stay private.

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
- Optional [storage fields](storage-api.md) describe disk cache and warmup
  in `cache` and local catalog and window state in `usenet`. A verified
  volume can also provide `cache.filesystem` independently of the managed
  cache quota. The [projection](projection.md) can omit each block
  independently. Missing data cannot establish that a component is
  disabled.

## Bridge snapshot

`version` identifies the Bridge build. `total_jobs` counts current jobs.
Show when `truncated` is true. The `jobs` array holds at most 200 rows.

| Job field | Allowed values |
|---|---|
| `app`, `protocol` | `sonarr` or `radarr`, and `torrent` or `usenet`. |
| `title` | Sanitized release text up to 160 UTF-8 bytes, with `Hidden title` for unsafe names. |
| `stage` | `in_progress`, `on_hold`, `staged`, `failed`, `unknown`. |
| `outcome` | `imported`, `failed`, `mixed`, `partial`, `unknown`, `unavailable`. |
| `reason` | `none`, `temporary`, `interrupted`, `rejected`, `unknown`. |
| `detail` | A fixed NZB rejection code, optionally followed by a dot and a matching detail code. Empty when absent or inapplicable. |

Staging prepares links. Only fresh
[client history](../../bridge/README.md#client-history-checks) for the same
staged job can establish an import outcome. Keep job counts separate from
submission totals and individual episode history rows.

Optional [history](../../bridge/README.md#dashboard-history) includes
up to 120 daily rows across 30 UTC dates by application and protocol.
Only `ok` history supports [totals](trends.md). Busy, degraded or missing
history leaves current jobs usable. Historical counters contain no
detailed rejection codes.

## Viewing and privacy

[Overview](overview.md) opens by default. Overview, Live network,
Playback, Cache and Usenet poll Core every two seconds while visible.
Bridge history and all other views load on demand. A missing source or
measurement is distinct from a measured zero. Dashboard never falls back
to probing a service or scraping its operator pages when a version lacks
a compatible endpoint.

Viewers can see sensitive media titles. The [library](movies-tv.md) uses
recognized stored labels and episode numbers without looking up richer
episode names. Unsafe names appear as `Hidden title`. Illustrations are
local placeholders.

[Player labels](playback-api.md) are off by default. Enabling them on Core
can disclose a person or room to every Core caller with `read` access and
every connected Dashboard viewer. The optional `plex.player_label` shares
the short lifetime of its Plex sample. Core stops returning a webhook
label 30 minutes after its event. It clears the
expired label from RAM at the next session sweep or sooner if a summary
reads it. Playback prefers a matched Plex label. The Readers detail of
Live network lists confirmed torrent webhook labels.

Dashboard has no admin proxy, background collection, media reads, torrent
wakes, tracker or provider probes, LAN discovery, public IP lookups,
remote artwork, analytics or CDN dependencies.
