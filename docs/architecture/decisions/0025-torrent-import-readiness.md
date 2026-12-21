# 25. Check torrent headers on Core's mount before publication

Date: 2026-12-21

## Status

Accepted

This record describes the design. The
[Bridge readiness guide](../../bridge/readiness.md) lists the available modes.

## Context

Core can file a torrent whose first bytes are unavailable. Creating a
staging link succeeds even when the target cannot be read. An engine
probe of a middle block bypasses the mount and can update swarm history.
An ordinary mounted open can wake a torrent and affect playback even if
the caller reads only a few bytes.

## Decision

Keep the [Bridge boundary](0021-separate-bridge.md). Bridge owns the
download state, retry journal and staging links. Core owns the mount.
Both sides opt in separately. Leave existing behavior as the default.

Use the existing scoped library permission for a bounded Core check.
Require an existing stub matching the full torrent hash, Core file
index, virtual path and size. Return only a fixed outcome. Do not
give Bridge an engine credential or a media mount.

Core supervises a short-lived child that opens the pinned mounted file.
Match the child's registered thread to the expected inode before open.
Use a separate direct-I/O handle for one header read of at most 4 KiB.
Use verified local data, including the mount's subtitle projection when
enabled. If that view cannot be built locally, return inconclusive.
Do not start a pump, update playback or change swarm history.

Allow two simultaneous attempts and one per torrent. Give the caller
a deadline. A signal can leave a FUSE request in progress. Retain the
slot until both the process and active read have finished. Inherit
the slot lock so a restart cannot admit a replacement for a stuck child.
Never abort a shared mount to recover readiness capacity.

In enforcement mode, check every selected physical file before staging.
Keep aliases for import. Retry inconclusive results for about 30 minutes,
then hold for manual intervention. Do not automatically fail, remove or
replace a grab on the strength of a readiness result. Preserve pending
work across restarts and reject results for deleted or replaced jobs.

## Alternatives

A separate reader could see the applications' mount namespace more
closely. It would need another service, mount access and a trusted way
to distinguish its opens. A check in the import script runs too late to
prevent the applications from seeing completion.

## Consequences

The check establishes point-in-time delivery on Core's mount. It cannot
confirm the application's path mapping, episode coverage beyond the
returned manifest, successful import or future playback. It cannot undo
a stub replacement that already happened during filing. Local verification
can require whole pieces and additional metadata, even for a short header.
A release with no locally verified data can stay held. Qualify warming,
application behavior and rollback before enabling enforcement.
