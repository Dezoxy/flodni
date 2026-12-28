# Warmup and disk cache

[Documentation](../README.md)

## Warmup cache eviction

Use an absolute or relative directory for `warmup_dir`. Relative paths are
resolved from Flodni's working directory. Unguarded startup can create a
missing cache directory. The daemon rejects the filesystem root and paths
where resolving a symbolic link before `..` would change the selected cache.

For a dedicated ext4 cache, set `cache_volume_quota_gib` in the
configuration file and restart. Zero leaves volume admission disabled.
Keep the existing `warmup_dir` immediately inside the separate mount,
for example `/cache/index` on `/cache`. Create that directory before
starting Flodni. A missing directory, invalid mount or unavailable
filesystem measurement prevents guarded growth. Check the volume
metrics before running maintenance.

The volume allowance counts ext4 usage across the filesystem, including
files outside the index. It also holds 512 MiB of headroom and 64 MiB
for the checkpoint allowance, even when the checkpoint is on another
disk. Media writes leave a further 256 MiB for plan records. Set
`disk_warmup_quota_gb` in GiB below the volume allowance to leave room
for these reserves, filesystem metadata and staged replacements.

The optional [Usenet cache](../deploy/usenet.md#verified-video-ranges)
uses `usenet_cache_quota_mib` in MiB. It defaults to zero. Leave space
for it **within** the volume budget. For example, on a dedicated volume
with a 200 GiB allowance, set the torrent quota to 190 GiB and the
Usenet quota to 8192 MiB. That leaves 2 GiB for the reserves above,
filesystem overhead and working space. Quotas are fixed by default.
Set `dynamic_cache_quota` to true and restart to let either cache
[borrow unused space](../deploy/usenet.md#dynamic-cache-quotas).
The sum of the two configured quotas still bounds the media budget.

With the Usenet cache enabled, set `usenet_warm_on_add` to `true` and
restart for [new-import warming](../deploy/usenet.md#warm-new-imports).
One worker can fetch the rest of the first and last 4 MiB per video.
It yields to playback. Leave it off to retain only verified admission
bytes without extra provider requests.

A writer reserves its estimated peak before making room by eviction.
Flodni keeps unsettled allocations charged until a filesystem sync
reconciles them. This can temporarily refuse writes. Existing plans
remain separate from rolling media. Other processes can still consume
space on the filesystem. Use a dedicated volume.
See [ADR 0014](../architecture/decisions/0014-bound-cache-growth.md).

With the warmup cache on, a new head file that would pass the quota evicts
whole media files, head and tail together. Files never played go first, then
played files; each class goes oldest written first. An eviction does not stop at
the quota: it goes down to 95% of it (a fixed mark, not a setting), so the next
head writes find room instead of each starting another directory walk. The
headroom comes from files never played; a played file is taken only as far as
the quota needs. This is built and runs
today. The cache also keeps an in-memory list of which files are warm; it is
internal and not served, and only the aggregates below are exported
(`flodni_warmup_files`). Evicting the least recently read file is built but
off by default (`warmup_eviction_order`, below). Warm on add and its catch-up,
which fill windows on their own, are described in their own section below; both
are off by default.

The quota counts allocated blocks, not apparent sizes: a sparse file (a tail
written in pieces, a head with holes) counts what it holds on disk, as the
start-up walk, the eviction walk, writes and removals all do. Where a platform
reports no block count for a non-empty file, its apparent size stands in. The
cache keeps a ledger of what each file has contributed to the total, so a
removal gives back exactly that, and every change to the total happens under
one lock. Where a filesystem reports blocks late (ZFS within a transaction
group), a write counts at least the bytes it wrote: the total never reads low
because of the lag, and the next eviction walk corrects the rest. The window
lengths and the coverage the cache serves still follow the logical length of
the files. An eviction walk holds that lock while it reads the directory, and
a head write waits for it; the daemon logs a walk that takes more than 50 ms.

- **Eviction order (built, off by default).** `warmup_eviction_order` is
  `"written"` (the default, the order above) or `"read"`: inside each class
  (never played first, then played) the file read least recently goes first.
  A file's read time is the last cache hit on its head or tail, kept in memory
  only (not persisted, not served); a file not read since the daemon started
  ranks by its write time, and a file written after its last read ranks by that
  write. The tracking costs one atomic load on the read path and nothing is
  stamped under the default order. The played protection, the protected files of
  a fill in flight and the lock order of the quota walk are unchanged. An
  unknown value is logged at load and replaced by `"written"`; it is read at
  start. **The measurement that should decide switching it on:**
  `flodni_warmup_cold_reopen_total{previously_played="true"}` over
  `flodni_playback_starts_total` reaching 5% of plays over a few weeks at a
  full quota. The `previously_played="false"` series is a different problem
  (warm data evicted before its first play points at the quota or the order, not
  at recency) and does not argue for this switch. Not measured yet: it has not
  run against real plays.

- **Open files are skipped (built).** A quota eviction never takes a file a
  media-server handle holds open; the files are counted at open and given back
  at release. When open files leave no room, a new head is not cached and its
  reader is served from the engine, so open files cannot grow the cache past
  the quota with new heads. An operator's `warmup evict` request, a torrent's
  removal and the removal of a corrupt head do not ask. By default,
  removal during a read causes a cache miss and the reader tries the
  engine. A strict read can fail if its window disappears or changes.

- **Played** means a playback confirmed by Plex's play webhook, never a
  scanner's read. A webhook marks at most one file: a movie by file name,
  IMDB id or a unique title (and year); an episode by file name, or by a
  unique IMDB id that agrees with the file's season and episode, or by series
  title, season and episode together (`Metadata.parentIndex` and
  `Metadata.index`). When several candidates fit equally, or an episode
  webhook carries no season and episode and no file name, no file is marked:
  a missed play costs one file its protection, a wrong mark would protect a
  season. Marking does not change which file the webhook starts playback
  for.
- **Protection expires.** A play protects its file for `played_protection_days`
  (default 90) counted from the last play; after that the file ranks as never
  played. `0` means a play protects forever. A negative value is logged at
  load and replaced by 90.
- **Limits.** Without a webhook nothing is ever played, so the order is
  oldest first. With the state database off (`enable_state_db`) the marks
  live in memory and are gone at restart. A play whose webhook arrives
  before the file is opened is not marked. When only played files remain,
  any read through the mount can evict the oldest played file, because a
  play's first reads cannot be told from a scan before the webhook arrives.
- **State.** The marks are in the state database table `file_state` (schema
  13): the last play and whether the quota evicted the file. Schema 14 adds
  the experimental per-file record (see
  ["Per-file records"](../reference/readability.md#per-file-records-experimental))
  to the same rows; schema 15 adds `daemon_marks`, three daemon times (see
  ["Play webhook"](plex.md#play-webhook)); schema 16 adds `queued_at` (see
  "Scope" under catch-up).
  Eviction removes bytes only; the readability record stays. A torrent
  removed from the library loses its marks, and a startup prune after a
  complete library scan drops the marks of torrents that left it.
- **Log line.** Each evicted file logs one line, `[WarmupEvict] ` followed by
  a JSON object: `hash` (full), `file` (index), `head_bytes`, `tail_bytes`
  (0 when that window was not on disk), `age_s` (since the newer window was
  written), `played` (inside its protection) and `trigger` (`head_create`,
  `warm_add` for an eviction made to fit a warm-on-add fill, or `request` for
  one made by `POST /api/warmup/evict`). It carries no path. The prefix and
  field names are meant to be stable.
- **Free space on request.** `POST /api/warmup/evict` with the body
  `{"target_gb": 10}` (or `{"target_bytes": 10737418240}`; give exactly one,
  not negative; `0` empties what may be evicted) evicts down to that size now,
  in the same order as the quota: files never played first, then played files,
  each oldest first. It answers `{"evicted_files": N, "evicted_bytes": N,
  "total_bytes_after": N, "target_bytes": N}`; a target at or above the
  current total evicts nothing. `400` is a bad target, `405` is any method
  but POST, `503` is the cache off. **It is destructive:** it deletes warmup
  cache files (a file that was played goes too once the unplayed ones are
  not enough), which then come back only through the swarm or a refill. It
  needs the `api_token` bearer header when a token is set (no `?token=`),
  deletes only inside the cache directory, and touches no torrent, stub or
  record except the eviction marks a quota eviction also writes. Each file
  logs the `[WarmupEvict]` line with `trigger` `request`, and the eviction
  counters move as for a quota eviction. The configured quota is not
  changed: the next new head still evicts down to it.
- **Cold reopen.** `flodni_warmup_cold_reopen_total` counts a confirmed play
  on a session that opened with no ready head, of a file with an eviction
  mark; it counts once per eviction and clears the mark. `previously_played`
  says whether the file had been played before, expired or not.
  `flodni_playback_starts_total` counts the same confirmed starts (not
  playing to playing), the denominator for the rate. A start whose webhook
  resolves to no single file is still counted, but its cold reopen is not,
  so the rate is a lower bound. Neither counts a play whose webhook matches
  no open file.

### Index cache block checks

[IMPLEMENTED] **Off by default.** To enable strict reads, set
`verify_cache_blocks` to `true` in Core's `config.json` and restart.
Set `warmup_dir` to a dedicated index directory. Core refuses to start
if it cannot activate the index cache or the directory walk fails.
Each of `warmup_head_size_mb` and `warmup_tail_size_mb` accepts 1 through
4096 MiB in this mode.
Omission or zero uses the defaults of 64 MiB and 16 MiB respectively.

Dashboard and service saves cannot toggle verification. While enabled
or pending, a save that omits the directory or either size, or echoes
its running value, keeps that field's file edit. Other valid changes
to these fields take effect at restart. To undo a pending edit, change
the file directly.

**Coverage.** When a torrent read reaches Core through FUSE and overlaps
an indexed head or recorded tail range, the entire request needs checked
bytes. This includes probes, seeks and resumed playback. An intact
overlapping window can supply the bytes. A responsive RAM hit cannot
bypass the check. If Core cannot resolve the torrent hash or file index,
it refuses reads touching either configured window with `EIO`. The next
request retries resolution. With the file identified, reads wholly outside
recorded coverage keep the usual engine behavior, which can return data
before piece verification. Pages already served by the kernel bypass
Core. Usenet, import readiness and local subtitle preparation keep their
own read paths.

**Storage.** Core writes a version 1 `.checks` file beside each indexed
head or tail as verified data arrives. The media layout stays unchanged.
Only bytes copied from verified torrent pieces can supply a new SHA-256
digest. Each digest binds the torrent hash, file index and size, window
type and geometry, and block offset and length. Blocks start at the window
boundary and span 1 MiB each, with a shorter final block when needed.

Startup accounts for companions without hashing media. A pre-existing
window cannot gain a proof by hashing its current contents. The checks
detect accidental damage. A writer with access to both files could
replace the data and its digest together.

Opportunistic head and tail writes are best effort. Core queues the
range without waiting for space. A worker copies verified resident bytes
and writes them to disk. A full queue or pieces that leave memory before
the copy can leave a gap in the cache.

**Recovery.** Core checks whole blocks on demand. Missing, stale or
malformed proofs and mismatched bytes require a verified source. Core
tries verified resident pieces first, then foreground torrent demand
within the [read deadline](playback.md#foreground-read-deadlines).
Without verified bytes the read fails, even offline, and returns no
partial data. A later request can try again.

Core can overwrite an affected block in place when the same window
still covers it and space permits. Repair never extends a window or
evicts another file. A full or read-only cache can still allow delivery
from verified pieces without saving the repair. The next offline read
can therefore fail even after a successful online read.

**[IMPLEMENTED] Bounded repair retry.** If the media write returns zero
bytes with `EIO`, `EINTR`, `EAGAIN` or `ETIMEDOUT`, Core may try once
more in the same worker. It keeps a private copy of the verified block
and its allocation permit. It checks the original file and proof versions,
coverage, removal generation and space again. It never requests more
torrent data for the retry. Partial writes, failed syncs and proof
publication errors get no retry.

Only one retry can run across Core. A one-second cooldown follows each
admission, including a failed recheck. There is no queue. With a deadline,
at least one second must remain both before admission and before the
second write. The original deadline still applies. A slow filesystem
call can consume the remaining time or outlive cancellation. Its worker
keeps the slot until the operation finishes. Monitor
[checked repair counters](../operations/metrics.md#checked-cache-repairs)
for persistent storage problems.

After a shrink, routine cleanup can remove a head that exceeds the new
limit by more than 16 MiB. Core cannot repair a retained oversized head
in place, so each start may need an online source.

**Cost.** A small read can require a full block read and hash. Core
retains up to 16 MiB of checked payloads for reuse with matching file
and proof versions. Concurrent checks and repairs use additional
temporary buffers outside the
[piece budget](../operations/engine.md#shared-piece-cache-budget).
The [startup comparison](../../tests/e2e/startup.md) measures clean
cached headers. The
[restart test](../../tests/e2e/repair.md#strict-upgrade-and-downgrade)
checks synthetic recovery and image compatibility.

**Rollback.** Set `verify_cache_blocks` to `false` or remove it and
restart. Core can then serve damaged bytes without checking them. It
still counts companions against the torrent quota and removes them
with their windows. Builds predating companion support ignore those
files and omit them from quota accounting. Re-enabling strict reads
may require fresh source data for windows written with checks off.

### Offline SSD block audit

[IMPLEMENTED] Stop Core and all other writers, or use a consistent
read-only local snapshot. Check that the intended disk is mounted.
Run the binary as the cache owner with the absolute path of the dedicated
torrent index. Use its real path without symlinks, a trailing slash,
`.` or `..` components. Do not point it at a network or virtual mount.

```sh
flodni audit-cache /path/to/offline/index
```

With Docker, override the image entrypoint. The default script starts
Core even when given extra arguments. Mount only the offline index and
run as its owner. Set `INDEX` to its absolute host path and `IMAGE` to a
verified Core image containing this command.

```sh
docker run --rm --network none --read-only --no-healthcheck \
  --cap-drop ALL --security-opt no-new-privileges \
  --user "$(id -u):$(id -g)" --entrypoint /usr/local/bin/flodni \
  --mount "type=bind,source=${INDEX:?},target=/index,readonly" \
  "${IMAGE:?}" audit-cache /index
```

The command runs before daemon initialization. It reads no configuration
or database, acquires no cache lock and does no fetching, repair or cleanup.
It scans only the top directory for head and tail windows and their
`.checks` companions. It checks each recorded block against the version 1
digest and geometry on disk, independently of current settings and
`.cover` files. It cannot establish current torrent identity, playback
coverage or which side of a disagreement changed.

The audit reads sequentially with a 16 MiB/s application limit, a 1 MiB
burst and a 4 KiB charge per directory entry. Kernel read-ahead and
filesystem metadata traffic can differ. Memory for reads is bounded by
one 1 MiB block and one proof with at most 4,097 slots. Ctrl-C or SIGTERM
cancels the pass between reads. An in-progress kernel call can delay exit.

Linux must support `openat2` and `SEEK_DATA`/`SEEK_HOLE`. The process
needs its normal `/proc/self/fd` mount and permission to use `O_NOATIME`
on the directory and files. Leaf mounts, links and special files are
refused. Extent checks depend on the filesystem's hole reporting.
The audit rechecks file versions and rejects observed changes. Those
checks cannot provide a snapshot of an active cache.

One JSON object on stdout contains aggregate counts. No filenames or
torrent identifiers are printed.

- `windows` counts head and tail candidates, including orphan proofs.
  `missing_proof`, `missing_media` and `invalid_proof` count missing
  companions, orphan proofs and malformed or incompatible records.
- `matched_blocks` and `mismatched_blocks` compare complete data with
  nonzero slots. `unproven_blocks` counts empty slots. `missing_blocks`
  counts proven ranges with a hole or truncated data. A missing companion
  has no known slot count.
- `complete` describes the scan. Check `canceled`, `changed`, `unsafe`,
  `unsupported`, `denied` and `io_errors` for incomplete passes. A change
  in the directory itself discards the totals.

Exit 0 requires a completed pass with at least one match and no findings.
Exit 1 means a completed pass found disagreements or missing or invalid
evidence. Exit 2 means invalid usage, no candidate windows, an incomplete
pass or an output error. A partial report cannot clear the cache.

### Cache disk

With `warmup_dir` on its own disk, make the disk part of the start. This is
the deployment side; Flodni cannot tell an unmounted disk from an empty
directory.

- Make the start depend on the mount: `RequiresMountsFor=` in the systemd
  unit, or a Compose bind mount without `create_host_path` (so Docker fails
  instead of creating the path on the host).
- Keep the empty mountpoint unwritable (`chattr +i` on it while nothing is
  mounted), so a create under it fails.
- Use a journalling filesystem (ext4 or XFS). Ordinary head writes can
  remain unsynced. Strict mode syncs data before publishing a proof. FAT,
  exFAT and NTFS can expose bytes that were extended but never written after
  an unclean unplug.
- Restart Flodni after the disk returns. A directory that vanished at runtime
  is not re-created, and the totals are not rebuilt without a restart.
- Never delete `.dense-migrated` by hand. A missing marker next to a populated
  cache now checks every head for holes at the next start and drops only
  those (one WARNING line with the counts, and each dropped head named), so a
  deleted marker costs a scan, not the cache; a cache that has the marker is
  not checked. Copy a cache without sparse options (no `rsync -S`, no
  `cp --sparse=always`), and keep the marker with the copy: a head with a
  stored run of zeros reads as a hole. ZFS with compression does the same
  (it stores all-zero records as holes), so with a missing marker it can drop
  heads that hold long zero runs.

The following describes the default cache behavior. With
[strict checks](#index-cache-block-checks), a failed cache initialization
stops Core. A read of a previously indexed range may fail even when
the engine can return unchecked bytes.

- **Absent at start.** It creates the directory and runs on whatever
  filesystem holds the path, with a WARNING `warmup_dir is not a separate
  mount` when the directory already existed on its parent's filesystem. That
  is only a hint, since a plain directory looks the same, and it does not
  refuse to start. If the directory cannot be created, it logs a WARNING and
  runs with no cache.
- **Vanished at runtime.** Nothing re-creates it. Head and tail writes and
  fills fail and log, reads miss and go to the engine, and the quota walk
  keeps its old total instead of storing 0. A hung filesystem can still block
  reads; there is no timeout.
- **Read-only.** Heads already there are served (one WARNING, once); nothing
  new is written, and a file the quota cannot unlink is neither evicted nor
  marked evicted.
- **Full.** Failed creates and writes are logged, nothing false is recorded,
  and a fill reports that the file was evicted.

## Warm on add

**Experimental, off by default.** With `warm_on_add` set (and `warmup_dir`
set, see below), Flodni completes head and tail windows for new files with
the normal policy (`POST /api/library/add`) in the background, so the first
play starts from the SSD instead of waiting for the swarm. It is implemented
and tested against fakes and, for one title, end to end: `make e2e` adds a
fixture with the switch on, waits for the fill, stops the seeder and reads both
windows back from the SSD. Pause, the wake of a closed torrent and removal
while queued are covered by unit tests only (the `catch-up` variant does wake a
closed torrent and reports the engine's state for it before the pass).

- **Cost.** It downloads the windows (by default 64 MiB of head and 16 MiB of
  tail per file, `warmup_head_size_mb` and `warmup_tail_size_mb`; the tail
  window is page-aligned: its start is rounded down to a 4 KiB boundary, so it
  is up to 4095 bytes longer, and a read of exactly the last N MiB of a file
  stays inside it) from the
  swarm for each added file with normal policy, played or not. A private tracker
  may count that download against the account; that is why it is off by
  default. A pack added episode by episode warms each episode. Catch-up (below)
  does the same for the titles already in the library, until the cache is full
  (about 190 files at the default 15 GB at a time; room freed by evictions is
  filled again), so it can cost a private tracker one download per not-warm
  title.
- **Switch.** `warm_on_add` is read at each add, so a change saved through
  the Core API applies to the next add. Switching it off drops the queue and
  stops a running fill at its next check. It works only with `warmup_dir` set
  (index mode, where nothing reaches the SSD before its pieces pass their
  checksum). With `warm_on_add` set and `warmup_dir` empty, Flodni logs one
  warning and warms nothing.
- **What it does.** An add that wrote stubs hands the new files to an
  in-memory queue (4096 files; over that a file is dropped and counted as
  `dropped_queue_full`). Two workers take one title at a time and fill each
  file's windows in 4 MiB chunks, writing only verified bytes. A restart
  forgets the queue; catch-up (below) feeds the files that were not warmed yet
  in a later pass.
- **Pause.** While a read-ahead pump runs, or a playback the media server
  confirmed (or that the read pattern shows) still has an open file, the
  warmer stops. A running fill stops at its next check, up to one fetch (8 s)
  later; the file goes back to the front of the queue and nothing is
  recorded. The optional
  [shared piece cache budget](../operations/engine.md#shared-piece-cache-budget)
  also pauses the queue under memory pressure. It resumes when two checks
  5 s apart find both playback and pressure clear.
- **Removal.** Removing the torrent cancels its queued files and stops a
  running fill; a later add of the same hash starts again. A fill that
  outlived the removal has its cache files removed once more.
- **Room.** It checks for room before it fetches. It may evict only files
  never played, oldest first, and only when the state database is on and at
  least one play has been recorded. Without that evidence it evicts nothing:
  a file with no room is dropped (`cache: dropped_quota` or
  `dropped_no_evidence`) and counted as `no_room`.
- **Closed torrents.** A torrent the engine closed is woken from its hash
  alone, and only if the engine still stores it: the stored record brings
  back the metainfo, the private flag and the trackers it was added with, so
  a private torrent gets no DHT, PEX or public tracker from the wake. A hash
  the engine does not store, or stores without its metainfo, is refused: the
  job is skipped, counted as `wake_error`, and nothing is recorded. The check
  and the load of the record are one step against a removal, so a torrent
  removed meanwhile does not come back (see
  ["A stub the engine does not store"](../library/stubs.md#a-stub-the-engine-does-not-store)).
- **Outcomes.** One per file attempt, the `outcome` label of
  `flodni_warm_fills_total{trigger="add"}` and `{trigger="catchup"}`:

| Outcome | `readability` | `cache` | Per-torrent record |
|---|---|---|---|
| `warmed`: windows complete and a swarm delivery time is known | `warmed` | `cached` | `last_swarm_read_at` set to the delivery time, failure count reset |
| `present`: complete, no delivery time | `present` | `cached` | untouched |
| `already_warm`: the windows were complete | unchanged (`warmed` if this file's own earlier attempt delivered) | `cached` | stamped only in that case |
| `no_room` | unchanged | `dropped_quota` or `dropped_no_evidence`; catch-up records nothing | untouched |
| `failed`: a chunk did not verify in time | `failed`, `failed_attempts` +1 | unchanged | untouched |
| `evicted`: quota eviction took the windows during the fill | unchanged | `evicted`, not retried | untouched |
| `lost`: the windows vanished with no eviction mark | unchanged (`warmed` if a delivery was seen) | `lost` | stamped if `warmed` |
| `write_failed`: another error, such as a failed write | as `lost` | `write_failed` | as `lost` |
| `index_mismatch`: the engine's file at the stub's index has another length than the stub | unchanged | unchanged, not retried; only the attempt time is recorded (catch-up looks again after 20 hours) | untouched |
| `wake_error`, `dropped_queue_full` | nothing recorded | | |
| `skipped`: a file left behind after a `wake_error`, after a `failed` with no peers or no running torrent, or (catch-up) after a `no_room` of the same title | nothing recorded | | |

- **Delivery time.** The time kept is the latest swarm delivery seen across
  the attempts of a file, so a fill paused at 20:00 and finished at 23:00 from
  RAM carries 20:00. If a media server scan filled the windows from the swarm
  first, that scan recorded its own delivery, and an `already_warm` fill adds
  nothing.
- **Retries.** `lost` and `write_failed` are retried from memory after 10
  minutes, 1 hour and 6 hours, then left alone
  (`flodni_warm_cache_failures_total` makes a failing disk visible); catch-up
  tries such a file again after 20 hours. After a
  timeout with no peers, or a torrent the engine did not have running, the rest
  of that title's files are skipped without a record; warm on add does not
  retry them, and catch-up (below) picks them up in a later pass.
- **Log line.** Each attempt logs one line, `[Warm] ` followed by a JSON
  object: `hash` (full), `file` (index), `trigger` (`add` or `catchup`),
  `outcome` (also `stopped` and `cancelled` for fills that recorded nothing),
  `cache`, `reason`, `head_bytes`, `tail_bytes`, `delivered_pieces`, `delivered_at`,
  `evicted` (files evicted for room) and `duration_ms`. It carries no path.
- **Catch-up.** Experimental, tested against fakes and, for one title, end to
  end (`make e2e`, variant `catch-up`: off, then on after a restart, then a
  second restart that feeds nothing, then the windows read back with the seeder
  dead). The quota stop, the exclusion of evicted files, the overwrite of a
  stale eviction mark and the 20-hour rule are covered by unit tests only. It
  warms the titles that are already in the library: the
  ones filed before `warm_on_add` was on, and the ones whose warm failed or was
  dropped. It runs only with `warm_on_add` on, `warmup_dir` set and the state
  database attached (without the database an eviction mark would not survive a
  restart). With `warm_on_add` off it does nothing; with it on and `warmup_dir`
  or the database missing, Flodni logs one warning and does nothing. The first pass
  starts one interval after the daemon starts (3 minutes at the default
  pace), then a pass starts 6 hours after the previous one ended, from a fresh
  walk of the stubs; two passes never run at once.
  - **Pace.** `warm_catchup_per_hour` (default 20) paces feeds by file count.
    A pack can start many files together and delay the next title by that
    many intervals. Consider this before switching a large pack to normal.
    Each feed reads the setting again, so a configuration save applies
    to a running pass. `0` turns catch-up and day-scale retries off. A negative
    value is logged and replaced by 20. A pace raised from 0, or `warm_on_add`
    switched on, takes effect at the next pass: up to 6 hours later, or at a
    restart. A pass feeds one title at a time while the warmer is idle.
    Titles with eligible re-warms go first, newest stub first within each
    group. A pack stays together, with its re-warms before ordinary retries.
    The pass uses at most one of the two workers. Adds skip the backlog
    and playback pauses catch-up like any fill.
  - **Scope.** `warm_catchup_scope` is `"all"` (the default; the rule below
    unchanged) or `"retries"`. Use `"retries"` with `warm_on_add` on and no
    backlog to walk: catch-up then feeds only files warm on add attempted
    and did not finish, so a failure there is tried again and the titles
    filed before warm on add was on are left alone. The files are: a failed
    read (the same 20-hour wait and 4 failed attempts as below);
    `dropped_quota`, `dropped_no_evidence`, `lost` and `write_failed`; and a
    file warm on add queued over an hour ago with no outcome recorded, which
    covers a restart in the middle of a warm, a wake error and a queue that
    was full (`file_state.queued_at`, schema 16: written when warm on add
    queues the file, cleared when an attempt records any outcome, and read
    after a restart). A file never attempted by warm on add (no record, or
    only `cached`), a file warm on disk and an evicted file (except the
    re-warm below, which both scopes run) are never fed, and the gauge
    counts the never-attempted ones as `out_of_scope`. The
    rest of the rules below (20 hours, the cap and the quota policy) apply
    in both scopes. An unknown value is logged and replaced by
    `"all"`. Evidence does not change with the scope: a retried read the
    swarm served, failed or not, counts as it does today, and
    `dropped_quota`, `write_failed`, `lost` and a refused wake never do and
    never touch the readability or the title's streak. The pass logs its
    scope (`"scope"` in both `[WarmCatchup]` lines) and
    `flodni_warm_catchup_scope{scope}` says which one the last pass ran.
    Recommended pace for `"retries"`: `warm_catchup_per_hour` 6. The
    retries are few, a handful of files a day, and each one wakes a torrent
    and reads a swarm that already failed or a cache that was full, so
    there is nothing to hurry; at 6 an hour the first pass starts 10 minutes
    after the daemon starts. The default 20 is sized for walking a backlog.
  - **Which files.** A [cold release](../library/cold-releases.md#cold-releases)
    skips both scopes,
    including re-warming, and contributes nothing to the backlog.
    A file is skipped when both windows are complete on disk
    (the disk decides, not the record; a record without `cache: cached` is
    written, with no wake). It is not warmed when its `cache` is `evicted`,
    or it carries an eviction mark or time, including a file evicted before
    schema 14: eviction is left to its next play, except the re-warm below.
    A file that failed 4 times is given up on; only a read through the mount
    that the swarm serves, or an add again, makes it eligible. Once one file
    of a title has given up through failed swarm reads (`lost` and
    `write_failed` do not count, nor `not_stored`), the title's other files
    are given up too, so a dead pack costs one wake a day for four days, not
    for four days per file; any swarm delivery for a file of the title after
    that give-up makes them eligible again. Warm on add of a new file is not
    affected: an add still tries once. A file attempted under 20 hours ago
    waits, and so does its whole title when any file of it failed under 20
    hours ago (a no-peers failure skips the rest of a pack without a record).
    A title the engine refused to wake (`not_stored`, for example a stub the
    engine never stored) waits for a play. Everything else is a candidate: no
    record, `dropped_quota`, `dropped_no_evidence`, `lost`, `write_failed`,
    and a record that says `cached` while the disk does not.
  - **Re-warm after eviction.** An evicted file is fed again when a
    webhook-confirmed play of it is recorded within the last
    `played_protection_days` (the same setting that protects it from
    eviction; `0` means a play counts forever) and no attempt on it has been
    recorded since that play. It then goes through the same rules as any
    candidate (the 20-hour wait, the cap, the engine refusing the hash, a
    title given up as a whole, which a re-warm never overrides) and
    the same pace and quota policy as any catch-up candidate. A file never
    played, or last played longer ago than the protection time, stays
    evicted until its next play. A re-warm is an attempt, so a file warmed
    again and evicted again, or one whose re-warm failed, is not fed again
    until it is played again. Under scope `"retries"` the re-warm is fed too:
    the file was kept once, so it is a retry, not the cold backlog. There is
    no state of its own: such a file counts as `pending` in
    `flodni_warm_catchup_files` (and as `left_no_room` when the pass left it
    for room), and the `pass_start` line carries `"rewarm"`, how many of the
    pending files are re-warms. Files left evicted stay `evicted`.
  - **Quota.** Catch-up fills only free space by default. Set
    `warm_catchup_evict_never_played` to `true` in `config.json` or
    [Dashboard Settings](../dashboard/administration.md) to allow eviction
    of cached windows for files without a confirmed play.
    It needs the state database and at least one confirmed play in the
    library to evict. Plays confirmed by the playback webhook or the
    library confirm API protect their files from catch-up eviction, including
    plays older than `played_protection_days`. Each fill reads the setting
    when it starts. A settings API update that omits it keeps its saved value.
    Before waking a torrent, catch-up checks whether free space and eligible
    victims can cover the missing windows. That check leaves the cache intact.
    When eviction is enabled and authorised, catch-up stages all missing
    verified bytes for both windows before it can evict. A failed download
    leaves existing windows intact. It checks for remaining play evidence
    and rechecks the oldest eligible files together before removal.
    If a new play, open handle or warm fill protects one of
    them and the remaining files cannot make enough room, it keeps them all.
    Otherwise it evicts only enough whole files to fit the missing windows.
    The separate 95% low-water mark for ordinary cache writes does not apply.
    If the cache cannot make room, the pass ends, the file counts as `no_room`, and
    `flodni_warm_catchup_files{state="left_no_room"}` holds what the pass left.
    Each catch-up write stages the updated head or tail, syncs it to disk
    and measures its allocated blocks before replacing the cached window.
    This check also runs when catch-up has no play history and cannot evict.
    If another writer takes the space during the fill, catch-up stops before
    publishing a window that would exceed the quota. A fill can evict
    only at its initial admission. If allocation costs more than estimated,
    a later pass can use the measured difference when choosing victims.
    The quota counts committed head and tail files. Allow temporary disk
    space for the missing bytes of both windows per rolling fill, one
    replacement window and coverage records. Replacement is atomic per
    window. A disk failure after eviction can leave a partial fill.
    A pass also ends after three cache-side failures (`lost`, `write_failed`)
    of its own files.
  - **Retries.** There is no new state: the 20 hours and the 4 failed
    attempts are computed from `last_attempt_at` and `failed_attempts`, so the
    6-hour pass picks a failed file up once its 20 hours are over. The
    in-memory retries of a cache-side loss (10 minutes, 1 hour, 6 hours) stay;
    after them only the 20-hour wait applies, with no cap.
  - **Closed torrents.** It wakes only through the same check as warm on add
    (the engine must still store the torrent), never from the stub's magnet.
  - **Log.** Its attempts log `[Warm]` lines with `"trigger":"catchup"`, and a
    pass logs one `[WarmCatchup]` JSON line at its start and one at its end,
    with counts only (no path).
- **Metrics.** `flodni_warm_fills_total{trigger,outcome}` (`add` and
  `catchup`, every outcome from 0),
  `flodni_warm_fill_bytes_total{trigger,window}`,
  `flodni_warm_cache_failures_total{reason}`, `flodni_warm_queue_files`,
  `flodni_warm_paused` and `flodni_warm_catchup_files{state}`, the backlog as
  of the last pass: `pending` (also what a pass left because it was stopped, the
  pace was set to 0 or its disk failed), `retry_wait`, `gave_up` (a file's own
  4 failed attempts, or a pack-level give-up), `evicted`, `not_stored`,
  `out_of_scope` (scope `retries` only) and `left_no_room`.
  Already warm files and files a pass found no longer candidates are not
  counted. `flodni_warm_catchup_scope{scope}` says which scope the last pass
  ran.
- **Limits.** The queue and the retries are in memory. The eviction time is
  kept in whole seconds. With the state database disabled the warmer fills,
  evicts nothing, and its records stay in memory and are not served; catch-up
  does not run. A wake that fails for a passing reason (the engine busy) also
  skips the title; catch-up feeds it again in a later pass, once its 20 hours
  are over if an attempt was recorded. A title removed and added again while
  `warm_on_add` was off keeps its removal mark until a restart: catch-up lists
  it as `pending` every pass and feeds nothing.

### Warm the next episode (built, off by default)

`warm_next_episode` (default `false`) fills the windows of the next episode
while one plays, so a binge starts at once. It is built and has not run against
real plays yet. It reuses warm on add's warmer, so it needs `warm_on_add` on and
`warmup_dir` set; without them Flodni logs one warning and does nothing. With
it off nothing is listed, queued or counted.

- **When.** A play the media server's webhook confirmed (the same single-file
  resolution that marks a file played). Flodni lists the library, finds that
  episode and takes the next one in the same show: the next episode of the
  season, else the first of the next season, by the season and episode in the
  stub names. The show is the stub's show directory. A file that is not a
  library episode (a movie) does nothing and counts nothing.
  Both the playing episode and the next must allow automatic warming.
- **One at a time.** At most one next-episode fill is in flight per playing
  show; a second confirmed play of the show meanwhile counts `in_flight`. The
  fills run on their own worker, one after another, even during playback.
  Under pressure from the shared piece cache budget, this worker waits
  until its next 5 s poll finds pressure clear.
- **Stops and skips.** A stop for a single, uniquely matched file (basename
  or path map) withdraws a waiting fill once its last known source stops.
  This includes the stop during a skip. A new play alone could be another
  viewer. If it arrives first, Flodni keeps one alternate for the show
  and checks its eligibility and cache room again on withdrawal. The
  alternate reserves no queue space and can still be refused.
- **Shared work.** Flodni tracks up to eight distinct source plays per
  target in memory. It keeps queued work when ownership is uncertain,
  including repeated starts on a live file, multiple observed handles
  or more sources than it tracks. A missing stop can leave work queued.
  This uses file events only and collects no player identities. A stop
  can interrupt the initial pressure wait. It leaves dispatched fills,
  manual requests, warm on add and catch-up alone.
- **Never evicts.** Before it queues anything it asks the cache whether the
  windows are warm already (`already_warm`) and whether they fit without
  evicting (`no_room`, then it skips). The fill itself runs under the
  never-evict policy, is not retried after a cache failure and stops at a
  removal or a shutdown; the next confirmed play asks again.
- **A season pack is skipped.** When the next episode is a file of the torrent
  being played (a pack), it is skipped (`same_torrent`) unless
  `warm_next_episode_same_torrent` is `true` (default `false`): a second reader
  on the playing torrent splits the engine's read-ahead, and a playing stream
  that slows down costs more than the head start gains. Only a next episode in
  another torrent is filled by default.
- **Metrics.** `flodni_warm_next_episode_total{outcome}` reports `queued`,
  `no_next`, `same_torrent`, `no_room`, `already_warm`, `in_flight`, `stopped`
  and `error`, every value present from 0. A stop before admission counts
  as `stopped`. A play retained as an alternate counts once as `in_flight`.
  `flodni_warm_next_episode_withdrawn_total` counts accepted requests
  withdrawn before dispatch. The fills themselves show as
  `flodni_warm_fills_total{trigger="next"}`.
- **What should decide switching it on.** Not measured yet. Switch it on for a
  trial when a series is watched episode after episode and the first read of
  the next one is slow: `flodni_session_first_byte_seconds` of a binge's
  later episodes. Then check that the playing stream does not slow down while
  a fill runs: `flodni_read_stalls_total{confirmed="true"}` should not rise
  against the same weeks with it off, and `flodni_warm_next_episode_total{outcome="no_room"}`
  should be small (a full cache is skipped, never evicted for this).
