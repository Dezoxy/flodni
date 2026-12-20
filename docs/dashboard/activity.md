# Session delivery and recent stalls

Core implements two optional fields on each authenticated
[playback row](playback-api.md) in `GET /api/dashboard/v1`. Both describe
the current open file session. Closing the session ends its history.
Torrent handles can share a row. Each open Usenet handle has separate
measurements until release, even for the same file. Scanners can cause
reads on either source.

## Delivery

Every two seconds Core samples in-memory counters for bytes returned by
successful FUSE reads. This includes rereads. A discarded torrent read
can count toward the older `bytes_served` counter without contributing to
delivery. Usenet counts only successful replies in both measurements.
A summary request never starts the sampler or contacts a provider.

Core omits `activity` until it has two measurements. A counter reset or
an interval outside 1 to 6000 milliseconds starts a new baseline. A
sample older than six seconds also leaves the field absent.

| Field in `activity` | Meaning |
|---|---|
| `age_ms` | Milliseconds since the latest sample, from 0 to 6000. |
| `interval_ms` | Elapsed milliseconds between the last two measurements. |
| `delivery_bps` | Bytes delivered per second over that interval. |
| `average_bps` | Bytes per second over up to 30 seconds, using at most 16 measurements. |
| `buffer_seconds` | Estimated whole seconds of coverage at the recent average delivery rate. |
| `ram_bytes` | Cumulative bytes from RAM read-ahead. |
| `disk_bytes` | Cumulative bytes from warmup head and tail windows. |
| `fetch_bytes` | Cumulative bytes served by the engine's fetch path, including any hits in its own cache. |

Rates use whole bytes per second. Positive rates below one appear as one
to keep zero reserved for intervals with no delivery.

Source totals cover the session through the latest sample. All three are
null when the source breakdown is unavailable or incomplete. They cannot
establish how many bytes crossed the network. Usenet rows leave all three
source totals and `buffer_seconds` null. Core has no per-handle source
breakdown or measured bytes ahead for Usenet.

Core estimates `buffer_seconds` by dividing the current `ahead_bytes` by
`average_bps`. It returns null when coverage is unknown or either rate
is zero. Reads can arrive in bursts, so this estimate can differ from
the time a player can continue without more data.

## Recent stalls

`recent_stalls` reports up to eight completed reads that took longer than
one second, newest first. Each entry gives `age_ms` since completion,
`duration_ms` spent on the read and `after_seek` from the same
classification used for `stalls_after_seek`. The array is absent when
there are no recorded events. Events remain available independently of
the delivery sampler. A slow read alone cannot establish a playback pause.
