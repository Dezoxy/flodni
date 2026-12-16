# 20. Cache verified Usenet ranges

Date: 2026-12-16

## Status

Accepted

Extends [14. Bound cache growth](0014-bound-cache-growth.md) and
[17. Embed an optional Usenet reader](0017-embed-usenet.md). Retains the
key boundary in [19. Seal Usenet archive keys](0019-seal-usenet-archive-keys.md).

## Context

Admission already fetches the first and last articles of a direct video
or each stored volume. The provider keeps eight articles across all open
files. Other reads can evict those articles before a media server probes
the video. A restart always empties that buffer.

## Decision drivers

- Serve repeated startup reads from verified local data when possible.
- Keep cache failures independent of admission and the saved catalog.
- Give Usenet its own eviction policy inside the existing volume limit.
- Preserve the ability to lock encrypted entries by withholding their key.

## Considered options

1. Keep only the shared memory buffer. Cold starts repeat provider reads.
2. Save verified media ranges obtained during successful admission.
3. Also fetch the remaining head and tail bytes in the background.

## Decision

Offer the second option independently. Make the third a separate opt-in
for newly admitted files. Each cache entry belongs to a specific saved
manifest, file ordinal and end of the video. Use the digest of the bytes
that were actually persisted, since two sealed envelopes can carry the
same public release ID.

Cache only the intersection of verified articles with the packed video.
For encrypted members the cache holds original ciphertext. A read still
requires an unlocked catalog entry and the usual in-memory decryption.
Never write a decrypted preview, archive password or member key to the
media cache.

Use the volume guard for peak allocation. Usenet entries have their own
allowance and cannot select a torrent window or subtitle plan for eviction.
The [operator guide](../../deploy/usenet.md) records which options are
implemented in each release.

## Consequences

The catalog remains the source of truth. A missing, corrupt or busy cache
can cost an extra provider read. A cache entry cannot create a library
link or bypass the availability check. A restart needs no cache backup
or provider sweep. The first and last article can cover an entire short
file, but larger files still depend on the provider for uncached ranges.

## Risks

Clear posts leave private video bytes on the cache disk. Restrict access
to the volume. A checksum detects accidental damage but cannot establish
trust in a disk controlled by another writer. Capacity and admission
limits can prevent warming, especially during a large multi-file import.
