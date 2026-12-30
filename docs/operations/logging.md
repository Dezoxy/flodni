# Session and daemon logs

[Documentation](../README.md)

## Session log

A session covers the reads of one torrent-backed file, from an open until
the file has been idle for a minute. `GET /api/sessions` lists the open
sessions and the last 200 closed ones, in memory. Each closed session is
also written to the log as one line, so a log store keeps the history. The
image tees the log to `tiramisu.log` under `$FLODNI_LOG_DIR` (default
`/state/logs`); that file survives a container recreate only when its
directory is on a mounted volume, and it is not rotated. Without the log FIFO the line
goes to stdout only. A session still open at shutdown is closed then, with
the same rules: one younger than 25 s is never condemned as a dead swarm.

```text
[GoProxy] 2026/11/12 09:02:10 [Session] {"path":"/mnt/flodni-real/tv/Example/Example.S01E01_0123abcd.mkv","hash":"0123456789abcdef0123456789abcdef01234567","size":31461601,"opened_at":"2026-11-12T09:00:05Z","closed_at":"2026-11-12T09:02:10Z","bytes_served":31461601,"first_byte_ms":12,"reads":241,"failed_reads":0,"outcome":"served","file_index":1,"bytes_fetch_block":135393,"bytes_racache_hit":31326208,"bytes_warmup_head":0,"bytes_warmup_tail":0,"swarm_served":true,"duration_ms":125000,"failure_reason":null,"reopens":0,"stalls":0,"max_stall_ms":0,"confirmed":false,"id":7,"resumed_from":0,"paced_ms":0}
```

Everything after `[Session] ` is one JSON object on one line, the same
object `/api/sessions` returns. An open session also carries the fields
marked "open sessions only". It has outcome `open`, no `closed_at` and
live counters, so the byte fields can differ from
`bytes_served` by a read in flight. Parse the JSON; do not grep the path,
which `json.Marshal` escapes (`&`, `<`, `>`). Key order is not part of the
contract. The prefix and the fields below are the
supported contract: fields may be added; none is renamed, retyped or
removed. Ignore fields and outcome values you do not know. The `[TTFF]`
and `[DeadSwarm]` lines are unchanged, and their wording is not a contract.

| Field | Type | Meaning |
|---|---|---|
| `path` | string | The stub's path in the library. |
| `hash` | string | Full info hash, lower-case hex. |
| `file_index` | number | The index the stub carries, as `file_index` in `GET /api/library/list`; 0 if it carries none. |
| `size` | number | File size in bytes. |
| `opened_at`, `closed_at` | string | UTC, RFC 3339, whole seconds. |
| `duration_ms` | number | Open to close, including the idle wait before the close. |
| `first_byte_ms` | number or null | Open to the first raw byte read before subtitle projection. `null` if no raw bytes were read. |
| `bytes_served` | number | Raw bytes read before subtitle projection, summed across the five serving paths below. |
| `bytes_fetch_block` | number | Bytes of reads that waited for the engine. |
| `bytes_racache_hit` | number | Bytes of reads answered from the read-ahead cache in memory. |
| `bytes_rolling_hit` | number | Raw bytes answered from the [rolling SSD cache](../playback/read-ahead.md#rolling-cache). Omitted at zero. |
| `bytes_warmup_head`, `bytes_warmup_tail` | number | Bytes of reads answered from the head or tail window on disk. |
| `swarm_served` | boolean | A read was answered through the engine while a peer was connected: the rule that sets `last_swarm_read_at`. |
| `reads`, `failed_reads` | number | Completed and failed raw reads, recorded before subtitle projection. |
| `failure_reason` | string or null | Why the last failed read gave up (the values of `last_failure_reason`); `null` if no read failed. Set whenever a read failed; only `dead_swarm` says the session counted as a failure. |
| `reopens` | number | Times a read on an open handle woke a torrent the engine had closed as idle. The wake at open does not count. |
| `stalls`, `max_stall_ms` | number | Completed raw reads that took over one second, and the slowest one in milliseconds. |
| `stalls_after_seek` | number | How many of `stalls` counted as cause `seek` (see `flodni_read_stalls_total`). The `[TTFF]` close line ends with the same number as `seek_stalls=N`. |
| `confirmed` | boolean | A play webhook confirmed the file while the session was open, or it was confirmed when the session started. Sticky: a later stop webhook does not clear it. |
| `id`, `resumed_from` | number | A number for the session, unique within one daemon run (it restarts at 1), and the `id` of the session this one continues; 0 for a session that began with an open. Follow `resumed_from` to stitch a paused playback back together. |
| `paced_ms` | number | Milliseconds the file's read-ahead pump was parked by fill pacing during the session; 0 with one viewer or pacing off. See [Fill pacing](../playback/read-ahead.md#fill-pacing). |
| `outcome` | string | `served`: 1 MiB or more, or over 64 KiB with a read past 8 MiB or in the tail window. `probe`: fewer bytes, a scan. `unserved`: no bytes. `dead_swarm`: the session counted as a failure in the readability record, whatever it served; it never appears when the state database is off. The thresholds may change. |
| `session_age_seconds` | number | Open sessions only, not in the log line: seconds since the session opened. |
| `last_read_offset`, `last_read_end` | number | Open sessions only, not in the log line: where the last served read started, and where it ended (start plus the bytes returned), in file bytes. Absent until a read has returned data. |
| `ahead_bytes` | number | Open sessions only, not in the log line: how many bytes from `last_read_end` on the player can read without waiting. It combines RAM, rolling SSD and verified engine pieces without double counting. It stops at the first gap, EOF or 1 GiB. Absent when `last_read_end` is, when the stub carries no `file_index`, or when the engine does not hold the torrent. Worked out when you ask, never on the read path. |
| `rolling_bytes` | number | Open sessions only. Published rolling payload for the active file, shared across opens. Omitted without a matching rolling entry or usable read position. |
| `rolling_ahead_bytes` | number | Open sessions only. Contiguous coverage from `last_read_end` in rolling SSD alone, up to 1 GiB. It can overlap RAM and engine coverage and is already included in `ahead_bytes` when measured. |
| `frontier_offset` | number | Open sessions only, not in the log line: the end (exclusive, in file bytes) of the run of verified pieces that starts at `last_read_end`, the engine alone, without the cache. It equals `last_read_end` when the piece under it is not complete, and stops at the end of the file or 1 GiB past `last_read_end`. Present when `ahead_bytes` is. |
| `pump_offset` | number | Open sessions only, not in the log line: the file offset the pump of this file fetches next. Present while a pump runs for the file. Read it with `player_off` and `ahead_bytes` to see whether a shallow `ahead_bytes` is a pump that lags or one that is not following the player. |
| `player_off` | number | Open sessions only: the player position the pump last saved (written when a primary handle is released), so it can trail the live position. Present with `pump_offset`. |
| `primary` | bool | Open sessions only: whether a primary handle is open on the file, the handle the pump follows. Present with `pump_offset`. |
| `refs` | number | Open sessions only: how many handles share the file's pump. Present with `pump_offset`. |

- The five byte fields split each raw read by answering path. One read
  can use both RAM and rolling SSD. Bytes fetched from the swarm reappear
  under the cache fields when later reads find them there, and the engine
  can answer a fetch from pieces it already holds. `swarm_served` records
  an engine response with a connected peer. A rolling hit leaves it unchanged.
- `served` means the reader got bytes, not that the swarm sent them.
- A session is per file, not per open or per playback. Opens that overlap
  share one. A playback that pauses for more than a minute (30 s once the
  session is older than 30 minutes) closes its session; the first read
  after that, on the same handle, opens a new one with `resumed_from` set,
  so a paused playback is one session per stretch of reads. Each session
  gets its own verdict: a resumed session that fails is judged on its own
  reads and, like any session, only counts as `dead_swarm` once it has
  lasted 25 s. A scan's handle that releases closes its session and leaves
  nothing to resume. A session that ended when another handle closed before
  the first byte shows as `unserved`, and its next read starts a resumed
  session.
- `reopens`, `stalls` and `max_stall_ms` are lower bounds: a play with long
  gaps spans several sessions, one per pause. The process-wide counters
  `flodni_torrent_reopens_total` and `flodni_read_stalls_total` have no
  such gap.
- The `confirmed` label of the three process-wide counters is per torrent: a
  scanner's stall on a sibling episode of a confirmed season pack counts
  `confirmed="true"`, while that session's own `confirmed` is false. The
  label comes from a set rebuilt once a second, so a webhook can show up in
  it a second late.
- Counting edges: a read that waits over a second for another reader's
  fetch counts its own stall; the wake's own duration is not part of the
  stall measure; reopens can exceed idle closes, because two reads in
  different cache chunks can both wake a closed torrent.
- A session still open when Flodni stops gets no line.
- `bytes_served` counts raw bytes before subtitle projection. A later
  projection failure can prevent those bytes reaching the kernel. The
  kernel page cache can answer repeated reads without a new Flodni request.
- The line carries the library path. Remove it before sharing a log.

## Live reader quality

[IMPLEMENTED] `GET /api/sessions/quality` returns a fresh JSON sample for a
local playback monitor. Core disables this endpoint by default. Set
`FLODNI_SESSION_QUALITY=1` on Core and restart to enable it. Only an
[authenticated reader](../deploy/authentication.md) may request it. An open
listener refuses access. Responses carry `Cache-Control: no-store`.

This optional request reads in-memory counters without contacting Plex,
the engine or an NNTP provider. It does not change `GET /api/sessions`,
playback decisions, admission or concurrency limits.

| JSON field | Type | Meaning |
|---|---|---|
| `key` | string | A fresh 32-byte random key in lowercase hexadecimal for this response only. |
| `complete` | boolean | False means the sample cannot establish unique matches. Discard it. |
| `readers` | array | Up to 64 current readers. Empty when incomplete or idle. No history. |
| `readers[].source` | string | `torrent` or `usenet`. |
| `readers[].file_key` | string | Lowercase hexadecimal HMAC-SHA256 of the relative virtual mount path. |
| `readers[].id` | number | Positive process-local uint64 for the torrent session or Usenet handle. |
| `readers[].opened_at` | string | UTC RFC3339Nano open time. |
| `readers[].confirmed` | boolean | Torrent session has a current or restored confirmation and no observed stop. A live player still needs a separate match. Always false for Usenet. |
| `readers[].stalls` | number | Reads taking over one second since open. Torrents count inner reads, so one FUSE request can add several stalls and can still fail. Usenet counts successful demand reads only. |
| `readers[].stalls_after_seek` | number | Subset of stalls attributed to a seek. |
| `readers[].failed_reads` | number | Torrent session failure observations can include both an exhausted refill and its parent. Usenet counts handle reads returning EIO or ETIMEDOUT. |
| `readers[].pending_ms` | integer | Only with `?pending=1`. Age in whole milliseconds of the oldest in-flight FUSE read on this handle. Zero if none or under one millisecond. |

Use `GET /api/sessions/quality?pending=1` to sample a wait before the first
byte or between replies. Only reads on the current open count. Kernel
read-ahead can issue these reads. Flodni's own prefetch is excluded.
A torrent still needs a matching live session. When one read
finishes, the next sample measures the oldest remaining read. A pending
read alone cannot establish that the player is buffering.

Decode `key` to bytes before computing each HMAC locally. Use the exact
UTF-8 path relative to the virtual mount, with slash separators and no
leading slash. Preserve case and Unicode bytes. A Usenet path includes
`usenet/<release-id>/<filename>`. A recipient can test guessed paths with
the key. Keep paths, keys and reader records in memory and send only
aggregates to monitoring. Never log the sample.

Match only one live player to one reader with the same file key in the
same complete sample. Duplicate Usenet opens keep distinct IDs and share
a file key. Torrent handles sharing one session make that row ambiguous,
so Core omits it and keeps unrelated rows. Closed or stopped sessions and
sessions without a matching live handle are absent. An open handle alone
does not establish playback. Reset counter baselines on a process restart,
identity or open-time change, missing evidence or a counter decrease.

Core returns an incomplete sample above 64 live handles across both
sources, including duplicates, or if it encounters an unsafe path, visits
over 128 torrent registry entries including releases, or detects Usenet
handle churn while copying counters. With `?pending=1`, visiting over 128
in-flight FUSE requests also makes the sample incomplete. A snapshot can
race an open, close or read completion.
The endpoint supplies no player details, filenames, hashes of torrents,
provider errors or upstream identifiers.

## Logging

The daemon logs through `log/slog` (`internal/flog`). The default output is
the text it has always printed, one line per event: an optional `[Name] `
prefix, the time (`2006/01/02 15:04:05`), then the message. There is no
level token in the line; the level only filters. A line that carries
structured fields appends the ones its message does not already show, as
`key=value`.

| Key | Env | Values | Default |
| --- | --- | --- | --- |
| `log_format` | `MKV_PROXY_LOG_FORMAT` | `text`, `json` | `text` |
| `log_level` | `MKV_PROXY_LOG_LEVEL` | `DEBUG`, `INFO` (`WARN`, `ERROR`: reserved, behave like `INFO`) | `INFO` |

`log_format` `json` prints one JSON object per line instead: `time`,
`level`, `msg`, `logger` (the `[Name]` prefix, when there is one) and the
line's fields. `msg` is the same text the default format prints, so a
documented line keeps its wording and payload in both formats. An unknown
`log_format` falls back to `text` with a warning. Both keys apply at start
and on a configuration save through the Core API.

`log_level` `DEBUG` shows the debug lines; any other value shows Info and
above. `WARN` and `ERROR` are accepted but reserved: they behave like `INFO`,
so a `log_level` never hides a contract line (`[Session]`, `[Warm]`,
`[WarmupEvict]`, `[Startup]`, `[Webhook]`, `[ReaderBudget]`, `[DeadSwarm]`). A line whose
text starts with `[DEBUG]` is Debug (hidden unless the level is `DEBUG`), one
with `WARNING` or `Warning` near its start is Warn, one with `ERROR` or
`[PANIC]` is Error, everything else is Info.

**Stable lines.** The text of these lines does not change without a note
here, in either format; match them by substring: `[DiskWarmup] Initial
size`, `[DiskWarmup] Active`, `[StateDB] Active:`, `[StateDB] Migration
complete:`, `[StateDB] Migration already completed`, `Failed to open
StateDB`, `InodeMap: Loaded`, `FUSE mounted at`, `[FUSE] mounted, bdi`, `Library
torrents with no
stored engine record with metainfo`, `Failed to parse`, `physical_source_path
... differs`, `CORRUPT CACHE`, `prune skipped`, `Startup GC: Pruned`, and,
from the GoStorm engine, `Successfully migrated`, `Settings file was corrupt`
and `Migrate torrent`. The container entrypoint's `is NOT on a mounted
volume` warning is printed by the shell and is not affected. The JSON
contract lines, `[Session]`, `[Warm]`, `[WarmupEvict]`, `[Startup] report` and
the `[Webhook]` status line, are described in their own sections and are byte-identical in
both formats; `[DeadSwarm]` and `[TTFF]` wording is not a contract. The
GoStorm engine's own log lines still use the standard logger, so they keep
their old shape in both formats.

**Tracker credentials in logs.** A private tracker's announce URL carries the
user's passkey, in its path, its query or its userinfo, and a magnet carries it
in `tr=` and `xs=`. Every log line that can hold a link, a magnet, an error built
from one or an announce URL goes through one redactor (`internal/redact`), which
keeps `scheme://host[:port]` and replaces the rest with `/<redacted>`: the add
line prints `add torrent https://tracker.example/<redacted>`, a failed announce
says which tracker failed and why. This covers the add API, the wake and
activation errors, the discovery boost's failure list and all of the engine's
own log lines, the debug ones included (the engine's `EnableDebug` setting
logs every announce, with its URL, redacted). A `torrs://` link is replaced
whole, since it packs the trackers.

The conversion from `log.Printf` is `scripts/slogify` (see its [README](../../scripts/slogify/README.md)); it
can be run again on a newer tree.

**Play line.** The daemon writes one `[Play]` line for a confirmed play
with at least one session that passed the playback filter. The fields below
follow the message as `key=value` in text and appear as keys in JSON. Only
sessions passing that filter contribute to the line. A pause can close a
session and the next read opens one linked by `resumed_from`. The play ends
when the session has closed and the last handle has been released, at
the final stop webhook, or at shutdown, whichever comes first. Releasing and
reopening a handle during a seek keeps the open session alive. The stop
takes a snapshot. A new play confirmed before that session closes starts
its own counters and start timer at reconfirmation. Its line excludes
requests started earlier and watch time before reconfirmation. Session
counters remain cumulative. Unconfirmed scans and probes write no line.
No read, pump or cache decision uses this record.

| Field | Meaning |
| --- | --- |
| `hash`, `file` | First 8 characters of the info hash, and the file name. |
| `start_ms` | Open to the first raw byte of the play's first session, before subtitle projection. -1 if no raw bytes were read. |
| `watch_s` | Confirmed watch seconds, counted as `flodni_confirmed_playback_seconds_total` counts them. |
| `stalls` | Served reads over one second, with `stalls_evicted`, `stalls_pump_behind`, `stalls_no_pump`, `stalls_swarm` (by `origin`) and `stalls_primary`, `stalls_second` (by `role`); each set sums to `stalls`. |
| `stalls_peers_none`, `stalls_peers_choking`, `stalls_peers_one`, `stalls_peers_several`, `stalls_peers_unknown`, `stalls_slots_full` | The same stalls by what the engine's peers looked like for the stalled piece (see ["Stall peers"](metrics.md#stall-peers)): the five `verdict` values, which sum to `stalls`, and how many found the torrent's connection slots full. |
| `stall_peers_connected`, `stall_peers_have`, `stall_peers_willing`, `stall_peers_choking_long`, `stall_peers_delivered`, `stalls_willing_idle` | The `kind` sums of `flodni_read_stall_peer_sum_total` over the play's stalls the engine could answer for, and how many of them had willing peers and no delivery. |
| `stalled_s` | Summed duration of those reads, in seconds. |
| `sessions`, `resumed` | Sessions merged into the play, and whether any continued an earlier one (a pause). |
| `bytes_fetch_block`, `bytes_racache_hit`, `bytes_rolling_hit`, `bytes_warmup_head`, `bytes_warmup_tail` | Raw bytes per serving path, summed over the sessions. FUSE can still discard a raw read. |

The counter `flodni_plays_total{stalled}` and the histogram
`flodni_play_start_seconds` use the same filter as this line. A stall is a
slow served read. The separate [confirmed play
outcomes](metrics.md#confirmed-play-outcomes) include failed starts with
zero bytes and short stops that write no line. A cached header can qualify
for a line even when a subsequent failure prevented playback progress.
