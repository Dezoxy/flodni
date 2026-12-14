# 14. Bound cache growth on a dedicated volume

Date: 2026-12-14

## Status

Accepted

Extends [11. Retain plans](0011-retain-subtitle-plans.md)

## Context

The rolling media quota cannot see independent plan records, a scratch
copy, the staged replacement for an existing file or other allocations
on the cache volume. Evicting a useful window before discovering this
limit can leave a viewer with no usable copy.

## Decision

Provide a file-only opt-in for dedicated ext4 mounts. Verify the mount
and opened index, count filesystem usage and reserve conservative peak
growth before eviction or publication. Hold charges for delayed writes
until the filesystem confirms a sync. Protect space for independent
plan records when admitting media writes.

## Consequences

A verified library pass can keep a plan after its media windows roll
out. Low headroom can refuse writes before the media quota fills. If
the mount cannot be verified, the guard refuses growth. A shared disk
cannot guarantee a fixed bound against unrelated writers.

## Related

- [One explicit run](0013-checkpoint-subtitle-preparation.md)
