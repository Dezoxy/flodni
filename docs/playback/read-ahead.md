# Read-ahead and pacing

[Documentation](../README.md)

## Read-ahead cache

One in-memory cache, sized by `read_ahead_budget_mb`, holds the chunks the pump
reads ahead of every player. All streams share it. It does not belong to the
file opened last.

- **Reopening the same file** at the same path can reuse RAM chunks when the
  torrent hash, file index and size agree. If a replacement takes that path,
  Flodni drops the old chunks and rejects late RAM writes from the old file.
  A delayed open or first read that resolves to the superseded file fails
  with `EIO`. If this interrupts startup, retry Play to reopen the file.
  Flodni checks file identity when reading RAM, including subtitle probes
  and copies into the SSD warmup window. The SSD cache policy and reads
  from other sources on already resolved handles remain unchanged.
  [Synthetic tests](../../internal/daemon/ram_writes_test.go) delay pump,
  demand,
  resume, seek and predictive fills across a replacement and check that
  the new file's cache stays empty or keeps its own bytes.
- **Opening another path** sweeps only idle files. A file stays active for
  120 s after any of its chunks was read or written.
- **First fill after a late play.** With `pump_on_open` off, a play can
  arrive after the first read. Predictions can then serve every request
  without a cache miss to start the pump. Even if the read-ahead lead
  reaches EOF, the watchdog gives the primary reader a first pump after
  10 s of eligibility. It requires a current confirmation for that file
  since the handle opened, recent reads, 12 sequential advances and at
  least 16 MiB of sustained progress. A cold file must already be resolved
  and active in the engine.
  The watchdog looks for a gap in RAM and the [rolling cache](#rolling-cache)
  within the [must-serve margin](#fill-pacing). At least 32 MiB must remain
  from that gap to EOF. The pump starts at the player's chunk and skips
  covered chunks so a later cached range cannot hide a gap.
  A new primary, a new play, a refused slot or a switch between first
  fill and ordinary restart begins another 10 s wait. A resume keeps
  the wait already served unless a final stop ended the playback.
  Once that handle has created or joined a pump, the usual EOF rule
  applies even after an eviction.
  [Synthetic tests](../../internal/daemon/pump_watchdog_test.go) cover
  late confirmation, handoff, slot pressure and a completed fill.
- **A pump can finish before its viewer.** For each playing file without a
  pump, the other pumps leave room for cached chunks at and beyond the
  earliest open primary reader's position. This counts each chunk once,
  including the whole partly consumed chunk and any chunks beyond a gap.
  It counts only cached payload, so a short last chunk costs its actual
  length. As the reader passes chunks, the other pumps can use that space.
  The reservation changes the lead limit. Eviction uses the separate
  playback positions below.
  Playing means confirmed or inferred by Core. A pause that leaves that
  state unchanged still counts while the primary handle stays open.
- **A file with a player is never idle.** Its viewer may be paused, so its
  chunks survive opens of other paths and any eviction of the idle class.
- **Playback protection (implemented).** Core prefers to keep the next
  128 MiB of continuous RAM data at each active playback position. For
  fewer available bytes, the target per position falls to the RAM budget
  divided by the number of positions on cached paths. Bitrate and playback
  duration have no effect. A gap ends the protected run. Overlapping runs
  share their bytes and an empty run takes no space away from other readers.
  A scan gets no protection.
- **Example.** With `read_ahead_budget_mb` set to 3072 and four separate
  positions, four full runs protect 512 MiB in total. The other 2560 MiB
  remain available for read-ahead. With a 256 MiB budget and the same four
  positions, the target falls to 64 MiB each. These are eviction priorities.
  A slow source, a seek or a gap can leave a viewer with less.
- **Two viewers of one file.** The primary reader steers the shared pump.
  A secondary reader at least one base chunk away can get its own
  read-ahead. Core requires 12 consecutive advances and either two
  [distinct players](plex.md#play-webhook) or 16 MiB of sustained progress.
  Each qualifying secondary can have one speculative fill in flight.
  It uses a spare data slot and yields to pressure. A two-second retry
  delay for recent targets keeps an unavailable chunk from causing a
  fetch on every read. Each distinct position counts towards the
  division of lead capacity. The shared pump counts once for fill pacing.
- **Seeks.** The pump uses the current share, capped at 2 GiB, to
  recognise a large forward jump. A genuine seek beyond that threshold
  can interrupt a blocked pump read. Rolling storage uses the smaller
  of that threshold and 1 GiB to reclaim abandoned data on a rewind.
  Core preserves a landing cached on SSD and data for another reader.
- **Over budget.** Each write counts the new payload and unlocks its shard
  before eviction. A scrape can briefly show more than `read_ahead_budget_mb`.
  The cache drops one chunk at a time in this order.
  1. The least recently touched chunk among idle files.
  2. A chunk entirely behind its player (already consumed), the least
     recently touched first.
  3. A chunk from a file with no player (a scan).
  4. An unread chunk outside the protected runs.
  5. A chunk that overlaps a protected run, as a last resort.

  Within the two playback groups Core first drops the chunk farthest
  ahead of its closest preceding reader. A new scan or speculative fill
  can itself lose the eviction. Eviction acts on whole chunks, so even a
  partly consumed chunk can cost more space than its protected bytes.
- **Gaps behind the pump.** During confirmed or inferred torrent streaming,
  a pump with a recently streaming primary checks for gaps before the next
  forward read, even when parked at its lead limit. The player offset must
  be past the first 2 MiB. Starting at the end of the primary's request,
  the pump looks for the first byte missing from RAM, the
  [rolling cache](#rolling-cache) and verified engine pieces.
  It can fetch one affected chunk per check without moving
  the forward cursor. Cold files, warmup windows and refused reads remain
  excluded.
- **Search bounds.** The near range covers the current player chunk and
  the next two. During streaming the pump can check up to nine aligned
  chunk starts in all.
  Each start must fall within both the lead and the
  [must-serve margin](#fill-pacing), including their boundaries. The scan
  stops at the cursor or EOF if either comes first. If RAM covers the range
  there is no piece lookup. For a longer scan the pump tries a nonblocking
  snapshot of at most 16,384 pieces. If unavailable, it can still use the
  ordinary lookup for the near range. Unknown coverage cannot trigger a
  repair.
- **Startup without an SSD cache.** While a warmup-eligible primary is
  still in warmup, the pump can repair only the near range. It requires
  three consecutive sequential advances and a player offset past 2 MiB.
  Core must have applied a still-active confirmation for the same path
  and torrent at or after the primary opened. A delayed confirmation can
  qualify. Inference alone cannot. The pump rechecks confirmation before
  publication. It skips chunks crossing the head boundary and uses only
  the bounded nonblocking piece lookup. If the lookup is busy, the pump
  skips that check. The repair leaves the handle in warmup. See the
  [startup tests](../../internal/daemon/pump_gap_startup_test.go).
- **Admission.** Repairs never queue for a data slot or take the last free
  one. Startup repairs and distant streaming repairs also yield to
  [piece pressure](../operations/engine.md#shared-piece-cache-budget),
  foreground fetches on any file and readers waiting for a slot. This
  includes the tail of a demand `FetchAhead` still filling after the read
  returns. A distant repair rechecks its margin before publication in case
  the share shrank. A primary handoff, seek, release or request reaching
  the gap can cancel the repair. Demand reads proceed independently.
- **Repair limits.** Checks are at least 500 ms apart. A repair gets one
  second when less than a quarter chunk remains before the gap and four
  seconds otherwise. An attempt starts another 500 ms wait on completion.
  Each near target gets one try per player chunk. A distant attempt stays
  recorded as the reader advances until the target enters the near range.
  Deferral does not spend a try. After a publication extends coverage to
  another untried gap in the window, the pump can delay forward reads in
  steps of up to 100 ms until the next check. It releases the repair slot
  first. The [repair tests](../../internal/daemon/pump_gap_window_test.go)
  simulate consecutive gaps, contention and a shrinking share.
- **Predictions.** Playback predictions check the entire next chunk,
  including for resolved cold files with playback evidence. With
  `pump_on_open` off, an ordinary unconfirmed reader without a pump can
  still predict an absent next chunk after a streaming miss in the final
  quarter of a chunk. A cache hit or a partial next chunk skips this
  prediction. Under piece pressure Core skips predictions.
  Each handle remembers its last four predictive targets and
  skips retries of those targets for two seconds. Both paths skip busy
  slots and discard incomplete, invalidated or superseded fills.
  [Synthetic tests](../../internal/daemon/pump_gap_test.go) cover these limits.
  A pump cursor far ahead still does not guarantee contiguous coverage.
- **A piece that fails its hash.** With `ResponsiveMode` on (the default), reads
  hand out bytes before their piece is checked, so the cache can hold bytes that
  turn out bad. When a piece that held data fails its hash, its chunks are
  dropped for every path of the file, a pump read in flight over it ends with
  nothing and retries, and a pump stream positioned on it restarts. The drop
  runs again after the fetch timeout (8 s) plus 500 ms, for a fetch that started
  before the failure. Legacy mode (`warmup_dir` empty) also cuts the SSD head at
  the failed range and drops an overlapping tail, since nothing verified those
  bytes. The head then refills only from the start. Index mode keeps its
  verified disk windows. It copies new bytes directly from completed pieces
  under the engine's RAM locks, even when a read started before the failure
  and finished after the repair. If a piece has changed or left RAM, the
  cache skips that write and preserves existing coverage. This protects
  future cache reads. A responsive read can still return bytes before their
  checksum is known. Each drop logs one `[HashFail]` line.
- **Metrics.** `flodni_readahead_evictions_total` is split by `reason` (`idle`,
  `behind`, `ahead`). `flodni_readahead_evictions_near_player_total` counts
  starts at or ahead of the player but less than one fair share away. The
  first one per file in 30 s is also logged at INFO. A drop farther ahead
  can still shorten a continuous run. See the
  [repair metrics](../operations/metrics.md#pump-gap-repairs) to distinguish
  a RAM publication from an observed gain in coverage.

## Rolling cache

**Optional, disabled by default.** Core can save unread torrent data
displaced from RAM during playback. A budget eviction offers the file
identity and byte range to a bounded queue. To write it, Core must still
be able to copy verified pieces from the engine's memory. Missing or
unverified data is skipped. Saving a range never starts a download.
This cache has no role in [warming heads and tails](warmup.md), Usenet,
seeding or deciding whether a title is ready.

| Limit | Scope |
| --- | --- |
| 4 GiB | Total payload, including pending reservations |
| 1 GiB | Per torrent file, shared by viewers and alternate paths to the file |
| 16 GiB | Payload writes in a rolling 24-hour window across restarts |
| 100 GiB | Free space to leave on the backing filesystem |

These are ceilings. No space is preallocated for a viewer. The write
budget uses hourly buckets and retains the oldest partial hour in full.
After a crash, an outstanding reservation is charged at restart.
The limit counts admitted payload and can include failed attempts. It
excludes filesystem metadata and device write amplification. Temporary
media disappears when Core closes its file descriptors.

**First use only.** Check the host device and available space. Use a
dedicated bind mount from a private directory on persistent ext4 storage,
on a separate device from `warmup_dir`. The 100 GiB check sees the mounted
filesystem. In a VM, monitor free space on the host separately. Keep the
directory out of backups and shares.

With Core stopped, run the following as Core's effective user from a
private parent directory on the checked filesystem. The directory must
be new. Both markers must be empty regular files with mode `0600` and
one link each. Do this once, outside recurring deployment tasks.

```sh
(
  set -euC
  umask 077
  mkdir -m 0700 rolling
  cd rolling
  : > .flodni-rolling
  : > .rolling-new
)
```

Bind that directory at `/rolling`, set `"rolling_cache_dir": "/rolling"`
in the configuration file and start Core. Changing this path through the
control API is disabled. Core keeps `.flodni-rolling` as the permanent
mount marker. On first open it renames `.rolling-new` to
`.rolling-initialized` before creating `.rolling-budget/writes`.
Preserve the same mount, permanent marker, initialized marker and
accounting directory across restarts, upgrades and rollback. Never
recreate `.rolling-new` on an existing store.

**Recovery.** Core continues without rolling storage if validation fails.
Missing or corrupt records, an extra setup marker or a leftover
`.rolling-budget/writes.tmp` prevent the store from opening. The
[Cache view](../dashboard/cache.md) shows availability and blocked writes.
A history failure during operation stops new saves. Existing checked hits
remain available. Failed reads fall through to the ordinary read path.

Stop Core before repairs. Check the mount and permissions and recover
the complete current accounting records together. Never discard an
unfinished reservation or restore an older allowance. If recovery is
impossible, keep rolling storage disabled for at least 24 hours after
all writers stop before provisioning a new directory. To disable the
feature, clear the setting and restart Core. Schedule restarts outside
playback.

## Starvation watchdog timing

[SIMULATED] A [replay](../../internal/daemon/pump_starvation_replay_test.go)
models pump loop visits and calls Core's revival decision. With a stationary
pump and a moving player close behind, the latest 16 visits span too little
time at 100 ms or 500 ms intervals. Even one nanosecond below 600 ms
falls short. At 600 ms and one second, revival first becomes possible
after nine seconds. A cursor jump clears the history. A reader budget
refusal also skips the sample. A lead limit park keeps it.

Two test alternatives keep observations at least one second apart for
10 or 15 seconds (at most 11 or 16 samples) and check every visit. Both
span at least nine seconds on fast and jittered visits. With
four-second visits or a blocked read returning at 12 seconds, only the
current and 15-second windows can fire at 12 seconds. One nanosecond
past either time limit, a first return loses the initial observation.
No model can evaluate during a blocked read. The replay changes no
runtime policy and measures no playback improvement.

## Fill pacing

When several streams start together, each pump fills its whole lead as fast as the
swarm allows. That is a burst of bulk traffic and work that no player needs yet, and it
can crowd out the bytes a player is about to read. Fill pacing meters only that bulk.
It is on by default and does nothing for one viewer.

- **What is paced.** A pump's lead is how far it reads ahead of its player. Up to the
  must-serve margin **M** the pump is never gated. Only the chunks beyond M draw tokens
  from one global bucket, and a pump that is denied parks for 100 ms (the park of the
  hard limit) and tries again, so its jump, re-anchor and watchdog logic keeps running.
  `M = min(fill_pace_margin_mb, lead limit / 2)`, never below one chunk.
- **Order.** The pump nearest its player is served first: a draw succeeds only
  when the bucket holds a chunk and no other waiting pump (seen in the last
  300 ms) has a smaller lead. A stream that starts late gets its tokens before
  the older ones, and the leads of the streams converge to within one chunk.
  The burst is two chunks of `read_ahead_base`; it does not change with the chunk
  size of the pump asking.
- **Where the lead is measured from.** The player's offset, or, when no primary handle
  reports one (it reads 0 until a handle has read, and 0 also when the player is at the
  start of the file), the offset the pump started at. That fallback matters only for an
  offset within the lead limit of 0, where it can only shrink the lead.
- **When it is engaged.** Only with two or more playing pumps, for a pump with a live
  playback, whose lead is above M, and while at least one playing pump is still
  filling: below 70% of its lead limit (the soft limit) and younger than 300 s. Once
  every playing pump is at its soft limit or older than 300 s, pacing disengages. A scan
  or a probe is never gated and never draws. With fewer than two playing pumps the gate
  is not entered at all, so a single viewer is served exactly as before.
- **A seek** moves the pump to the player: its lead falls to M or less and needs no
  tokens. Only a chunk that will be read draws: a chunk already cached is skipped
  before the gate, and a read that comes up short gives its unread tokens back.
- **Where it has an effect.** Pacing needs a lead limit above M plus a
  chunk. Each pump gets a share of the budget left after reservations,
  minus up to three chunks of slack. A small budget with big chunks leaves
  nothing to meter. The table shows chunks beyond M per pump with no
  reservations, the default 16 MiB chunk and `fill_pace_margin_mb` 128.

  | `read_ahead_budget_mb` | 2 streams | 4 streams | 8 streams | 16 streams |
  | --- | --- | --- | --- | --- |
  | 256 (default) | 3 | 1 | 0 | 0 |
  | 1024 | 21 | 7 | 3 | 1 |
  | 2048 | 53 | 21 | 7 | 3 |

  At the default budget five or more streams leave pacing with nothing to do; the
  fairness it adds is for budgets of 1 GiB and up.
- **The default is a fairness setting.** At 500 Mbit/s the bucket seldom runs dry on a
  fast link; it mostly enforces the order above. To take load off a host (a small
  passively cooled box that must not run flat out while several streams fill), lower
  `fill_pace_mbit`. Only the bulk beyond M is limited, so playback itself is not.

| Key | Default | Meaning |
| --- | --- | --- |
| `fill_pace_enabled` | `true` | Switch for the whole feature. |
| `fill_pace_mbit` | `500` | Bulk fill rate for all pumps together, in megabits per second (1 to 1000000; a value outside is logged and replaced by 500). |
| `fill_pace_margin_mb` | `128` | The must-serve margin, in MiB (0 to 1048576; outside is replaced by 128). |

All three are read live: a config save applies to the next chunk. The log carries
`[Pace] engaged streams=N filling=K` and, rate-limited,
`[Pace] disengaged after Xs bulk=Y MiB peak=Z Mbit/s`. A session's `[Session]` line and
`/api/sessions` record carry `paced_ms`, the time its pump was parked. The series are
in the metrics table (`flodni_pump_fill_bytes_total` and the other `flodni_pump_*`
pacing rows); `flodni_pump_paced_stalls_total` should stay near 0.
