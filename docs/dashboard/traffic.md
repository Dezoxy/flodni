# Aggregate traffic in the Core summary

Core implements two optional objects in the [summary](core.md) at
`GET /api/dashboard/v1`. Both contain process-wide numbers and can appear
on a control port with authentication disabled. Neither identifies a
reader, file, torrent, article or peer.

A background sampler collects local counters at startup and every two
seconds. HTTP requests only read saved observations. Core omits both
objects before the first sample and when the latest sample is more than
six seconds old. A fresh baseline provides `io` alone. Older builds can
omit both objects entirely.

## Totals and gauges

The counters in `io` accumulate from process startup. A disabled source
can have zero counters. Check [storage status](storage-api.md) for
configuration and readiness.

| Field | What Core counts |
|---|---|
| `torrent_bytes` | Useful torrent payload received before piece verification. |
| `usenet_bytes`, `downloaded_articles` | Decoded, verified NNTP BODY payload bytes and successful article downloads across all lanes. |
| `torrent_delivery_bytes`, `usenet_delivery_bytes` | Bytes returned in successful FUSE replies, including scans and rereads. |
| `ram_bytes`, `disk_bytes`, `fetch_bytes`, `unknown_bytes` | Torrent delivery split by RAM read-ahead, disk (warmup windows and rolling SSD), engine fetch and unattributed bytes. A fetch can hit the engine cache. |
| `usenet_disk_hits`, `usenet_disk_misses` | Playback window lookups with and without usable data. |
| `usenet_ram_hits`, `usenet_ram_misses` | Immediate article cache hits and submissions for transfer. Joining an existing download adds no miss. |
| `usenet_served_bytes` | Bytes returned by Usenet library reads, including partial reads. |
| `usenet_disk_bytes`, `usenet_ram_bytes`, `usenet_network_bytes` | Library bytes attributed to a disk window, article cache or network transfer. |

The Usenet source counts can add up to less than `usenet_served_bytes`.
Shared downloads, encrypted blocks and sources without attribution can
leave bytes unclassified. A failed FUSE operation can discard a partial
library read. Download totals exclude protocol overhead, and cache hits
can deliver the same bytes more than once.

A mixed RAM and rolling SSD reply splits its bytes between the two
delivery counters. [Rolling cache](core.md#playback-cache) saves and
read attempts have separate counters. The route history's warmup write
rate excludes rolling writes.

Two fields are gauges at the latest observation. `connected_sockets`
counts authenticated NNTP connections across both pools, including idle
ones. `active_transfers` counts outstanding BODY requests, including
connection setup.

## Rates and history

Core computes `traffic` from two consecutive samples using actual elapsed
time. A gap over six seconds, a counter reset or an invalid rate interrupts
the series. A fresh pair restores rates. A measured idle interval produces
zero. Rates use whole **bytes per second** and round down independently.

| Field | Meaning |
|---|---|
| `age_ms`, `interval_ms` | Age of the latest sample from 0 to 6000 ms and observation duration from 1 to 6000 ms. |
| `torrent_bps`, `usenet_bps` | Download rates from the respective payload counters. |
| `torrent_delivery_bps`, `usenet_delivery_bps`, `delivery_bps` | FUSE delivery rates by source and combined. |
| `ram_bps`, `disk_bps`, `fetch_bps` | Torrent delivery from RAM, combined disk caches and engine fetches. |

The optional `traffic.disk_routes` object covers only the latest interval.
Core needs rolling cache counters at both observations. It omits the
split if the counters reset or disagree with the combined delivery.

| Field | Bytes per second |
|---|---|
| `warmup_bps` | Successful torrent FUSE delivery from warmup head and tail windows. |
| `rolling_bps` | Successful torrent FUSE delivery from the rolling SSD cache. |
| `rolling_write_bps` | Verified payload saved to the rolling cache after RAM evictions. |

The first two rates can sum to one byte per second less than `disk_bps`
because Core rounds each rate down separately. Saves count cache work
and never increase delivery. Dashboard drops an incomplete or inconsistent
split and keeps the combined rate. Neither history array stores the split.

`history` holds up to 256 rows in memory for up to one hour, oldest first.
Each row has seven integers in this order.

```text
[age_ms, interval_ms, torrent_bps, usenet_bps, delivery_bps, ram_bps, disk_bps]
```

Core normally keeps individual observations for five minutes and combines
older contiguous intervals into roughly one-minute windows. It uses byte
deltas and elapsed time across each window and preserves sampling gaps.
Restarting Core clears the history.

## Route history

Core can also publish `traffic.route_history`. It uses the same sampling
windows as `traffic.history`. Read the two arrays by index. The last row
describes current rates. Older Core versions omit this extension. A null
row marks a gap in attribution. Missing rates must never be treated as
measured zeros.

Each non-null row holds 17 integers. Times are milliseconds. All rates
are whole bytes per second, rounded down separately after combining
byte deltas over the interval.

| Index | Measurement |
|---|---|
| 0, 1 | End age and interval, matching the corresponding history row |
| 2, 3 | Torrent and Usenet delivery to FUSE |
| 4, 5 | Engine fetch and unattributed torrent delivery |
| 6, 7 | RAM cache fills and budget evictions |
| 8 | Warmup head and tail writes |
| 9 | Engine demand reads |
| 10, 11 | Demand bytes verified at read start and demand bytes without a snapshot |
| 12 | Engine read-ahead |
| 13, 14, 15, 16 | Usenet delivery from RAM, disk, network and unknown sources |

Use the RAM and disk delivery values in the seven-field history row
alongside the engine fetch and unattributed values for torrent delivery.
The four Usenet components belong to Usenet delivery alone. Only bytes
returned by successful FUSE replies count toward either total. Shared
article transfers and encrypted reads can leave the Usenet source unknown.

Demand and read-ahead measure work at the engine. A fetched byte can be
cached, served more than once or discarded. A verified byte belongs to a
piece already complete when demand started. An incomplete piece may still
contain some cached bytes. Concurrent transfers and evictions mean that
these observations cannot identify which request caused a download.

The verification snapshot covers at most 256 pieces per demand read.
Busy registry, metadata or engine locks leave demand unobserved.
Missing file mappings also leave demand unobserved. The sampler skips
these observations so a demand read can proceed without waiting for them.
No telemetry lookup opens a file or wakes a torrent.
Read-ahead includes pump reads, gap repairs, prefetches
and the additional bytes after a demand fetch's requested prefix.
Cancelled reads returning no bytes add no demand. Separate SSD warmup
jobs fall outside these demand and read-ahead counters.

RAM fills count published payload. A progressive fill counts only growth
beyond its previous largest published prefix. Budget evictions count the
payload removed under memory pressure. Invalidations, replacements and
idle cleanup do not count as budget evictions. Warmup writes count logical
payload written to the head and tail windows, including rewrites. They
exclude staging copies, filesystem overhead and metadata. Fill and write
rates can include previously downloaded data.
