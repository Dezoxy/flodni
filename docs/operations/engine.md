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
- **`redial_dropped_peer`** in `config.json` (default `false`). When a
  peer drops, Core can offer its address back to the same torrent before
  the next tracker announce. Only an outgoing connection to an address
  supplied by that torrent's own tracker qualifies. No DHT, PEX or
  public tracker fallback is involved. Incoming, hole-punch and direct
  connections are excluded, including stored peers restored as direct
  connections when a torrent wakes.

  About 3 s after the drop, Core checks that the switch is still on and
  the torrent is open, known private, missing data and has no connected
  peers. This first attempt needs no playback confirmation. If the engine
  accepts the address, Core can offer it once more about 2.5 s later
  (roughly 5.5 s after the drop). Core repeats the checks and skips the
  retry if a connection is in progress or a peer is queued.

  The retry requires active confirmed playback and a waiting foreground
  read on the same file. Waiting on an existing fill counts. A detached
  fill alone does not. Core binds a play or resume to the resolved source
  of an already open handle or validates an early webhook at handoff.
  Neither a restored playback flag nor confirmation of an unresolved
  source suffices. A reopen can reuse confirmation only while Core
  retains the same source generation. Replacement invalidates it.

  Core admits up to 16 concurrent sequences, with one address per info
  hash. The first submission starts a limit of one sequence per minute
  per hash, even if the engine refuses it or the torrent closes and
  reopens in the same process. The engine's dial limits still apply.
  `flodni_engine_peer_redials_total` counts each accepted addition.
  Acceptance guarantees neither a connection nor delivery. See the
  [privacy tests](../../internal/gostorm/torr/redial_test.go) and
  [test guide](../../tests/e2e/capacity.md#source-withdrawal-and-reconnect).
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

## Shared piece cache budget

Set `piece_cache_budget_mib` to a positive whole number of MiB in Core's
`config.json`. Omit it or set it to `0` (the default) to disable it.
This setting is available only in `config.json`. Changes require a Core
restart and leave each torrent's `CacheSize` unchanged.

Every 500 ms, Core estimates the total buffer capacity for complete and
partial pieces and spare buffers across all open torrents. At or above
the target, Core releases only spare buffers and measures again. If the
remaining capacity still meets or exceeds the target, Core reports
pressure and limits background work.

- Warm on add and catch-up pause at the next check. They resume after
  two polls 5 s apart find both playback and pressure clear.
- Next-episode warming waits for the first 5 s poll that finds pressure
  clear. It can resume during playback.
- Core skips optional next-chunk predictions and defers new
  [gap repairs](../playback/read-ahead.md#read-ahead-cache) during startup
  without an SSD cache and beyond the near range during streaming. Demand
  reads and forward pumping continue. During streaming the current and
  next two chunks remain eligible when a spare slot is available. Pressure
  alone does not discard an admitted fill.

The target is soft. Core keeps downloaded pieces even when they alone
exceed it. A low target can hold up warming indefinitely. The separate
`read_ahead_budget_mb` controls the pump's chunk cache. `GOMEMLIMIT`
applies to the wider Go runtime, which already includes piece buffers.
See the [memory metrics](metrics.md) for how to compare the budget,
pressure and trimmed bytes with process memory.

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
