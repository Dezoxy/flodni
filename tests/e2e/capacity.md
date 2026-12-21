# Compare four viewers during a source interruption

Run `make e2e-capacity` manually with Python 3, Docker and `/dev/fuse`.
Use `make e2e-capacity PAIRS=1` for one smoke pair. Select a local Docker
context before running. Both builds use the current working copies of
Git-tracked files, excluding untracked and ignored files. With both images
already built, skip the build and run the paired workload directly.

```bash
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity --pairs 5
```

Each baseline and outage starts fresh containers and volumes on an
internal Docker network with no published ports or host media. Core has
3 CPUs, 3 GiB of RAM and a 64 MiB read-ahead budget. The seeder has 2 CPUs
and 2 GiB. Four synthetic private torrents serve separate files. The reader
checks every byte of 192 reads of 128 KiB per viewer at a target of 25 Mbps.
When D seeks to 160 MiB, the seeder holds the requested piece. The reader
releases it immediately in the baseline and after two seconds in the outage.
A, B and C must each finish at least two verified reads within the outage.

Standard output is JSON Lines. Each case reports the hold duration and each
viewer's first read, seek, steady p95 and p99 latency, stalls, maximum gap,
throughput and progress during the hold. A stall is a read taking more than
500 ms. The stall count includes the first read (timed from open) and D's
seek. Steady p95 and p99 exclude both. After the reads, the runner samples
Core's process RSS, peak RSS and the sum of its cache buffer gauges. The
reader shares the Core container's limits. Each pair compares healthy
viewers separately against the target of less than a 20% p95 increase. A
zero baseline yields a null ratio. Timing targets are observations. Missing
evidence, wrong bytes, insufficient progress, helper errors and cleanup
failures fail the command. Require a zero exit and a final `complete` event.
This short check cannot establish a capacity limit or sustained memory use.

## Short capacity matrix

Run `make e2e-matrix` on the same local setup for five fresh repeats of
21 cases (105 runs). The matrix targets 8, 25 and 80 Mbps per viewer with
1, 2, 4 and 8 viewers. Each viewer reads a separate file from offset zero
or shares one file with starting offsets spaced 2 MiB apart. One viewer
uses only the separate layout. The largest case writes just over 2 GiB of
synthetic files. Allow additional Docker space for images, state and logs.

Select one case by viewer count, target Mbps and layout. Set `REPEATS=1`
for a smoke run of the selection. With built images, the Python command
runs the same case directly.

```bash
make e2e-matrix MATRIX_CASE=4-25-shared REPEATS=1
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity \
  --matrix --case 4-25-shared --repeats 1
```

Each case starts a fresh stack under the limits above. Viewers open
together and verify 96 sequential reads of 128 KiB each through FUSE.
There is no seek or outage. All viewers finish their first read before
any starts the second. The common window runs from the latest second
read start to the earliest final read completion. Each viewer must start
and finish at least two reads inside it or the case fails with
`insufficient matrix overlap`.

Each JSON Lines case records the repeat, viewer count, layout and target
Mbps. Viewer Mbps includes opening, waiting for the other viewers and
pacing. First read latency includes opening. Steady p95 and p99 exclude
the first read. Individual read timings exclude the barrier and pacing
delays. Stalls include all reads taking more than 500 ms.

The source samples torrent payload bytes queued across peers before it
signals readiness and every 250 ms thereafter.
`source_total_bytes` is the latest cumulative sample since startup and must
be positive. `sampled_source_bytes` is the delta across the reader command,
which can be zero after prefetch. `sampled_source_mbps` uses that delta
and `source_sample_seconds`, including command overhead and one extra
sampling interval at the end. Samples can lag. Queued bytes can include
buffered or repeated data. Only the reader verifies delivered bytes.

Alongside the RSS and buffer measurements, `core` records a snapshot after
the reader exits. Counters start with the fresh daemon. They cover demand
calls, retries, successful fetch sharing, cache evictions, discarded fills
and completed waits for data slots and wake admission, including total
wait seconds per resource. `deduplicated_fetches` counts waiting readers
served by a shared fill. `demand_retries` counts actual follow-up calls.
Neither identifies duplicate retry ranges. Read-ahead bytes, outstanding
demand and current waiters can change after the snapshot. Require a zero
exit and a final `complete` event. This short matrix cannot establish safe
sustained load or memory use after an idle period.
