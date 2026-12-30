# Install Flodni Dashboard privately

[Dashboard](../../dashboard/README.md) · [Documentation](../README.md)

**Operator example.** Run Dashboard as a separate unprivileged container on
a Linux Docker host with Compose. The
[example](../../dashboard/compose.example.yaml) starts only Dashboard. It
publishes no ports and mounts only the viewer password. Add a separate
file for each source you want to enable.
Dashboard needs no media, state directory, Docker socket or FUSE device.

<a name="planned-release-pairing"></a>

## Release pairing

[Dashboard source 2026.12.12](../../dashboard/VERSION) targets Core
`2026.12.40` and [Bridge `2026.12.8`](../bridge/compatibility.md).
The [Cache view](cache.md#reading-the-bars) uses Core's optional playback
measurements for
[shared buffers](../development/releases.md#shared-playback-buffers).
Before updating Core or Bridge, check the
[backup and rollback requirements](../development/releases.md).
The optional read-only [catalog maintenance](usenet.md#catalog-maintenance)
report uses the existing Core summary. Older summaries still work.

[Plex details for multiple opens](playback-api.md#optional-plex-sessions)
require support in both Core and Dashboard. Existing fields support the
[session timeline](playback.md#session-timeline),
[import comparisons](imports.md#keep-your-place) and
[submission dates](trends.md).

The published measurement update paired Core `core-v2026.12.30` and
Dashboard `dashboard-v2026.12.2` with Bridge `bridge-v2026.12.3`.
It added [aggregate traffic](traffic.md) and [session activity](activity.md).
Follow the [Core image migration](../deploy/upgrades.md#core-image-migration)
when moving from the former package. Core reports `v2026.12.30` to
Dashboard.

[Dashboard 2026.12.4](https://github.com/Dezoxy/flodni/releases/tag/dashboard-v2026.12.4)
shipped the redesign of all nine views and [navigation](interface.md).
Playback separates concurrent streams into rows on desktop and cards on
mobile. No Core or Bridge upgrade is needed to run Dashboard.

[PR #482](https://github.com/Dezoxy/flodni/pull/482)
added the live pump marker in Dashboard `2026.12.5`. It appears when Core
supplies [`pump_offset`](playback-api.md#reading-a-row). With older Core
builds, Pump position shows a dash and the marker is absent.

Dashboard `2026.12.6` added
[reader details](live-network.md#inspect-a-reader) to Live network
using existing Core session data. No new credentials
or media mounts are required. Without visible confirmed sessions,
the diagram keeps the Readers total. Viewer names remain optional.

Dashboard `2026.12.7` added [Screening Room](overview.md) to
Overview using the existing Core summary. Text and measurements need
no new routes or tokens. Browsers without a saved theme start in
**Dark**. Select **Auto** to follow the system appearance.

Dashboard `2026.12.8` added [Reliability](reliability.md) and
[engine health](cache.md#engine-memory-and-waits) using the existing
Core summary. Playback and Live network can
[estimate coverage](activity.md#reading-estimated-coverage) from measured
delivery and contiguous bytes ahead. These estimates describe local file
availability. The player has its own buffer.

Bridge `2026.12.6` can supply
[Usenet admission](usenet.md#bridge-admission) and
[mounted checks and removals](imports.md#since-bridge-started). These
counts reset on Bridge restart. Use [Import trends](trends.md) for daily
staging events and final client outcomes. A removal before staging
cannot establish why the job ended.

The optional Dashboard image uses `ghcr.io/dezoxy/flodni-dashboard`.
Each service has its own release process. The Dashboard
[qualification checks](releasing.md) are implemented in source. Verify
publication and the actual image digests separately before deployment.

### Upgrading an existing installation

Keep the existing private origins and tokens. Missing optional fields
leave the corresponding measurements unavailable. Check the
[asset list](contracts.md#http-contract) at the private HTTPS proxy.
Include authenticated `GET /share.mjs` alongside `/reliability.css` and
`/reliability.mjs`. Reload open tabs and verify
[screen sharing](interface.md#screen-sharing) before sharing a window.

With Bridge configured, check the
[page route and headers](#configure-the-private-https-proxy) using
**Load all jobs** when the [Imports](imports.md) list is truncated.
A successful summary alone cannot verify paging.

For [Service health history](contracts.md#service-health), preserve
`X-Flodni-Health: 1` on `GET /api/version`. Older Dashboard versions or
proxies that strip this header still support browser timing checks.

Core restarts clear the in-memory traffic and engine charts. Allow two
samples for rates to appear. A quiet interval can show zero. A compatible
Core can retain up to 30 UTC days of confirmed torrent outcomes across
restarts. Reliability needs the optional `playback_history` field and
permission to see sessions. Missing days have unknown coverage.

After the upgrade, check [Service health](interface.md) for the installed
Dashboard version and the expected versions of the connected sources.
A successful version check alone cannot confirm playback.
With an existing read, check [Playback](playback.md) for delivery and
[Overview](overview.md) for history. Cache hits can serve data without
a matching download. Only a verified cache filesystem can report space.
Each visible monitoring tab with automatic updates running requests Core
every two seconds when the previous request has finished.
[Pause updates](interface.md#pause-updates) stops automatic requests.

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
3. Configure the [private HTTPS proxy](#configure-the-private-https-proxy)
   before connecting a browser. Keep this origin exclusive to Dashboard.
4. Sign in with HTTP Basic as `viewer`. Dashboard sets no cookies. Browsers
   may remember these credentials. Close the private session after use.

## Prepare the host

1. Choose a [qualified Dashboard release](releasing.md). Verify the
   provenance and record its version and full image digest. A source
   version alone does not establish that a release exists. Keep the last
   working digest, Compose files and credential file references for rollback.
2. Use an existing user-defined Docker bridge created with `--internal`.
   Restrict membership to Dashboard, the private HTTPS proxy and any
   configured sources. An external network in Compose means the operator
   manages its lifecycle. Check its isolation separately. Do not attach
   Dashboard to a second network. The example listens on all container
   interfaces so the proxy can reach port 8091. Restrict inbound traffic
   to the proxy, including on the host. Internal networks alone do not
   prevent connections between members.
3. Copy the example to a private deployment directory outside this
   repository as `compose.example.yaml`. Run the following commands there.
   Use an unlogged administrative shell with tracing off. Export only
   file paths, origins, the network name and the digest.

```sh
export DASHBOARD_IMAGE_SHA256='<64 lowercase hex digits after sha256:>'
export DASHBOARD_NETWORK='<existing private network name>'
export DASHBOARD_PASSWORD_PATH=/etc/flodni-dashboard/viewer-password
docker network inspect --format '{{.Driver}} {{.Internal}}' "$DASHBOARD_NETWORK"
```

Continue only if this prints `bridge true` and you have checked membership
and firewall rules. A shared application network with unrelated containers
is unsuitable. Attach the proxy and sources through their own deployment
configuration. Give each a unique private DNS alias on this network.

On a rootful Linux host without user namespace remapping, install each
secret from a protected file with mode `0400` and owner `65534:65534`.
Keep the parent directory root-only. Provision the same
[viewer password](#private-listener-and-login) in the viewer's password
manager. The following commands assume root and a private provisioning
directory outside the checkout.

```sh
install -d -m 0700 /etc/flodni-dashboard
install -m 0400 -o 65534 -g 65534 /secure/input/viewer-password "$DASHBOARD_PASSWORD_PATH"
```

With remapped users, grant the host identity mapped to container UID
65534 read access instead. File bind mounts retain host permissions.
Keep secret values out of Compose, environment variables, command lines,
logs and the repository.

## Configure the private HTTPS proxy

- Give Dashboard a dedicated private HTTPS origin with a trusted
  certificate. Point private DNS at the proxy. Reject unexpected hosts
  and block public access. Resolve `flodni-dashboard` on the internal
  network and forward to `http://flodni-dashboard:8091`. Re-resolve the
  service name after a container replacement.
- Preserve the original HTTP `Host` exactly, including any nondefault
  HTTPS port. For example, a request to `https://dashboard.example:8443`
  must arrive with `Host: dashboard.example:8443`. Preserve the single
  `Authorization` header and any `Origin`, `Referer` and `Sec-Fetch-Site`
  headers. Dashboard checks the browser origin against `https://` plus
  that host. Basic credentials are readable on the internal HTTP hop.
- For [administration](administration.md), allow only the additional
  routes and methods listed there. For viewer access, forward only
  exact GET paths without queries. Allow `/api/version` and
  the configured `/api/core` and `/api/bridge` routes. Restrict `/healthz`
  to the proxy's private health checker. Allow `/` and the exact local
  [asset paths](contracts.md#http-contract) for your version.
  With Core configured, allow `/api/movies` and `/api/tv` for the
  [library](library-api.md). Keep both source listeners and
  `/api/dashboard/v1` outside the viewer proxy. Point health checks at
  the correct service. Core uses `/api/live`, Dashboard uses `/healthz`.
- With Bridge configured, allow `GET /api/bridge/imports` for
  [full backlog searches](imports.md). Preserve `X-Flodni-Page` and
  `X-Flodni-Batch`. Keep Bridge's `/api/dashboard/v1/imports` private.
  Every viewer can load all screened titles.
- For optional [Plex artwork](playback-api.md#optional-plex-artwork),
  allow the exact viewer path `GET /api/artwork` without a query.
  Preserve `X-Flodni-Artwork` unchanged and Dashboard's `img-src blob:`
  policy. Keep Core's `/api/dashboard/artwork` private.
- Disable access logs, request and response capture, caching, CORS and
  external scripts, fonts or artwork. Rate-limit logins and set connection
  and request timeouts. Keep headers, queries, URLs, media titles and player
  labels out of diagnostics.

<a name="choose-sources"></a>

## Optional sources

The base file works alone for a health and login check.
Configure each source with both settings or leave both unset.

| Origin | Credential file | Required access |
| --- | --- | --- |
| `DASHBOARD_CORE_URL` | `DASHBOARD_CORE_TOKEN_FILE` | Dedicated Core bearer token with the `read` scope only |
| `DASHBOARD_BRIDGE_URL` | `DASHBOARD_BRIDGE_TOKEN_FILE` | Dedicated Bridge bearer token on its private Dashboard API listener |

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

Use a certificate trusted by the image for HTTPS. Never use `localhost`
to reach a sibling container. See the
[request limits](contracts.md#source-requests) for summaries and library lists.

### Core

Use a Core build with the [Dashboard summary](core.md) and scoped
authentication. The control listener uses `metrics_port` (default 9080).
Give it the private alias `flodni`. Include that name in Core's
`allowed_hosts` or the overriding `MKV_PROXY_ALLOWED_HOSTS`, preserving
other callers' names.

Create a separate read-only caller offline with the Core CLI.

```sh
(
  set -eC
  umask 077
  flodni auth new-token --name dashboard --scopes read > /secure/input/dashboard-issued
  sed -n '1p' /secure/input/dashboard-issued > /secure/input/core-token
)
```

The commands require new output files. Protect both as credentials.
Line one of `dashboard-issued` supplies the bare Dashboard token. Add
the JSON entry on line two to the existing `tokens` array in Core's
`auth_tokens_file`. Core loads the file at startup. Follow the
[scoped token migration](../deploy/authentication.md#scoped-tokens-auth_tokens_file)
if Core still uses a shared token. Combining the two modes stops startup.
The `read` scope also grants other Core reads, including library metadata.
Keep the caller separate from Bridge and administrator credentials.

Leave [player labels](playback-api.md) off unless every Core caller with
`read` access and every Dashboard viewer may see room or person names.
To opt in, set `FLODNI_DASHBOARD_PLAYER_LABELS=1` on Core and restart
Core during a maintenance window. Remove it and restart Core to opt out.
Webhook names expire from the summary after 30 minutes.

[Plex session polling](playback-api.md#optional-plex-sessions) is another
opt-in. Review access to playback times, client types and screened titles
before setting `FLODNI_DASHBOARD_PLEX_SESSIONS=1` on Core. It requires
control authentication, Core's configured Plex URL and token, and exact
path matches. Check `plex_path_map` when mount paths differ. During
eligible opens Core polls Plex every five seconds, even with no viewer
tab open. Player names still require the label setting. Remove the
polling variable to disable it. Restart Core after changing either
setting. Dashboard needs no Plex credentials.

To show [Plex viewers](playback-api.md#optional-plex-viewers) on Overview,
Live network and Playback, also set `FLODNI_DASHBOARD_PLEX_VIEWERS=1` on
Core and restart. Leave it off unless every Core reader and Dashboard
viewer may see account or profile names alongside viewing activity.

To show backdrops on Overview, enable Plex sessions, set
`FLODNI_DASHBOARD_PLEX_ARTWORK=1` on a compatible Core and restart it.
Review who can see artwork and whether Plex may contact its providers.
Core can prepare images even when no viewer has Dashboard open.
Remove the flag and restart Core to stop this work.

```sh
export DASHBOARD_CORE_URL=http://flodni:9080
export DASHBOARD_CORE_TOKEN_PATH=/etc/flodni-dashboard/core-token
install -m 0400 -o 65534 -g 65534 /secure/input/core-token "$DASHBOARD_CORE_TOKEN_PATH"
```

Save this as `compose.core.yaml`.

```yaml
services:
  flodni-dashboard:
    environment:
      DASHBOARD_CORE_URL: "${DASHBOARD_CORE_URL:?set the private Core control origin}"
      DASHBOARD_CORE_TOKEN_FILE: /run/secrets/core-token
    volumes:
      - type: bind
        source: "${DASHBOARD_CORE_TOKEN_PATH:?set the absolute Core read token file path}"
        target: /run/secrets/core-token
        read_only: true
        bind:
          create_host_path: false
```

### Optional Bridge

**Every Dashboard viewer can see release titles.** If replacing the old
Bridge page, [review access and migrate](../bridge/status.md) first.
The current Bridge API requires no Bridge viewer password.

Enable the [Bridge dashboard API](../bridge/dashboard.md#dashboard-api)
on a private listener. Set `BRIDGE_UI_PORT=8081` if distinct
from its download port, `BRIDGE_UI_BIND` to Bridge's reserved private IPv4
address on this network and `BRIDGE_DASHBOARD_API=1`. Give Bridge the alias
`flodni-bridge`. Keep the listener unpublished. Loopback alone cannot serve
a separate Dashboard container.

Mount a unique random token at `KEY_DIR/bridge-dashboard-token` on
Bridge. The default `KEY_DIR` is `/run/secrets`. Bridge validates the
token at startup. Give Dashboard a read-only copy of that token. Keep the
source configuration changes and restarts in their own maintenance windows.

```sh
export DASHBOARD_BRIDGE_URL=http://flodni-bridge:8081
export DASHBOARD_BRIDGE_TOKEN_PATH=/etc/flodni-dashboard/bridge-token
install -m 0400 -o 65534 -g 65534 /secure/input/bridge-dashboard-token "$DASHBOARD_BRIDGE_TOKEN_PATH"
```

Save this as `compose.bridge.yaml`.

```yaml
services:
  flodni-dashboard:
    environment:
      DASHBOARD_BRIDGE_URL: "${DASHBOARD_BRIDGE_URL:?set the private Bridge API origin}"
      DASHBOARD_BRIDGE_TOKEN_FILE: /run/secrets/bridge-token
    volumes:
      - type: bind
        source: "${DASHBOARD_BRIDGE_TOKEN_PATH:?set the absolute Bridge token file path}"
        target: /run/secrets/bridge-token
        read_only: true
        bind:
          create_host_path: false
```

## Start and verify

Stage the exact verified image on the host. Compose never pulls it
implicitly. Confirm the printed version matches the release.

```sh
image="ghcr.io/dezoxy/flodni-dashboard@sha256:$DASHBOARD_IMAGE_SHA256"
docker image pull "$image"
docker run --rm --network none --read-only "$image" --version
dashboard_compose() {
  docker compose --env-file /dev/null -p flodni-dashboard -f compose.example.yaml "$@"
}
```

Choose one file set. The minimal check uses the base file alone.

```sh
dashboard_compose config --quiet
dashboard_compose up -d
```

For Core, add its file to both commands.

```sh
dashboard_compose -f compose.core.yaml config --quiet
dashboard_compose -f compose.core.yaml up -d
```

For both sources, include both files. Omit the Core file for Bridge alone.

```sh
dashboard_compose -f compose.core.yaml -f compose.bridge.yaml config --quiet
dashboard_compose -f compose.core.yaml -f compose.bridge.yaml up -d
```

Check for `200` and `ok` on the private health check. That confirms only
the HTTP listener. From a private client check the HTTPS origin with curl.
Leave the password prompt interactive.
Expect `401`, then the installed version, then `200` for each enabled source.
Run only the source checks you configured. Open the private origin and
sign in as `viewer` using HTTP Basic. [Overview](overview.md) opens first
and needs Core for its measurements. Check each configured source in
[Service health](interface.md). Close the private browser session after
use to clear remembered credentials.

```sh
origin=https://dashboard.example:8443
curl -sS -o /dev/null -w '%{http_code}\n' "$origin/api/version"
curl -fsS --user viewer "$origin/api/version"
curl -sS --user viewer -o /dev/null -w '%{http_code}\n' "$origin/api/core"
curl -sS --user viewer -o /dev/null -w '%{http_code}\n' "$origin/api/bridge"
```

## Diagnose and roll back

- Startup failure usually means an unreadable secret, incomplete source
  pair, invalid origin or reused credential. Verify host permissions and
  mount paths without printing file contents. Recreate Dashboard after
  replacing a mounted file so it reads the new inode.
- A `403` can indicate a rewritten host or browser origin. A `404` can mean
  a disabled source, unsupported path or unexpected query. HEAD returns
  `405`. See the [HTTP contract](contracts.md#http-contract).
- A fixed `502` can indicate private DNS failure, a refused credential,
  a redirect, an incompatible source or a busy service. Check the source's
  listener, host allowlist, scope and
  [request limits](contracts.md#source-requests). The other source can
  remain available.
- To roll back, restore the previous qualified digest, compatible files
  and credential references. Stage that digest and repeat the same
  validation and start commands with `up -d --force-recreate`. Verify
  health, login and each enabled source again. Dashboard writes no state.
  To withdraw it, disable its proxy route and replace `up -d` with
  `stop` in the same command. Leave the network and sources intact.
