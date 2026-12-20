# Playback

**Implemented in source.** Open `/#playback` in the
[Dashboard](interface.md). The
[Playback module](../../dashboard/web/playback.mjs) displays observations
from Core's open torrent sessions and Usenet file handles.
No media reads, device lookups or provider requests are needed.

## Reading the sample

**Open sessions** counts registry entries, including media scans. Multiple
handles can share a torrent session. Core marks torrent playback confirmed
when it receives a matching play event. By default each open Usenet
handle has its own unconfirmed row with a hidden title. With optional
[Plex sessions](playback-api.md#optional-plex-sessions), a fresh match
can confirm either source on this screen and supply a screened title
when the original is hidden. An unconfirmed session can still be playing.
The API does not provide a distinct viewer or device count.

Core returns up to 64 rows. Confirmed and unconfirmed counts apply to
those rows. The sample can change between checks. Filtering changes the
list without changing the counts or making another request. Older Core
versions may return only the total. If authentication is off, Core hides
individual sessions. In either case the two confirmation counts stay
unknown.

## Reading each file

- **Player** displays a screened player label when Core supplies one for
  confirmed playback. A matched Plex label takes precedence over an older
  torrent webhook label. A label can describe more than one session.
  Dashboard keeps it only in the current sample.
- **Plex** appears on a confirmed torrent or Usenet row when Core supplies
  a match. It can show playback state, client, stream decision, resolution
  and codecs. The time bar needs both a position and a duration. It stays
  at the sampled position until the next refresh.
- **First byte** measures time from opening to first data. A dash means
  unavailable. A measured zero stays visible.
- **Reads** and **Failed reads** show the session counters. **After seek**
  counts a subset of stalls. **Longest stall** is in milliseconds.
- The ruler runs from byte zero to the file size. Its three dots locate
  the start of the last data read, the player position followed by the
  pump and the exclusive frontier of verified pieces. Hover over the
  offset labels for exact bytes. Missing positions have no dot.
- **Available ahead** includes verified pieces and RAM from the end of
  the last read. The frontier uses verified pieces alone. Core checks
  both up to 1 GiB ahead. Cumulative served bytes include rereads and
  can exceed file size. None of these figures measures viewing time.
- When Core also provides the end of the last read, the ruler separates
  the read itself, consecutive verified pieces and any additional bytes
  available beyond the frontier. Gray means unknown. A seek can leave
  gaps anywhere in the file. Without a read end, the view keeps the dots
  and shows available bytes separately against the 1 GiB scan limit.
- **Delivery** shows the last measured rate of successful file reads.
  **Recent average** covers up to 30 seconds. **Est. coverage** divides
  available bytes by that average when both rates are positive. Bursty
  reads can make this differ from how long a player can keep playing.
  The panel expires when the sample exceeds six seconds in age.
- **RAM**, **Disk** and **Fetch** show cumulative bytes delivered through
  each torrent read path. Disk covers warm head and tail windows. Fetch
  can include engine cache hits. The split appears only when all three
  counts are known.
- **Recent stalls** lists up to eight slow reads, newest first. Each shows
  its age at refresh, duration and any seek association. A slow read alone
  cannot establish a playback pause.
- Download speed and peer and seeder counts cover the whole torrent.
  Several rows may share one swarm. The view drops those figures when
  the sample is missing or more than 45 whole seconds old. Sample age
  includes the time spent fetching and reading the response.

## Refresh

The view requests same-origin `GET /api/core` on entry and every two seconds
while visible. The timeout is eight seconds. Hiding or leaving cancels
requests and timers. Returning clears old results until the new check
finishes. Errors use fixed messages. No session identifiers are displayed
or used to match rows across checks.

From the repository root, run
`node --test dashboard/web-test/playback*.test.mjs`.
The [polling tests](../../dashboard/web-test/playback.test.mjs) and
[card tests](../../dashboard/web-test/playback-cards.test.mjs) use
synthetic sessions and a simulated clock.
