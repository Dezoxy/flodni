# Torrent engine

[Documentation](../README.md)

## Engine stall gaps

Two gaps in the vendored engine could leave a reader waiting. Both are
implemented and tested with stand-ins; neither was shown to remove a stall on
a real swarm in this repository's end-to-end test, which no longer stalls at
the places they were first seen (the stale cache priorities, now dropped).

- **An idle peer is not woken by an order-only change (always on).** The
  engine asks its peers to update their requests when a priority change alters
  the set of pieces it wants, but not when the change only reorders them. A
  peer with nothing in flight then sits idle until the next chunk, keepalive
  or announce. The cache that sets the priorities (`torrstor`) now asks every
  peer of the torrent to update its requests after a priority change it
  makes, through the engine's existing public `AllowDataUpload` (Flodni never
  disallows uploads, which a test pins by scanning the source for
  `DisallowDataUpload`; so its only effect is that update). The engine itself
  is not changed. The engine package pins both halves in `peer_wake_test.go`:
  an order-only change wakes no peer, and `AllowDataUpload` wakes every one.
  The wake fires only when a priority differs from what the cache set before
  (a repeated identical set wakes nobody), and wakes within 20 ms of each
  other are merged into one, run after the last of them. It wakes every peer,
  including choked ones the engine's own wake would skip; the cost on a large
  public swarm is not measured. It is a fix and has no switch.
- **`redial_dropped_peer`** in `config.json` (default `false`, read when a
  peer drops). The engine does not keep a dropped peer to redial, and floors a
  tracker's announce interval at one minute, so a private torrent whose only
  peer drops waits up to a minute to hear of it again. With the switch on, when
  a connection that this torrent dialed from its own tracker drops, and
  3 s later the torrent is private, still missing data and has no connected
  peer, that address is added back to the same torrent once. Nothing else is
  involved: no DHT, no PEX, no public tracker, no address from anywhere but
  the dropped connection; connections from any other source (DHT, PEX,
  incoming, hole-punch, direct) are never redialed, nor is a torrent that
  is not private. A torrent is redialed at most once a minute, so a seeder that
  drops again at once is not called in a loop (the engine's own dial limits
  still apply). The 3 s and the 1 minute are constants. The series
  `flodni_engine_peer_redials_total` counts the redials. The privacy cases are
  pinned in `internal/gostorm/torr/redial_test.go`. Not covered: an incoming
  connection that drops (its remote port is not a listening one), a peer
  restored from the stored torrent record when a closed torrent wakes (the
  engine tags those as direct, so the redial skips them, and the main
  single-seeder case after a wake is therefore not covered), and two peers
  dropping together (one address is redialed, not both). A redial the torrent
  did not take (an address it already knows) is not counted.
- **Re-announce after the tracker's `min interval`** (engine; no switch).
  The engine now keeps the `min interval` an HTTP tracker sends with its
  announce interval (a UDP tracker sends none). The engine method
  `AnnounceWhenDue` lets a torrent whose swarm is starved announce again
  after that `min interval`, and only if the tracker sent one that is shorter
  than its interval. It is for private torrents, whose regular announce
  cannot be shortened (a tracker's `min interval`, the unofficial key most
  trackers send, is the least a client must wait; its regular interval is
  longer): with no `min interval`, or with a UDP tracker, it sends nothing
  and returns 0. The regular announce loop and the
  forced announce share one per-tracker record, so neither starts while the
  other is in flight, the regular loop waits its normal interval from the
  forced announce's end, and at most one forced announce goes out between two
  regular ones. A forced announce follows only a successful regular one; if it
  fails, the regular loop's next announce moves to the later of its previous
  due time and one min interval after the failure (never a full interval from
  it, never sooner than the min interval). A malformed `min interval` is
  ignored and the announce proceeds. A private torrent reaches only the
  trackers it carries: no DHT, PEX or added tracker. Implemented and tested
  with a fake tracker in
  `internal/anacrolix-torrent/forced_announce_test.go`. The daemon calls it for
  a starved private torrent (see
  ["Starved-torrent re-announce"](trackers.md#starved-torrent-re-announce)).
- **`engine_refill_v2`** in `config.json` (default `false`, read once at
  start: a change needs a restart). Four request-refill changes adapted from
  upstream, none of them measured on a real swarm yet, so they are opt-in:
  a refill sorts at most the larger of two pieces and four queues of
  candidate chunks instead of the whole readahead window; a peer whose
  requests another peer holds may be robbed of them when it has delivered
  nothing for 2 s while expecting chunks (the steal grace still applies);
  a peer's queue is topped up when it falls to half of its target instead of
  at empty, paused for 5 s after the peer rejects a request it held; and the
  request-update timer, which is compiled out today, would use a timer that
  releases its function when stopped. The queue target is whatever the
  engine's adaptive pipeline (or Gradient2) says, so the half-queue point and
  the candidate cap follow it. With the switch off none of this code is
  reached: the refill decisions are the ones the engine made before. To A/B
  it on one swarm, run a period with it off and a period with it on, same
  library and viewers, and compare `flodni_read_stalls_total`,
  `flodni_session_first_byte_seconds`, `flodni_readahead_refetched_bytes_total`
  and the sessions' `stalls` and
  `max_stall_ms`. The
  decisions are pinned in `internal/anacrolix-torrent/refill_flagoff_test.go`
  (switch off) and `refill_v2_test.go` (switch on).
- **`engine_cold_boost`** in `config.json` (default `false`, read once at
  start: a change needs a restart). When a player starts reading a file, that
  is the primary handle's first read past the header region (the SSD head
  window), the torrent's per-connection limit is raised from the configured
  value to 35 if it is below 35 (the default is 25), until 1 MiB of useful
  data has arrived or 30 s have passed. Then the configured limit is restored
  exactly once, also when the torrent closes during the boost. Library scans,
  warm on add, probe handles, header reads and tail probes never start it,
  and a later seek on the same handle does not start it again. The end is
  checked on the once-a-second stats tick, so the boost ends within a second
  of either condition. It helps a swarm with more peers than the limit, where
  a cold start waits for one of them to unchoke the torrent; it does little
  for a small private swarm that has fewer peers than the limit anyway. A
  limit of 35 or more is left alone. It adds no peer source: discovery is
  unchanged, so a private torrent stays private. To A/B it, run a period with
  it off and a period with it on, same library and viewers, and compare
  `flodni_session_first_byte_seconds` and `flodni_read_stalls_total`. With the
  switch off the code is not reached. Pinned in
  `internal/gostorm/torr/coldboost_test.go` (the engine side) and
  `internal/daemon/coldboost_handle_test.go` (when it starts).

## Engine settings: what applies live

The engine's `POST /settings` accepts `action: set` or `def` for defaults.
[Dashboard Settings](../dashboard/administration.md) uses `set` for the
editable fields. The engine stores the settings, then applies changes
according to how it reads each field.

| Applied | Fields |
| --- | --- |
| **In place**: stored, no torrent is dropped, the torrent client stays | `CacheSize`, `ReaderReadAHead`, `PreloadCache`, `UseDisk`, `TorrentsSavePath`, `RemoveCacheOnDrop`, `RetrackersMode`, `TorrentDisconnectTimeout`, `ResponsiveMode`, `AdaptiveShield`, and the fields the engine does not read after start (`BlockListURL`, `SslPort`, `SslCert`, `SslKey`, `ShowFSActiveTorr`, `StoreSettingsInJson`) |
| **Restarts the engine**: drops every active torrent, then builds a new client | `ForceEncrypt`, `EnableDebug`, `EnableIPv6`, `DisableTCP`, `DisableUTP`, `DisableUPNP`, `DisableDHT`, `DisablePEX`, `DisableUpload`, `DownloadRateLimit`, `UploadRateLimit`, `ConnectionsLimit`, `AggressivePeerManagement`, `PeersListenPort` |

A request that changes only in-place fields never touches the client. One that changes
any restart field rebuilds, as every settings save used to.

**Torrents that are already loaded.** A `CacheSize` change does **not** resize the cache
of a torrent that is already loaded. It applies to torrents loaded after the change: a
torrent keeps the cache it was opened with until it is closed (idle expiry or a drop)
and loaded again. Its read-ahead is derived from that size, so it cannot outgrow it. A
`ReaderReadAHead` change applies to loaded torrents too, on their next read-ahead
update (about a second): it is a percentage of the cache they have, and no cache is
resized. `RetrackersMode` applies to torrents added afterwards. `ResponsiveMode` is latched
when a stream opens, so it applies to readers opened after the change.
A preload is a share of the cache the torrent has. `UseDisk` and
`TorrentsSavePath` do not move the warmup directory, which is fixed at start.

**Download speed.** The engine's torrent status reports `download_speed` as
the rate of useful data (what the torrent kept) and `download_speed_raw` as the
wire rate, which also counts protocol overhead, duplicates and waste. Both
are sampled once a second.

**Refusal under playback.** A change that would restart the engine while the daemon
counts a confirmed playing session (a media-server webhook confirmed it, no stop, and
a handle on the file is open) answers `409` and stores nothing:

```json
{"error": "settings change needs an engine restart (DisableDHT, PeersListenPort) and 1 playing session(s) would be interrupted; resend with force to restart anyway",
 "fields": ["DisableDHT", "PeersListenPort"], "sessions": 1}
```

Add `"force": true` to the request to restart anyway. Playback does not
block changes to in-place fields. Dashboard asks for confirmation before
applying a change that restarts the engine or retrying after a 409.
It sends `force` only after you confirm.
