# Torrent readability

[Documentation](../README.md)

## Readability record

`GET /api/torrents/health` on the control port lists what Flodni has
recorded about each torrent's reads. With a token set it needs the bearer
header (no `?token=`). It answers 503 when the state database is off:
nothing is recorded then. The fields below are the supported contract for
outside tools; log wording and stub names are not (the `[Session]`
[log line](../operations/logging.md#session-log) is the one log format that is).

| Field | Meaning |
|---|---|
| `hash` | Full info hash, lower-case hex. Join it with `GET /api/library/list`. |
| `consecutive_failures` | Consecutive failures from mount sessions, wakes or [swarm probes](file-lifecycle.md#checking-swarm-readability). A failed mount session counts once, after 25 s with nothing served by the swarm. |
| `first_failure_at` | Start of the current run of failures; `null` when the count is 0. |
| `last_failure_at` | Last recorded failure; kept after a reset. |
| `last_failure_reason` | `no_peers`, `timeout` (the read gave up with peers connected or hit its foreground deadline while waiting for bytes), `not_active` (the engine did not have the torrent running), `unknown` (the engine did not answer in time), `metainfo_timeout` (the metainfo did not arrive within a wake's 45 s wait, see below), `not_stored` (the engine refused to wake the torrent because it keeps no record of it; not a failed read, see below); `null` for older records. |
| `last_failure_source` | `mount` for a FUSE reader, `wake` for a wake whose metainfo never arrived, or `probe` for a failed library probe. |
| `last_swarm_read_at` | The latest recorded swarm read from a mount session, a verified library probe or a warm fill with delivery evidence. `null` if none was recorded. |

`?failing=1` keeps torrents with at least one consecutive failure,
`?min_failures=N` those with at least N.

- Only bytes from the swarm reset the count. A cache hit never does.
- `not_stored` is not a swarm failure. A read through the mount on a torrent
  the engine refused to wake (see
  ["A stub the engine does not store"](../library/stubs.md#a-stub-the-engine-does-not-store))
  sets `last_failure_reason` to `not_stored`, `last_failure_source` to `mount` and
  `last_failure_at`, once per handle. A wake before the engine is up
  (`engine not ready`) is never recorded. It does not change `consecutive_failures`
  or `first_failure_at`, so such a torrent is not listed by `?failing=1` or
  `?min_failures=N`, and it is never a dead-swarm verdict. A session on it
  reports `failed_reads` 0. A later swarm read or failure replaces the reason.
- No entry means no evidence either way, not that the torrent reads.
- A `null` `last_swarm_read_at` is not a failure: reads answered from the
  caches do not set it.
- A session whose bytes came from the read-ahead pump rather than direct
  fetches may not set `last_swarm_read_at`; treat a single failure as weak
  evidence.
- A wake that had to fetch the metainfo from the swarm resets the count
  without setting `last_swarm_read_at`.
- `metainfo_timeout` is a swarm-side failure: the wake waited 45 s and the
  swarm could not deliver the metainfo (a private torrent with no peers looks
  like this). The open fails with EIO before a session exists, so it is
  recorded by the wake, with `last_failure_source` `wake`. It adds one to
  `consecutive_failures` (and starts `first_failure_at`), but at most once per
  torrent per 10 minutes: a player's retries, each a 45 s wait, are one
  occasion, so a burst cannot reach a threshold. A metainfo that arrives, or a
  swarm read, ends the streak. The check discovers no peers and never
  contacts one: it only reports a wait that already ran. A cancelled open or
  a torrent closed during the wait is not recorded.
- A cancelled read, a read Flodni refuses for the reader
  budget, and an open that fails before any read are not recorded either.
- Times are UTC. A mount session records its result when it closes, up to
  two minutes after its last read. A probe records its own result before
  it replies.
- An entry goes when the last stub of its torrent is removed through the
  library API, replaced by an add, or deleted through the mount. A session
  still open on that torrent is closed first, by the usual close rules (a
  session under 25 s gets no dead-swarm verdict), so it cannot write the
  entry back. A stub deleted directly on disk leaves the entry in place. Such
  entries stay until a startup prunes them. The prune runs only after a
  complete scan: both `movies` and `tv` exist and each held at least one
  stub, and no read failed. It is skipped otherwise, and the log says so. A stub
  that parses but declares a size outside the valid range is logged with
  its path and counted separately (the start-up summary line); it does not
  block the prune and its torrent's rows stay. An unreadable directory
  or file, or a stub that does not parse, still blocks it. The periodic
  inode prune applies the same test to its own walk.
- Join from `GET /api/library/list`: an entry whose hash that list does
  not carry belongs to a torrent that left the library. Ignore it.
- New reason and source values may appear; ignore the ones you do not
  know. `GET /api/library/list` always reports `file_index` (the
  engine's index, starting at 1; 0 means the stub carries none). Per-file
  records are the experimental `files` array below.

### Per-file records (experimental)

Each torrent object carries a `files` array, always present (`[]` when empty)
and followed only by `swarm` (below). It is **experimental**: it is outside
the contract sentence above and the stable-names promise, and its names may
change until its first consumer runs against it. It is served only with the
state database on. Three things write it. In index mode (`warmup_dir` set), a read through
the mount that leaves a file's head and tail windows both complete records the
file. In any cache mode, a quota eviction records `cache: evicted`, also for a
file with no earlier record. With `warm_on_add` set, the warmer records every
attempt, its catch-up included (see
["Warm on add"](../playback/warmup.md#warm-on-add)). A file nobody opened and
the warmer never tried has no record. A file whose windows were already
complete before this version may have none until a later read writes to them.
A torrent with records and no failure row is listed with
`consecutive_failures` 0 and nulls, unless `?failing` or `?min_failures` is
set; those keep their per-torrent meaning.

| Field | Meaning |
|---|---|
| `file_index` | The engine's file index, as in `GET /api/library/list`. |
| `readability` | `warmed`: the swarm delivered a piece under the windows (the engine stamps each piece when it passes its checksum); `present`: warm on add completed the windows and the engine holds no delivery time (rare); `failed`: a warm-on-add fill timed out; `unknown`: no verdict. `present` never replaces `warmed`; `failed` does, and the delivery time stays. The mount path writes only `warmed` and leaves `unknown` when the engine holds no stamp. |
| `cache` | State of the windows on disk, separate from `readability`: `cached`; `evicted` (quota eviction); `dropped_quota` and `dropped_no_evidence` (warm on add found no room and did not fetch, the first when it was allowed to evict never-played files, the second when it was not); `lost` (the windows vanished with no quota eviction mark) and `write_failed` (a write failed), both retried; `unknown` before any record. It is the last recorded event, not a live probe: a cache directory wiped by hand still reads `cached`. |
| `failed_attempts` | Warm-on-add fills in a row that got no bytes from the swarm in time; a `warmed` record resets it. Cache-side failures do not count. |
| `first_failed_at`, `last_attempt_at` | Start of the current run of failed fills, and the last warm-on-add attempt that recorded; `null` when unset. The mount path sets neither. |
| `last_swarm_delivery_at` | When the engine last completed a piece under the windows, not when the windows were written: a fill that read from RAM hours later still carries the delivery time. |

- Eviction changes `cache` only; it never changes `readability`.
- Times are RFC 3339 UTC or `null`.
- A scan by a media server that pulls the windows from the swarm counts as a
  swarm delivery, because the stamp is the fact, not who asked.
- The mount path does not touch `last_swarm_read_at` or the failure count of
  the torrent; the session verdict still owns those. Warm on add stamps
  `last_swarm_read_at` (with the delivery time, and it ends the failure
  count) only for a `warmed` outcome; `present`, `failed` and the cache-side
  outcomes never touch the per-torrent record.
- The series `flodni_warm_fills_total{trigger="mount",outcome}` counts the
  records the mount path wrote (`warmed`, or `cached` when no stamp exists);
  `trigger="add"` is warm on add.

### Swarm signal (experimental)

Each torrent object also carries a `swarm` key, always present, followed only
by `scrape` (below). It is **experimental**, outside the contract sentence above and the
stable-names promise, like `files`. It is `null` for a torrent the engine does
not have open: Flodni never wakes a closed torrent to fill it, and a torrent
with no record is not listed here at all.

| Field | Meaning |
|---|---|
| `awake` | Always `true` when the object is present. |
| `peers` | Peers connected to the engine now. |
| `seeders` | Connected peers that have every piece; `null` until the metainfo is in. |
| `last_piece_at` | RFC 3339 UTC time the engine last completed a piece of this torrent; `null` if none since it opened (the stamp is not kept across a close). |
| `rate_bps` | Download rate in bytes per second as the engine's one-second ticker last measured it. |

- The values come from a snapshot the daemon rebuilds every 15 s from the
  engine's existing stats; a request reads the snapshot and does not touch the
  engine. A torrent opened or closed since the last snapshot shows the old
  state for up to 15 s, and nothing is served before the first snapshot.
- `flodni_swarm_awake_torrents` (gauge) is the number of torrents in that
  snapshot.
- Not a verdict: zero peers on an awake torrent is a fact about now, not a
  dead swarm. Tested against a fake engine only; not run against a real swarm.

### Tracker scrape (experimental)

**Experimental**, apart from the stable fields listed below, and outside the
contract sentence above like `files` and `swarm`. Flodni asks each stored torrent's own
trackers how many seeders and leechers they know and reports the best answer
per torrent. Built and tested against local fake trackers (HTTP and UDP), not
against a real tracker.

**Stable fields.** These keys now have a consumer and are stable: they keep
their name and JSON type, and they are present in every object, null included.
- In each torrent's `scrape`:
  - `seeders` (number or null);
  - `answered`, `failed` and `unknown` (numbers);
  - `source` (`"http"`, `"udp"` or null);
  - `error` (string or null);
  - `run_id` (number).
- The top-level `scrape_pass.run_id` (number).

A test pins them (`scrape_contract_test.go`). The other fields stay
experimental: `leechers`, `scraped_at`, `unscrapable` and
`scrape_pass.finished_at`. So does the wording of `error`; its value set may
grow.

- **Which trackers.** The announce list of the torrent's stored record, as it
  is. A private torrent (BEP 27), and one whose metadata is not known yet and
  so might be, is asked at its own trackers only: every tier of its record
  that holds a host of the public lists Flodni adds on its own account
  (matched by lower-case host, so a rotated-out entry, another path, scheme or
  case still matches) is dropped whole, and there is no DHT, PEX or public
  fallback in this path. Residual gap: a record saved before the retracker
  gate keeps no record of where a tier came from, so a legacy tier in which no
  entry's host is in any current list cannot be told apart from the torrent's
  own. HTTP trackers are scraped at the BEP 48 URL (the last
  path segment `announce` becomes `scrape`; a tracker without one is skipped
  and counted), UDP trackers per BEP 15. Other schemes are skipped.
- **Passes.** A pass scrapes every stored torrent once. Hashes of one tracker
  go together: `tracker_scrape_batch` per HTTP request (default 100, 1 to 200;
  UDP keeps its 70 per packet). Each tracker host has its own worker, with its
  own timeout (10 s per request) and backoff: at least `tracker_scrape_pace_ms`
  (default 1000, 100 to 60000) between two requests to one host, doubling after
  each failed request (30 s, up to 6 hours or the interval), at least the
  tracker's own `min_request_interval` or failure reason interval, and after
  three failures in a row the host's remaining torrents of that pass get an
  error. A slow or failing host never delays another host. A block longer than
  2 minutes (a long backoff, or a tracker's long minimum interval) is never
  waited out inside a pass: the host's remaining torrents end that pass with
  `host backing off`, and the next pass serves the torrents tried longest ago
  first. A pass therefore ends in minutes, not hours.
  **Network.** HTTP scrapes use the engine's tracker proxy and user agent when
  one is configured; with a proxy configured UDP trackers are not scraped
  (UDP cannot go through it; logged as `udp skipped: proxy`), and an invalid
  proxy setting stops the scrape from starting. Before the torrent store is
  open (the first seconds after start) a pass is refused, `POST` answers 503.
  Answers over 512 KiB, nesting beyond 6 levels and redirects are refused.
- **Schedule.** `tracker_scrape_hours` (default 24, 0 to 8760) is the interval
  between scheduled passes, each start varying by up to 10 %, and each host
  waiting a random part of interval/48 (at most 10 minutes) so hosts do not
  start together. **0 turns the schedule off**; the on-demand route still
  works. The settings are read at start-up. Results are in memory: after a
  restart a torrent shows `scrape: null` until the next pass reaches it.
- **On demand.** `POST /api/torrents/scrape` (all torrents) or
  `?hash=<40 hex>` (one) starts a pass and answers 202 at once with
  `{"run_id": N, "started_at": ...}`. While a pass runs a second POST answers
  409 with the running `run_id`; an unknown hash is 404. Both routes need the
  bearer token when `api_token` is set. A manual pass has no start jitter but
  keeps the pacing and backoff.
- **On failure evidence (opt-in).** `scrape_on_failure` (default `false`,
  read live) starts a one-torrent pass, trigger `evidence`, when Flodni
  records failure evidence for a torrent: a dead-swarm verdict, a metainfo
  timeout or a failed warm. The record then holds fresh seeder counts within
  seconds instead of up to `tracker_scrape_hours` old. At most one such pass
  per torrent per hour, and none while another pass runs (no queue); the
  trigger returns at once and never waits on a read. It is the same pass as
  the other routes, so a private torrent is asked only on its own trackers.
  Off by default. A log line
  `[Scrape] evidence pass for <8 hex> started (<cause>)` marks each pass.
  An evidence pass becomes the latest pass in the status route and in
  `/api/torrents/health`, so a consumer that starts a full pass and then
  reads the health must accept a newer evidence pass there, or keep this
  switch off.
- **Status.** `GET /api/torrents/scrape/status` returns the latest pass:
  `run_id`, `trigger` (`schedule`, `manual` or `evidence`), `scope` (`all` or `one`),
  `state` (`running` or `done`), `started_at`, `finished_at` (null while
  running), `torrents`, `ok`, `errors`, `skipped` (counts of torrents:
  answered, ended in an error, nothing to scrape), and `previous` with the
  finished pass before it (or null).
- **Health.** Each torrent object has `scrape`, null until a pass has reached
  it. A scrape entry alone lists a torrent only while it is stored: one refused,
  dropped or removed after a pass began is not listed:

| Field | Meaning |
|---|---|
| `seeders`, `leechers` | The most seeders among the trackers that **answered with a count** (the leechers of that answer): 0 if every tracker that answered said 0; **null, never 0, when no tracker gave a count** (all failed, or all omitted the hash). For HTTP only a hash present in the tracker's `files` is a count (0 included); an omitted hash is "not known to this tracker" and is not counted. UDP answers a fixed triple per hash, so its 0 stays 0, and on a 0 tie an HTTP answer wins over a UDP one. |
| `answered`, `failed`, `unscrapable`, `unknown` | Integer facts about the torrent's trackers in that pass: gave a count; failed, timed out or were skipped as `host backing off`; cannot be scraped (`wss://` or another scheme, no BEP 48 scrape URL, UDP behind a proxy); answered over HTTP and omitted the hash. Flodni reports the facts and **the verdict is the caller's**: a 0 with `failed` above 0 is a weaker signal than a 0 with `failed` 0, and a 0 with `answered` 1 of several trackers is weaker than a 0 from all of them. |
| `source` | `http` or `udp`: the answer the numbers came from (a UDP 0 may mean unknown, so a consumer can weight it lower); null when there are no numbers. |
| `scraped_at` | RFC 3339 UTC time the entry was written. |
| `error` | Set only when no tracker gave a count, else `null`: the first failure as the host (`scheme://host:port`) and a failure class (`timeout`, `connection failed`, `http status N`, `tracker: <its reason>`, `malformed response`, `response too large`, `host backing off`, `internal error`, ...), or `unknown_to_tracker` when the trackers that answered all omitted the hash. Never a URL. |
| `run_id` | The pass that wrote the entry. |

  The response also has a top-level `scrape_pass` with the `run_id` and
  `finished_at` of the last finished pass over all torrents (null before the
  first; a one-torrent pass or one cut short by a shutdown does not count).
  If one tracker of a torrent answered and another failed, the answer is used
  and there is no error; `failed` says so. A torrent a pass did not reach (a
  one-torrent pass, a shutdown, a torrent added during the pass, no scrapeable
  tracker) keeps its
  previous entry with its old `run_id`; nothing writes an empty or zero entry.
  Entries of torrents that are no longer stored are dropped at the next full
  pass.
- **Secrets.** Announce URLs carry a passkey. No log line, health field,
  status field or metric holds an announce or scrape URL, a path or a query;
  they name the host only, and text a tracker sends back has every token of
  the announce URL (case-insensitively, longest first, and the first and last
  8 characters of a long one) replaced by `***` and is cut to 80 characters.
- **Metrics.** `flodni_tracker_scrapes_total{result}` (`ok`, `error`,
  `skipped`, counted per torrent and tracker; a hash a tracker omitted
  counts as `error`), `flodni_torrents_by_seeders{bucket}`
  (`0`, `1-2`, `3+`, torrents with numbers only),
  `flodni_tracker_scrape_evidence_total{result}` (`started`, `rate_limited`,
  `busy`, `disabled`: what `scrape_on_failure` did with each failure
  evidence event),
  `flodni_tracker_scrape_pass_running` (0 or 1) and
  `flodni_tracker_scrape_last_pass_finished_timestamp_seconds` (absent before
  the first full pass).
- Not covered: a tracker that answers 0 for a torrent it does not know reads
  as 0 seeders (BEP 48 gives no way to tell them apart), trackers behind
  redirects or authentication other than the URL, IPv6 literals in UDP
  trackers are untested.
