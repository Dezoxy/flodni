# Library stubs

[Documentation](../README.md)

## Stub contents and the stub scrub

A stub is a small JSON file: `url` (the engine's stream link, which carries the
info hash and the file index), `size`, `imdb` and `magnet`, written with sorted
keys. The `magnet` is always the bare `magnet:?xt=urn:btih:<40-hex info hash>`:
no `tr=`, `dn=` or `xs=`. A request's magnet, or the announce list of an
uploaded `.torrent`, goes to the engine and no further, because a private
tracker's announce URL carries the account's passkey. Nothing reads the stub's
magnet back (a wake takes the hash from the stream link and the engine's stored
record). The one indirect reader is the id lookup described under the scrub:
a stub with no `imdb` field gets its id from a regex over the whole file, so an
id that only an old `dn=` held is not carried by a new stub.
`library.WriteStub` takes the hash, not a magnet,
so no add path (magnet, `.torrent`, pack, replace) can write a tracker. Stubs
are written with mode 0644, as before.

Stubs written by older versions may still hold the full magnet. `flodni
scrub-stubs [--dry-run] [--allow-root] <source_path>` rewrites those once, on
request; the daemon never does it on its own. `source_path` is required and is
the directory the daemon is given as its source (it holds `movies/` and `tv/`),
not the mount path. It is not read from `config.json`, because the daemon's own
command-line source wins over the config and the two can differ. Flags go
before the path: a flag after it is refused, never ignored.

- **What it changes.** Only the `magnet` field, rebuilt from the hash the old
  one carried. Every other field and its bytes stay as written, because the
  rewrite goes through the stub encoder and a stub the encoder would not
  reproduce byte for byte is left alone and reported. A line-based legacy stub
  has only its magnet line replaced.
- **What it leaves.** A stub is clean only when its magnet is exactly
  `magnet:?xt=urn:btih:<40 lowercase hex>`, or empty; it is not written. A
  stub with no `imdb` field whose old magnet holds an IMDb-looking id
  (`tt` and 7 to 10 digits) is left alone and counted skipped, because the
  reader finds that stub's id by a regex over the whole file, magnet included,
  and a rewrite would lose it. A line-based stub whose third line is not a
  magnet is reported. Files that are not stubs (not JSON or line format with an
  `http(s)` link and a size, or larger than 64 KiB), symlinks and non-`.mkv`
  files are never written or followed.
- **mtime guarantee.** Each rewrite is one new file in the stub's directory
  that already has the stub's mode, owner, atime and mtime (set on the file
  before it replaces the stub), renamed over the stub after a last check that
  the stub is still the file that was read. The stub never exists with another
  mtime, which matters because the mount reports it to the media server and a
  change makes it rescan. Nothing touches the final path after the rename. The
  owner is set by the scrub, not by `atomicfile`: when it cannot be set (a
  non-root run over files of another user) that stub is reported, not rewritten.
- **Dry run.** `--dry-run` writes nothing; `rewritten` counts the stubs a real
  run would rewrite.
- **Output and exit codes.** One line, `scrub-stubs: scanned=N rewritten=N
  skipped=N errors=N`, and one `scrub-stubs: <path>: <reason>` line per error
  on stderr, with a fixed reason. It never prints a magnet or a URL. Exit 0:
  stubs were scanned and nothing failed. Exit 1: at least one stub was
  reported. Exit 2: a bad invocation (a flag after the path, no or several
  paths), neither `movies/` nor `tv/` under the path, a run as root without
  `--allow-root`, or no stub scanned at all (which also catches the mount path
  given by mistake).
- **Run it as the daemon's user.** As root it refuses unless `--allow-root` is
  given: a root run over a tree another user can write is the case to avoid. For
  example `docker exec --user <daemon uid> <container> flodni scrub-stubs
  /path/to/source`.
- **With the daemon running.** Safe, with one small window. A stub the daemon
  removed, replaced or rewrote since the scrub read it (a different inode, size
  or mtime) is skipped and never recreated or overwritten; that check runs
  immediately before the rename. The check and the rename are two steps, so a
  removal or a replace in between is still lost to the scrub. The only way to
  close it is to stop the daemon first, which is the recommended way for a
  library that is being changed.

The engine's own record of a torrent (its saved `config.db` entry) holds the
magnet or `.torrent` it was added with, trackers included: a closed torrent
wakes from it. After the scrub it is the only copy of a private torrent's
trackers, so back it up. No library route returns it.

## Listing stubs

`GET /api/library/list` (control port, `type=movies` or `type=tv`) reports each
stub with `path`, `fuse_path`, `size`, `hash`, `imdb`, `file_index`, `season`,
`episode`, [`warm_policy`](cold-releases.md#cold-releases) and `linked`.

| `linked` | Meaning |
|---|---|
| `true` | A library symlink points at this stub's base name. |
| `false` | None does: nothing the media server sees uses this stub. |
| `null` | There is no linked set to compare against: no walk has finished, no `plex_path_map` target is configured, or the set is older than three walk intervals. |

The set is the one the play webhook uses to break a tie between candidate
stubs. It is kept in memory and refreshed every five minutes; `list` reads no
extra file. Report only: nothing is removed or changed because a stub is
unlinked, and a stub linked by a link outside the `plex_path_map` targets reads
as `false`.

For the first 50,000 entries the HTTP list can also include three optional
fields. This limit applies only to the extra observations. The list still
returns all stubs. The stream URL must match the configured format with an
explicit file index, a full hash and a positive, JavaScript-safe stub size.
A legacy or ambiguous URL can leave these fields absent.

- `windows` reports `complete` when the memory indexes cover both configured
  warmup windows or `partial` for some indexed bytes with gaps. Both require
  the tail tracker to know the same media size as the stub. A head index
  alone lacks that size. A known conflict returns `size_mismatch` and
  suppresses the other observations.
- `readability` reports the historical record for this torrent and file
  index. `warmed` means swarm delivery was recorded, `present` means the
  windows were complete without a delivery time, and `failed` records a
  failed warmup attempt. History can survive eviction and carries no size
  of its own.
- `read_age` is `under_day` or `older` at 24 hours or more. It refers to
  the last delivery for `warmed` and the last attempt for `failed`. A later
  check can update the attempt time without changing readability. Age is
  absent for `present`, missing times and future times.

These independent observations can change as Core lists files. They use
only in-memory lookups and never probe media, wake a torrent or enumerate
sessions. Missing evidence is unknown. A complete index does not establish
integrity, current swarm availability or playback readiness.

## Auditing stubs against the engine's file list

`GET /api/library/audit` (control port, behind `api_token` like the other
routes) checks every stub's `index` against the file list saved with its
torrent's record, using the engine's own ids. It reads the stubs the list
route reads and the records without waking any torrent; it changes no stub,
record or state, and it runs only when asked, never at start.

```json
{"checked": 120, "mismatched_total": 1, "truncated": false,
 "mismatched": [{"path": "...", "hash": "...", "index": 3, "stub_size": 200,
                 "engine_length": 100, "reason": "length_differs"}],
 "no_file_list": {"stubs": 2, "torrents": 1, "hashes": ["..."]},
 "unreadable": 0,
 "orphan_records": [{"hash": "...", "name": "..."}]}
```

| Field | Meaning |
|---|---|
| `checked` | Stubs compared against a stored file list. |
| `reason` `no_such_file` | The index names no file in the list (`engine_length` is `null`). |
| `reason` `length_differs` | The index names a file of another length than the stub's `size`. |
| `no_file_list` | Stubs whose record holds no file list (saved before the metainfo arrived). They cannot be checked until one wake stores the list; the audit does not wake them. |
| `unreadable` | Stubs with no readable hash. |
| `orphan_records` | Torrent records the engine stores that no stub references, as `hash` (lower-case hex) and the stored `name`, sorted by hash and not capped. Nothing else of a record is shown, and a name that looks like a URL or magnet link is left empty. Report only: nothing is removed. An unreadable stub may reference one of them, so check `unreadable` first. `[]` when there are none. |

`mismatched` and `no_file_list.hashes` hold at most 200 entries each;
`mismatched_total` and `truncated` give the full count. Repair a reported
stub with `POST /api/library/remove` for its hash, then `POST /api/library/add`
again, which writes the stub from the engine's current list.

## A stub the engine does not store

A closed torrent wakes only from its stored record. Core checks that the
record and its metainfo both match the requested hash. This is the
[strict wake](../roadmap.md#before-a-deployment-relies-on-it). A bare
magnet would enable DHT and public trackers before the engine knew whether
the torrent was private (hard rule 3). A stub with no record, from an add made
before the engine saved it, a lost `config.db` (see
["Engine state and backup"](../operations/backup-and-recovery.md#engine-state-and-backup))
or a raw engine `rem` with the stub left, stops opening until it is
added again. At startup the daemon logs one `WARNING: N of M library
torrents have no stored engine record with metainfo` line, naming the first
five hashes, and exports `flodni_library_torrents_unstored` (counted once,
after the library walk). If any record is unreadable or invalid, startup
logs a warning without identifiers, omits the gauge and reports
`library_unstored` as `null`.

A temporary read failure logs `torrent store unavailable`. Missing, malformed
or mismatched metainfo gives `invalid stored torrent record`. A foreground
wake returns `EIO` in either case. The next request can retry. Neither error
marks a dead swarm or latches a missing record. After access checks, the
engine port's `/play` and `/stream` return 503 for a temporary lookup failure
and 500 for an invalid record. Neither falls back to adding the link.

Only a confirmed missing record prompts a re-add:

- An open of the stub answers `EIO` (`ENOENT` if the stub is already gone
  from disk) and logs `[VFS] wake refused at open ...`.
- A read on a handle that is already open, whose torrent the engine closed and
  then does not store, answers `EIO` with no fetch and no engine call after the
  first; the handle stays refused until it is reopened.
- Neither is a dead swarm. No failed read is marked and no dead-swarm verdict
  follows. The readability record gets its own reason, `not_stored` (see
  "Readability record"), and `flodni_wake_refused_total` counts it.
- A wake that comes before the engine is up is not a refusal. It is the
  separate, transient `ErrEngineNotReady`: an open or a read answers the same
  `EIO`, logs `engine not ready` (at most one line per 10 s), and writes
  nothing: no `not_stored` in the readability record, no latch on the handle
  or in warm on add, no `flodni_wake_refused_total`. The next read asks again.
  Start-up waits for the engine to come up (up to 60 s, then logs a WARNING and
  goes on) instead of a fixed 2 s.

The library adds the engine now saves at once (`save_to_db`), so only existing
stubs are affected. To repair one, add the hash to the engine with
`save_to_db` set (`POST /torrents` with
`{"action":"add","link":"magnet:?xt=urn:btih:<hash>","save_to_db":true}` on
the engine port; an explicit add, so the link's trackers are used and a
private torrent needs its `.torrent` instead), or run a library remove and
then a library add. A library add alone answers "already present" and changes
nothing.

Every path that starts a torrent for a hash, labelled:

| Path | Kind | What it does |
|---|---|---|
| A read or an open through the mount, warm on add, catch-up | wake | `native.Wake` loads the stored record (`torr.LoadStoredContext`). The magnet supplies only the hash. It refuses an unstored hash or a non-magnet link without fetching it. |
| `/play/{hash}/{id}`, `/stream` with a stored hash | wake | `torr.LoadStoredContext`. After access checks, `/play` accepts a bare hash (40 hex or 32 base32) and returns 404 for an unstored hash. Other formats return 400 without fetching or reading a URL or file. `/stream` wakes a stored hash from its record the same way. |
| The engine's own lookup of a stored torrent | wake | `torr.LoadStored` loads the stored record in the background. |
| `/stream?link=` on a new link with a legacy token or `admin` scope | explicit add | Checks again under the lifecycle lock. A stored record takes precedence over the link. Only a confirmed absence allows a link add. |
| `POST /torrents` (`add`) and upload | explicit add | The caller's link or file starts the torrent, a stored record or not; the stored metainfo and trackers are merged in when there is one. |

A cancelled playback request leaves the lifecycle queue without activating
the torrent. Native wakes return their wake slot. The same cancellation
check covers the final lookup before an authorized `/stream` link add.
If the file head is already cached, an open can return immediately and let
the background wake continue independently. Its 45 s timeout applies to the
metadata wait. Cancellation cannot interrupt an engine add, a save or kernel
I/O already in progress.

A load, a save and a removal of one torrent are serialised in the engine, so a
torrent that was removed stays removed: a wake that was still adding it
finishes first and the removal then takes it, and a save by an idle close that
lost the race writes no record. The one case left is an explicit add of the
same hash after the removal, which is a new add. This is unit-tested under the
race detector, and end to end: the `removal` variant of `make e2e` removes
three titles back to back (two through the library API, one with `rm`) while a
fourth is read and a descriptor is open on one of them.

## A stub whose file index is stale

A stub names its file by the index the engine gave it when the stub was
written. Flodni writes the index and the size from the same engine record, so
its own stubs agree with the engine. A stub from elsewhere, or an engine that
numbered a pack's files another way, can leave the index naming a different
file. The ids are the engine's own (the list saved with the torrent's record
and `Status()` serve the same ids): not the order of the metainfo and not a
sort of the paths. An open compares the stub with that list by one rule: the
stub's index wins when the engine's file there has the stub's length; else the
file of that length (by name if several), or the open fails with `EIO`.
[Cold releases](cold-releases.md#cold-releases) make this check at the first
data read
instead, so a stale stub can open and fail on that read.

- **The counter.** `flodni_stub_index_mismatch_total` counts the paths whose
  stub index differs from the file an open resolved, or names no file of the
  stub's length, once per path per process. Each first open logs one
  `WARNING: stub index:` line naming the path. It is 0 from the start. A
  non-zero value means a stale stub exists; zero over a few weeks of use means
  none of the files opened has one.
- **To repair a stub:** run a library remove and then a library add of the
  title. A library add alone answers "already present" and changes nothing.
- **What is guarded.** The open reads the engine's list from the engine when
  the torrent is loaded, else from the record saved with it, without waking the
  torrent. A warm head under the stub's index is used only when the file there
  has the stub's length; otherwise the open is cold (the torrent is woken
  first) and resolves by the rule above. When no file has the stub's length the
  open fails with `EIO` and the counter moves: nothing is served for a stub
  that cannot be matched. A record saved before the metainfo has no list; then
  an open takes a warm head only if it is no longer than the stub's file. Warm
  on add and catch-up refuse a file whose engine length differs from the
  stub's size (outcome `index_mismatch`). Not guarded: a torrent with no
  stored list whose stale stub shares its index with another file's warm head
  of a plausible length; `GET /api/library/audit` lists such stubs.
