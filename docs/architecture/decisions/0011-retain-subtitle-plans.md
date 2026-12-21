# 11. Retain subtitle plans independently of cached media

Date: 2026-12-13

## Status

Accepted

## Context

[ADR 10](0010-reuse-subtitle-preparation.md) introduced optional persistent
plans. The original layout used only the first 16 bits of the file identity
digest for the filename. A different file could overwrite a valid plan even
when disk space remained. A library preparation pass needs those records
to coexist and survive eviction of their media windows.

## Decision

Shard the private plan directory by digest prefix and use the full file
identity digest as the record name. Preserve the existing verification
requirement, record checksum, atomic publication and lookup limits. Keep
the 256 MiB record allocation limit independent of media warmup accounting.
Legacy records remain in place and can answer a lookup when their
identity, version and checksum are compatible. Count both layouts toward
the allocation limit and reserve space for atomic publication. Refuse a
new record when its allocation would exceed the limit.

## Consequences

Two torrent files with a shared digest prefix can keep their plans across
restart. Rolling media eviction frees the cached head and tail windows.
An applicable plan still skips the metadata scan on a future open. The
ordinary read path supplies any missing media bytes. The plan store remains
rebuildable and uses its own capacity. A format or file identity change can
still require preparation.

## Related

- [Operator guide](../../playback/subtitles.md#hide-embedded-subtitles)
- [Warmup eviction policy](0008-catch-up-eviction.md)
