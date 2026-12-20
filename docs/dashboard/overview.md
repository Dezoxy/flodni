# Core overview

**Implemented in source.** [Dashboard](interface.md) opens Overview at
`/` or `/#overview`. The [module](../../dashboard/web/overview.mjs) and
[stylesheet](../../dashboard/web/overview.css) load on demand. Follow
[Live network](live-network.md) for traffic, [Playback](playback.md) for
open sessions or [Service health](interface.md#reading-a-failed-check)
to check each configured service.

Overview requests the [Core summary](core.md) through `GET /api/core` on
entry, on manual refresh and every two seconds while visible. Changing
views or hiding the tab stops requests. **Reachable** means Dashboard
returned a valid summary. It says nothing about a particular media file.

- **Download speed** converts useful torrent bytes per second to decimal
  bits per second. The chart keeps up to five minutes of rate observations
  in this tab. Reloading clears them. The first sample appears as a dot.
  The swarm age at refresh reflects Core's separate sampling cycle,
  normally 15 seconds. The chart identifies samples by subtracting the
  reported sample age from Core uptime, allowing one second for rounding.
  A slower response cannot create another point. Missing observations and
  a drop in uptime break the line. An age over 45 seconds, including time
  spent waiting for the response, clears the current rate and torrent
  counts. A dash means unavailable.
- **Torrents** counts open torrents and their peer connections. A peer can
  appear on multiple torrents. Core can report an unknown seeder total.
- **RAM buffer** shows cached payload against the budget. The dark segment
  is the portion accessed within 120 seconds. Used includes active bytes.
- **File sessions** can include media scans. Confirmed means Core matched
  a playback event. Only displayed rows contribute to the confirmation
  count. Older or restricted summaries can omit details. Torrent sessions
  and open Usenet handles share a limit of 64 rows per response.
- **First byte** measures the delay from opening to receiving data.
  **Player offset** is a byte position. **Ahead** counts contiguous
  available bytes past the last read, up to 1 GiB. Neither estimates
  elapsed or remaining playback time.

Run `node --test dashboard/web-test/overview.test.mjs` for synthetic checks.
