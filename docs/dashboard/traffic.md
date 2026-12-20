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
| `ram_bytes`, `disk_bytes`, `fetch_bytes`, `unknown_bytes` | Torrent delivery split by RAM read-ahead, warmup head and tail windows, engine fetch and unattributed bytes. A fetch can hit the engine cache. |
| `usenet_disk_hits`, `usenet_disk_misses` | Playback window lookups with and without usable data. |
| `usenet_ram_hits`, `usenet_ram_misses` | Immediate article cache hits and submissions for transfer. Joining an existing download adds no miss. |
| `usenet_served_bytes` | Bytes returned by Usenet library reads, including partial reads. |
| `usenet_disk_bytes`, `usenet_ram_bytes`, `usenet_network_bytes` | Library bytes attributed to a disk window, article cache or network transfer. |

The Usenet source counts can add up to less than `usenet_served_bytes`.
Shared downloads, encrypted blocks and sources without attribution can
leave bytes unclassified. A failed FUSE operation can discard a partial
library read. Download totals exclude protocol overhead, and cache hits
can deliver the same bytes more than once.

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
| `ram_bps`, `disk_bps`, `fetch_bps` | Torrent delivery rates from the three known answering paths. |

`history` holds up to 256 rows in memory for up to one hour, oldest first.
Each row has seven integers in this order.

```text
[age_ms, interval_ms, torrent_bps, usenet_bps, delivery_bps, ram_bps, disk_bps]
```

Core normally keeps individual observations for five minutes and combines
older contiguous intervals into roughly one-minute windows. It uses byte
deltas and elapsed time across each window and preserves sampling gaps.
Restarting Core clears the history.
