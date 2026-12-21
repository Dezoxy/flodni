# Flodni Dashboard

**Implemented in source.** Dashboard is an independent Go service with its
own [module](go.mod), process and [version](VERSION). It can read Core and
Bridge independently on demand. The [viewer](../docs/dashboard/interface.md)
and Dashboard health and version endpoints work with both sources unset.
The service needs no database or media mounts and writes no state.
The source version alone says nothing about a published image or deployment.

## Build and check

Run inside `dashboard/` with Go 1.26.10 or later. This module uses only
the standard library. Run its checks separately from the Core module.

```sh
go test -race ./...
go vet ./...
node --test web-test/*.test.mjs
go run . --version
build_dir=$(mktemp -d)
go build -o "$build_dir/flodni-dashboard" .
```

`--version` prints the embedded Dashboard version and exits without
reading credentials or opening a socket. Rebuild after changing `VERSION`
or the embedded [web assets](assets.go). Browser tests use Node.js 20.19
or later. Running the viewer requires only the Dashboard binary.

## Private listener and login

1. Set `DASHBOARD_PASSWORD_FILE` to a protected file outside the repository.
   Use a unique random password for Dashboard alone. Supply one nonblank
   line of printable UTF-8, optionally ending in LF or CRLF. Spaces are
   significant. The service reads the file at startup. Restart Dashboard
   after rotation. An unreadable or invalid password file stops startup.
2. Run the binary without arguments. `DASHBOARD_LISTEN` defaults to
   `127.0.0.1:8091`. Override the address only on a private network
   restricted to your proxy. A failed bind stops startup. Never publish
   this plain HTTP port. Basic credentials are readable on this hop.
3. Give Dashboard a dedicated HTTPS origin. At the proxy, allow only its
   configured host and the exact GET paths below. Keep health checks
   private. Pass the original Host including any nondefault port, the
   Authorization header and browser origin headers unchanged. Disable
   caching and request logging, including headers and queries. Apply
   login rate limits and connection timeouts. Do not share the origin
   with other applications or enable CORS.
4. Sign in with HTTP Basic as `viewer`. Dashboard sets no cookies. Browsers
   may remember these credentials. Close the private session after use.

## Optional sources

Configure each source with both settings or leave both unset.

| Origin | Credential file | Required access |
| --- | --- | --- |
| `DASHBOARD_CORE_URL` | `DASHBOARD_CORE_TOKEN_FILE` | Dedicated Core bearer token with the `read` scope only |
| `DASHBOARD_BRIDGE_URL` | `DASHBOARD_BRIDGE_TOKEN_FILE` | Dedicated Bridge dashboard bearer token on its private status listener |

Use a distinct trusted HTTP or HTTPS origin per service, with an optional
port and no credentials, path, query or fragment. A trailing slash is
accepted. Use HTTPS unless the network hop is isolated. Disable header
and body logging on these routes. Titles can reveal viewing habits.

Mount separate, protected files outside the repository. Supply the bare
token with at most one final LF. Use Core's `flodni auth new-token` format
(`fl_` and 43 base64url characters). Scope enforcement belongs to Core.
Bridge expects 32 to 4096 visible ASCII characters with no spaces. Never
reuse the viewer password or another source token. Missing pairs, invalid
origins, invalid token formats and reused credentials stop startup. Restart
Dashboard after rotation. Startup makes no source requests.

Dashboard sends a fresh bearer-authenticated `GET /api/dashboard/v1` for
each Core or Bridge summary. Each source allows four concurrent summary
requests and up to four connections to its host. The summary body limit
is 256 KiB. Movies and TV use a separate shared slot for one Core list
request at a time. The [library API](../docs/dashboard/library-api.md)
limits the list body to 32 MiB and each stub to 64 KiB. It validates the
full list and returns at most 50,000 entries with a truncation flag.

All source requests use a five-second timeout, including separate
two-second limits on dialing and the TLS handshake. Response headers
are limited to 16 KiB. No browser headers, environment proxies, redirects
or compressed responses are used. Unconfigured routes return `404`.
Busy, incompatible or unavailable sources return a fixed `502` response.
Check that the configured source supports the endpoint and accepts its
token. The other source remains available independently.

## HTTP contract

| Request | Access | Response |
| --- | --- | --- |
| `GET /healthz` | No login | `200` with `ok` and a newline, for process liveness only |
| `GET /` | Viewer | Read-only Dashboard shell |
| `GET /style.css`, `GET /app.mjs` | Viewer | Shared stylesheet and module |
| `GET /overview.css`, `GET /overview.mjs` | Viewer | Overview assets |
| `GET /live-network.css`, `GET /live-network.mjs` | Viewer | Live network assets |
| `GET /playback.css`, `GET /playback.mjs` | Viewer | Playback assets |
| `GET /cache.css`, `GET /cache.mjs` | Viewer | Cache assets |
| `GET /usenet.css`, `GET /usenet.mjs` | Viewer | Usenet assets |
| `GET /trends.css`, `GET /trends.mjs` | Viewer | Import trends assets |
| `GET /movies-tv.css`, `GET /movies-tv.mjs` | Viewer | Movies and TV assets |
| `GET /imports.css`, `GET /imports.mjs` | Viewer | Imports assets |
| `GET /api/version` | Viewer | `200` with JSON such as `{"version":"2026.12.3"}` |
| `GET /api/core` | Viewer | Core version, uptime, session count, swarm, memory and optional traffic, playback, cache and Usenet details |
| `GET /api/bridge` | Viewer | Bridge version, job count, truncation flag, up to 200 current jobs and optional daily history |
| `GET /api/movies` | Viewer | Movie stubs from Core `GET /api/library/list?type=movies` |
| `GET /api/tv` | Viewer | Episode stubs from Core `GET /api/library/list?type=tv` |

The [shell](../docs/dashboard/interface.md) loads view assets on demand.
Opening `/` selects [Overview](../docs/dashboard/overview.md). Overview,
Live network, Playback, Cache and Usenet poll Core every two seconds
while visible. Bridge history in Usenet refreshes on demand.
Navigation fragments stay in the browser. Serve all asset paths through
the same authenticated HTTPS origin. There is no fallback page for
unrecognized paths.

The [projection](sources_projection.go) emits only known fields. Dashboard
2026.12.2 accepts Core Git tags such as `core-v2026.12.30` and returns
the binary version `v2026.12.30` to existing viewers. Core development
builds report `dev` without a revision hash. Unknown swarm samples and
seeder counts stay null. Optional session data requires both
`sessions_visible` and `sessions`, with up to 64 rows. A hidden list must
be empty even when the total is positive. Unsafe titles become
`Hidden title`.

The [planned pairing](../docs/dashboard/install.md#planned-release-pairing)
adds [aggregate traffic](../docs/dashboard/traffic.md) and
[session activity](../docs/dashboard/activity.md). Older Core versions
can omit these groups. Core retains up to one hour of traffic in memory.
[Optional Plex matching](../docs/dashboard/playback-api.md#optional-plex-sessions)
runs on Core. Dashboard needs no Plex credential. Review viewer access
before enabling playback details or player names.

Bridge stages and client outcomes remain separate.
[Import trends](../docs/dashboard/trends.md) uses up to 120 daily rows
grouped by application and protocol across 30 UTC dates including today.
Missing, busy or degraded history leaves current jobs available.

Other methods return `405`, including HEAD. Browser requests marked
cross-site or same-site return `403`. When supplied, `Sec-Fetch-Site`
must be `same-origin` or `none`. Origin and Referer must match the dedicated
HTTPS origin. Duplicate origin headers are rejected. Clients without
browser metadata can connect, so keep the proxy boundary in place.

Every other GET requires exactly one valid Basic login or returns `401`.
After login, unknown paths, encoded variants and queries return `404`.
Responses prohibit caching, framing and referrer disclosure. The content
security policy permits scripts, styles and connections only from the same
origin. Dashboard omits HTTP request logs and raw server diagnostics.

The header, read, write and idle timeouts are 5, 10, 15 and 60 seconds
respectively. SIGINT and SIGTERM allow up to 20 seconds to finish requests.
