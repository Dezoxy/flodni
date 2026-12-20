# Playback observations in the Core summary

[Core](core.md) includes `sessions_visible` and `sessions` in
`GET /api/dashboard/v1`. The existing control gate must authenticate a
reader with the `read` scope to show individual observations. A control
port with authentication off returns `sessions_visible: false` and an empty
array, even when the caller supplies a bearer header. Older builds can omit
both fields.

`open_sessions` counts all open registry entries. When rows are visible,
Core takes up to 64 entries from the same registry walk and orders those
rows oldest first. If the total exceeds the array length, the selection is
incomplete and can vary between requests. A row represents an open file
session, which multiple handles can share. A media scan can also open one.

## Reading a row

| Field | Meaning |
|---|---|
| `title` | Display label up to 160 UTF-8 bytes, or `Hidden title`. |
| `source` | `torrent` for a known torrent session, otherwise `unknown`. |
| `size_bytes`, `bytes_served` | File size and cumulative bytes served. Rereads can push the second value past the first. |
| `first_byte_ms` | Milliseconds from session opening to first data, null until then. |
| `reads`, `failed_reads` | Read and failure counters from the open session. |
| `stalls`, `stalls_after_seek`, `max_stall_ms` | Stall count, the subset attributed to seeks and longest stall in milliseconds. |
| `confirmed` | Core received a matching playback confirmation for this session. |
| `session_age_seconds` | Whole seconds since the session opened. |
| `last_read_offset` | Start of the last recorded data read, null before one completes. |
| `player_offset` | Byte position the read-ahead pump follows, null without a pump. |
| `ahead_bytes` | Contiguous bytes available from the end of the last read in verified pieces or the RAM cache. |
| `frontier_offset` | Exclusive file offset reached by consecutive verified pieces alone from that same point. |
| `peers`, `seeders`, `rate_bps` | Connected peer and seeder counts and useful download bytes per second for the whole torrent. |

Ahead and frontier reuse the open session calculation, bounded to 1 GiB
past the read. Piece lookup uses only the live in-memory torrent. A miss
never loads a stored record or extends the torrent lifetime. Both fields
are null when unavailable. The player offset measures
a file position and does not establish a playback timestamp. Swarm fields
use the same sample as the summary and are null without a matching torrent
or when `swarm.age_seconds` exceeds 45. An unknown seeder count remains null.
Multiple sessions can share one swarm, so summing row rates can overcount.

## Coverage and privacy

Core recognizes movie and episode stub names with the expected torrent
suffix. It removes that suffix and movie quality tags, preserves available
year and episode labels and converts underscores to spaces. Unrecognized,
unsafe, identifier-like and oversized labels are hidden. The label is
display text and cannot identify a session across requests.

Only torrent handles currently register these observations. Usenet playback
has no entry in this registry. Core has no retained client or device label
that it can reliably associate with a session. The endpoint adds no
webhook fields, stored history, media reads or network probes.
