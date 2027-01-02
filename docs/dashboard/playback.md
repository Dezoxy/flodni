# Playback

**Implemented in source.** Open `/#playback` in the
[Dashboard](interface.md). The
[Playback module](../../dashboard/web/playback.mjs) displays observations
from Core's open torrent sessions and Usenet file handles.
No media reads, device lookups or provider requests are needed.

![Expanded torrent session with a first byte, two stalls, file positions and estimated coverage](../screenshots/dashboard-playback.png)

*In this synthetic session, the first byte arrived in 84 ms. One of the
two stalls followed a seek. Core reports 440 MiB available ahead, enough
for about 2 minutes 52 seconds at the recent average delivery rate.*

## Reading the sample

**Open sessions** counts all open registry entries, including media scans.
Multiple handles can share a torrent session. Each open Usenet handle
counts separately. The API does not count distinct viewers or devices.

Core returns up to 64 rows. The other summary counts cover only those
rows, which can change between checks. Older Core versions may return
only the total. If authentication is off, Core hides individual sessions.
In either case, the other counts stay unknown.

- **Playing** and **Paused** count only states reported by matched
  [Plex sessions](playback-api.md#optional-plex-sessions). A confirmed
  session can have no known Plex state.
- **Attention** counts each sampled session once if the swarm or Usenet
  failure counter is positive or a slow read completed in the last 30
  seconds.
  Request time counts toward that limit. The badge, count and filter
  update together between refreshes. Neither signal proves that the
  player is buffering.

## Comparing sessions

The desktop table alternates row colors. Each mobile card has its own
border. In **All**, confirmed sessions appear first. Unconfirmed sessions
start in a collapsed group showing the session count and how many have
read warnings. Expand the group to see those files. Dashboard keeps the
group open across refreshes and filter changes while you stay on Playback.

Core confirms torrent playback when it receives a matching play event.
By default, Usenet rows are unconfirmed and their titles are hidden.
A fresh Plex match can confirm either source on this screen and supply a
screened title when the original is hidden. An unconfirmed session can
still be playing.

Choose **All**, **Confirmed**, **Unconfirmed** or **Attention** to filter
the list. The summary stays the same and filtering makes no extra request.
**Unconfirmed** and **Attention** show matches directly even when the
group is collapsed. **Attention** can include both kinds of session.

## Session timeline

For **Multiple opens**, one Plex session matches several stable handles
on the same torrent file (`file_playback`). The row can show the viewer,
device, state and progress. Rates and counters cover all opens, including
possible scans. Dashboard omits the reader timeline, first-byte delay
and individual delivery rate. If two Plex sessions match the file,
neither supplies a viewer name.

Expand the row to see [file positions](#reading-each-file) under
**Combined file reads**.
The ruler shows the latest read across all handles, which can come from
a scan. It also shows the file's pump position, verified piece frontier
and available bytes ahead when known. Use **Plex time** for the viewer's
playback position.

When that single Plex session reports **Playing**, the row and
**Combined file reads** in **Details** can show **File coverage**.
Dashboard divides the contiguous bytes available from the end of the
most recent read across all handles (`ahead_bytes`) by the file's recent
average FUSE delivery rate. The estimate cannot tell you how much the
player has buffered or how long the viewer can keep watching. `≥` marks
the 1 GiB scan limit when more file remains. A paused or unknown state
hides the estimate. Without a piece map, the cache lower bound
(`cached_ahead_bytes`) alone cannot supply an estimate.

For other rows, open a file from [Overview](overview.md#featured-sessions)
or expand **Details**. To investigate a stall, choose **Pause updates** and read
the last minute from top to bottom. **Update once** replaces the sample.
Each refresh stands alone, even if the same file stays expanded.

- **Buffering** requires a fresh, matched Plex report. The player can
  report buffering while Core has bytes available. It can also keep
  playing during a slow file read. The order of observations alone
  cannot establish the cause. Short events can fall between Plex polls.
- Compare that report with the most recent **Read offset jump**, completed
  slow reads, the start of the oldest pending file read and the latest
  terminal failure. A jump suggests a seek but cannot establish intent.
  A pending read marked **≥60 s prior** has waited at least a minute.
  Missing times do not rule out an earlier failure or seek.
- **Available ahead** measures contiguous local data at the sample. The
  first-byte delay, failed reads and stalls after seeks describe the
  whole file session. Estimated coverage uses the recent delivery rate.
  Usenet has read timing but no ahead measurement.
- Multiple opens can make a match ambiguous. **Shared history** excludes
  earlier stalls and coverage that Core cannot tie to this play.
  File-level coverage can still appear outside the timeline. The
  player may be unmatched, disabled or stale. Live evidence expires
  after six seconds or when the Plex sample reaches ten seconds.
  Pausing freezes the displayed observation.

For finished torrent plays, see [Reliability](reliability.md). Its
anonymous examples cannot be linked back to an open file.

For a featured file, Dashboard compares the screened title, source,
player label and file size in two complete samples. It also checks
confirmation and the optional viewer label. For multiple opens, the
Plex client and type of match must also agree. Session age and Core uptime
must advance together within one second of rounding. Only the gap
between the previous response and the next request counts toward the
minimum advance. A slow response can contain an earlier observation.

The comparison stays in memory. The address remains `/#playback`.
Hidden titles, ambiguous matches, a gap over six seconds or missing
evidence stop automatic selection. A quick restart with identical labels
and indistinguishable clock readings can still look like the same file.
Choose a row manually if needed.

## Reading each file

Expand a row or card to inspect its diagnostics. Choose **Show all details**
to compare them. In **All**, this also opens the unconfirmed group.
Rows with the same displayed title, source, player label
and file size expand together. **Multiple opens** rows form separate
groups that also compare viewer and client. Details stay open on refresh
only if the number of matching rows stays the same. These fields cannot
uniquely identify a session.

- With [Plex viewers](playback-api.md#optional-plex-viewers) enabled,
  matched rows can show an account or profile name. Torrent download is
  the whole torrent's rate, which can be shared across several files.
  Compare [Live network](live-network.md) for individual file delivery.
- **Player** displays a screened player label when Core supplies one for
  confirmed playback. A matched Plex label takes precedence over an older
  torrent webhook label. **Multiple opens** skips that fallback.
  A label can describe more than one session.
  Dashboard keeps it only in the current sample.
- **Plex** appears on a confirmed torrent or Usenet row when Core supplies
  a match. It can show playback state, client, stream decision, resolution
  and codecs. The time bar needs both a position and a duration. It stays
  at the sampled position until the next refresh.
- **Plex stream** separates reported video, audio and subtitle decisions.
  An overall **Transcode** can mean Plex copied video and converted only
  the audio. **Burned in** means Plex drew subtitles into the video.
  **Speed** compares conversion to real time. At **1.25×** Plex converted
  1.25 seconds of media per second. **Throttled** can mean Plex slowed
  down after getting ahead. Neither value establishes buffering or
  measures file delivery. A dash means Plex supplied no usable value.
  The panel needs [stream data](playback-api.md#plex-stream-decisions).
- **First byte** measures time from opening to first data. A dash means
  unavailable. A measured zero stays visible.
- **Reads** and **Failed reads** show the session counters. For torrents,
  failed reads count swarm failures. A checked read can end in an I/O
  error without changing the swarm verdict. Its terminal failure can
  appear on the timeline even with zero swarm failures. **After seek**
  counts a subset of stalls. **Longest stall** is in milliseconds.
- The ruler runs from byte zero to the file size. A vertical marker
  locates the last read start even when the read spans less than a pixel.
  The percentage gives its byte position in the file. Dots mark the read
  start, live pump cursor and exclusive frontier of verified pieces.
  Hover over the offset labels for exact bytes. Missing positions have
  no dot.
- **Pump position** shows where the pump is fetching. If no pump runs or
  an older Core omits its cursor, the label shows a dash. The saved
  player position never substitutes for the cursor. Gaps can remain
  behind the pump.
- **Available ahead** includes verified pieces, RAM and rolling SSD from
  the end of the last read. The frontier uses verified pieces alone. Core
  checks both up to 1 GiB ahead. Cumulative served bytes include rereads and
  can exceed file size. None of these figures measures viewing time.
- **Cached ahead** gives a lower bound when Core lacks the piece map.
  The ruler shows the longer continuous range starting at the end of
  the read in either RAM or rolling SSD. Core checks each cache separately,
  so adjacent ranges can extend beyond the displayed bound. The frontier
  and estimated coverage stay unknown. A missing bound does not establish
  an empty cache.
- When Core also provides the end of the last read, the ruler separates
  the read itself, consecutive verified pieces and any additional bytes
  available beyond the frontier. Gray means unknown. A seek can leave
  gaps anywhere in the file. Without a read end, the view keeps the dots
  and shows available bytes separately against the 1 GiB scan limit.
- **Avg. delivery** shows the rate of successful file reads over up to
  30 seconds. Expand a row to compare **Delivery** for the latest interval
  with that **Recent average**. A quiet interval can show zero between
  bursts of reads.
- [**Est. coverage**](activity.md#reading-estimated-coverage) divides
  contiguous local bytes ahead by the recent average FUSE delivery rate.
  It can span a quiet interval between bursts. The pump can pass gaps.
  `≥` marks the 1 GiB scan limit when more file remains. A dash means
  there is no reliable estimate. The delivery panel expires when the
  sample exceeds six seconds in age.
- **RAM**, **Disk** and **Fetch** show cumulative bytes delivered through
  each torrent read path. Disk covers warmup windows and rolling SSD.
  Fetch can include engine cache hits. The split appears only when all
  three counts are known.
- Core supplies up to eight slow reads with ages, durations and any seek
  association. The timeline orders recent events oldest first. Separate
  **Recent stalls** lists show older events or the original newest-first
  observations when the combined timeline is unavailable.
- Download speed and peer and seeder counts cover the whole torrent.
  Several rows may share one swarm. The view drops those figures when
  the sample is missing or more than 45 whole seconds old. Sample age
  includes the time spent fetching and reading the response.

## Refresh

The view requests same-origin `GET /api/core` on entry and every two seconds
while visible unless [updates are paused](interface.md#pause-updates).
Pausing keeps warnings and rates fixed even when you change a filter
or expand a row. The timeout is eight seconds. Hiding or leaving cancels
requests and timers. While updating, returning clears old results until
the new check finishes. Errors use fixed messages. No session identifiers are displayed
or used to match rows across checks.

From the repository root, run
`node --test dashboard/web-test/playback*.test.mjs`.
The [polling tests](../../dashboard/web-test/playback.test.mjs) and
[card tests](../../dashboard/web-test/playback-cards.test.mjs) use
synthetic sessions and a simulated clock.
