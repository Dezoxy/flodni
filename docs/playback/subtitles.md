# Embedded subtitles

[Documentation](../README.md)

## Hide embedded subtitles

Set `"hide_embedded_subtitles": true` in `config.json` or enable **Hide embedded
subtitles** in [Dashboard Settings](../dashboard/administration.md).
Save and restart Flodni. The default is `false`. The restart gives every
reader and the kernel page cache the same view for the lifetime of the
mount.

Flodni presents Matroska text and bitmap subtitle tracks as opaque
metadata. In conventional self-contained, nonfragmented MP4, it hides
supported MOV_TEXT tracks with the `sbtl` handler and `tx3g` sample
description. It changes the four-byte `trak` box type to `free` for
each eligible track in the returned view. File lengths, offsets, audio
and video bytes, and media blocks stay intact. The original torrent and
raw caches retain the original bytes. External subtitle files can still
be used.

Flodni detects the container from its header, including MP4 files filed
under a `.mkv` stub. Chapter tracks stay visible. A MOV_TEXT track can
be hidden when its only track references are chapter links that surviving
audio or video tracks also carry. Other layouts with ambiguous references
or unsupported selectable subtitle or caption tracks pass through
unchanged, including files that mix supported and unsupported track types.
Fragmented or encrypted MP4 and MP4 with external data references also
pass through unchanged. Flodni saves no reusable plan for a recognized
unsupported MP4.

On a plan cache miss, the first read prepares the view. Every reusable
scan uses verified metadata, including when
persistence is disabled. The torrent engine waits for piece checksums
and compares the bytes it copied with the current completed pieces in
RAM before giving them to the parser. If the bytes cannot be confirmed,
a later read can retry within its own deadline. For a resolved torrent
file, preparation bypasses the caller's buffer and the raw SSD windows.
While the torrent identity is unresolved, a read may use its own sample
and the in-memory read cache for that request alone. Flodni keeps the
plan and parser only for resolved files. A cold first open can take
longer. If required pieces are no longer in RAM after the torrent goes
idle, preparation can need peers even with a warm head and tail on SSD.
Ordinary raw media reads keep their usual data path and caches.

The MP4 parser follows box boundaries and skips media payloads. Sample
table checks cover structure, including table lengths and entry counts.
Media verification is limited to the source reads used by the normal
preparation path. The parser allows 64 KiB of metadata, 2,048 reads,
1,024 box headers, and 128 tracks. A layout that exceeds those limits
passes through unchanged.

For Matroska, Flodni can use the leading `SeekHead` of a known-size
`Segment` when it directly indexes every observed `Tracks` element.
It walks EBML element headers to verify that any late indexed `Tracks`
starts at an element boundary.

Flodni also recognizes a narrow layout where the leading `SeekHead` has a
single pointer to a terminal `SeekHead` of at most 4 KiB. It requires
observed `Info` and exactly one `Tracks` before the first known-size
`Cluster`. The terminal index must agree with the observed metadata and
identify a contiguous run of supported, known-size metadata ending at the
terminal index. Each target in that run must start within the final 1 MiB
of the `Segment`. This lets Flodni use the observed `Tracks` without walking
the intervening `Clusters`. The shortcut assumes that the index is complete,
so unlisted late copies of `Tracks` in the skipped range can go undetected.

If the indirect layout fails validation, Flodni resumes the normal
structural walk. A failed tail fetch returns a source error so a later
read can retry. The structural walk skips size-declared `Clusters` by
length, uses child headers to find the boundary of an unknown-size
`Cluster`, and locates the end of an unknown-size `Segment`.

After a `Segment` with an explicit size, Flodni accepts up to 1 KiB of
trailing zero bytes as padding. It checks every byte from the declared
end of that `Segment` to the end of the file and leaves the padding intact.
A zero-filled gap before another document still fails preparation.

An extended scan follows element boundaries. This can fetch much of a torrent
when metadata is distant or the file contains many small blocks. Each engine
request is limited to the required metadata range, and nearby headers in an
unknown-size `Cluster` are read in windows of up to 16 KiB. Torrent transfers
still work in pieces. Each source fetch has a deadline that includes waiting
for a reader slot. The whole FUSE read, including subtitle preparation, has
an 8-second deadline for scan reads and a 20-second deadline for playback
reads. Track and EBML header metadata retain a 1 MiB read budget and an
element count limit. Flodni supports up to 16 concatenated Matroska documents.
A metadata read failure leaves the view unresolved and serves no bytes.
It returns `EIO`, and the whole-request deadline takes precedence with
`ETIMEDOUT`. A later read can retry.

Concurrent reads of the same resolved torrent file share the preparation. A
later read can retry a temporary failure and resume an interrupted metadata
scan. The mount retains up to eight idle preparations for five minutes
each. A parked preparation issues no fetches and holds no reader slot. The
mount also remembers up to 64 successful plans in memory, keyed by torrent
hash, file index and size. A replaced release gets its own plan. Flodni
logs the start and result of an extended scan.

To reuse completed plans after a restart, set `persist_subtitle_plans`
to `true` in `config.json` or enable **Keep subtitle plans across restarts**
in Dashboard Settings, then restart. The default is `false`. This setting
requires subtitle hiding and an existing `warmup_dir`. Flodni keeps the
plans under `warmup_dir/subtitle-plans` in a private directory. New
records live at `subtitle-plans/v2/<prefix>/<full-digest>`, using the
first two hexadecimal characters of the file identity digest as a shard.
Records hold that digest and checksummed plans limited to 4 KiB per
record, 300 edit ranges and 1 MiB of total edited bytes. The plan cache
has its own 256 MiB record allocation limit. Evicting a file's cached
media windows leaves its subtitle plan available. Records contain no
paths, titles, trackers, credentials or raw media bytes.

A disk cache hit skips metadata preparation. An offline read can still
succeed when its raw media bytes are available in the warmup cache. Flodni
waits up to 100 ms for a disk lookup. A busy or slow cache, or a missing,
incompatible or invalid entry, falls back to preparation. Version-two
records include MP4 edit support. Compatible version-one records with
Matroska edits remain reusable in either layout. Version-one no-op
records are rechecked lazily on the next access using verified metadata,
which may need peers. A downgraded binary treats newer records as cache
misses. The disk worker inventories both layouts once when it starts
and charges at least one filesystem allocation unit per record,
or the actual allocated size when larger. It reserves space for the
staged record. A full store refuses new plans and retains existing ones.
An oversized plan or a busy write queue can also skip the disk write.

For new imports, enable `prepare_subtitle_plans_on_add` and restart.
This option defaults to `false`. It needs `hide_embedded_subtitles`,
`persist_subtitle_plans`, `warm_on_add` and a working `warmup_dir`.
After a successful [warm on add](warmup.md#warm-on-add) fill, Flodni can save a
plan before the first viewer opens the file. It checks completed pieces
in memory first. For older SSD windows it reconstructs the complete v1
pieces, including adjacent file bytes where needed, and checks them
against the original torrent hashes.

This step requests no additional pieces. Cold releases stay cold.
One file at a time gets a four-second deadline including the wait for
that slot. The worker yields when it detects playback or foreground
preparation. A storage call already in progress may finish first.
Missing coverage, cancellation or a failed plan write leaves the import
and its media windows intact. Playback can use the normal verified reader.
Turning the option off and restarting stops new automatic preparations
and keeps existing plans.

To disable reuse across restarts, turn `persist_subtitle_plans` off and
restart. Existing cache files stay on disk and reusable scans still use
verified metadata. To restore embedded subtitle tracks in the mount,
follow the subtitle hiding rollback below.

Extended scans also respect `refuse_unconfirmed_reads` when enabled and
armed by a matched play webhook. Metadata fetched outside the warmup
windows counts toward the unconfirmed reader's margin. Once the margin is
reached, a metadata fetch outside the windows waits for a late play webhook
under the normal reader-budget grace period. If the hold expires, the read
returns `EIO` without an engine fetch for that range.

Plex may have saved an earlier list of embedded tracks. After mounting,
Flodni can ask Plex to **Analyze** the affected movies and episodes one at
a time. To enable automatic analysis, configure `plex.url`, `plex.token`
and the relevant `plex.library_id` or `plex.tv_library_id`. Flodni shares
these section IDs with its regular Plex refreshes after library additions
and removals. To keep those refreshes disabled, leave the IDs at `0` and
run Plex's per-item **Analyze** once for each affected item after the
restart. The existing `FLODNI_PLEX_URL` and `FLODNI_PLEX_TOKEN` overrides
also work. The mounted files must be readable by Plex.

Flodni checks every part of every version against its own stubs and targets
only items it can verify. The automatic pass skips items that Plex
identifies as MP4 even when the path ends in `.mkv`. For an affected MP4
item, wait until the updated Flodni version is running with subtitle
hiding enabled and Plex points to the current file. Run Plex's per-item
**Analyze** once and let it finish before checking the track list.
If Plex uses a different mount path, add its prefix to `plex_path_map`. For a separate
library of symlinks, map its Plex prefix to the directory visible to
Flodni and ensure each link resolves to its mount. Map or section changes
take effect at restart.

New analysis requests wait while Flodni has a webhook-confirmed play or
Plex reports active work. The enabling pass requests analysis only for
verified items whose Plex details still advertise embedded tracks. It then
checks every ten seconds for up to two minutes for those tracks to disappear
from Plex's catalogue. Missing stream details are retried and reported.

Flodni records each attempt in `plex-subtitle-migration.jsonl` in its state
directory before it sends the request. With automatic migration enabled,
a restart resumes outstanding checks and preserves completed progress.
A missing response leaves the attempt recorded and can be resolved if
the expected change appears in Plex. A definitive authorization or
rate-limit rejection pauses the pass for five minutes before retrying.
In either direction, three consecutive ambiguous or unconfirmed
verification attempts pause the pass for 30 minutes. This cooldown
survives a restart. Look for `[Plex subtitles]` in the daemon log
for verified outcomes, accepted requests awaiting proof, ambiguous
submissions, and failures. For an item the pass missed or could not verify,
use Plex's per-item **Analyze** after Flodni has mounted with the desired
setting.

Save pending Dashboard settings before changing `config.json`.
To pause the automatic Analyze pass in either direction, set
`"pause_plex_subtitle_migration": true` in `config.json` and restart Flodni
when idle. Flodni continues to serve the configured subtitle view, refresh
Plex after library changes, and retain the migration journal. Plex may
finish Analyze requests it already accepted. Set the pause switch back to
`false` (the default) and restart when idle to resume.

To roll back, set `hide_embedded_subtitles` to `false` and restart Flodni.
The mount serves the original streams again. Flodni first checks unchanged
media with evidence of embedded tracks from the enabling pass. If Plex
already reports the original count, Flodni records the item as restored.
Otherwise, it requests analysis, waits 30 seconds before the first check,
and polls for up to 140 seconds. A result is verified only when Plex reports
at least the original observed embedded-track count.

New, replaced, and other verified Flodni items with no such evidence follow
with at least 30 seconds between requests. An item without embedded tracks
in Plex's catalogue may already have been analyzed while the filter was on.
Flodni reports successful responses for these items as accepted fallback
requests. Check Plex's subtitle menu for an individual result.

## Prepare an existing library once

Set `subtitle_plan_maintenance` in the configuration file and restart
Flodni to enable explicit preparation. It defaults to `false`. This
requires subtitle hiding, persistent plans and a writable index cache.
Core preserves this setting on API saves. Neither startup nor a schedule
launches work. This operation never asks Plex to analyze an item.

Run `flodni subtitle-plans` as the daemon's user on the same host. In a
container use `docker exec` inside the running instance. The command
talks to the daemon through a private Unix socket in its state directory.
Use an owner-controlled state directory without group or public write
permission on a filesystem that supports Unix sockets and their modes.
With Docker Desktop, use a native Linux volume for state. A shared
host directory can refuse the socket's permission change and leave
maintenance unavailable. There is no HTTP action. Use `--state-dir DIR`
on any command to specify that directory, for example
`--state-dir /state/STATE`.

Commands return a JSON status object. A start returns before the work
finishes. Poll `status` and check for `state` equal to `completed` between
phases. Use the returned `id` for subsequent actions. This example starts
with an empty checkpoint. To replace a completed or stopped snapshot,
include its current `--id` on the next `dry-run`.

```bash
flodni subtitle-plans status
flodni subtitle-plans dry-run --per-kind 100
# Set ID to the id returned by dry-run. Wait for completion.
flodni subtitle-plans verified-local --id "$ID"
# Optional after local completion. Set BYTES to the approved payload budget.
flodni subtitle-plans bounded-fetch --id "$ID" --budget-bytes "$BYTES"
# After completion, confirm which plans are currently usable.
flodni subtitle-plans verify --id "$ID"
```

Omit `--per-kind` for the whole library. A sample can take
`--priority-stdin` with up to 200 unique file digests, one per line.
Each digest is the hexadecimal SHA-256 of the raw 20-byte info hash
followed by the file ID and size as two unsigned 64-bit big-endian
integers. Priority controls selection within the sample. Flodni groups
the selected files by torrent.

Use `flodni subtitle-plans pause --id "$ID"` for a planned interruption.
Check for `paused`, then use `resume --id "$ID"` or `stop --id "$ID"`.
A snapshot gets one peer budget. A resume keeps the charges already
recorded. Save the final status before replacing a snapshot.

Each snapshot covers physical MKV stubs under `movies` and `tv`. A movie
or episode may have multiple paths but only one plan for a given torrent,
file index and size. Flodni caps the census at 100,000 candidates and
64 MiB of retained path data. New files wait for a new snapshot or their
normal import. Cold releases can have existing records checked while
remaining exempt from new preparation.

| Action | Work |
|---|---|
| `dry-run` | Create the snapshot, check saved plans and estimate local verification. Writes progress only. |
| `verified-local` | Use verified RAM or check complete SSD pieces. Save completed plans and confirm them by reading them back. |
| `bounded-fetch` | After local work completes, request missing pieces under a positive payload budget in bytes. |
| `verify` | Recheck current stubs and saved records for the snapshot without fetching pieces or preparing plans. |
| `status` | Inspect progress, readiness, outcomes and payload accounting. |
| `pause`, `resume`, `stop` | Interrupt a phase, continue from its checkpoint, or end the phase and keep saved plans. |

Pause becomes available once the initial census publishes its snapshot.
Stop can cancel the census earlier and preserve the previous snapshot
if the replacement has yet to commit. Once the final checkpoint begins,
pause and stop can report a conflict. Check status for the final outcome.
Engine contention gets a bounded retry. A grant already recorded
remains spent.

Flodni keeps one private `subtitle-pass.db` checkpoint in its state
directory, limited to 64 MiB. It holds identity digests, outcomes and
progress, without media or paths. It may be included in state backups.
The plan cache has its own lifecycle. A stopped job, a new snapshot or
an evicted media window leaves existing plans intact. A replacement
release must pass verification under its new identity.

A piece can span adjacent files. Flodni charges the full piece size
before a request. Failed attempts retain their charge. If the measured
payload for a file attempt costs more, the excess counts too. The
observed value measures incoming torrent payload during that attempt.
Concurrent reads of the same torrent can increase it. Late replies and
protocol overhead can add traffic beyond this measurement. A piece
budget cannot enforce a limit on all network traffic.

While a charged strict piece read is in progress, Flodni defers automatic
idle expiry for that torrent. The protection ends when the read returns,
is canceled or reaches its existing item deadline. The bounded-fetch item
has up to 20 seconds. An explicit close can still interrupt the read.

When a torrent closes while waiting for an unavailable piece, Flodni
can finish the measurement from that same torrent's final counter and
move on to the next file. It never uses a replacement's counter. If
the measurement is uncertain, for example after a webseed closes with
requests outstanding, the job pauses with `metering_unknown`.

After an interruption, inspect the checkpoint before resuming. A
missing measurement leaves the reservation spent. A restored backup
can predate requests, so check the remaining allowance separately.
Run `verify` for fresh readiness counts after a restart. A saved outcome
describes earlier work and can remain visible after a plan disappears.
See
[ADR 0013](../architecture/decisions/0013-checkpoint-subtitle-preparation.md).

### Playback priority during preparation

With playback idle and enough budget, `bounded-fetch` uses up to two
workers. It selects the first eligible file from a different torrent
among the next 64 positions, including the cursor, for the second
worker. Each torrent gets at most one worker. Foreground reads, imports
and warming keep priority.

During steady, confirmed playback with enough contiguous data buffered
ahead, one worker can continue on unrelated torrents. Playback opens,
seeks, metadata preparation, low buffers and uncertain playback state
make preparation yield. Other phases still wait for playback to end.
A scheduling wait ends when pressure subsides. A manual pause or restart
needs an explicit resume. Check the job's wait reason in `status`.

Whole-piece grants refill at 100 Mbit/s (12,500,000 bytes/s) while idle
and at 1 MiB/s during steady playback. Both modes allow a 32 MiB burst.
The worker spaces new torrent activations at least three seconds apart.
During steady playback it can start a new torrent only if every still-live
torrent it previously started is serving confirmed playback. All live
torrents it started count toward the global limit of five. It can reuse
an unrelated active torrent without occupying another slot.
A shared connection can deliver more payload than the grant size.

A file can receive at most two charged attempts in one snapshot. The
first sweep follows source order and the retry sweep starts from the
opposite end. The workers share the piece budget, refill allowance and
activation limits. Files can finish out of order. The cursor advances
when the earlier files settle, and a resume skips later files already
settled in that sweep.

After two probes on a source produce no payload, Flodni still checks
local data on the remaining files. It reports `source_deferred` when
they need peers, or when their torrent is in active playback. Deferred
files can be revisited in the retry sweep. Lifecycle contention can
result in `engine_deferred`. Both outcomes leave the release's swarm
verdict intact.
See
[ADR 0015](../architecture/decisions/0015-prepare-subtitles-during-steady-playback.md).

`peer_unavailable` means the file could not be verified and no payload
arrived on the last probe. `peer_partial` means the worker saw traffic
but could not finish the plan. These results concern preparation. The
ordinary playback fallback remains available.

### Recover a job before downgrading

An interrupted grant remains spent. Each attempt with a missing
measurement is counted separately on restart. The checkpoint carries a
temporary marker while a grant is unsettled or later files are settled
ahead of the cursor. Flodni v2026.12.17 keeps serving the mount with
this marker present and leaves subtitle-plan maintenance unavailable.

To downgrade, resume on the newer release with the latest state and
wait for `bounded-fetch` to report `completed`. Catching up removes the
marker and leaves the latest outcomes and accounting readable by the
older release. An explicit `stop` permanently ends the pass, clears the
marker and retains the latest outcomes and accounting. If a downgrade
already left maintenance unavailable, return to the newer release with
the same state directory to finish the pass. Keep the latest checkpoint.
Restoring an older copy can restore budget already spent.
See [ADR 0016](../architecture/decisions/0016-prepare-subtitles-in-parallel.md).
