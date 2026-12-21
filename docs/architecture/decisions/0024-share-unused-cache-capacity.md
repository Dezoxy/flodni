# 24. Share unused cache capacity

Date: 2026-12-21

## Status

Accepted

Extends [20. Cache verified Usenet ranges](0020-cache-verified-usenet-ranges.md).

## Context

A fixed partition can rotate torrent windows while Usenet has space,
or the reverse. Both caches use the same guarded filesystem, but each
owns its inventory and knows which entries it may remove.

## Decision

Keep fixed quotas by default. Offer a startup switch for a single
controller that adjusts both limits within their configured sum.
Require at least 2 GiB of working space above that sum. The volume
guard continues to admit peak growth independently.

Reduce the donor limit before increasing the recipient limit. Serialize
each resize with its own writers and never hold both cache locks.
Reconcile from observed limits after a refused expansion. Restore loans
from measured occupancy on restart without persisting another ledger.

Only the borrower can evict its entries to return a loan. Defer reclaim
during playback. Apply the strict catch-up protections to torrents
and the existing identity checks to Usenet records.

## Consequences

There is no shared eviction index or cross-cache file deletion. A busy
store or protected inventory can delay a transfer. Effective limits can
differ from the configured shares. See the
[operator guide](../../deploy/usenet.md#dynamic-cache-quotas) for checks
and rollback.
