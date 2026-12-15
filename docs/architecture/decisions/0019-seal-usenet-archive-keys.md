# 19. Seal Usenet archive keys

Date: 2026-12-15

## Status

Accepted

Amends the supported archive formats in [ADR 17](0017-embed-usenet.md)
and extends the recovery behavior in
[ADR 18](0018-isolate-usenet-startup-failures.md).

## Context

A stored encrypted archive can be read in ranges because a video occupies
one continuous AES-CBC stream across the ordered volumes. A process restart
needs the derived member key and initialization vector to reopen those
ranges. Saving the submitted NZB or its password would persist a reusable
credential that is only needed during admission.

## Decision drivers

- Keep restart and random-access playback for one stored video.
- Keep passwords out of saved state and diagnostics.
- Leave torrent and clear Usenet playback available if an archive key is
  missing, invalid or wrong, subject to the startup path and auth guards.
- Bound work on malformed posts and preserve the complete availability
  check before publication.

## Considered options

1. Continue excluding encrypted archives.
2. Keep decryption material only in memory and require another NZB
   submission after each restart.
3. Save only the derived member decryption material in a sealed manifest
   that requires a separately configured recovery key.

## Decision

Use the third option for supported stored RAR4 and RAR5 volumes. The
password comes from a single tag on the current NZB. Admission derives the
member key under a CPU budget, verifies the archive layout and proves the
video metadata from the verified endpoint articles. Every selected article
still needs a successful availability check.

The daemon reads a separate archive recovery key at startup from outside
the physical source and daemon state. Seal the derived member key and
initialization vector with AES-GCM and bind that
payload to the archived file and range metadata. Keep names, sizes, offsets
and article IDs in the manifest in plaintext. Playback decrypts the
necessary blocks in memory without staging an extracted file.

## Consequences

- Existing clear manifests keep their IDs and format. The encrypted
  manifest format needs an archive-capable reader and the original recovery
  key after restore. A recognized entry that cannot be opened stays on disk
  and prevents new encrypted admissions until recovery.
- An absent key leaves direct and clear archive admission available. Bad
  key files outside the source directory degrade only encrypted support.
  The scoped status route reports archive key readiness and locked counts.
- There is no automatic rotation. Back up the key separately from the
  catalog and preserve compatible state and links when rolling back.

## Risks

- The key and sealed catalog together let a holder decrypt saved archive
  members if the article ciphertext remains available. Catalog metadata
  remains private even without the key.
- Usenet article CRCs and the metadata proof do not authenticate every
  decrypted byte. Missing or damaged articles can still prevent playback.

## Related

- [Encrypted Usenet operation and recovery](../../deploy/usenet.md#enable-encrypted-archives)
- [Threat model](../security/threat-model.md)
