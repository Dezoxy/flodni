# 27. Quarantine unlinked Usenet manifests offline

Date: 2026-12-30

## Status

Accepted

Extends [ADR 17](0017-embed-usenet.md) and
[ADR 18](0018-isolate-usenet-startup-failures.md).

## Context

A library upgrade can remove the last link to a release. The reader
still needs an immutable manifest for any remaining link or pending
import. At the admission limit, existing releases stay readable while a
new import can fail. Manifest timestamps cannot tell when a link went
away. Video cache pressure says nothing about a release's references.

## Decision drivers

- Keep all linked releases readable, including files in staging.
- Keep recovery local and preserve the original sealed bytes.
- Bound maintenance work and keep it outside the playback path.

## Considered options

1. Raise the quota alone. This postpones the next refusal.
2. Evict old manifests by age or access time. A rarely played file
   can still be the only copy of a library reference.
3. Check references offline and move confirmed candidates to a
   recoverable directory on the same filesystem.

## Decision

Use the third option. Core provides a separate offline command. The
operator or backup job holds the host writer lock, stops the services,
verifies a consistent cold backup and passes explicit confirmation.
Core also locks the catalog directory against a running reader.

Check the full library and staging trees and the Bridge journals.
Track absence from the first complete observation of the same manifest.
Require at least 14 days of consecutive evidence. Revalidate before
moving any batch. A failed or interrupted pass cannot count as a
successful observation. Reserve the daily allowance before moving files.

Move each manifest without replacement into a private directory under
the catalog. Exclude that directory from active quota accounting. The
restore command checks integrity, available quota and the destination.
Provide no purge operation. Dashboard can display an aggregate snapshot
and cannot authorize a move.

## Consequences

Quarantine returns admission capacity while consuming the same storage
and backup space. Maintenance lengthens the offline window. A busy
queue or an incomplete inventory can defer cleanup indefinitely. The
operator needs a compatible reader, the original recovery key for sealed
manifests and continued access to the provider's articles.

## Risks

The host must supply all writer and reference roots, check the backup
and keep writers stopped. A directory lock alone cannot exclude a
different application changing links. Keep the command away from
network callers and protect both the active and quarantined metadata.

## Related

- [Offline maintenance and recovery](../../deploy/usenet.md#offline-catalog-maintenance)
- [Dashboard report](../../dashboard/storage-api.md#catalog-maintenance)
