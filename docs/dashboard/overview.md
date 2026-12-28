# Core overview

**Implemented in source.** [Dashboard](interface.md) opens Overview at
`/` or `/#overview`. The [module](../../dashboard/web/overview.mjs) and
[stylesheet](../../dashboard/web/overview.css) load on demand. Follow
[Live network](live-network.md) for traffic, [Playback](playback.md) for
open sessions or [Service health](interface.md#reading-a-failed-check)
to check each configured service.

Overview requests the [Core summary](core.md) through `GET /api/core` on
entry, on manual refresh and every two seconds while visible unless
[updates are paused](interface.md#pause-updates). Changing views or
hiding the tab stops requests. **Reachable** means Dashboard
returned a valid summary. It says nothing about a particular media file.

**Service health** uses the current Core summary. Bridge and Dashboard
show the last check in this tab or **Not checked**. Choose **Check now**
to open Service health and check all three APIs. Overview never polls
Bridge or tests a media file.

## Featured sessions

**Screening Room** highlights the first two visible confirmed torrent
or Usenet sessions in Core's response. Two files with the same title
can both appear. With no eligible sessions the section stays hidden.
The text comes from the same summary as the full **File sessions** list.

- **Now playing** and **Paused** come from a matched Plex session.
  A frozen sample uses **Playing** for the first state.
  **Confirmed** means Core confirmed the session but the Plex state is
  unknown. A progress bar requires both a valid Plex position and duration.
- A file can show its source, playback method, video codec, resolution
  and optional [viewer and device labels](playback-api.md). The device
  label falls back from the Plex player to a torrent webhook label,
  then a recognized Plex client.
- **FUSE** measures successful file reads for this session. A measured
  zero can appear while Plex plays from its buffer. A dash means the
  rate is missing or older than six seconds, including request time.
  This rate expires independently of the torrent download sample.
- A failed read count covers the current file session. **Recent slow read**
  means a slow read completed in the last 30 seconds. Neither observation
  proves that a player buffered.

**Multiple opens** means a single Plex session matches a torrent file
with several open handles. The card keeps Plex state, progress and
permitted labels. It skips the webhook label and artwork and shows
**Combined file reads** in place of a rate. The file list hides first
byte and ahead for these rows. Missing Plex time appears as a dash.

Select a featured file to inspect its
[combined reads or session timeline](playback.md#session-timeline).
If the current sample cannot identify one matching file, select a row
manually in Playback.

With [Plex artwork](playback-api.md#optional-plex-artwork) enabled on Core,
Overview can show a backdrop behind each featured session. Text and
measurements remain available without artwork. A decorative landscape
appears when the picture is absent, hidden or fails to load.
Pausing cancels pending images and keeps displayed artwork available
until the sample changes or you leave. **Update once** can reuse a
matching picture. New pictures wait for automatic updates to resume.
**Hide artwork** removes both pictures and stops image requests on this
page. The choice survives **Refresh view** and switching views. Select
**Show artwork** or reload the page to restore pictures. Hiding them
does not disable Core's background work or restrict other viewers.

## Summary and file sessions

The traffic chart shows the latest measured file delivery, torrent and
Usenet rates. A dash means unavailable. A zero means Core observed no
traffic on that path. Inspecting an earlier chart interval leaves these
current rates unchanged.

Compare open files below the chart. **Open sessions** counts all open
sessions across Core. Alternating rows separate sessions on desktop.
On phones each file has its own card. Follow **Playback** for read
failures, stalls and other diagnostics. Resource usage follows the list.

- **Swarm only** is the fallback for older Core summaries. It shows
  useful torrent payload in decimal bits per second. File delivery and
  Usenet are unavailable. The chart keeps up to five minutes of rate
  observations in this tab. Reloading clears them. The first sample
  appears as a dot until more measurements arrive.
  The swarm age at refresh reflects Core's separate sampling cycle,
  normally 15 seconds. The chart identifies samples by subtracting the
  reported sample age from Core uptime, allowing one second for rounding.
  A slower response cannot create another point. Missing observations and
  a drop in uptime break the line. An age over 45 seconds, including time
  spent waiting for the response, clears the current rate and torrent
  counts. A dash means unavailable.
- **Torrents** counts open torrents and their peer connections. A peer can
  appear on multiple torrents. Core can report an unknown seeder total.
- **RAM buffer** shows cached payload against the budget. Active bytes
  were accessed within 120 seconds. Used includes active bytes.
- **File sessions** can include media scans. Core can confirm a row
  through a playback event or an exact [Plex match](playback-api.md).
  Only displayed rows contribute to the confirmation count. Older or
  restricted summaries can omit details. Torrent sessions and open
  Usenet handles share a limit of 64 rows per response.
- **First byte** measures the delay from opening to receiving data.
  **Plex time** shows reported progress and the duration if available
  for a confirmed session. Otherwise **Byte offset** shows a file
  position. **Ahead** counts contiguous available bytes past the last
  read, up to 1 GiB. Byte counts cannot tell you how long a viewer has
  watched.

## Traffic

With aggregate rates from Core, **Traffic** replaces the swarm-only
chart. Its three lines use decimal bits per second.

- **File delivery** counts successful filesystem replies, including scans
  and rereads. Cached data can keep this line high with no downloads.
- **Torrent** counts useful payload received before verification.
- **Usenet** counts decoded, verified article payload across all lanes.

Choose **5 min** or **1 h** to inspect Core's in-memory history. Older
intervals can cover roughly a minute. Peaks are the highest interval rates
in view. Averages weight each interval by its observed time inside the
range. Gaps contribute neither bytes nor time. Restarting Core clears its
history.

Hover or tap the chart to see rates below the plot. With the chart focused,
the arrow keys move between intervals. Home and End select the oldest and
newest readings. Escape clears the selection. Gaps show **No observation**.

**Idle** means all three reported rates are zero. Rates expire after six
seconds including request time. A stale or missing sample clears the
traffic graph. If the summary includes only process counters, the view
waits for a rate interval. When neither aggregate field has been seen,
the fallback chart shows only the torrent swarm.

Run `node --test dashboard/web-test/overview*.test.mjs` for synthetic checks.
