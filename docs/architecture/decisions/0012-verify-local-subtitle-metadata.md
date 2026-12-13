# 12. Verify local metadata before preparing subtitle plans

Date: 2026-12-13

## Status

Accepted

Extends [10. Reuse subtitle preparation](0010-reuse-subtitle-preparation.md)

## Context

A warmup header can contain all the track metadata needed for a virtual
Matroska file. Reopening its torrent to verify those same bytes can consume
the first read deadline. A saved plan can affect many subsequent opens,
including after a restart. A corrupt header could even produce a plausible
plan with zero edits.

## Decision

Allow a local preparation attempt to use completed pieces still in memory.
For older media windows, verify the stored v1 info dictionary against the
torrent hash and match stored file IDs to the original file extents.
The engine assigns IDs in a different order from the byte stream. Check the
entire containing piece against its digest before passing a slice of the
verified copy to the existing parser. A piece can include part of a nearby
file in the same torrent. Use only covered bytes from each window.

Treat missing coverage, ambiguous identity and unsupported metadata as
unavailable. The local reader never requests pieces. Ordinary playback
retains its verified demand path when no usable plan is available.

## Consequences

Locally verifiable metadata can produce the same persistent edit records
as foreground preparation. The SSD may contain enough bytes to parse a
track yet lack the rest of the piece needed to verify it. Such a file can
still need peers. A checksum computed only over the bytes found on disk
would preserve undetected errors and is insufficient for this decision.

## Related

- [Independent plan retention](0011-retain-subtitle-plans.md)
