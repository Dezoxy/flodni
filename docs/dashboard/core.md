# Core summary for Flodni Dashboard

Core serves `GET /api/dashboard/v1` on its control port. The response is a
compact JSON summary with `Cache-Control: no-store`. The handler reads
in-memory counters, the existing swarm snapshot and, for authenticated
readers, open session and buffer state. It never wakes a torrent, probes a
tracker, contacts a provider or reads a media file.

Use a dedicated
[`read` token](../deploy/authentication.md#scoped-tokens-auth_tokens_file)
on the Dashboard server. Send it as a bearer token over a private connection.
The scope also allows other Core reads, including individual sessions and
library data. Keep the token and the Core control port out of the browser.
The viewer login is separate. Core's authentication settings apply to the
summary. If Core authentication is off, anyone who can reach the control
port can read the aggregate data.

## Response

This synthetic excerpt omits storage and [traffic](traffic.md) fields.
It shows an open control port with two open torrents and one session.
Without Core authentication, readers see the session count but no
individual rows.

```json
{
  "version": "dev",
  "uptime_seconds": 7200,
  "swarm": {
    "active": 2,
    "peers": 6,
    "seeders": null,
    "rate_bps": 1048576,
    "age_seconds": 9
  },
  "memory": {
    "used_bytes": 33554432,
    "active_bytes": 16777216,
    "budget_bytes": 268435456,
    "entries": 2
  },
  "open_sessions": 1,
  "sessions_visible": false,
  "sessions": []
}
```

- Core returns the `version` embedded in its binary unchanged. Release
  builds use `vYYYY.M.N`. Dashboard's [projection](projection.md#core)
  also accepts `core-vYYYY.M.N` and removes the `core-` prefix.
- `uptime_seconds` counts whole seconds since Core started.
- [Traffic observations](traffic.md) include aggregate process totals and
  connection gauges in `io`, plus recent rates and history in `traffic`.
  Both fields are optional.
- `swarm` is null until the first sample. Core samples open torrents at
  startup and normally every 15 seconds. `age_seconds` counts whole seconds
  since sampling began. A slow or stopped sampler can leave an older
  snapshot. Refreshing this endpoint never refreshes that sample.
- `active` counts open torrents. `peers` and `seeders` sum connections across
  them. One peer can count on multiple torrents. If any seeder count is
  unknown, the total is null. A sampled empty swarm has zero counts and rate.
- `rate_bps` sums useful download **bytes per second**. Core truncates each
  torrent's last engine rate to whole bytes per second before summing.
- `memory` describes the RAM read-ahead cache. `used_bytes` counts cached
  payload. `active_bytes` counts payload bytes in chunks accessed within
  the last 120 seconds. `budget_bytes` is the effective cache limit and
  `entries` counts chunks.
- [Storage summaries](storage-api.md) cover disk cache and warmup in
  `cache` and local catalog and window state in `usenet`. Core omits
  `cache` when the allocation guard is busy and `usenet` when the catalog
  is busy. An absent section means unavailable. Optional
  `cache.filesystem` reports capacity, free and available space on a
  verified filesystem. Connection counts and downloads cannot establish
  current provider health.
- `open_sessions` counts torrent file sessions and individual open Usenet
  handles. Scans can contribute to both counts.
- `sessions_visible` says whether the authenticated reader can see the
  [playback observations](playback-api.md) in `sessions`. The array holds
  up to 64 rows. It is empty on an open listener. Each visible row can
  include [delivery rates and recent stalls](activity.md).

These measurements can change independently while Core builds the summary.
The response contains no paths, hashes, addresses or session IDs.

## Optional player labels

Only `FLODNI_DASHBOARD_PLAYER_LABELS=1` on Core enables `player_label`.
The default is off. All Core callers with `read` access and all connected
Dashboard viewers can see these names. A player title can identify a room
or person.

Core takes a screened `Player.title` from an authenticated Plex play or
resume webhook that uniquely matches an already open torrent session.
Only a visible, confirmed session can show a label. A stop, a close, a
reopen or a new matching event without a safe title clears it. Core
rechecks the match and live playback before returning a label.

Core stores labels only in RAM. It stops returning a label 30 minutes
after the event even if playback continues. The next session sweep
clears the expired label from memory unless a summary read clears it
first. Webhook labels alone need no extra Plex requests.

## Optional Plex sessions

Set `FLODNI_DASHBOARD_PLEX_SESSIONS=1` on Core and restart to enable
[background Plex observations](playback-api.md#optional-plex-sessions).
Core uses the configured Plex URL and token. Authenticated readers can
see matched playback details and screened titles for torrent and Usenet
rows. Player names still require the separate label setting. Remove the
variable and restart to return to webhook-only operation.

[Viewer names](playback-api.md#optional-plex-viewers) require polling
and a separate opt-in on Core. Review reader access before enabling it.

With polling and control authentication enabled, set
`FLODNI_DASHBOARD_PLEX_ARTWORK=1` on Core and restart to prepare
[Plex artwork](playback-api.md#optional-plex-artwork) for matched files.
The summary can then include a temporary `plex.artwork_key`. The JPEG
uses a separate authenticated request. Artwork is off by default and
independent of viewer names.
