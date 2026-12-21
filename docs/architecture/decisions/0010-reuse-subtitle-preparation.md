# 10. Resume subtitle preparation and optionally keep completed plans

Date: 2026-12-13

## Status

Accepted

## Context

The virtual filesystem prepares the embedded subtitle overlay before it
returns bytes for an affected file. A Matroska seek index can locate the
needed metadata directly. Other layouts need an extended walk over element
boundaries. On a torrent with distant metadata or slow peers, one reader
can time out while the parser is making progress. Restarting preparation
on each attempt repeats file reads. The mount's completed plans in memory
also disappear on restart.

## Decision drivers

- Keep metadata fetches under the active reader's deadline, reader-budget
  policy and slot limits.
- Give simultaneous opens of the same torrent file a consistent view.
  Return an error while the overlay is unresolved.
- Reuse preparation across retryable failures and canceled reads with
  bounded idle work in memory. Keep bytes awaiting piece checksums out
  of reusable work, including when persistence is disabled.
- Keep persistence optional, discardable and independent of the database
  and media index. Apply a disk limit outside the index quota.

## Considered options

- Restart a parser on every interrupted read. This requires little state
  and can repeatedly fetch the same distant metadata.
- Let a background worker finish the parser after the last reader
  leaves. This can finish before the next read, and it needs its own
  policies for traffic, slot use, priorities and cancellation.
- Resume one parser with the next active reader. This preserves its
  progress under the new reader's existing limits and bounds the
  memory carried between reads.
- Require verified metadata only when persistence is active. This allows
  faster preparation from responsive reads otherwise. A parked parser
  could keep metadata from a piece that later fails its checksum.
- Keep completed plans only in mount memory, in the state database, or
  in files on disk. Memory alone loses plans across restarts. A database
  cache shares the state store's lifecycle. Files beside the warmup index
  give the derived data a separate storage and failure boundary.

## Decision

Use one preparation per resolved torrent hash, file index and size. The
parser yields when it needs a metadata range. The active reader fetches
that range and returns it to the parser. If a reader leaves or a range
temporarily fails, pause the parser and let a later read resume it. A
parked parser issues no fetches and holds no reader slot. Keep up to eight
parked parsers and expire each after five minutes idle. Keep up to 64
successful plans in the mount's memory. A plan applies to the reader's
output buffer and preserves the original file length, offsets and media
blocks.

Add the off-by-default `persist_subtitle_plans` setting. With hiding
enabled and an existing `warmup_dir`, keep successful edit plans and
successful no-op results in the private `subtitle-plans` subdirectory.
Each record has a format version, a full digest of the torrent file
identity, a checksum and a fixed set of edit types. Check version, key,
checksum, size and edit bounds before reuse. Store no raw media bytes or
library paths. Use one disk worker and a bounded queue for cache I/O.
An active read waits at most 100 ms for a cache lookup before continuing
normal preparation. Writes publish atomically outside the FUSE request.
Mount shutdown cancels pending work and waits up to 100 ms for the
worker before continuing unmount.

Require verified metadata for all reusable scans, including when
persistence is disabled. Use range-bounded engine reads within the
active reader's existing deadlines and budget. The strict reader waits
for piece checksums. After copying, the engine compares the returned bytes
with the current completed pieces in RAM. This catches eviction or refill
between the completion check and the copy. A range that fails this check
can be retried by a later read. For a resolved torrent file, preparation
bypasses the caller's buffer and the raw SSD windows. While the torrent
identity is unresolved, the read may use its own sample and the in-memory
read cache for that request alone. Flodni keeps the plan and parser only
for resolved files. Ordinary raw media reads keep their usual data path
and caches.

## Consequences

The cache has 65,536 fixed slots of up to 4 KiB each, for up to 256 MiB
of records plus one staging file and filesystem overhead. Each slot can
hold one file's record. A different file assigned to the same slot can
replace it and make a future read prepare the evicted plan again. Old
versions, corrupt records, oversized plans, missed writes and unavailable
storage also lead to normal preparation.

A resumed plan needs an active read to make progress. Idle eviction can
require a fresh scan. Metadata ranges can touch many torrent pieces
even with bounded fetches. When there is no reusable plan, waiting for
verified pieces can add latency to the first open or require reachable
peers, even with a warm head and tail on SSD. A disk hit skips preparing
the overlay, so an offline read can succeed when the ordinary media path
can supply the requested raw bytes from the warmup cache.

Turning persistence off and restarting leaves the cache files unused.
Turning subtitle hiding off and restarting restores the ordinary mount
view. Plex may need analysis to refresh its saved stream list.

## Risks

The cache directory relies on owner-only access. The record checksum
checks integrity. A changed planner or wire format needs a new cache
version when an old plan can no longer be trusted. Version mismatches
cause a miss and leave the old slot available for replacement.

## Related

- [FUSE read behavior](0005-fuse-timeouts-splice-readahead.md)
- [Operator guide](../../playback/subtitles.md#hide-embedded-subtitles)
- [Daemon component view](../README.md#important-views)
