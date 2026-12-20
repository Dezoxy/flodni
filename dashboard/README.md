# Flodni Dashboard

**Implemented in source.** Dashboard is an independent Go service with its
own [module](go.mod), process and [version](VERSION). This first build has
two endpoints and no UI. It makes no upstream requests and needs no Core
or Bridge credentials, databases, mounts or services. It writes no state.
The source version alone says nothing about a published image or deployment.

## Build and check

Run inside `dashboard/` with Go 1.26.10 or later. This module uses only
the standard library. Run its checks separately from the Core module.

```sh
go test -race ./...
go vet ./...
go run . --version
build_dir=$(mktemp -d)
go build -o "$build_dir/flodni-dashboard" .
```

`--version` prints the embedded Dashboard version and exits without
reading credentials or opening a socket. Rebuild after changing `VERSION`.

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

## HTTP contract

| Request | Access | Response |
| --- | --- | --- |
| `GET /healthz` | No login | `200` with `ok` and a newline, for process liveness only |
| `GET /api/version` | Viewer | `200` with JSON such as `{"version":"2026.12.0"}` |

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
