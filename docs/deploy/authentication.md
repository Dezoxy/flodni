# Core authentication and Dashboard access

<a name="authentication-and-the-control-panel"></a>

[Documentation](../README.md)

For browser administration,
[move to Dashboard](#move-browser-access-to-dashboard).
Core's private service APIs continue to accept bearer tokens.

## Scoped tokens (`auth_tokens_file`)

One shared `api_token` grants full service API access. A tokens file gives
each caller its own token with only the scopes it needs, so a leaked webhook
URL cannot write the configuration. The file holds names, scopes and
SHA-256 hashes. Core reads it at startup and never writes it.

Make a token and its entry, offline (no daemon, no file written):

```sh
flodni auth new-token --name webhook --scopes webhook
```

Line 1 of stdout is the token, shown once: give it to the caller. Line 2 is the
entry; add it to the `tokens` array of the file:

```json
{"tokens": [{"name": "webhook", "scopes": ["webhook"], "sha256": "<64 hex characters>"}]}
```

`new-token` hashes the token for you: the entry's `sha256` is the SHA-256 of the
token, hex (`printf %s "$TOKEN" | sha256sum` gives the same). A token is 256
random bits, so a plain hash is enough; a hand-hashed short password is outside
the model, which is why `new-token` is the only supported way to make one. The
file can be mounted read-only and backed up without leaking a credential.

### The scopes

A token holds one or more of nine scopes. `admin` implies all the others; no
other scope implies another (a `library` token cannot read sessions unless it
also holds `read`).

| Scope | What it opens |
| --- | --- |
| `webhook` | The two play webhooks (`POST`), the only routes that take `?token=`. |
| `metrics` | `GET /metrics*` on the control port. |
| `read` | Health detail, the startup report, sessions, the [Dashboard summary](../dashboard/core.md), optional [Plex artwork](../dashboard/playback-api.md#optional-plex-artwork), the library list, file, audit and file-action previews. |
| `library` | Library add, remove, confirm, inspect, opt-in torrent header checks, release warm policy and Usenet admission, availability checks and status. |
| `file_action` | Dispatch one previewed library file action. |
| `scrape` | `POST /api/torrents/scrape` and its status. |
| `engine` | The control port's library probe and the engine's torrent list, active and get, settings get, cache and streaming routes. `/stream` plays or reports a hash the engine already holds and never adds by link. |
| `upload` | `POST /torrent/upload`, which adds a torrent. |
| `admin` | Everything above, plus config reads and writes, restart, warmup evict, the engine's settings set, torrent add and removal on the engine, shutdown, and `/stream` that adds. |

`GET /api/live`, `GET /api/health` and the engine's `GET /echo` need no
credential. Unlisted routes, methods and engine actions require `admin`.
The separate Dashboard administration routes under `/api/dashboard/admin/`
also require a verified proxy identity on Core's administrator list.
A bearer token alone cannot authorize them.

The [live reader sample](../operations/logging.md#live-reader-quality) at
`GET /api/sessions/quality` requires an authenticated identity with `read`.
On an open listener Core refuses this request with HTTP 403, even if a
client sends a bearer header. A metrics-only token cannot read this sample.
The endpoint is off by default and returns HTTP 404 to authorized readers
until enabled. For example, add this to the Core service in Compose and
recreate the container.

```yaml
environment:
  FLODNI_SESSION_QUALITY: "1"
```

Only the exact value `1` enables the endpoint. Removing the variable and
recreating Core disables it. Aggregate metrics work independently.

[Plex player labels](../dashboard/playback-api.md) are off by default.
Setting `FLODNI_DASHBOARD_PLAYER_LABELS=1` on Core can expose a room or
person's name to **every Core reader with the `read` scope** and every
viewer of a connected Dashboard. Review those permissions before opting in.

[Plex session polling](../dashboard/playback-api.md#optional-plex-sessions)
is a separate opt-in. Set `FLODNI_DASHBOARD_PLEX_SESSIONS=1` and restart
Core to share matched playback times, client type and screened media
titles with the same readers. Core reuses its configured Plex URL and
token. The player name still needs the separate label setting.

With polling enabled, `FLODNI_DASHBOARD_PLEX_VIEWERS=1` on Core exposes
[Plex account or profile names](../dashboard/playback-api.md#optional-plex-viewers)
alongside matched playback activity to all those readers. This is off
by default and independent of device labels. Restart Core after changing it.

With polling enabled, `FLODNI_DASHBOARD_PLEX_ARTWORK=1` lets the same
readers retrieve backdrops for matched playback. Images can reveal
titles even without viewer labels. Plex may contact its providers.
This option is off by default and requires a Core restart.

### One token per caller

Give each caller the scopes it needs and nothing more; no caller needs `admin`
day to day.

| Caller | Scopes |
| --- | --- |
| a media bridge that files titles | `library`, `upload` |
| a health job that retries dead swarms | `read`, `scrape`, `engine`, `library` |
| a removal job | `library` |
| a playback guard that checks sessions and torrent health (`GET /api/sessions`, `GET /api/torrents/health`; `GET /api/health` is open and needs no token) | `read` |
| an operator CLI | `library`, `upload`, `engine`, `metrics` |
| a webhook sender that cannot set headers (the `?token=` form) | `webhook` |
| a metrics scraper | `metrics` |
| Dashboard monitoring | `read` |
| Dashboard Settings | A signed proxy assertion for an allowed administrator |
| the break-glass credential | `admin`, kept offline |

`GET /api/library/list` needs `read`. If the identity provider is down,
use the offline `admin` token with the private Core service APIs. Keep
that token out of Dashboard and the browser.

A configuration that uses the tokens file and the proxy sign-in looks like this
(the `auth_jwt` values show Cloudflare Access; see "Proxy-signed identity (IdP
mode)" below for what is checked and how the keys are fetched):

```json
{
  "auth_tokens_file": "/run/secrets/flodni-tokens.json",
  "auth_jwt": {
    "issuer":   "https://<team>.cloudflareaccess.com",
    "audience": "<application audience tag>",
    "jwks_url": "https://<team>.cloudflareaccess.com/cdn-cgi/access/certs",
    "header":   "Cf-Access-Jwt-Assertion",
    "allowed_emails": ["admin@example.com"]
  }
}
```

Replace the sample address with the administrators you intend to admit.
Migrate from the shared token in this order. Core refuses to start with
both token settings enabled.

1. Make one token per caller with `flodni auth new-token` and put the entries in
   the file. Keep one `admin` token offline as the break-glass credential.
2. Move each caller to its own token: the media server's webhook URL to a
   `webhook`-only token (the only kind `?token=` accepts), the scraper to a
   `metrics` one, the bridge to `library` and `upload`, and so on. Do this
   before the restart if the callers can hold both; a caller still sending the
   old `api_token` is refused after it.
3. Remove `api_token` from `config.json` and from `FLODNI_API_TOKEN`.
4. Set `auth_tokens_file` in `config.json` (or `FLODNI_AUTH_TOKENS_FILE`, which
   wins) and restart. Check `GET /api/startup`: `auth.mode` is `scoped`.

To return to the shared token, disable Dashboard administration, remove
`auth_jwt` and `auth_tokens_file` (including environment overrides), restore
`api_token` and restart Core. Restore each caller's matching credentials.

A token is `fl_` plus 43 characters. A name matches `[a-z0-9][a-z0-9_-]{0,31}`
(`internal` is reserved). Scopes are `admin`, `engine`, `file_action`,
`library`, `metrics`, `read`, `scrape`, `upload` and `webhook`. The `admin`
scope implies all the others. To
rotate, add the new entry, move the caller to the new token, remove the old
entry and restart. The file's keys are exact and lower case (`tokens`, `name`,
`scopes`, `sha256`); any other spelling stops the start.

Both servers (the control port and the engine's 8090 and TLS port) enforce the
scopes from one route table, and deny by default: a route, method or engine
action the table does not list needs `admin`. The engine port reads the bearer
header only. A token may ride in `?token=` only on the two webhook routes and
only if its scopes are exactly `webhook`; anywhere else the parameter is refused
(`query_not_allowed`) without a lookup. A verified `auth_jwt` assertion is
`admin` on the control port, and its non-GET requests need an `Origin` of the
same host and port, `Sec-Fetch-Site: same-origin` when present, and
`Content-Type: application/json`. Set `auth_panel_https` to true at startup
(default false) to require an HTTPS origin even when a proxy terminates TLS.
Core also requires HTTPS when the request uses TLS or the first
`X-Forwarded-Proto` value is `https`. Proxy-authenticated GETs refuse
`Sec-Fetch-Site: cross-site`.

`flodni_auth_refusals_total{route,scope,reason}` counts every refusal of both
gates, in every mode. `route` is the route pattern from the table (never a raw
path), `unmatched` for a path no row names, or `pre_route` for a refusal by the
engine's outer gate, which runs before routing; `scope` is the scope the route
needs (empty for `pre_route`), never the presented token's, so no name or token
can become a label. `reason` is one of:

| Reason | Meaning |
| --- | --- |
| `missing` | No credential on a route that needs one. |
| `invalid` | A credential was presented and is wrong (unknown token, bad shape). |
| `scope` | A valid token without the scope the route needs. |
| `query_not_allowed` | A `token` query parameter where it is not allowed, or on a webhook with a token that holds more than `webhook`. |
| `body` | The engine's action peek refused the body (too large, unparsable, encoded). |
| `csrf` | The `Origin`, `Sec-Fetch-Site` or `Content-Type` rule for a proxy-authenticated request. |
| `jwt_malformed`, `jwt_alg`, `jwt_unknown_kid`, `jwt_keys_unavailable`, `jwt_signature`, `jwt_issuer`, `jwt_audience`, `jwt_expired`, `jwt_not_yet_valid`, `jwt_claims` | A proxy assertion was present and failed. |
| `host`, `origin`, `cross_site` | The Host allowlist and the open-port `Origin` and `Sec-Fetch-Site` refusals. |
| `closed` | The gate was built with no credential store and answers 503: a wiring mistake, never a configuration. The engine also logs an error at start. |

A refusal is logged with the method, the quoted path, the address and the
reason, never the query, a token, a cookie or a header value; a success on a
mutating route logs the token's name.

Flodni refuses to start, and never falls back to an open port, in each of these
cases; the message names the cause and never prints a token:

- the tokens file cannot be read or parsed, is not a regular file, is over
  64 KiB, has trailing data, an unknown or re-cased key, or a repeated one;
- the file holds no token or more than 64, an entry without scopes or with an
  unknown scope, a repeated name or hash, a hash that is not 64 lower-case hex
  characters or is the hash of the empty string, or a bad or reserved name;
- `api_token` (or `FLODNI_API_TOKEN`) and `auth_tokens_file` are both set:
  remove `api_token`, there is no alias;
- `auth_jwt` is set without `auth_tokens_file`, or its block is incomplete,
  names `Authorization` as its header, or has a `jwks_url` that is not https;
- `gostorm_url` is not a loopback address (the engine is called without a
  credential);
- `config.json` exists but cannot be read or parsed, in every mode, because the
  pointer to the tokens file lives there;
- `config.json` holds `api_token` more than once, re-cased (`API_TOKEN`,
  `Api_Token`) or as `null`, or `auth_tokens_file`, `auth_jwt` or
  `auth_panel_https` repeated, re-cased or as `null`;
- `config.json` holds any other top-level key whose name contains `auth`,
  whatever its case or separators (`auth_token_file`, `auth-tokens-file`,
  `author`);
- the `auth_jwt` block repeats, re-cases or adds a key.

Any other unknown top-level key only logs one warning that lists the names. A
file writable by group or others only logs a warning. `GET /api/startup` and the
`[Startup] report` line carry an `auth` section (`mode` of `open`,
`legacy_token` or `scoped`, the token count, the scopes in use, and `jwt`) with
no name, hash or path. With only `api_token` set, behaviour is as before: one
token with every scope, `?token=` on the two webhook routes, and a wrong bearer
on a webhook still falls through to the query token.

In scoped mode `api_token`, `auth_tokens_file`, `auth_jwt` and
`auth_panel_https` are startup-only: `POST /api/config` answers 403 (and writes
nothing) to a change, as it does to a non-loopback `gostorm_url`. A save
writes back the file's current value of `auth_tokens_file`, `auth_jwt` and
`auth_panel_https`, in every mode, so a hand edit made since the start survives
it; a post may echo either the running value or the file's, and one that matches
neither is refused. `api_token` must stay unset in scoped mode. Flodni's own calls to its
engine go in-process, with no credential and no URL.

### Move browser access to Dashboard

<a name="finding-a-setting-in-the-control-panel"></a>
<a name="panel-sign-in-session-cookie"></a>

**Breaking change in source.** Core no longer serves `GET /control`,
`POST /control/login` or `POST /control/logout`. Core ignores the old
`flodni_session` cookie and no longer sends `Flodni-Auth: login` on a
401. There is no browser token prompt or redirect to Dashboard.

1. Keep the previous image digests, configuration and a consistent
   [backup](../operations/backup-and-recovery.md). Before upgrading,
   verify private service access. An operator with the `admin` scope can
   still use `GET` and `POST /api/config`, `POST /api/gostorm/settings`
   and `POST /api/restart`. Protect config responses as private data.
   Automation using these APIs needs no browser login.
2. If you need a browser, choose compatible Core and Dashboard builds
   with [Dashboard Settings](../dashboard/administration.md). Configure
   scoped tokens, a [proxy identity](#proxy-signed-identity-idp-mode)
   with the Dashboard application's audience and a nonempty
   `auth_jwt.allowed_emails` list of administrators. Keep Dashboard's
   service token restricted to `read`. A viewer login alone grants no
   settings access.
3. Remove old proxy rules for the Core page, login and logout. Keep
   Core's control and engine ports private. Close old tabs and clear the
   former panel's site data, including any `flodni_session` cookie and
   the legacy `flodniApiToken` local storage entry. Clearing browser data
   does not revoke a service token.
4. After upgrading, verify `GET /api/health`, the authenticated startup
   report and any automation. If enabled, open **System → Settings** at
   `/#settings` on Dashboard. Verify an allowed administrator can load
   both forms and an ordinary viewer cannot. Core checks proxy identity
   on every administration request. If a save times out, reload and
   inspect stored settings before retrying.

To roll back, disable the Dashboard administration routes and restore
the previous verified builds and matching configuration using the
[upgrade guide](upgrades.md). Older Core versions may serve the page
again. Keep its proxy routes closed and verify private API access.
A restart invalidates old Core sessions. Recover through the private
service APIs if proxy login is unavailable.

### Response headers

- Every control-port response, including errors and open probes, carries
  `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`.
  Core adds `Strict-Transport-Security: max-age=31536000` when it detects
  HTTPS through TLS, the first `X-Forwarded-Proto` value or the
  startup setting `auth_panel_https`.
- File bytes the engine streams (`/stream`, `/play`) come from the swarm, so a browser
  never renders them. Only video and audio, chosen by file extension from a fixed table
  (playlists such as `.m3u` are not in it), keep their real type. Everything else,
  images and SVG included, is `application/octet-stream` with
  `Content-Disposition: attachment`, and every streamed response carries
  `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`.

### Confirming an upload

`POST /torrent/upload` still uses the `upload` scope. The 32 MiB body cap
includes multipart framing. A larger body returns 413 and adds nothing.
No usable `.torrent` returns 400 and an engine refusal returns 500.
The presence of a multipart text field named `save` requests a save even
if empty or set to `false`. By default this runs in the background.

**Implemented in source.** Send `save=true` and `wait_for_save=true` alongside
the file to get HTTP 200 with the usual torrent status only after the
record is saved. The metadata wait is capped at 300 seconds. A timeout
returns 504 and a failed save returns 500, each with a fixed JSON `error`.
The torrent may already be in the engine after a failure.

Check for both HTTP 200 and the response header `X-Flodni-Save: committed`.
Only a successful wait sets this header. Older engines can ignore the new
field and return 200 before the save. If the header is absent, treat
persistence as unconfirmed.

A single multipart text field `wait_for_save=false` keeps the default
behavior. Any other value, repeated field, file part or query parameter
named `wait_for_save`, or `true` without `save`, returns 400 before the
engine add.

### Upgrading from v0.2.x to v0.3.0

With no token configured nothing about the open port changes, except the items
marked "every mode". Read these before the first start of v0.3.0:

- A `config.json` that exists but cannot be read or parsed stops the start, in
  every mode. v0.2.6 started on the defaults and raised the `config_parse_failed`
  alarm: clear that alarm in `GET /api/startup` first.
- `config.json` keys are stricter, in every mode: an unknown key whose name
  contains `auth` (a typo such as `auth_token_file`, or `author`) and a repeated,
  null or re-cased `api_token` or `auth_*` key stop the start. The one that
  bites is `API_TOKEN`: v0.2.6 read the file case-insensitively, so
  `{"API_TOKEN": "..."}` was a working token; it now refuses. Rename it
  `api_token`.
- `api_token` together with `auth_tokens_file` stops the start; see the
  migration order above.
- In every mode the library add and inspect routes require a `magnet:` link
  with a [v1 BTIH first](../library/filing.md#engine-add-semantics) when a
  link is supplied. Invalid or conflicting links, including `http(s)` and
  `file:`, return HTTP 400 before the engine is called.
- `POST /torrents` (the engine port) no longer reads a `file:` path: the
  link is refused as an unknown scheme. An `http(s)` link is the only fetch an
  add makes: at most 10 MiB, 60 s in all, up to 3 redirects and only on the
  host it started at (a redirect to a `magnet:` link still works). The poster
  check has one 10 s deadline in total, HEAD and GET fallback together, and the
  same redirect rule.
- With `save_to_db` set, `POST /torrents` answers only after the record is
  saved: 200 when it is, 504 when no metadata arrived before the timeout (the
  optional `metadata_wait`, in seconds, bounds it), 500 when the save failed (a
  JSON `error` says which). Without `save_to_db` it answers at once, as before.
  The library add sends its `metadata_wait` on, so a dead swarm answers 504
  "no metadata" within about that wait plus 5 s. The add call is capped at
  2 minutes (it was 30 s per call before the engine waited for the record).
- See [Confirming an upload](#confirming-an-upload) for the upload body
  limit and optional wait for a database save.
- The engine answers 404, not a 307 redirect, to `POST /torrents/` with a
  trailing slash, in every mode.
- Scoped mode, once chosen: both ports deny by default, a wrong bearer is
  refused rather than falling through to a query token, and `gostorm_url` must
  be a loopback address. A caller holding the old `api_token` is refused after
  the restart that adopts the file.

## Control and engine access

The control server on `metrics_port` (default 9080) allows open service
access unless you configure authentication. In shared-token mode, set
`api_token` in `config.json` or `FLODNI_API_TOKEN` (the variable wins).
Except for `GET /api/health` and `GET /api/live`, service requests need
`Authorization: Bearer <token>`. Only `/plex/webhook` and `/webhook`
also accept `?token=<token>` for senders that cannot set headers.
Dashboard administration requires scoped authentication and a verified
proxy identity even when the ordinary service APIs are open.

`GET /api/config` returns both `api_token` and `plex.token` blank. It
reports `plex_token_source` as `env`, `file` or empty. In Dashboard
Settings, leave the Plex token blank to keep the value in `config.json`
or enter a replacement. A post with an empty or absent `plex.token`
preserves the current file value, including any hand edit. Core never
writes the environment value from `FLODNI_PLEX_TOKEN` to the file.
To clear the stored value, remove `plex.token` from `config.json`.
Changing the scheme, host or port in `plex.url` can send the stored
token to a different server. If a token is stored, Core refuses such a
change without a replacement token (409). On an open port,
`POST /api/config` refuses both a nonempty `plex.token` and a changed
`plex.url` (403). Edit the file or set the token through the environment
and restart Core.

On an open port, Core also refuses `POST /api/restart` and any
`POST /api/config` carrying a nonempty `api_token` (403). An absent or
empty token preserves the file's current value. Set the token through
`FLODNI_API_TOKEN` or edit `config.json`, then restart the service.
Core refuses a save when it cannot read or parse `config.json` (409)
in any mode. A save keeps the permission bits of the existing file.
Core creates new files with mode 0600.

In shared-token mode, external clients of GoStorm on port 8090 must
send the same token in the header for every route except `GET /echo`.
The engine rejects query authentication. On an open port
(no token) both servers refuse a request that carries an `Origin` header whose
hostname differs from the `Host` it was sent to: 403, logged with method, path
and address, so a web page in a browser on your network cannot drive the API
with a cross-site POST. Only hostnames are compared, not scheme or port,
because a TLS-terminating tunnel hands Flodni plain http with the original
`Host` while the browser's `Origin` says `https`. A request with no `Origin`
(Plex, curl, scripts, and the GET navigations and `<img>` loads a browser
sends without one) is unchanged; `Origin: null` is refused. Because a page can
still send those GETs, `GET`/`HEAD /stream` on an open port never adds a
torrent: it plays or reports a hash the engine already stores or holds, and
answers 403 ("adding by GET is disabled; use `POST /torrents`") for any other
link, for an `http(s)` or `file:` link (refused before any fetch, so no
server-side request and no local file read), and for `&save` or `&preload`
(they change state). A stored hash wakes from its record only, so the link's
trackers are never used. A page can still wake a stored hash through
`GET /stream` or `GET /play`. With a token set, `/stream` can add a new
hash only after a successful lookup finds no record. Add through
`POST /torrents` or `POST /torrent/upload`. An open port's hostname
check allows a page on the same hostname but another port.
The engine on 8090 no longer sends CORS headers. Its `wipe` torrent
action, which deleted every stored torrent and had no caller, is gone.
`/shutdown` and the Plex webhook require POST because a GET from a web
page carries no `Origin`. The webhook returns 405 for other methods.
For TLS guidance, see [`SECURITY.md`](../../SECURITY.md).

## Host allowlist

**DNS rebinding is open by default.** The `Origin` check cannot stop it: the
attacker's hostname resolves to your LAN address, so `Origin` and `Host` both
carry the attacker's name and match. An IP-only deployment is just as exposed,
because the server accepts any name as `Host`. Set a Host allowlist everywhere;
an IP-only deployment uses `["localhost"]`:

| Key | Env | Values | Default |
| --- | --- | --- | --- |
| `allowed_hosts` | `MKV_PROXY_ALLOWED_HOSTS` (comma list, wins over the file) | hostnames, for example `["flodni.example", "flodni"]` | empty: off |

When the list is not empty, both servers (control port and engine port) answer
403 with `host not allowed` to a request whose `Host` hostname is not listed,
with a token or without, and log it with method, path, address and the refused
Host. The match ignores case, the port and a trailing dot. Entries are
lowercased and stripped of a port at load; an entry with a scheme, a path, a
wildcard or a leading dot is not a hostname and is dropped with a warning
(a non-ASCII name is kept with a warning: list the `xn--` form a browser
sends). A list that is not empty as written but has no valid entry, or that has
the wrong type in `config.json`, or an environment value with no entry, fails
closed: the check stays on and admits only the always-allowed hosts below, with
a warning at start. Only an empty list is off. With no token enforced,
`POST /api/config` refuses (403) a body that would change what the next start
enforces: `allowed_hosts`, or a `gostorm_url` host that adds a new name. Edit
the file or the environment and restart. An invalid posted list is refused
with 400. Core logs the effective list at startup.
Restart after changing the list or, with checking enabled, `gostorm_url`.
The engine reads its list only at startup.

Always allowed in addition: IP literals (v4 and v6), `localhost` and this
machine's own hostname (in Docker the container's hostname, not the service
name, unless you set `hostname:`). The engine port also admits the hostname of
`gostorm_url`, which Flodni's own calls use. Every other name a client uses
must be listed: a script or a container that calls `http://flodni:9080` needs
`flodni` in the list. Behind a gateway that rewrites `Host`, list the name the
gateway sends, which may not be the name in the Plex webhook URL; the refusal
log shows it. Wildcards are not supported.

With no token, both servers also refuse `Sec-Fetch-Site: cross-site` on any
method, logged like the `Origin` refusals. `same-origin`, `same-site`, `none`
and a missing header pass. A browser sends the header only over HTTPS
or to `localhost`, so for a plain HTTP LAN address only the `Origin`
check and allowlist apply. The open probes `GET /api/health`,
`GET /api/live` and the engine's `GET /echo` are exempt from the
cross-site navigation check.

## Proxy-signed identity (IdP mode)

`internal/apiauth/jwt` verifies an identity assertion that an identity-aware
proxy puts in a request header (ADR 0004). The
control gate calls it, and `auth_jwt` needs `auth_tokens_file` (without one
the daemon refuses to start). The block, when you add it to
`config.json`:

```json
"auth_jwt": {
  "issuer":   "https://<team>.cloudflareaccess.com",
  "audience": "<application audience tag>",
  "jwks_url": "https://<team>.cloudflareaccess.com/cdn-cgi/access/certs",
  "header":   "Cf-Access-Jwt-Assertion",
  "allowed_emails": ["admin@example.com"]
}
```

The values show Cloudflare Access; `<team>` and the audience tag are your own.
Any proxy that signs an RS256 or ES256 assertion and publishes a JWKS fits,
such as oauth2-proxy. The mode is off when the block is absent.
`allowed_emails` accepts ASCII addresses and ignores case for A-Z. When
the list is set, Core refuses tokens with `email_verified` false. An empty
list leaves the general control API unrestricted by email and disables
Dashboard administration, which always requires an explicit match.

`issuer`, `audience`, `jwks_url` and `header` are required.
`header` cannot be `Authorization`. `jwks_url` must use HTTPS. Those refusals
(and an incomplete block) stop the start. `auth_jwt`
is startup-only: `POST /api/config` never writes it, and a post that carries a
block that equals neither the file's nor the running one is refused with 403
(a post without one keeps the file's). The audience must be this application's
own, or anyone the proxy admits to another application passes.

What a token must satisfy: exactly one header value (at most 16 KiB) of three
strict unpadded base64url segments; `alg` `RS256` or `ES256`, matching the
key's type (the key decides, never the token); a `kid` that names a key in the
JWKS; no `crit` (`jwk`, `jku`, `x5c` and `x5u` are ignored); a valid signature
(an ES256 signature is exactly 64 bytes); `iss` equal to `issuer`; `aud`
(string or array, not null or empty) holding `audience`; `exp` not past and
`nbf` not ahead, with 60 seconds of skew; a `sub`; and an `email` in
`allowed_emails` when that list is set. An `email` claim with any non-ASCII
byte is refused whether or not the list is set (Unicode case folding would
otherwise let a look-alike match). Failures carry a reason: `missing` (no
header) or `jwt_malformed`, `jwt_alg`, `jwt_unknown_kid`,
`jwt_keys_unavailable`, `jwt_signature`, `jwt_issuer`, `jwt_audience`,
`jwt_expired`, `jwt_not_yet_valid`, `jwt_claims`.

The keys come from `jwks_url` over https with a 5-second timeout, a 64 KiB cap
and no redirects. Only RSA keys of 2048 bits or more and P-256 EC keys on the
curve are kept, honouring each key's `use` (`sig`) and `alg`; a key without a
`kid`, or a repeated `kid`, fails the fetch, as does an empty set. Keys are
cached for 24 hours; an unknown `kid` triggers one refresh, at most once a
minute (after failures the wait grows 1, 2, 4 up to 15 minutes), with one
fetch in flight; a failed fetch is logged once, by cause class only (never the
URL). If the provider is down the last good set keeps working until it is 24
hours old, then verification fails closed. A key the provider revokes stays
trusted until the next successful fetch.
