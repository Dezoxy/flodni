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
