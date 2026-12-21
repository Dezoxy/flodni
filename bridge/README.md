# Flodni Bridge

Flodni Bridge lets Sonarr and Radarr submit torrents and optional NZBs
to [Flodni](../README.md). It implements the download client operations
these applications use. The bridge stages symlinks after admission.
The media server reads the linked files through Flodni's FUSE mount.
An existing library link continues to work while the bridge is offline.

**Status** — This source tree builds Bridge `2026.12.4`. See the
[compatibility matrix](#versions-and-compatibility) for isolated test
coverage. The first public release was
[`2026.12.0`](https://github.com/Dezoxy/flodni/releases/tag/bridge-v2026.12.0).
Qualify production paths, permissions and saved jobs before migration.
The bridge and import helper use the repository's
[GPL-3.0 license](../LICENSE.md).

## Build and test

From the repository root, use Python 3.15 or the container image.
The application and unit tests use the Python standard library. The
import helper also needs a POSIX shell and standard file utilities.

```sh
python3 -m unittest discover -s bridge/tests
docker build -t flodni-bridge:dev bridge/
docker run --rm --network none flodni-bridge:dev --version
```

The tests use temporary directories, synthetic metadata and loopback
servers. They need no indexer, swarm, news account or application key.
When the Go sources are present, the contract test also checks the
bridge's allowlist against the rejection codes declared by Flodni.
See [Testing](TESTING.md) for the separate coverage thresholds, isolated
application imports, mounted reads and recovery checks.

## Connect the services

Use a private network shared with Flodni and the media applications.
The download API listens on HTTP port 8080. Keep it off the public
internet and restrict it to service clients. For browser access, use the
separate [read-only status page](#read-only-status-page).
It needs no FUSE device, privileged container or news credentials.
Run with a read-only root filesystem, all Linux capabilities dropped
and `no-new-privileges` enabled. Set container memory and process
limits after measuring peak usage with the intended upload sizes.

1. Run Flodni with a dedicated
   [scoped token](../docs/deploy/authentication.md#the-scopes) granting
   `library` and `upload`. The latter handles large torrent uploads.
2. Give the bridge a private, persistent `/state` directory and a separate
   writable staging directory at `/media/cloud-downloads`. The image
   runs as UID and GID 65534 by default. Choose permissions that let
   the applications traverse staging and the bridge write there. A
   shared non-root UID for the bridge and importers also allows torrent
   moves from the bridge's staging folders.
3. Mount staging at that same absolute path in Sonarr and Radarr. Mount
   Flodni's virtual filesystem at `/cloud/virtual` in the applications
   and player. Absolute symlinks must resolve in each container.
4. Install [cloud-import](cloud-import) as an executable import script
   inside each media application. It is also available in the bridge
   image at `/usr/local/bin/cloud-import`. Configure the application to
   run its own copy. The script recreates Usenet links on import from
   read-only staging. A torrent move needs write access to its staging
   folder. Ordinary files defer to the application's transfer logic.
5. Mount secrets as read-only files. Configure a download client for
   each enabled protocol using the bridge service name and port.
   Use the application's connection test before enabling searches.

| Client type | Sonarr category | Radarr category | Credential |
|---|---|---|---|
| qBittorrent | `sonarr-cloud` | `radarr-cloud` | Bridge password |
| SABnzbd | `sonarr-usenet` | `radarr-usenet` | Separate SAB API key |

### Example container

This torrent-only example assumes an existing private Docker network
and three absolute host paths in the shell environment. Prepare the
directories and permissions first. Only the bridge should have write
access to its state. Keep the directory of bridge secrets outside the
checkout and give it only the files listed below.

```sh
docker run --name flodni-bridge --network "$MEDIA_NETWORK" \
  --read-only --cap-drop=ALL --security-opt=no-new-privileges \
  --mount "type=bind,src=$BRIDGE_STATE,dst=/state" \
  --mount "type=bind,src=$BRIDGE_STAGE,dst=/media/cloud-downloads" \
  --mount "type=bind,src=$BRIDGE_SECRETS,dst=/run/secrets,readonly" \
  flodni-bridge:dev
```

For NZBs, add the Usenet environment settings below before the image
name. See the [reader guide](../docs/deploy/usenet.md) for the matching
Flodni settings. The provider login and archive key stay in Flodni.

### Secret files

The default directory is `/run/secrets`. Never put keys in an image,
example file or request log.

| Filename | Purpose |
|---|---|
| `cloud-bridge-password` | Nonempty qBittorrent login password required at startup, even for an NZB-only setup. |
| `sonarr-key`, `radarr-key` | Application API keys for torrent grab history, metadata and optional client history checks for both protocols. |
| `flodni-token` | Dedicated Flodni bearer token. Required for Usenet. |
| `cloud-bridge-usenet-key` | Separate 32-character hexadecimal API key for the optional SAB listener. |
| `bridge-ui-password` | Dedicated password for the optional status page. Use a unique printable password on one line. |
| `bridge-dashboard-token` | Separate bearer token for the optional [dashboard API](#dashboard-api). |

### Environment

| Setting | Default or requirement |
|---|---|
| `FLODNI_URL`, `GOSTORM_URL` | `http://flodni:9080` and `http://flodni:8090` |
| `SONARR_URL`, `RADARR_URL` | `http://sonarr:8989` and `http://radarr:7878` |
| `PORT` | `8080` |
| `BRIDGE_UI_PORT` | Unset disables the status listener. Set a decimal port from 1 through 65535 distinct from `PORT`. |
| `BRIDGE_UI_BIND` | `127.0.0.1` by default. Accepts loopback, private IPv4 addresses or an explicit `0.0.0.0` for an isolated container network. |
| `BRIDGE_DASHBOARD_API` | `0` by default. Set to `1` to enable the [dashboard API](#dashboard-api) on the private status listener. |
| `STATE_DIR`, `KEY_DIR` | `/state` and `/run/secrets` |
| `FLODNI_TOKEN_FILE` | `/run/secrets/flodni-token`, independent of `KEY_DIR` |
| `LINK_ROOT`, `CLOUD_ROOT` | `/media/cloud-downloads` and `/cloud/virtual`. Set the same values in the importer's environment if you override them. |
| `BRIDGE_PUBLIC_TRACKERS` | Empty. Optional newline-separated public UDP tracker URLs. |
| `BRIDGE_CLIENT_HISTORY` | `0` by default. Set to `1` for [client history checks](#client-history-checks). Other values prevent server startup. |
| `BRIDGE_TORRENT_READINESS` | `0` by default. Use `observe` for [mapping checks](#torrent-mapping-observations), `mounted` for [Core header checks](#mounted-torrent-observations) or `enforce` to [gate completion](#torrent-readiness-enforcement). Other values prevent server startup. |
| `FLODNI_USENET_ENABLED` | Set to `1` to enable SAB file uploads. |
| `FLODNI_USENET_CONNECTIONS` | When enabled, match the reader's connection count. |
| `FLODNI_USENET_CATALOG_QUOTA_BYTES` | When enabled, match the reader's catalog limit in bytes. |
| `FLODNI_USENET_ARCHIVE_KEY_REQUIRED` | Set to `1` to require an available archive key and no locked releases. |

### Privacy and admission

Use POST for qBittorrent login, add and delete. Send the password in the
login form. A query parameter cannot log in. Native clients can omit
`Origin`. When present, it must match the bridge's HTTP host and port.
Requests marked as coming from another origin on the same site or a
different site are refused. The session cookie uses `HttpOnly` and
`SameSite=Strict`.

The bridge connects directly to its configured services and ignores
proxy environment variables. Make sure those addresses are reachable
from its private network.

Submit the original torrent file for private releases. A bare magnet
cannot establish privacy before the engine obtains metadata. The
bridge adds no trackers to magnets and performs no seeder check on them.
It only uses the configured extra trackers when the torrent file has
an explicit integer `private=0`. A missing flag leaves those trackers
unused. When configured trackers respond, the bridge refuses a public
grab if the highest reported seeder count is below five. No response
leaves the count unknown and permits admission. Flodni's own peer
discovery policy remains separate.

Bridge runs up to four torrent filings at once and holds at most eight
running and queued jobs combined across both categories. A duplicate
hash already queued, running or filed needs no new slot. A failed job can
be submitted again. Removing a queued job frees its slot. For a running
job, removal stops further history polls and metadata lookups at the next
check. An in-flight request or a three-second polling sleep can still
finish. The worker checks the original job again before submitting to
GoStorm or Flodni. A re-grab of the same hash waits for the previous
worker to release it.

Bridge accepts all new jobs in a request together or none of them.
An accepted add returns `Ok.`. Pending jobs report `metaDL` by default
and `checkingDL` with enforcement enabled.

| Response from `POST /api/v2/torrents/add` | Action |
|---|---|
| HTTP 503 `busy` with `Retry-After: 5` | Wait at least five seconds and retry when capacity returns. A worker could also be temporarily unavailable. |
| HTTP 200 `Fails.` with `X-Flodni-Torrent-Hint` | Split the request into batches of at most eight new torrents. Retrying the same oversized batch while idle cannot help. |

Check the [application tests](integration/README.md) for retry behavior.
Do not assume the applications automatically retry a refused request.

For Sonarr, a combined video in an uploaded v1 torrent can have a
staging name such as `S01E01E02` even when Flodni's mounted filename
contains only `S01E01`. The bridge adds consecutive episode markers
only when the source matches the returned season, first episode and
byte size unambiguously, and the mounted name matches the torrent.
The link still points to the exact file Flodni returned. Bare magnets,
ambiguous matches and unsupported naming patterns keep the mounted
name. Check Sonarr's episode associations before assuming a complete
season upgrade in those cases.

Sonarr can record a season grab one episode at a time. If the bridge
initially sees a single episode, it waits three seconds and reads the
history once more when the polling deadline allows. This also delays
single-episode torrent grabs. An empty result or temporary connection
failure on that second read leaves the first result in use. A partial
history can still look like a single episode if Sonarr takes longer
to finish recording the grab.

SAB accepts NZB file uploads up to 16 MiB. Flodni checks the layout,
decoded byte boundaries and selected articles. A terminal refusal
shows a fixed message and an allowlisted
[rejection reason](../docs/deploy/usenet.md#rejection-reason-header).
A missing or unexpected reason yields a status-specific fallback.
For HTTP 422, Bridge also shows a single recognized detail matching
`archive_header` or `nzb_no_supported_video`. Missing, duplicate or
mismatched details leave the parent message unchanged.
Only `article_missing` indicates a confirmed provider miss. A gap in
the NZB declaration alone says nothing about provider availability.

#### Enabling torrent readiness

Both services leave these checks off by default. Follow
[ADR 0025](../docs/architecture/decisions/0025-torrent-import-readiness.md)
and verify the [planned pairing](#versions-and-compatibility) by digest.
Drain active filings before changing modes and restart Bridge each time.

1. Back up state and staging together. Start with
   `BRIDGE_TORRENT_READINESS=observe` and check for `mapped_unread`
   on representative movies, episodes and packs.
2. Review who has the `library` scope. Enable Core's
   [mounted header check](../docs/reference/file-lifecycle.md#mounted-torrent-header-check)
   with `"torrent_import_readiness": true` in `config.json` and restart
   Core. Set `BRIDGE_TORRENT_READINESS=mounted` and check how often
   Core can sample every file under your existing warming policy.
3. Keep observing if cold files regularly return `inconclusive_unavailable`.
   The check uses verified local data only. It never starts a download or
   warms the cache, so a cold job can exhaust every retry and stay paused.
4. Verify importer paths, recovery and rollback on an isolated setup.
   Only then consider `BRIDGE_TORRENT_READINESS=enforce`. Monitor the
   client queues and Bridge status page for holds.

#### Torrent mapping observations

With `BRIDGE_TORRENT_READINESS=observe`, Bridge logs one result after
successfully staging a torrent job. A pack is one job. Bridge checks
the original Core add response against the requested hash, media type,
season and any requested single episode. It checks that file indices
are unique and positive, sizes are positive and virtual names follow
Core conventions. A combined episode counts once even when the staging
link has an alias.

- `mapped_unread` means the returned mapping passed these checks.
  Bridge has no evidence that the files open or contain readable bytes.
- `inconclusive_*` means Bridge could not validate the mapping. This
  includes unsupported layouts, responses over 128 files and packs
  containing specials outside the requested season. Enforcement holds
  jobs whose mapping fails the same checks.

For packs, Bridge checks only the files Core returned. It cannot detect
an omitted episode from a season request alone or independently verify
the reported indices and sizes against the mount.

The `observe` setting adds no requests. Bridge opens no media in any
mode. Both observation modes run after publication. A staged job still
reports `stoppedUP` with progress 1 even when a file is unreadable.
Neither mode protects a previous stub, confirms an import or predicts
playback. Both observation modes leave the journal format unchanged
and skip retries. To disable observations, unset the variable and
restart after draining filings. An interrupted `metaDL` job still
becomes an error on restart.

#### Mounted torrent observations

Set `BRIDGE_TORRENT_READINESS=mounted` to have Core check headers after
the mapping passes. This requires Core's `torrent_import_readiness`
setting and an existing scoped token with `library` permission. Bridge
uses the same token file as the add request. It needs no mount access
or additional scope. A missing token, disabled endpoint or older Core
leaves the observation inconclusive.

Two background workers share eight job slots, separate from filing.
Each turn sends one `POST /api/library/readiness` with the full hash,
Core file index, size and original relative virtual path. Each job has
one file in flight at a time. After a successful sample, a pack goes
to the back of the queue. Bridge uses a seven-second socket timeout
and checks the elapsed time while reading the reply, capped at 1 KiB.
It follows no redirects. A slow connection can occupy a worker.

Bridge logs `sampled` only if Core sampled every selected file.
Core uses verified local data through its own mount. The first
inconclusive file stops the pass with `inconclusive_busy`,
`inconclusive_timeout`, `inconclusive_mismatch` or
`inconclusive_unavailable`. A full Bridge queue also gives
`inconclusive_busy`. These results cannot establish swarm failure.
Removing a job discards remaining checks and late results, including
after a new grab of the same hash. In-flight requests can still finish
on Core. Pending observations are lost on restart.

#### Torrent readiness enforcement

Set `BRIDGE_TORRENT_READINESS=enforce` only with the same Core setting
and scoped token required for mounted observations. Verify that importers
see the same virtual tree as Core. Enforcement requires `LINK_ROOT` and
`CLOUD_ROOT` to be absolute paths below the filesystem root with no
`.` or `..` components. Bridge checks the configured strings at startup
without opening media. Bridge checks new torrent grabs before
creating staging links or reporting completion. Existing staged rows and
Usenet jobs keep their previous behavior.

- A job starts in `checkingDL` (queued) at zero progress. The size is zero
  until the selected files are known. Bridge then reports their total size.
  Until publication, the file list and both paths are empty and the job has
  no completion time. Eight queued or checking jobs fill the readiness
  limit. A new job then gets HTTP 503 even if a filing worker is free.
- Bridge saves the validated selection, aliases and retry schedule in
  `torrents.json`. The two mounted workers sample one physical file per
  turn. A combined episode keeps its staging alias and needs one sample.
  A successful pass must cover every selected file within two minutes
  and finish before the job expires. Only then can Bridge publish links
  and report `stoppedUP` at full progress.
- A busy or unavailable reader, timeout or mismatch ends that pass.
  Bridge records each attempt before making requests. Up to nine passes
  can start over 30 minutes from receipt of the mapping. Delays start at
  15 seconds and grow to eight minutes, with a shorter final delay. Each
  retry starts from the first file. Restarting resumes the saved schedule
  without reusing samples or repeating the add.
- On expiry, Bridge reports `stoppedDL` (paused) for manual review.
  An uncertain add, duplicate JSON field in the add response, missing or
  invalid mapping or restart before the mapping was saved goes directly
  on hold. Holds retain the known size and free readiness capacity.
  The status page shows **On hold**.
  Dashboard shows `in_progress` while checking and `unknown` on hold.
  Its current schema reserves `on_hold` for Usenet.

Bridge checks the job identity and deadlines again immediately before
replacing the journal, then logs `Torrent readiness verified` only after
commit. Normal restarts recover the saved state. Atomic file replacement
alone cannot guarantee recovery after sudden power loss. Killing Bridge
between link creation and commit can leave unreferenced staging links
without reporting completion. Use `--check-staging` to detect them.

Inspect Core, the virtual mount and the library before retrying. Core can
already have replaced a TV stub during filing. A sampled header cannot
guarantee later playback or confirm import. Bridge takes no automatic
removal, blocklist, search or replacement action for readiness failures.
The existing configured public seeder rejection still reports an error.
A repeat submission of a held hash keeps its hold. After resolving the
cause, manually remove the queue item in the app without blocklisting,
deleting media or requesting a replacement search, then explicitly grab
the release again if needed.

**Rollback.** Drain pending checks where possible. Unset
`BRIDGE_TORRENT_READINESS` or set it to `0` **before**
switching to any earlier Bridge binary. Older versions can reject even
`mounted` at startup. Restarting this version without enforcement converts
pending checks to manual holds. Earlier versions leave `checkingDL` and
`stoppedDL` rows incomplete and cannot resume checks. They may synthesize
paths from titles, but there are no staged links for those pending rows.
After disabling Bridge checks, set `torrent_import_readiness` to `false`
and restart Core to close the endpoint.

#### Radarr movie title warnings

For a torrent with a single Radarr grab record, Bridge checks the movie
title against the release name, the grab history title and, when available,
the video filename. It can log one of these fixed messages before sending
the release to Flodni for naming and staging.

```text
Radarr movie warning: torrent video filename conflicts with requested title
Radarr movie warning: release title conflicts with requested title
```

The filename takes precedence. It is checked only for an uploaded v1
torrent with one unambiguous video. Magnets, hybrid torrents and multiple
videos still allow the release check. Bridge uses the metadata it already
has. The warning adds no fields to logs, requests or saved jobs and leaves
acceptance, naming and staging unchanged.

The check requires a single year marker and at least two distinct,
unrelated words on each side. It considers the original title and
alternate titles from Radarr. A year difference alone never triggers a
warning. For the same or adjacent years, Bridge also requires both the
original title and an alternate title list. It skips uncertain evidence
such as numeric titles, common sequel markers and unrecognized scripts.
Missing aliases can still cause false warnings. Check the grab in Radarr
to confirm a mismatch.

## Read-only status page

The optional page groups current jobs by application, protocol, stage
and import outcome. Paused Usenet jobs show a fixed hold reason when
available. **Staged** means Bridge prepared links. **Library import**
shows the latest cached [client history check](#client-history-checks)
for that exact staged job. Without a result, when it expires after five
minutes or while checks are off, import stays **Unknown**. **Unavailable**
means the worker could not obtain usable history.

The **Client history totals** section covers today and the previous 29 UTC
days across both applications. Each final check adds one job outcome.
Matching history rows count separately, so a season pack can contribute
one imported job and several episode imports. Disabling checks preserves
previous totals. A busy or degraded counter store makes the totals
unavailable while the current job table remains usable.

**Refresh** reads in-memory snapshots only. It samples each journal
separately, makes no requests to Sonarr, Radarr or Flodni and adds no
counts. The page shows neither job names nor identifiers. Removed jobs
leave the current table before their final checks finish.

1. Mount a dedicated password at `KEY_DIR/bridge-ui-password`. Use a
   unique random value. Bridge refuses an empty password, the download
   password or the active SAB key. Leave `BRIDGE_UI_PORT` unset to keep
   the page disabled when the dashboard API is off. No template or
   additional secret is then required.
2. Set `BRIDGE_UI_PORT` to a separate port, for example `8081`. The
   default loopback bind suits a proxy in the same network namespace.
   For a separate proxy container, bind explicitly to Bridge's private
   address on the proxy network. Use `BRIDGE_UI_BIND=0.0.0.0` only if all
   container interfaces are isolated from untrusted clients. Do not
   publish the port. Restrict access to the trusted proxy.
3. Serve a dedicated HTTPS origin through that proxy. Forward only
   `GET /` without a query and pass the `Authorization` header unchanged
   to the status port. Keep the download API on its private listener.
   Disable proxy caching and credential logging. Configure request time
   limits and login rate limits there. HTTP Basic credentials travel in
   cleartext between proxy and Bridge, so keep that hop private.
4. Sign in as `viewer` with the dedicated password. The page sets no
   cookie and offers no management actions. Browsers can remember Basic
   credentials. Close the private browser session after use.

An invalid enabled configuration or a failed status bind stops startup.
The page handles one request at a time with a five-second socket timeout.
If either journal lock is busy, the page can return HTTP 503. Refresh
later. The download API continues serving on its own listener.

## Dashboard API

The separate [Flodni Dashboard](../dashboard/README.md) service can read
a Bridge snapshot. Both the service and the connection are optional.
See the [planned release pairing](#versions-and-compatibility). The
built-in status page still shows aggregate counts only.

**Dashboard viewers can see release titles.** Give Dashboard its own
viewer password and private HTTPS origin. Keep the Bridge status listener
private to Dashboard and the status page proxy. Continue forwarding only
`GET /` through that proxy. Keep the raw Bridge response and bearer token
out of browsers and logs.

1. Configure the [status listener](#read-only-status-page), including
   its viewer password. Mount a separate random token at
   `KEY_DIR/bridge-dashboard-token`. Use 32 to 4096 printable ASCII
   characters without spaces, optionally followed by a single LF.
2. Set `BRIDGE_DASHBOARD_API=1`. Bridge checks the token against the
   viewer credentials, download password, SAB key, mounted application
   keys and Flodni token at startup. An invalid setting, missing listener,
   missing token or reused credential stops startup. Leave the setting
   unset or set it to `0` to disable the route.
3. In Dashboard, set `DASHBOARD_BRIDGE_URL` to the private Bridge status
   origin, including the port. Point `DASHBOARD_BRIDGE_TOKEN_FILE` at a
   read-only mount of the token. Leave both unset to omit Bridge.
4. Dashboard sends `GET /api/dashboard/v1` with exactly one
   `Authorization: Bearer <token>` header and no query. The endpoint
   rejects requests with `Origin` or `Sec-Fetch-Site`. The viewer login
   grants access only to the aggregate page. The dashboard token grants
   access only to this snapshot.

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

Enabling the snapshot leaves [client history checks](#client-history-checks)
off by default. Set `BRIDGE_CLIENT_HISTORY=1` separately to collect import
evidence. Staging alone cannot confirm a library import.

The endpoint samples each journal separately in memory. Reads add no
counts, write no state and contact no upstream service. All responses
use `Cache-Control: no-store`. A busy journal returns HTTP 503. Disabled
or unknown targets return 404, missing or invalid credentials return 401,
browser headers return 403 and unsupported methods return 405.
[Loopback tests](tests/test_dashboard_api.py) use synthetic jobs.

### Dashboard history

The optional `history` object reads existing
[daily counts](#daily-bridge-counts) in memory. An older Bridge or an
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
[History tests](tests/test_dashboard_history.py) exercise the UTC boundary,
counter failures and the combined response limit with synthetic data.

## Operate and recover

- `GET /health` checks the HTTP listener. Run `--check-usenet` inside
  the running bridge container to test authenticated SAB readiness.
  Add `--require-archive-key` for the encrypted archive gate.
- Run one bridge instance per private state directory. Bridge refuses
  to start if `STATE_DIR` is a symlink or the filesystem cannot lock
  the directory with `flock`. Bridge holds the lock until exit. A second
  writer exits before touching staging or either journal, even on a
  different port. Older versions do not honor this lock.
  `--check-usenet` can still run while the lock is held.
  Protect `torrents.json`, `usenet.json` and staging as private metadata.
  The Usenet journal stores job metadata and a digest. It does not
  retain NZB bodies.
- Each new torrent job gets its own directory, even when two release
  titles are identical. Use the completed job's `content_path` instead
  of constructing a path from the title. Existing journal paths remain
  valid. Removing one job leaves a shared legacy folder in place while
  another job references it.
- Detailed NZB refusal messages live in memory until removal or restart.
  The journal retains the generic failure so an older reader can reopen
  it. The rejection log includes the status, reason and any fixed detail.
- A temporary failure or interrupted NZB admission leaves a paused job.
  Diagnose the cause before explicitly removing and resubmitting it.
  Retrying the identical upload while held returns its existing job ID.
- Before upgrading, drain active jobs and back up state and staging
  together, preserving symlinks. Keep the previous image digest and
  configuration. Stop the old instance before starting its replacement.
  Verify client connections, history and existing library links. If a
  rollback needs a snapshot, reconcile jobs added since that snapshot
  before restoring. Never run two writers against the same journals.
- An interrupted legacy `metaDL` job reports an error on restart.
  Check the library before retrying a submission. A previous
  admission may have completed even if the bridge lost its response.

### Daily Bridge counts

Run `python3 -B /app/flodni_bridge.py --stats` inside the container to
read the last saved `stats.json` in `STATE_DIR`. The command needs no
keys, network or running listener. It skips recovery, takes no writer
lock and changes no files. The JSON report groups counts by UTC date
and configured category. `-cloud` means torrent and `-usenet` means SAB.
An unscoped poll goes under `unknown-cloud` or `unknown-usenet` unless a
requested torrent identifies its category. Missing counters mean zero
observations. The file contains no job identifiers, names or error text.

- `posts` counts valid submissions reaching admission, including refused
  batches. `items` counts the submitted torrents, magnets or NZBs.
  `deduplicated_posts` counts successful posts with no new job.
  `deduplicated_items` includes repeated items in accepted mixed batches.
- `jobs` counts committed claims. A `retries` event is a new claim with
  a matching failed row still in that application's journal. Removed
  rows and failures still waiting for a successful journal save provide
  no evidence for a retry. These counts cannot establish how many distinct
  releases were ever submitted.
- `saturated` counts capacity refusals, `oversized` counts torrent
  batches too large to admit and `admission_failed` counts worker start
  or journal errors. SAB can refuse an upload before validating its
  contents. `busy_uploads` and `oversized_uploads` count those separately
  from valid posts.
- `staged`, `failed`, `rejected`, Usenet `held` and `interrupted` count saved
  transitions, including interruptions recovered at restart. If a failure
  or hold first reaches disk in a later save, it counts once on the day
  of that save. Rows removed or replaced before that save do not count.
  A season pack can stage several files in one job. `info_polls`, `files_polls`,
  `properties_polls`, `queue_polls` and `history_polls` count requests
  separately. Neither staging nor polling confirms a library import.

Bridge keeps today and the previous 29 UTC dates, pruning on startup
and writes and filtering on reads. Polls share a 30-second timer.
Other events save immediately and include pending polls. A restart can
lose unflushed polls. Journal and statistics writes are independent, so
a crash can also leave gaps. If the file is invalid, changes unexpectedly
or cannot be written, Bridge logs `Bridge statistics degraded` once and
stops recording until restart. Filing continues. Check the private state
directory and preserve the original file before investigating.

Exit `0` and `status=ok` describe a readable snapshot. It can be stale
after a writer failure. A missing, unsafe or invalid snapshot produces
`status=degraded` and exit `2`.

### Client history checks

Set `BRIDGE_CLIENT_HISTORY=1` to let one background worker check Sonarr
and Radarr history. Configure the corresponding application URLs and API
key files above. Each request sends a download ID only to the client
mapped to that job's category. The worker reads one page of at most 250
history rows and 1 MiB per check. It follows no redirects and never
saves history responses. A five-second socket timeout and a five-second
deadline checked between body reads limit slow responses. A stalled header
or a read already in progress can delay the worker past the deadline.

The worker scans up to eight journal slots every 30 seconds, checking only
staged jobs. It retains up to 256 recent outcomes in memory for five
minutes. Polls do not increment the counters below. After Bridge saves
a removal, it queues a final check for that staged, failed or held job.
Removal never waits for the client. A restart can lose pending final
checks and counts between the journal and statistics writes. Bridge
does not reconstruct removed jobs or retry a failed statistics write.

Each final observation adds one job outcome to the configured category
on the UTC day the worker records it. Use `--stats` to inspect the totals.

- `client_imported_jobs` and `client_failed_jobs` require one matching
  grab and the corresponding import or explicit failure for every episode
  or movie. An unstaged job cannot confirm import.
- `client_partial_jobs` means only some targets have results.
  `client_mixed_jobs` means different targets have imports and failures.
- `client_unknown_jobs` covers missing or ambiguous evidence.
  `client_unavailable_jobs` includes inaccessible clients, invalid or
  incomplete pages and checks dropped when the 256-entry final queue
  fills. `client_overflow_jobs` counts those drops within that total.
- `client_grabbed_rows`, `client_imported_rows` and `client_failed_rows`
  count matching history rows separately. A season pack can contribute
  one imported job and several episode imports.

Bridge checks the exact download ID, target IDs and UTC timestamps.
Live polls use the exact start of the lookup as their cutoff. For a final
check, Bridge records when removal starts. The worker waits up to one
second for that UTC second to end, skipping the wait if it has passed.
The final check can include whole-second imports and failures during
the removal second. Only a unique Usenet ID can also count a whole-second
grab in that second. Torrent jobs still need a grab before the exact
cutoff. History row IDs must place the grabs before the results.

The next whole second is excluded, even if the worker runs late.
Fractional timestamps still have to fall fully before the original
removal instant. Later matching events or competing grabs make the
outcome unknown. An unknown outcome excludes rows admitted only by
the removal-second rule from all three row counters.

Torrent hashes can recur. Bridge excludes earlier history and requires
a known staging time for imports. A grab in the admission second can
confirm only a complete import with no competing attempt and every import
strictly after the staging second. The unique Usenet ID needs no admission
timestamp.

Before rolling back, preserve `stats.json` privately. Older versions with
a smaller counter allowlist report degraded statistics when they see the
new fields. Disabling checks stops new observations but keeps prior totals.
Filing continues independently of statistics.

### Check staging

In the container, run `python3 -B /app/flodni_bridge.py --check-staging`
with the same mounts, paths and Usenet setting as the bridge. It prints
counts only, skips startup and recovery, reads no credentials and never
follows links or opens media. It compares completed jobs with folders in
the four Bridge categories and checks torrent link names once per folder,
including shared legacy folders.
A missing torrent folder also counts all its missing links. The Usenet
journal lacks filenames, so the check counts observed links in completed
folders and flags empty folders. It cannot detect individual missing Usenet
links or tell whether media targets exist.

Exit `0` means no discrepancies observed. Exit `1` means missing or
unreferenced entries or empty completed Usenet folders. Exit `2` means
incomplete results. Unsafe entries and malformed journals count as
`unsafe`. Access failures, missing required journals and scan limits count
as `unreadable`. A missing Usenet journal is optional only when Usenet is
disabled and both Usenet categories are absent. An invalid journal skips
its categories. The limits are 16 MiB per journal, 64 components per root
and 100,000 staging entries overall. A live job can change between the
journal read and directory scan. Repeat when idle before investigating
residue. The command never repairs or deletes entries.

## Versions and compatibility

The bridge reports its own [build version](VERSION) with `--version`.
The versions advertised by its qBittorrent and SABnzbd endpoints
describe protocol compatibility and stay independent of that build.

The planned torrent readiness pairing is `bridge-v2026.12.4` with
`core-v2026.12.32`. Dashboard needs no change. Wait for the releases
and verify the images by digest before deployment.

The previous plan paired `bridge-v2026.12.3` with `core-v2026.12.29` and
optional `dashboard-v2026.12.1`. That Core version moved to
`ghcr.io/dezoxy/flodni-core`. Its binary and API reported `v2026.12.29`.
Migrating to the new image repository requires no changes
to service DNS names, `FLODNI_URL`, `GOSTORM_URL` or API paths.

The [isolated tests](TESTING.md#torrent-readiness) below cover source
candidates. They do not qualify release images or a deployment. The
mounted and application tests ran separately. The automated application
runs cover recovery before expiry.

In an additional local run outside CI, simulated Core kept one header
unavailable for the full 30 minutes. After nine attempts the pinned
Sonarr and Radarr versions both showed a paused job with its full size
remaining. Over the next 90 seconds neither requested a replacement,
blocklisted, imported or removed the job. Bridge made no more checks
and created no staging links. This run used the Bridge code from
[PR #475](https://github.com/Dezoxy/flodni/pull/475).

The `2026.12.2` candidate used the Bridge code tested in
[PR #414](https://github.com/Dezoxy/flodni/pull/414) at `47e7b79`.
Bridge tests passed on Linux amd64 and arm64. The `arr`, `mounted-reads`
and `extended` suites passed with the repository fixtures. The earlier
`2026.12.1` results come from
[PR #399](https://github.com/Dezoxy/flodni/pull/399).

| Bridge | Counterpart | Coverage |
|---|---|---|
| 2026.12.4 source candidate | Linux Core and FUSE | Enforced completion passed with a private local seeder and warm-on-add. The harness checked the scoped sample, rejected two changed identities, compared staged headers and verified imported byte ranges. Application requests were simulated. |
| 2026.12.4 source candidate | Sonarr 4.0.20.3014 and Radarr 7.0.3.10918 | A simulated Core withheld one header. Three Sonarr queue rows shared one two-file pack. Radarr queued one movie. Both applications showed the full size remaining and imported the same grabs after fresh samples succeeded. The generated media stayed readable. |
| 2026.12.4 pending journal | Bridge rebuilt from `bridge-v2026.12.3` | The older binary retained `checkingDL` and showed fallback paths without staging links. |
| 2026.12.2 source candidate | Flodni Core source `47e7b79` | Isolated daemon and FUSE reads with local torrent and news fixtures, including same-build Bridge recovery. |
| 2026.12.2 source candidate | Sonarr 4.0.20.3014 | Multi-episode NZB import, torrent season upgrade, rejected replacement, cleanup and job and episode history counts. |
| 2026.12.2 source candidate | Radarr 7.0.3.10918 | Torrent import, NZB upgrade, rejected replacement, cleanup and job and movie history counts. |
| 2026.12.2 source candidate | [Dashboard API](#dashboard-api) | Synthetic loopback and history tests covered access controls, title filtering, current jobs and bounded UTC counters. They did not qualify a Dashboard image pairing. |
| 2026.12.1 source candidate | Flodni Core source `749cecb` | Isolated daemon and FUSE reads with local torrent and news fixtures. |
| 2026.12.1 source candidate | Sonarr 4.0.20.3014 | Multi-episode NZB import, torrent season upgrade, rejected replacement, cleanup and verification of job and episode history counts. |
| 2026.12.1 source candidate | Radarr 7.0.3.10918 | Torrent import, NZB upgrade, rejected replacement, cleanup and verification of job and movie history counts. |
| 2026.12.0 source candidate | Flodni v2026.12.26 source | Real daemon, private local seeder, TLS news fixture, FUSE reads, rejection codes and restart. |
| 2026.12.0 source candidate | Sonarr 4.0.20.3014 and 4.0.19.2979 | Multi-episode NZB import, torrent season upgrade, rejected replacement and cleanup. |
| 2026.12.0 source candidate | Radarr 7.0.3.10918 and 6.1.1.10360 | Torrent import, NZB upgrade, rejected replacement and cleanup. |

The application tests use simulated Flodni responses and generated
videos. The separate mounted-read suite uses simulated client requests
and a real Flodni daemon. See the [test matrix](TESTING.md).

Bridge releases use `bridge-vYYYY.M.N` tags and the separate
`ghcr.io/dezoxy/flodni-bridge` image. Pin a qualified image by digest.
Matching the core's calendar version is unnecessary. See
[ADR 21](../docs/architecture/decisions/0021-separate-bridge.md)
for the process and release boundaries.

Before enabling releases, protect the `bridge-v*` tag pattern and
restrict the `bridge-release` environment to those tags with maintainer
approval. Only then set the repository variable `BRIDGE_RELEASE_ENABLED`
to `true`. The [release workflow](../.github/workflows/bridge.yml)
requires an annotated tag on a commit reachable from `main`. Its numeric
part must match `VERSION`. Include a `Breaking:` line in the tag message.
The workflow tests both Linux architectures and checks provenance before
assigning the image tag. A bridge release leaves the latest core release
in place. Check package visibility and verify an unauthenticated pull
of the qualified digest before advertising public availability.
