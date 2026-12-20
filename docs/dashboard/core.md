# Core summary for Flodni Dashboard

Core serves `GET /api/dashboard/v1` on its control port. The response is a
compact JSON summary with `Cache-Control: no-store`. The handler reads
in-memory counters, the existing swarm snapshot and, for authenticated
readers, open session and buffer state. It never wakes a torrent, probes a
tracker, contacts a provider or reads a media file.

Use a dedicated [`read` token](../../README.md#scoped-tokens-auth_tokens_file)
on the Dashboard server. Send it as a bearer token over a private connection.
The scope also allows other Core reads, including individual sessions and
library data. Keep the token and the Core control port out of the browser.
The viewer login is separate. Core's existing authentication settings apply
to the new route, including unauthenticated access if Core auth is off.

## Response

This synthetic example shows an open control port with two open torrents
and one session. Only the aggregate count is visible without authentication.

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

- `version` is the Core build version. Uptime counts whole seconds since
  process startup.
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
- `open_sessions` counts open entries in the session registry. It does not
  indicate how many players have confirmed playback.
- `sessions_visible` says whether the authenticated reader can see the
  [playback observations](playback-api.md) in `sessions`. The array holds
  up to 64 rows. It is empty on an open listener.

These measurements can change independently while Core builds the summary.
The response contains no paths, hashes, addresses or session IDs.
