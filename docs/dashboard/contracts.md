# Flodni Dashboard contracts

**Designed.** These contracts describe the target for independently
released Dashboard, Core and Bridge builds.
[Decision 22](../architecture/decisions/0022-separate-dashboard.md)
defines the service boundary.

## Access and requests

Give Dashboard a dedicated private HTTPS origin. Forward HTTP Basic
credentials only to Dashboard over an isolated hop. Sign in as `viewer`.
Disable proxy caching and request logging. Keep secret files outside the
repository and use distinct credentials for each role.

| Dashboard setting | Purpose |
|---|---|
| `DASHBOARD_LISTEN` | Defaults to `127.0.0.1:8091`. Restrict any other bind to the private proxy network. |
| `DASHBOARD_PASSWORD_FILE` | Viewer password for Dashboard alone. |
| `DASHBOARD_CORE_URL`, `DASHBOARD_CORE_TOKEN_FILE` | Core control origin and dedicated bearer token with only the [`read` scope](../../README.md#the-scopes). |
| `DASHBOARD_BRIDGE_URL`, `DASHBOARD_BRIDGE_TOKEN_FILE` | Optional pair for the private Bridge status origin and its separate dashboard bearer token. |

| Request to Dashboard | Access | Result |
|---|---|---|
| `GET /healthz` | No login | Only `ok` and a newline. Checks Dashboard liveness without contacting either source. |
| `GET /api/version` | Viewer | JSON object with Dashboard's own `version` string. |
| `GET /api/core` | Viewer | Core summary from a server-side `GET /api/dashboard/v1`. |
| `GET /api/bridge` | Viewer | Current jobs from a server-side `GET /api/dashboard/v1` on Bridge when configured. |

Only configured origins and fixed paths are eligible. Reject queries and
writes. Never relay browser credentials, cookies or arbitrary headers.
Bound request time and response size, refuse redirects and build fresh
JSON from the allowed fields below. Use `Cache-Control: no-store`. Keep
raw upstream bodies and errors, credentials, tracker URLs, file paths,
hashes, job identifiers and IP addresses out of viewer responses and logs.

## Core summary

- `version` identifies the Core build. `uptime_seconds` counts whole seconds
  since startup. `open_sessions` counts registry entries. Playback needs
  separate confirmation.
- `swarm` is null before the first sample. `active` counts open torrents.
  `peers` and `seeders` sum connections across them. Unknown seeder totals
  remain null. `rate_bps` measures useful download **bytes per second**.
  `age_seconds` measures time since sampling began. Core normally samples
  every 15 seconds. Mark a sample stale after 45 seconds, even if the HTTP
  request just succeeded.
- `memory` describes RAM read-ahead. `used_bytes` counts cached payload,
  `active_bytes` the payload in chunks accessed in the last 120 seconds
  and `budget_bytes` the effective limit. `entries` counts chunks.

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

## Viewing and privacy

Poll only while the view is visible. Distinguish an unconfigured Bridge,
an unavailable source, an unknown value and a measured zero. Keep the
other source usable. Never fall back to probing a service or scraping
its operator pages when a version lacks a compatible endpoint.

Show signed-in viewers full safe media titles, episode names and sanitized
device names where available. Render names as text. Read bounded library
metadata only on demand with Core's `read` scope. Use existing local
artwork or a placeholder. No background collection, media reads, torrent
wakes, tracker or provider probes, LAN discovery, public IP lookups,
remote artwork, analytics or CDNs. Dashboard offers no admin proxy.
