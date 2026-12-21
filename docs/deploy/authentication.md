# Authentication and the control panel

[Documentation](../README.md)

## Scoped tokens (`auth_tokens_file`)

One shared `api_token` opens every route. A tokens file gives each caller its
own token with only the scopes it needs, so a leaked webhook URL cannot write
the configuration. The file holds names, scopes and SHA-256 hashes, never a
token; it is read once at start and Flodni never writes it.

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
| `read` | Health detail, the startup report, sessions, the [Dashboard summary](../dashboard/core.md), the library list, file, audit and file-action previews. |
| `library` | Library add, remove, confirm, inspect, opt-in torrent header checks, release warm policy and Usenet admission, availability checks and status. |
| `file_action` | Dispatch one previewed library file action. |
| `scrape` | `POST /api/torrents/scrape` and its status. |
| `engine` | The control port's library probe and the engine's torrent list, active and get, settings get, cache and streaming routes. `/stream` plays or reports a hash the engine already holds and never adds by link. |
| `upload` | `POST /torrent/upload`, which adds a torrent. |
| `admin` | Everything above, plus config reads and writes, restart, warmup evict, the engine's settings set, torrent add and removal on the engine, shutdown, and `/stream` that adds. |

`GET /api/live`, `GET /api/health`, `GET /control` and the engine's `GET /echo`
need no credential. A route, method or engine action the table does not list
needs `admin`.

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
| the panel behind an identity-aware proxy | the proxy's assertion (below), which is `admin` |
| the break-glass credential | `admin`, kept offline |

`GET /api/library/list` needs `read`, not `library`. That is six tokens plus the
break-glass one. The break-glass `admin` token is
also the way into the panel when the identity provider is down.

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
    "allowed_emails": []
  }
}
```

Migrate in this order, because both settings together stop the start and the
change is one restart:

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

To roll back, restore `api_token` and remove the file setting.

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
`Content-Type: application/json`. `auth_panel_https` (startup-only, default
false) says the panel is served over https, so that `Origin` must be https.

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
| `csrf` | The `Origin`, `Sec-Fetch-Site` or `Content-Type` rule for a cookie or proxy-header request. |
| `session` | A session cookie that is expired, tampered with or from before a logout. |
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

### Finding a setting in the control panel

On `/control`, **Find a setting** searches both forms by label, section or
setting key. Search runs locally, excludes field values and never submits a
form. Use the up and down arrows to browse results, Enter to focus a field
and Escape to clear the search. Opening an Advanced section this way leaves
your saved mode unchanged.

Each form enables its save button only after loading its settings. If a
load fails, reload the panel before editing that form. Review inline
validation hints before saving. If a save cannot be confirmed, reload to
check the stored settings before retrying.

### Panel sign-in (session cookie)

A person signs in to the panel with an `admin` token, so the browser keeps no
token. `POST /control/login` with `{"token": "..."}` answers 204 and sets the
`flodni_session` cookie; a token without `admin` gets 403, an unknown one 401
(counted as `scope` and `invalid`). `POST /control/logout` revokes every
session. Both routes exist only in scoped mode (404 in open and `api_token`-only
mode) and only the control port reads the cookie, never the engine's.

- The cookie holds the token entry's name, an expiry and a generation, with an
  HMAC-SHA256 tag. It is `HttpOnly`, `SameSite=Strict`, `Path=/`, with no
  `Domain`, and expires 12 hours after login (absolute: use never extends it).
- `Secure` is set when the request arrived over TLS, when the login's `Origin`
  is https, when a proxy said `X-Forwarded-Proto: https`, or when
  `auth_panel_https` is true. Logout clears the cookie with the same rule.
- The HMAC key is 32 random bytes made at each start and kept in memory, so a
  restart signs everyone out. Logout increments a process-wide generation, so
  every cookie issued before it stops verifying, a stolen copy included. The
  cookie also names its token entry, which must still exist and hold `admin` on
  every request.
- A cookie request is an ambient-credential request: a non-GET needs the same
  `Origin` host and port, `Sec-Fetch-Site: same-origin` when present, and
  `Content-Type: application/json`, as `auth_jwt` requests do (refusals count as
  `csrf`; a bad or revoked cookie counts as `session` and is not retried as
  another credential).
- A 401 in scoped mode on the control port carries `Flodni-Auth: login`, which
  makes the panel show its sign-in form; without that header (open and
  `api_token`-only mode) the panel keeps its bearer prompt.
- Cookies ignore ports: the browser sends `flodni_session` to every port of
  the panel's hostname, so run no other service you do not trust on it.
- The panel page answers `Content-Security-Policy: frame-ancestors 'none'` and
  `X-Frame-Options: DENY`.
- Every control-port response (the panel, every API route, refusals and the open
  routes) carries `X-Content-Type-Options: nosniff` and `Referrer-Policy:
  same-origin`. `Strict-Transport-Security: max-age=31536000` is added only when the
  request is known to be https: it came over TLS, the first `X-Forwarded-Proto` is
  `https`, or `auth_panel_https` is true. The engine port is unchanged.
- File bytes the engine streams (`/stream`, `/play`) come from the swarm, so a browser
  never renders them. Only video and audio, chosen by file extension from a fixed table
  (playlists such as `.m3u` are not in it), keep their real type. Everything else,
  images and SVG included, is `application/octet-stream` with
  `Content-Disposition: attachment`, and every streamed response carries
  `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`.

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
- The library add and inspect routes accept only a `magnet:` link whose first
  `xt` is an anchored 40-hex or 32-base32 hash, in every mode; any other link,
  `http(s)` and `file:` included, is 400 before the engine is called.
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
  `POST /torrent/upload` with `save` still saves in the background, and its
  body is capped at 32 MiB: a larger one answers 413 and adds nothing. An
  upload with no usable `.torrent` answers 400, and an engine refusal 500. The
  library add sends its `metadata_wait` on, so a dead swarm answers 504 "no
  metadata" within about that wait plus 5 s, as before, not 502; the add call is
  capped at 2 minutes (it was 30 s per call before the engine waited for the
  record).
- The engine answers 404, not a 307 redirect, to `POST /torrents/` with a
  trailing slash, in every mode.
- Scoped mode, once chosen: both ports deny by default, a wrong bearer is
  refused rather than falling through to a query token, and `gostorm_url` must
  be a loopback address. A caller holding the old `api_token` is refused after
  the restart that adopts the file.

## Control and engine access

The control server on `metrics_port` (default 9080) is open unless you set a
token. Set `api_token` in `config.json` or `FLODNI_API_TOKEN` (the variable
wins) and every route except the panel page and
`/api/health` needs `Authorization: Bearer <token>`. The Plex webhook cannot send
headers, so `/plex/webhook` and `/webhook` also accept the token in the URL,
for example `http://host:9080/plex/webhook?token=<token>`; no other route
does. `/control` loads without it and asks for the token on its first call,
then keeps it in the browser's local storage. `GET /api/config` never
returns the token, and saving from the panel leaves it unchanged.
It does not return `plex.token` either (empty), but adds
`plex_token_source` (`env`, `file` or empty) so the panel can say whether a
Plex token is in use. The panel's token field starts empty: leave it empty to
keep the stored token, type to replace it. A post with an empty or absent
`plex.token` keeps the one `config.json` holds at that moment (a hand edit
included); an environment token (`FLODNI_PLEX_TOKEN`) is never written to the
file. The panel cannot clear the token; delete `plex.token` from `config.json`.
The stored token is sent wherever `plex.url` points, so a save that changes the
URL's scheme, host or port needs a typed token: without one it is refused with
409 (`re-enter the Plex token when changing plex.url`), and the panel makes the
token field required once the URL field changes. On an open port (no
`api_token`), `POST /api/config` also refuses with 403 a non-empty `plex.token`
and a changed `plex.url`, as it does for `api_token`; set them through
`FLODNI_PLEX_TOKEN` or by editing `config.json`, then restart. A body that leaves
both unchanged or absent saves as before.
With no token enforced (the port is open), two control routes are refused with
403 and a JSON `error`, because any client that reaches the port could
otherwise take the service over: `POST /api/config` when the body carries a non-empty
`api_token` (whatever its value; a body without it, or with it empty, saves as
before and keeps the token `config.json` holds now, one added by hand since the
start included; nothing is written on a refusal), `POST /api/config` while
`config.json` cannot be read or parsed (409, so a file being edited is not replaced
by defaults; with a token set this answers 409 too), and `POST /api/restart`
altogether. Each refusal is logged with
method, path and address. Set the token through `FLODNI_API_TOKEN` or by editing
`config.json` and restart the service yourself; from then on an authenticated
caller can change the token and restart through the API. The Control Panel's
Restart button shows that hint instead of restarting while the port is open.
A panel save keeps the permission bits of an existing `config.json` (a new
file is created 0600), and secrets are better passed as the
`FLODNI_API_TOKEN` and `FLODNI_PLEX_TOKEN` environment variables than stored
in the file. The
same token covers GoStorm's port 8090 (every route except `GET /echo`, header
only, no `?token=`); external clients of 8090 must send it. On an open port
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
`POST /torrents` or `POST /torrent/upload`. The panel's own
save and restart calls are same-origin POSTs that do carry `Origin`, and pass
because the hostnames match, so a reverse proxy in front of the control port
must preserve the `Host` header (nginx: `proxy_set_header Host $host;`), or
every panel save gets 403; a Cloudflare tunnel preserves it by default. A page
on the same hostname but another port is not stopped. The engine on 8090 no
longer sends CORS headers; its `wipe` torrent action, which deleted every
stored torrent and had no caller, is gone; and `/shutdown` and the Plex
webhook no longer answer GET (`/shutdown` is `POST`, the webhook 405s other
methods), because a GET from a web page carries no `Origin`. There is no
TLS: see [`SECURITY.md`](../../SECURITY.md).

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
with 400. The effective list is logged once at start, and a save from the
panel needs a restart to apply; so does a `gostorm_url` change while the list
is on, because the engine's list is fixed at start.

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
and a missing header pass, so the panel's own fetches pass, behind a TLS tunnel
too. A browser sends the header only over https or to `localhost`, so a page
fetching a plain-http LAN address sends none and only the `Origin` check and the
allowlist apply: it is a second signal, not a replacement. The routes that hold
no data and are open anyway (`/control`, `/api/health`, `/api/live`, the engine's `/echo`)
are exempt, so a link from another site still opens the panel; a cross-site
navigation to any other route is refused without a token.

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
  "allowed_emails": []
}
```

The values show Cloudflare Access; `<team>` and the audience tag are your own.
Any proxy that signs an RS256 or ES256 assertion and publishes a JWKS fits,
such as oauth2-proxy. The mode is off when the block is absent, and
`allowed_emails` (optional; ASCII only, matched case-insensitively for A-Z; a
token with `email_verified` false is refused when it is set) is off while
empty. `issuer`, `audience`, `jwks_url` and `header` are required; `header`
may not be `Authorization`, and `jwks_url` must be `https`. Those refusals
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
