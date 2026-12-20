# Playback observations in the Core summary

[Core](core.md) includes `sessions_visible` and `sessions` in
`GET /api/dashboard/v1`. The existing control gate must authenticate a
reader with the `read` scope to show individual observations. A control
port with authentication off returns `sessions_visible: false` and an empty
array, even when the caller supplies a bearer header. Older builds can omit
both fields.

`open_sessions` counts all open registry entries. When rows are visible,
Core selects torrent sessions first, fills remaining slots with Usenet
handles and sorts the selected rows by age, oldest first. The shared limit
is 64 rows. If the total exceeds the array length, the selection is
incomplete and can vary between requests. Multiple handles may share one
torrent session. Each Usenet handle counts separately until release. A
media scan can contribute to either count.

## Reading a row

| Field | Meaning |
|---|---|
| `title` | Display label up to 160 UTF-8 bytes, or `Hidden title`. |
| `player_label` | Optional screened Plex player title, up to 64 UTF-8 bytes. See [player labels](#optional-player-labels). |
| `source` | `torrent`, `usenet` or `unknown`. |
| `size_bytes`, `bytes_served` | File size and cumulative bytes served. Rereads can push the second value past the first. |
| `first_byte_ms` | Milliseconds from session opening to first data, null until then. |
| `reads`, `failed_reads` | Read and failure counters from the open session. |
| `stalls`, `stalls_after_seek`, `max_stall_ms` | Stall count, the subset attributed to seeks and longest stall in milliseconds. |
| `confirmed` | Core received a matching playback confirmation for this session. |
| `session_age_seconds` | Whole seconds since the session opened. |
| `last_read_offset` | Start of the last recorded data read, null before one completes. |
| `last_read_end` | Optional exclusive end of the last recorded torrent read, in bytes. Core and Dashboard omit it unless both offsets are available and `0 <= last_read_offset <= last_read_end <= size_bytes`. |
| `player_offset` | Byte position the read-ahead pump follows, null without a pump. |
| `ahead_bytes` | Contiguous bytes available from the end of the last read in verified pieces or the RAM cache. |
| `frontier_offset` | Exclusive file offset reached by consecutive verified pieces alone from that same point. |
| `peers`, `seeders`, `rate_bps` | Connected peer and seeder counts and useful download bytes per second for the whole torrent. |

For torrents, the two offsets describe one inner read recorded by the
time-to-first-byte (TTFF) instrumentation. A later repair or timeout can
discard those bytes before FUSE replies to the reader.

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

Usenet rows use `Hidden title` because catalog filenames are untrusted.
They remain unconfirmed. Player, ahead, frontier and swarm measurements
are null. Successful demand reads supply bytes and the last read offset.
Timeouts and I/O failures count as failed reads. Caller cancellations and
empty reads leave these counters unchanged. A successful read taking over
one second counts as a stall. It counts as a seek stall if it starts away
from the previous known end with no read in flight. An error or EOF resets
that reference. The endpoint adds no media reads or network probes.

## Optional player labels

Labels are off by default. To enable them, set
`FLODNI_DASHBOARD_PLAYER_LABELS=1` on Core and restart it. Only the exact
value `1` enables labels. Remove the variable and restart to disable them.
A player name can identify a person or room. Enable this only if every
reader with the Core `read` scope and every connected Dashboard viewer
may see these names.

Core accepts only `Player.title` from an authenticated Plex `media.play`
or `media.resume` webhook for an already open torrent session. One media
part must match one registry entry by exact basename or the existing
`plex_path_map` resolution. IMDb IDs, linked choices among duplicates,
fuzzy guesses, manual marks and restored confirmation cannot supply a
label. A player title is sender-provided display text, never an identity
or a count of viewers.

The field is absent if the title is missing, malformed, over 64 UTF-8
bytes, or fails the display rules. These reject dots, path separators,
URLs, addresses and identifier-like text. The optional player object is
limited to 4 KiB. Invalid player data does not prevent normal confirmation.
Webhook debug logging reports payload size instead of a raw preview,
including for malformed events.

A matched stop, a new matched play or resume without a safe title,
reopening the path or closing the session clears the label. Core checks
uniqueness and live playback again when serving the summary. A busy
playback record suppresses the label. Labels expire 30 minutes after
the event even during continuous reads. The existing session sweep drops
expired labels from memory even if nobody requests a summary. Labels
stay out of logs, the state database, general session records and history.
Core makes no additional Plex requests.

See [session delivery and recent stalls](activity.md) for the optional
`activity` and `recent_stalls` fields.
