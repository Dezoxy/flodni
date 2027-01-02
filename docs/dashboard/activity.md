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
| `disk_bytes` | Cumulative bytes from warmup windows and rolling SSD. |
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

## Reading estimated coverage

Playback and Live network use the same estimate for a torrent. Divide
the contiguous local bytes after the last read by the recent average
FUSE delivery rate in bytes per second. For example, 40 MiB at 2 MiB/s
gives about 20 seconds. Coverage ends at the first byte missing from RAM,
rolling SSD and verified pieces, even if the pump has already passed it.
The estimate describes local file availability at that rate. Plex playback
time and data already buffered by the player are separate measurements.

For a [file match](playback-api.md#optional-plex-sessions) across multiple
opens (`file_playback`), only [Playback](playback.md#session-timeline)
shows **File coverage**, and only while Plex reports playing. The last
read and combined rate can include scans. Live network omits the estimate
because these measurements cannot identify a reader.

- `0 s` means zero available bytes ahead. `< 1 s` means some data is
  available but less than one second at the recent average.
- `≥` marks a lower bound when the scan reaches 1 GiB and more file
  remains. Reaching EOF exactly at that limit gives a regular estimate.
- Between bursts, a fresh zero delivery rate with a positive recent
  average still supports an estimate. A missing or inconsistent position,
  unknown coverage, a zero average, an expired activity sample or a
  reported pause leaves a dash. The estimate ends at EOF.

## Recent stalls

`recent_stalls` reports up to eight completed reads that took longer than
one second, newest first. Each entry gives `age_ms` since completion,
`duration_ms` spent on the read and `after_seek` from the same
classification used for `stalls_after_seek`. The array is absent when
there are no recorded events. Events remain available independently of
the delivery sampler. A slow read alone cannot establish a playback pause.

Both views flag slow reads through age 30,000 ms, including request time
and time since refresh. The warning expires even while the next request
is pending. Failed reads take priority and remain flagged for the session.
Playback keeps the sample time and ages for inspection except on
**Multiple opens** rows, where it omits the event list.
