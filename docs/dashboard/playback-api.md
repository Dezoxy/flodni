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
| `plex` | Optional [Plex observation](#optional-plex-sessions) for one exact open handle. |
| `file_playback` | Optional Plex observation for one torrent file with multiple open handles. Mutually exclusive with `plex`. |
| `source` | `torrent`, `usenet` or `unknown`. |
| `size_bytes`, `bytes_served` | File size and cumulative bytes served. Rereads can push the second value past the first. |
| `first_byte_ms` | Milliseconds from session opening to first data, null until then. |
| `reads`, `failed_reads` | Read and failure counters from the open session. |
| `stalls`, `stalls_after_seek`, `max_stall_ms` | Stall count, the subset attributed to seeks and longest stall in milliseconds. |
| `confirmed` | Core received a matching playback confirmation for this session. |
| `session_age_seconds` | Whole seconds since the session opened. |
| `last_read_offset` | Start of the last recorded data read, null before one completes. |
| `last_read_end` | Optional exclusive end of the last recorded torrent read, in bytes. Core and Dashboard omit it unless both offsets are available and `0 <= last_read_offset <= last_read_end <= size_bytes`. |
| `player_offset` | Player byte position saved when a primary handle releases the file. Zero before a position is saved, null without a pump. |
| `pump_offset` | Optional live byte cursor of the torrent read-ahead pump. Core and Dashboard omit it without a pump or outside `0 <= pump_offset <= size_bytes`. Older Core builds omit it. |
| `ahead_bytes` | Contiguous bytes available from the end of the last read across verified pieces, RAM and rolling SSD. Overlaps count once. |
| `cached_ahead_bytes` | Optional positive lower bound on contiguous cached bytes from the end of a torrent read when the piece map is unavailable. |
| `frontier_offset` | Exclusive file offset reached by consecutive verified pieces alone from that same point. |
| `peers`, `seeders`, `rate_bps` | Connected peer and seeder counts and useful download bytes per second for the whole torrent. |

For torrents, `last_read_offset` and `last_read_end` describe the latest
successful nonempty FUSE reply attributable to this session. They cover
the whole request after repair. In-place subtitle filtering preserves
the offsets. A cancellation, timeout, failed projection or repair split
between sessions does not advance this position. Older Core versions and
`/api/sessions` report the last inner read, which can include bytes that
FUSE ultimately discards.

Ahead and frontier reuse the open session calculation, bounded to 1 GiB
past the read. Piece lookup uses only the live in-memory torrent. A miss
never loads a stored record or extends the torrent lifetime. Both fields
are null when unavailable.

When both are null, Core can still report `cached_ahead_bytes` if it can
match the open file. It measures contiguous bytes from `last_read_end`
separately in RAM and on rolling SSD and reports the longer range.
These observations can occur at different times, so Core never joins
adjacent ranges for this field. Dashboard accepts the bound only for a
nonempty torrent read with known offsets. The value cannot exceed 1 GiB
or the bytes remaining after `last_read_end`.
An absent bound leaves coverage unknown. The bound never supplies the
piece frontier or an estimate of playback time.

The pump cursor can advance past gaps and does not measure contiguous
coverage. Neither the saved player offset nor the pump cursor establishes
a playback timestamp. Swarm fields use the same sample as the summary
and are null without a matching torrent
or when `swarm.age_seconds` exceeds 45. An unknown seeder count remains null.
Multiple sessions can share one swarm, so summing row rates can overcount.

## Live playback window

**Implemented in Core.** The optional top-level `playback_window` object
requires authenticated read access and a complete list of sessions.
Its `schema` is 1. Its `sessions` array has the same length and order as
the visible rows. Each entry is null when unavailable or a tuple of
`[pending_ms, seek_age_ms, failure_age_ms, flags]`.

- Times are integer milliseconds from 0 to 60000. The oldest pending
  local demand read uses 60000 for a minute or more. Null means no
  pending read on a uniquely matched handle. A zero is a measured
  duration below one millisecond.
- The other times give the ages of the latest measured read offset jump
  and terminal failure. Null means no usable event in the last minute.
  Torrent timing uses the current play interval and the same terminal
  replies as [failure timing](core.md#anonymous-playback-history).
  A failed checked demand with a matched terminal reply can have timing
  even when the torrent session reports zero swarm failures in
  `failed_reads`. Usenet uses successful noncontiguous demand reads and
  failed replies on the individual handle. Its failure time requires a
  positive `failed_reads` count.
- Flag 1 marks a Plex buffering report. The existing `plex.state` remains
  `unknown` for that report. Flag 2 alone indicates multiple opens.
  In that case all times are null. Flag 4 excludes session-wide history
  from the combined view after a reopen, resume or replay. It can combine
  with flag 1. Zero means no flags.
- The object's `plex_age_ms` is the age of the existing Plex poll in
  milliseconds, below 10000, or null. It applies only to rows with a
  confirmed single-handle `plex` match. Polling and viewer labels keep their
  existing independent opt-ins.

Core compares the live handles before and after the sample. It uses
at most 64 live handles, visits up to 128 torrent handle entries and
checks up to 128 in-flight reads. A capped or changing census can leave
the window unavailable. Core stores no new log, identifier or checkpoint.
The UI orders events within this response only. Timing is approximate
because Core samples the player, file reads and available data separately.

## Coverage and privacy

Core recognizes movie and episode stub names with the expected torrent
suffix. It removes that suffix and movie quality tags, preserves available
year and episode labels and converts underscores to spaces. Unrecognized,
unsafe, identifier-like and oversized labels are hidden. The label is
display text and cannot identify a session across requests.

By default Usenet rows use `Hidden title` because catalog filenames are
untrusted. They remain unconfirmed without a Plex match. The top-level
player offset, ahead, frontier and swarm measurements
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

The row's top-level `player_label` comes only from `Player.title` in an
authenticated Plex `media.play` or `media.resume` webhook for an already
open torrent session. One media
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
Webhook labels alone make no additional Plex requests.

With Plex polling enabled, Core keeps the webhook label only when it
can verify one live open for that file and no fresh poll shows multiple
matching Plex sessions. Dashboard also hides webhook labels for rows
marked as multiple opens, even if Core has polling turned off.

## Optional Plex sessions

Set `FLODNI_DASHBOARD_PLEX_SESSIONS=1` on Core and restart to enable this
separate feature. The default is off. Remove the variable and restart to
disable it. Review which Core readers and Dashboard viewers can see
playback activity, client types and media titles before enabling it.

With control authentication enabled, Core reuses `plex.url` and
`plex.token` to poll `GET /status/sessions` every five seconds when an
open file can be matched. The request has a two-second timeout, refuses
redirects and accepts at most 1 MiB. A summary request only reads local
state. No client calls Plex through Dashboard.

For Direct Stream and transcode sessions, Plex can omit the file path.
In that case Core can request `GET /library/metadata/{ratingKey}` from
the same server. Each poll allows up to eight library requests within
a shared two-second timeout. The library item, media and part IDs must
identify one file. Core caches the path for up to 30 seconds and checks it
against open files on each poll. Playback time and client details come
from the current session. A failed lookup leaves that session unmatched.

Core compares exact virtual paths under the mounted root. For a different
Plex namespace, configure `plex_path_map`. A mapped library link may
point to a virtual path. Core reads the link without opening the media.
A match needs exactly one Plex item with one media file and one part.
Two sessions for the same path, ambiguous items and basename-only matches
supply no Plex details. Core rejects incomplete samples, including more
than 64 open handles across both sources or more than 64 Plex items or
parts.

- One live handle can supply `plex` for a torrent or Usenet file.
- Several handles can supply `file_playback` only when they share the
  exact mapped path, physical stub and torrent hash. Each handle must
  have a distinct ID and a known opening time. Core checks that the
  same set of opens is still present before displaying the match.
  Reads combine all opens, including possible scans. The observation
  cannot identify which handle belongs to the viewer.

A failed poll, changed set of opens for the path, reopen or sample age
of ten seconds removes the observation from the summary.

A match sets `confirmed` on the displayed row only. Playback controls,
reader budgets and webhook state are unchanged. Core can replace
`Hidden title` with a screened Plex media title up to 160 UTF-8 bytes.
A usable stub title takes precedence. The two objects use the same fields
except that only `plex` can carry artwork.

| Field | Meaning |
|---|---|
| `position_ms`, `duration_ms` | Plex playback position and duration in milliseconds. Each is null when unavailable. |
| `state` | `playing`, `paused` or `unknown`. |
| `client` | Recognized Plex product name or `unknown`. |
| `decision` | `directplay`, `copy`, `transcode` or `unknown`. |
| `stream` | Optional [stream decisions](#plex-stream-decisions) from the current Plex transcode session. |
| `video_codec`, `audio_codec`, `resolution` | Recognized source media values or `unknown`. |
| `player_label` | Optional screened player name, only with the separate [label setting](#optional-player-labels). |
| `viewer_label` | Optional screened Plex account or profile name with the [viewer setting](#optional-plex-viewers). |
| `torrent_shared` | True when a named row shares a torrent with another open session. |
| `artwork_key` | Temporary handle for a prepared [backdrop](#optional-plex-artwork), when enabled. |

Core keeps the sample in memory. The response excludes paths, addresses,
account and client identifiers and session keys.

### Plex stream decisions

Core reads the optional `TranscodeSession` from the matched session.
The existing `decision` remains the overall result. For example, copying
both video and audio can indicate a remux even if Plex labels the part
as transcoded.

When any stream measurement is available, the nested `stream` is a five-value
array. The compact form keeps 64 sessions within the summary size budget.

| Index | Source field | Value |
|---|---|---|
| 0 | `videoDecision` | 0 unknown, 1 direct play, 2 copy, 3 transcode |
| 1 | `audioDecision` | Same codes as video |
| 2 | `subtitleDecision` | Same codes, plus 4 for burn-in |
| 3 | `speed` | Number from 0 to 1000 times real time, or null |
| 4 | `throttled` | Boolean or null |

Core rounds speed to three decimal places. A positive value too small to
represent stays unknown. Only a measured zero produces zero. Missing or
unsupported answers leave their own values unknown. For example,
`[2,3,0,1.25,false]` reports copied video, converted audio, no subtitle
decision and conversion at 1.25 times real time without throttling.

The existing session poll supplies these measurements. Core makes no
additional request and stores no stream history.

## Optional Plex viewers

With Plex sessions enabled, set `FLODNI_DASHBOARD_PLEX_VIEWERS=1` on
Core and restart to share names. The default is off. Remove the variable
and restart to disable it. Review access first. **Every Core caller with
the read scope and every connected Dashboard viewer can see these names
alongside playback activity.** Player labels are a separate option.

Only a fresh, unique match can supply a name. Core uses the screened
`User.title` from the current Plex session, up to 64 UTF-8 bytes.
A missing or unsafe name leaves the row unnamed. Two Plex sessions
watching the same file cannot be distinguished by the file path, so
neither receives a guessed name. Names stay out of traffic history.

The existing `rate_bps` belongs to the whole torrent. Multiple open files
can share that rate, including files with no Plex match. On a truncated
list, Core withholds the named row's rate if sharing remains uncertain.
Never add shared rates or divide them among viewers. The session's own
`activity.delivery_bps` measures file bytes delivered through FUSE.

See [session delivery and recent stalls](activity.md) for the optional
`activity` and `recent_stalls` fields.

## Optional Plex artwork

Set `FLODNI_DASHBOARD_PLEX_ARTWORK=1` on Core and restart to enable
backdrops. This requires control authentication and
[Plex sessions](#optional-plex-sessions). Remove the variable and restart
to disable it. **Every authenticated Core reader and connected Dashboard
viewer can see the available images.** A picture can identify a title
even if the text is hidden. Viewer and player labels remain independent.

Core prepares images for fresh single-handle matches in the playing or
paused state, even with no Dashboard open. It accepts a Plex artwork path only
for the matched item or, for an episode, its series. Core contacts the
configured Plex server using its existing credentials. Plex may fetch
missing artwork from its providers or update its own cache.

One background worker attempts one image at a time. An uninterrupted
match with the same artwork gets at most two attempts, at least 30
seconds apart. Core accepts JPEG input up to 4 MiB, with each dimension
at most 4096 pixels and at most 4096 × 2160 pixels in total. It re-encodes
the image without metadata and keeps the result in memory, up to 960 ×
540 pixels and 256 KiB per image.

Use the existing `read` credential for `GET /api/dashboard/artwork` with
one `X-Flodni-Artwork` header containing the 32 lowercase hexadecimal
characters from `plex.artwork_key`. Send no query. Core rechecks the
current match and serves only a prepared JPEG. The request starts no
Plex lookup. A lost match, expired sample or reopened file invalidates
the handle. A missing image returns `404` to an authorized caller.
