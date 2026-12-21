# 16. Prepare subtitles in parallel when idle

Date: 2026-12-15

## Status

Accepted

Extends [13. Checkpoint one explicit library preparation run](0013-checkpoint-subtitle-preparation.md)
and [15. Prepare subtitles during steady playback](0015-prepare-subtitles-during-steady-playback.md).

## Context

An idle bounded-fetch pass can spend an item deadline waiting for one
torrent. Other torrents can already have verified pieces or responsive
peers. Seeking another source within a fixed window can overlap these
waits while keeping the pass's resource and recovery rules.

## Decision

Allow up to two workers during idle bounded-fetch with enough budget.
Select the first eligible file from a different torrent within the next
64 sweep positions for the second worker. Give each torrent at most one
worker. During steady playback allow one worker on an unrelated torrent.
Foreground reads, imports and warming keep priority.

Share the existing job budget, whole-piece refill allowance, wake
spacing and live activation limit. Commit each charge before its
request. Record settled outcomes ahead of the cursor and advance the
cursor across the contiguous settled prefix in either sweep direction.

Keep the existing checkpoint and row encoding and add two optional
sets of offsets in the checksummed header. One records outstanding
charged attempts and the other records settled files ahead of the
cursor. Write an empty top-level version marker in the same transaction
whenever either set has entries. Remove it when both sets are empty.
Recover each unresolved charge as an unknown measurement while keeping
its full debit. Resume skips files already settled ahead of the cursor.

## Consequences

Overlapping distinct sources can shorten the idle pass within the same
piece and activation allowances. The cursor can lag the number of files
that have already settled. The current command and rate settings also
apply to the parallel pass.

Flodni v2026.12.17 rejects the marked checkpoint and leaves maintenance
unavailable while the mount continues serving files. To downgrade an
unfinished pass, run the newer release against the latest checkpoint and
resume to completion. The current outcomes and byte accounting remain
available once the marker is gone. Restoring an older state copy can
restore allowance already spent.

## Related

- [Operator guide](../../playback/subtitles.md#recover-a-job-before-downgrading)
