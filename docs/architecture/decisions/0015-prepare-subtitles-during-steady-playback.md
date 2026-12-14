# 15. Prepare subtitles during steady playback

Date: 2026-12-14

## Status

Accepted

Extends [13. Checkpoint one explicit library preparation run](0013-checkpoint-subtitle-preparation.md)

## Context

A one-time library pass can run for hours. Waiting for all playback to end
leaves long periods when verified reads are already buffered and unrelated
torrents could supply metadata. New playback, seeks and buffer refills need
those resources immediately. Requests on the playing torrent can compete
with the player and make shared payload harder to attribute.

## Decision

Allow the explicitly started peer phase to request pieces from unrelated
torrents during steady, confirmed playback. Require verified data buffered
ahead. Yield on an open, seek, foreground metadata preparation, playback
pressure or uncertain readiness. Keep the existing conservative admission
rules for the other phases, imports and warming.

Refill whole-piece grants at 1 MiB/s during steady playback with the
existing 32 MiB burst allowance. Allow a new torrent activation only when
every still-live torrent this worker previously started is serving
confirmed playback. The global limit of five live torrents started by the
worker includes those serving viewers. If the file needs peers from a
torrent in active playback, defer it through the existing `source_deferred`
outcome and retry sweep. Use the existing checkpoint and whole-piece
accounting.

## Consequences

The pass can make limited progress during viewing. Active playback can
still defer an individual file through both sweeps. The grant rate governs
requests and the recorded budget limits their cumulative cost. Incoming
traffic also includes replies already in flight and other engine activity.
The operator still starts, pauses and resumes the job explicitly.
