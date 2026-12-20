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

- **Player** appears only when a compatible Core has player labels enabled
  and supplies a safe label for a visible, confirmed torrent session.
  A label can describe more than one session. Dashboard keeps it only in
  the current sample and never looks up the device.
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
`node --test dashboard/web-test/playback.test.mjs`.
The [tests](../../dashboard/web-test/playback.test.mjs) use synthetic
sessions and a simulated clock.
