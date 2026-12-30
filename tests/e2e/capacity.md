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

## Two viewers seeking apart

Use the local Core and seeder images from the short capacity matrix,
built from the revision under test. The reader runs inside Core and is
copied from the seeder image. Run one pair for a smoke check or omit
`--repeats` for five pairs.

```bash
python3 -B tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity \
  --shared-seek --repeats 1
```

Each phase gets a fresh isolated stack with one private torrent. A and B
open distinct handles to the same pinned file. Both finish a first read
before either continues. They start at 0 and 2 MiB respectively, read
6 MiB each, then seek on their existing handles to 160 and 48 MiB and
read another 18 MiB each. Each viewer targets 25 Mbps. Every 128 KiB
read must match the deterministic fixture. Both viewers must finish at
least two further reads between the later seek completion and the earlier
final read completion.

The scan phase adds a simulated subtitle extractor after both seeks.
It opens the same file four more times, at 80, 112, 144 and 192 MiB.
Each handle reads 4 MiB at full speed with the same byte checks, then
closes. The scanner pauses 250 ms between sections. Its first through
last reads must fit inside the common post-seek interval, with at least
two complete reads per viewer during this span, including the pauses.
This simulates forward scans and reopens without parsing subtitles.
No play webhook or media server is involved.

Both phases poll Core's open session on loopback 48 times after both
verified seeks. Each request starts at least 67 ms after the preceding
request started. A slow response delays the next poll. Polls run
independently of the scanner and its pauses. The entire interval from
the first request through the final response must fit inside the common
post-seek interval. This takes at least 3.149 seconds. In the scan phase,
at least one entire request and response must also fit between the first
scanner read's start and the last scanner read's end, including pauses.
That snapshot can describe any region of the file.

Each snapshot describes the file's last read. `shared.known` counts usable
`ahead_bytes` observations before EOF. `shared.empty` counts zeros among
them. The four entries in `shared.regions` partition the 48 samples by the
half-open byte range from `last_read_offset` to `last_read_end`.

- `A` and `B` count positive-length reads wholly within [160, 178) MiB
  and [48, 66) MiB respectively.
- `scanner` counts reads wholly within one of the four scanned sections
  during the scan phase.
- `other` includes reads crossing a boundary or outside these regions.

Each region reports `samples`, `known` and `empty`. Missing coverage
equals `samples - known` and never counts as zero bytes. Both seek regions
must have at least one known sample per phase or the comparison fails.
Each viewer's `shared.seek_empty_fraction` is the fraction of known
samples in its seek region with zero bytes ready ahead. Both fractions
use the full sampling run, including polls outside the scanner's read
interval. A positive `seek_empty_fraction_delta` means more frequent sampled
gaps in the run with the scan. Compare the denominators as well as the
fractions.

This proxy measures coverage by position on one shared file. Kernel
read-ahead can extend beyond application requests and polls may observe
the same read repeatedly. The counts cannot identify a handle, establish
independent gap events or prove a viewer stalled. File-wide
`core.pump_behind_stalls` counts served reads over one second classified
as pump behind.

In the JSON Lines report, each viewer's `shared` fields include the seek
destination, overlap counts, longest wait, slow reads over 100 ms and
stalls per observed hour. As in the matrix, a stall takes over 500 ms.
These counts and the longest wait include the initial open and the seek.
Steady p95, p99 and `deadline_misses` exclude both. A miss means the read
itself exceeded the 25 Mbps block interval, about 42 ms. This measures
delivery against the requested pace. It cannot prove a cache gap.
Throughput and the stall rate use elapsed time from open to final read,
including pacing and the first-read barrier. Rates extrapolated from a
few seconds of synthetic playback are sensitive to individual delays.

The runner pins both image IDs and alternates phase order across repeats.
Each comparison reports scan minus baseline for each viewer. A positive
wait delta means a longer wait. A negative throughput delta means slower
delivery. Require exit zero and a final `complete` event after cleanup.
These measurements set no performance policy or threshold.

## Background polling

With the two local images from `make e2e-matrix` built from this revision,
run five paired repeats (ten fresh stacks). Append `--repeats 1` for one
smoke pair.

```bash
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity --poll
```

Each repeat runs the `4-25-separate` matrix workload twice. The `baseline`
phase has no background polling. In the `polling` phase only the reader gets
`CAPACITY_POLL=1`. It requests Core's local `/api/dashboard/v1` and
`/metrics/prometheus` twice each while all four viewers are active. Both
phases retain the usual post-read measurements.

The polling case adds a `poll` object. It records two request `pairs` and
four `open_sessions`. The time from the first pair finishing to the second
starting (`gap_ms`) must be at least 2,000 ms. Each viewer must start and
finish at least two verified reads strictly inside that gap. `min_reads`
records the lowest count among the four viewers. `dashboard_bytes` and
`prometheus_bytes` total response bytes per endpoint across both pairs.
The report omits response bodies.

The comparison reports each viewer's steady read p95 in milliseconds
(`baseline_ms` and `poll_ms`) and their ratio (`p95_ratio`, null for a
zero baseline). These timings have no pass threshold. Missing evidence
or a failed request stops the run. This profile exercises local Core
HTTP requests only. It runs no dashboard UI, media server or cache
warm-up job.

## Mixed four-viewer workload

Run `make e2e-mixed` for five repeats of three cases (15 fresh stacks).
This target uses `--mixed`, which enables Core's existing
`redial_dropped_peer` switch in all three disposable configurations.
The switch stays off by default in Core. The ordinary pair and matrix
workloads keep their original settings.

Use `make e2e-mixed REPEATS=1` for a smoke run. With both images already
built, run one repeat directly. The second command runs the same cases
as a separate diagnostic with the switch left at its default.

```bash
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity \
  --mixed --repeats 1
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity \
  --mixed-default --repeats 1
```

All three cases use the four-viewer limits, read count, block size and
25 Mbps pacing above. First the reader opens A, verifies the first
128 KiB and immediately reopens A to check that block again. `cold_ms`
and `reopen_ms` cover each open through the first read. A fresh stack and
a quick reopen do not guarantee a cache miss followed by a cache hit.

During the timed workload a separate reader verifies the first 1 MiB
of A while all four viewers are active. `scan_bytes` must be 1,048,576.
B starts at 80 MiB to simulate a resume. After 48 reads, D seeks to the
last 128 KiB containing generated Matroska Cues, verifies the bytes and
resumes at 160 MiB. The reader measures the tail read as `seek_ms`,
excluding the wait for source withdrawal before that read. A cached
tail that completes before release fails the case. The test checks
bytes and timing. It does not decode media.

- `mixed-baseline` releases the requested tail data immediately.
- `mixed-slow` delays delivery for two seconds on a live connection.
- `mixed-cut` withdraws D's torrent from its only seeder before the tail
  read. After the two-second hold, the seeder restores the torrent.

In both interruptions, D's tail read must span the hold. A, B and C
must each complete at least two verified reads inside it. Each case
requires the seeder's hold, resume and delivery markers, a verified
tail and all subsequent reads. The runner allows two seconds for the
seeder's delivery marker after the reader exits.

Each event identifies the `mixed` or `mixed-default` profile. The
environment records `redial_dropped_peer`. Each completed case reports
`core.peer_redials` from `flodni_engine_peer_redials_total`. This counter
records how many peer addresses Core accepted back into private torrents
since startup. It covers the whole fresh daemon and cannot identify the
connection that delivered D's bytes. The `mixed` profile requires at
least one redial in `mixed-cut`. The `mixed-default` diagnostic requires
zero in every case. Both profiles require the same verified reads.

In the first local synthetic run with redial off, D's first tail read
failed in `mixed-cut` with `viewer D: read 49: read error`. A separate
run with redial enabled recovered the seek in about 3.02 seconds. These
observations establish neither the cause of the failure nor a recovery
deadline. They do not predict behavior on a deployment. A read failure
still exits nonzero and leaves the repeat incomplete in either profile.

Each case also includes the memory and Core measurements from the matrix.
Only the matrix workloads sample the source rate. Each complete repeat
compares A, B and C separately against that repeat's mixed baseline for
both interruptions. Require a zero exit and a final `complete` event.

## Source withdrawal and reconnect

Use the local Docker and FUSE setup above. Build distinct Core and
seeder images for the same Linux architecture from a committed checkout
that includes the test. Run the same `mixed-cut` workload with two
different holds to compare recovery.

```bash
set -eo pipefail
git archive HEAD | docker build -f docker/Dockerfile -t flodni:capacity -
git archive HEAD | docker build -f docker/Dockerfile --target e2e-seeder -t flodni-e2e-seeder:capacity -
python3 -B tests/e2e/reconnect.py flodni:capacity flodni-e2e-seeder:capacity \
  --hold-ms 2000 --playback confirmed --redial on
python3 -B tests/e2e/reconnect.py flodni:capacity flodni-e2e-seeder:capacity \
  --hold-ms 4000 --playback confirmed --redial on
```

Choose `--playback confirmed` or `--playback unconfirmed` independently
of `--redial on` or `--redial off`. Redial changes only the disposable
Core's `redial_dropped_peer` setting. Use `--repeats 3` for three fresh
runs of a case. The default is one. The existing `--mixed` and
`--mixed-default` profiles still use two seconds.

After each viewer finishes 48 reads, the reader checks that D has an
active, unconfirmed session. The confirmed case sends a synthetic play
webhook for D and requires that same session to become confirmed before
the seeder withdraws D's torrent. The unconfirmed case sends no webhook.
D's tail read must span the hold, all bytes must match and A, B and C
must each complete at least two verified reads during the hold.

Read the JSON Lines output for each repeat. A successful `case` reports
verified bytes, D's `seek_ms`, the reader's monotonic `hold_ms`, and the
other viewers' `during_hold` counts and stalls. After a read failure the
runner still tries to collect the following evidence before cleanup.

- `delta` counts FUSE read timeouts, accepted peer redials and matched and
  unmatched webhooks across Core. A pass requires zero timeouts, no
  unmatched webhooks and exactly one match for confirmed playback or
  none for unconfirmed. Redial on requires at least one accepted peer
  address and off requires zero. Acceptance alone cannot prove that D
  reconnected or received data.
- `markers` reports which steps the reader and seeder reached.
  `held_to_release_ms` and `held_to_resume_ms` use the marker files' wall
  clock timestamps. They show when the reader released the hold and when
  the seeder restored the torrent relative to the withdrawal marker.
  The peer can drop before the seeder writes `source.held`.
  `seek_to_resume_ms` measures from `viewer.seek` to `source.resumed`,
  a conservative upper bound that includes time spent closing the peer.

Both requested holds are minimums. Check the actual times in each row.
For the 2000 ms case, if `hold_ms`, `held_to_resume_ms` or
`seek_to_resume_ms` reaches the 3000 ms redial delay, the runner reports
an inconclusive `short_hold_overrun` and exits nonzero.

Require exit zero and a final `summary` covering all repeats. A `failed`
event stops the run and returns nonzero, even for an expected read error.

With [peer redial](../../docs/operations/engine.md#engine-stall-gaps)
enabled, a four-second hold can outlast the first attempt at 3 s.
Compare confirmed and unconfirmed runs with the same hold. Only the
confirmed case can qualify for the extra attempt around 5.5 s after
the drop. The test requires at least one accepted addition with redial
on. Passing alone cannot establish that the retry ran or caused recovery.

## Overload matrix

Run `make e2e-overload` for five fresh repeats of 12 cases (60 stacks).
The separate and shared layouts each run 16 and 32 viewers at 8, 25 and
80 Mbps per viewer. These runs use the short matrix's 96 reads, overlap
check and timing rules. To bound scratch space, each file is 32 MiB plus
12,345 bytes and shared starting offsets are spaced 512 KiB apart. The
largest case writes just over 1 GiB of synthetic files. The smaller files
and closer offsets change cache sharing and how soon read-ahead reaches
EOF. Compare results within this profile.

```bash
make e2e-overload MATRIX_CASE=16-25-separate REPEATS=1
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity \
  --overload --case 16-25-separate --repeats 1
```

This profile requires cgroup v2 with memory and swap accounting. Alongside
the matrix results, `cgroups` records current and peak memory, current swap
and OOM and OOM-kill counts for both containers. Core's cgroup includes the
reader while it runs. The peak covers container lifetime. Current samples
follow the reader's exit and can miss pressure during a read.

On a reader error, the runner collects Core counters and memory evidence
while both services are alive. A `failed` event identifies the repeat,
workload and fixed error. Only a zero-byte, non-EOF read error with complete
evidence, no OOMs and successful cleanup allows the remaining cases to run.
The command still exits nonzero and omits `complete`. Wrong bytes, short
reads, unexpected read status, close failures, OOMs, incomplete evidence
and infrastructure errors stop the run.

If a service dies before the runner can collect counters, the overload
runner checks Docker's `OOMKilled` flag before cleanup. A confirmed OOM
adds the affected role (`core` or `source`) to the fatal diagnostic.
An inconclusive inspection leaves the original failure in place. Cleanup
must succeed even when a case fails.

## Memory pressure

Use the overload setup above with local Core and seeder images built
from this revision. The test needs cgroup v2 CPU and memory accounting.
Run one repeat (the default) or add `--repeats 3` for three repeats.
The second repeat reverses the order shown below.

```bash
python3 -B tests/e2e/pressure.py flodni:capacity flodni-e2e-seeder:capacity
```

Each repeat runs five fresh stacks with 16 synthetic readers targeting
25 Mbps each. Every reader verifies 96 reads of 128 KiB through FUSE.
The read-ahead budget stays at 64 MiB. Only the test Core varies its Go
target. The reader runs with `GOMEMLIMIT=off` in every case.

| Files | `pump_on_open` | Core `GOMEMLIMIT` |
| --- | --- | --- |
| Shared | Off | `off` |
| Separate | Off | `off` |
| Separate | On | `off` |
| Separate | Off | `1500MiB` |
| Separate | On | `1500MiB` |

Add `--piece-budget` to test a fixed 128 MiB soft budget for piece
buffers across torrents. Only the synthetic Core receives
`piece_cache_budget_mib` at startup. Omit the flag for the original
profiles and output.

```bash
python3 -B tests/e2e/pressure.py flodni:capacity flodni-e2e-seeder:capacity --piece-budget
```

With the flag, each scrape must report `flodni_piece_cache_budget_bytes`
equal to 134217728. The shared case must keep `flodni_piece_cache_pressure`
at zero in all scrapes. Each separate case must reach one in at least
one active sample. The `flodni_piece_cache_trimmed_bytes_total` counter
can stay at zero when there is no spare capacity to release. Check
`active_max` for these series and `piece_cache_budget_mib` in the summary.
A missing series or unmet condition invalidates the run.

Each JSON Lines `sample` requires the same reader process to hold 16
synthetic FUSE file descriptors before and after the scrape. Shared
readers open the same file separately. The observer skips partial opens
and closes. The Go reader independently verifies that steady reads
overlap across all 16 viewers.

In each `case`, `active_max` takes each field's maximum independently.
Use `peak_buffer_sample` for the breakdown from the scrape with the
largest buffer total. Sampling can miss short peaks. The Core cgroup's
`cpu_usage_usec` covers the read batch, including the reader, observer
and command overhead.

Require exit zero and a final `summary` covering all five cases per
repeat. Wrong bytes, missing samples, OOM events and cleanup failures
invalidate the run.

Compare the first two cases for the effect of sharing a file. For
separate files, compare the two Go targets with the pump setting held
constant. Check CPU use, read latencies and stalls alongside memory.
A lower target can cause more frequent garbage collection.

`go_memory_limit_bytes` reports the Go runtime's soft target (zero for
`off` here). `go_memory_used_bytes` reports what Go counts against it.
Go can exceed the target. Core's container keeps its 3 GiB cgroup limit
in every case. The cgroup also accounts for the reader, file cache and
other memory outside Go. The [memory metrics](../../docs/operations/metrics.md)
overlap. Compare them separately. These short tests change no defaults
and cannot establish a safe target for sustained playback.

## Read-ahead RAM replay

[SIMULATED] Run the
[opt-in replay](../../internal/daemon/pump_gap_replay_test.go) from the
repository root on Linux with the Go build dependencies. Allow
space for up to 2 GiB of cached payload plus buffers and Go overhead.

```bash
GOMEMLIMIT=2500MiB FLODNI_GAP_REPLAY=1 \
  go test -count=2 -v -run '^TestPumpGapReplay$' ./internal/daemon
```

Each repeat runs 300 virtual seconds per case with 16 MiB chunks and
256, 512, 1024 and 2048 MiB budgets. The solo control reads at 10 Mbps.
The other cases start 7, 20, 10 and 49 Mbps readers on separate files at
0, 10, 80 and 90 seconds. Compare steady joins with four-second bursts
and with holes injected on the 10 and 49 Mbps paths at 162 seconds.
The replay checks every delivered byte, scheduled progress and the payload
budget. Each pump gets one serial visit every 500 ms.

Compare `READER` minimum and p10 contiguous bytes and time below 15, 30
and 60 estimated seconds after each reader's first minute. Unknown Core
estimates are counted separately. Follow `TRACE` for the first missing
byte relative to the read end and cursor. A zero missing offset ends a
gap episode. After a `DROP`, `restore` measures until the read end plus
contiguous bytes reaches the original hole's end. Demand can contribute.
Compare attempts, publications and immediate gains alongside `CACHE`
evictions. The replay measures gains up to the 1 GiB session scan cap.
Core's [repair counters](../../docs/operations/metrics.md#pump-gap-repairs)
measure only the shorter repair window in these cases. The simulated
source responds immediately and the engine holds no verified pieces.
Repeated source bytes count duplicate chunk requests. This replay cannot
measure peer traffic, FUSE latency or player buffering.

For comparison with `core-v2026.12.37`, copy only the replay test into a
scratch checkout of that tag. Add the following declaration in
`internal/daemon/pump_gap_replay_stub_test.go` there and repeat the same
command. The older pump uses only `sessionFilePieces`. This extra variable
lets the same test compile without changing the older pump.

```go
package daemon

import "flodni/internal/gostorm/native"

var pumpGapFilePieces func(string, int, int64, int64, int) *native.FilePieceMap
```

## Six-hour soak

Run `make e2e-soak` on a host that can stay awake for six hours plus setup,
the last cycle and cleanup. This requires cgroup v2 memory accounting.
Use `make e2e-soak SOAK=smoke` for two cycles (about five minutes). The
`soak-smoke` profile checks the harness and cannot qualify a six-hour run.

```bash
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity --soak 6h
python3 tests/e2e/capacity.py flodni:capacity flodni-e2e-seeder:capacity --soak smoke
```

One fresh stack serves repeated four-viewer matrix batches on separate
files at 25 Mbps per viewer. Only the seeder gets `CAPACITY_SOAK=1` to
extend its lifetime. Both containers disable Docker logging. Core file logs
stay in disposable storage. A hangup on systems with SIGHUP triggers the
same cleanup as SIGTERM. Each batch starts a new reader and verifies
the same 12 MiB per viewer. Caches and counters persist between batches.
A zero source payload delta is valid once the files are warm.

Each cycle waits 130 seconds after the reader exits, covering the default
60-second session idle period and 60-second cleanup tick. The idle sample
requires no reader process, open sessions, playing pumps, demand fetches
or engine waiters. Active loans and unfinished copies must also be zero
in `idle.demand_bytes`, `idle.pump_bytes`, `idle.prefetch_bytes`,
`idle.readahead_copy_bytes` and `idle.warmup_write_bytes`. The runner checks
the Core process start time, container identities and start times,
restart counts, memory limits and OOM counters. Missing evidence, a restart
or an OOM fails the run. The idle wait must take 130–145 seconds and each
cycle at most five minutes.
More than ten seconds of divergence between wall and monotonic elapsed
time also fails the run. The full profile finishes a complete cycle at
or after six hours and emits `complete` only after successful cleanup.

Each `cycle` event includes a Unix timestamp in seconds, elapsed and idle
seconds, the matrix measurements and an `idle` snapshot. Inspect Core RSS
and peak RSS, heap spans in use, goroutines, open file descriptors, cache
buffer backing bytes by holder and in total, and both containers' memory
and OOM counts. `idle_change` compares each sample to the first cycle's
idle values. Look for sustained growth across comparable samples. Buffers
can remain cached, gauges can straddle ownership transfers and heap use
can vary with garbage collection. The test sets no leak threshold and
does not simulate six hours of continuous streaming.

## Mixed 24-hour qualification

This manual workload uses the
[Bridge mounted-read setup](../../bridge/e2e/README.md)
and requires cgroup v2. Build the three local images there first. Keep
the host awake and allow time for startup, the last cycle and cleanup.
Run each profile separately and save standard output as JSON Lines.

```bash
python3 -B tests/e2e/mixed_day.py --profile smoke
python3 -B tests/e2e/mixed_day.py --profile 1h
python3 -B tests/e2e/mixed_day.py --profile 6h
python3 -B tests/e2e/mixed_day.py --profile 12h
python3 -B tests/e2e/mixed_day.py --profile 24h
```

Pass `--core IMAGE --seeder IMAGE --bridge IMAGE` to select other local
images. The runner resolves content IDs once and never pulls. Each run
starts fresh volumes and a private internal network with no published
ports. Memory limits are 2 GiB for Core, 1 GiB for the seeder and 256 MiB
each for Bridge and the simulated services. Core alone gets FUSE access.
The ordinary Bridge token stays scoped to library and upload. The local
observer uses a separate temporary metrics and webhook token inside Core.
The synthetic TLS certificate lasts two days to cover the final cycle.

One stack stays up across all cycles. The fixture imports the private
torrent and an original NZB through the real Bridge and `cloud-import`.
Each cycle then does the following.

1. Open both library links on the Core mount. Read the entire torrent
   video (150 MiB plus 12,345 bytes) in 1 MiB blocks and the 1.25 MiB
   news video in 8 KiB blocks, with 160 ms between reads. Require the
   mounted lengths and SHA-256 digests to match the independent seeder
   and generated article data. The local tracker canary must stay silent
   between its positive controls.
2. Send a simulated play webhook for the torrent. In parallel, scan that
   video at the head, middle and tail, re-submit the torrent and submit
   the upgrade NZB. Require completed jobs, correct staging and importer
   results, history cleanup and verified bytes through separate imported
   links. Reuse the synthetic releases but require a new, absent destination
   for each import. Cycle numbers keep the links distinct on the disposable
   library volume. Both viewers must finish reads before, during and after
   each of two windows. The import window runs from submission to the
   later of the two verified importer acknowledgements, excluding subsequent
   history cleanup. The scan window covers the separate torrent comparison.
   Each viewer reports `reads_during_imports` and `reads_during_scan` for
   reads started and finished within the respective window.
3. Require observed piece pressure under an 8 MiB soft budget. The data
   slot limit is one. Record waits and wait seconds for data slots and
   wake lifecycle admission, including counts of cancellations and
   timeouts. Record refused wakes, unconfirmed reads, cache volume
   admissions and Usenet window writes separately. These counts can be
   zero. The test does not enable reader refusal or force an outage.
4. Send a stop webhook. After 130 seconds idle, check service identities,
   process start times, restart counts, OOM events and memory limits.
   Require no open media descriptors, sessions, pumps, outstanding reads,
   fetches, waiters or borrowed buffers. Report process RSS and descriptor
   counts, cgroup memory, Core heap usage and cache holders. Compare each
   idle sample with the first in `idle_change`. Review growth across cycles.
   Garbage collection and cached data can affect these values. The test
   sets no arbitrary RSS or descriptor growth threshold.

Each viewer reports open through first block, steady p95 and p99 and
longest latency in milliseconds. These timings include `dd` and pipe
overhead inside Core. Throughput in Mbps includes pacing. The counters
use Core's webhook-confirmed torrent time for failed starts and stalls
per confirmed hour. Each cycle requires positive confirmed time and one
served play. The final rates use summed counts and seconds. Usenet FUSE
failures and stalls are separate because that path has no equivalent
confirmed-time counter. These results cover delivery of synthetic bytes.
Codec playback and production capacity remain untested.

Only `mixed-day-24h` can qualify a full day. Smoke runs exactly two
cycles. The `1h`, `6h` and `12h` profiles are separate shorter validations
using the same checks. Each timed profile finishes a complete cycle
after both monotonic and wall time reach the selected duration. Reject
clock divergence over ten seconds, idle waits outside 130–145 seconds
and cycles over five minutes. Require exit zero and a final `complete`
event after successful cleanup. A short run, an interrupted report or
several reports added together cannot qualify.

A `failure` event includes `stage`, a fixed `reason` and, once cycling
begins, the current `cycle`. When available, `role` identifies the service
or viewer and `observed` gives the failing measurement. For example, an
idle check on cycle 18 could report the following synthetic result.

```json
{"event":"failure","profile":"mixed-day-6h","stage":"idle","cycle":18,"reason":"borrowed_pump_bytes","role":"flodni","observed":1024}
```

- `service_sample_unavailable`, `process_sample_unavailable`,
  `core_sample_unavailable` and `counter_sample_unavailable` mean the
  named evidence was missing, malformed or could not be collected.
  `service_restarted` reports Docker's restart count. `container_identity`
  and `process_identity` indicate a changed container or process start
  relative to baseline. Neither exposes IDs or timestamps.
- `media_descriptors`, `sessions_open`, `playing_pumps`, `demand_in_flight`
  and waiter failures report counts. `read_in_flight` reports the oldest
  FUSE read age in seconds. Borrowed buffer reasons give the holder and
  bytes. A positive idle sample alone cannot prove a persistent leak.
- `idle_interval` and `cycle_interval` report seconds. `clock_divergence`
  reports elapsed wall seconds minus elapsed monotonic seconds.
- Import, scan, pressure and viewer failures identify which check failed.
  For example, `viewer_progress_imports` means the viewer completed no
  full read inside the import window. `operation_failed` is the fallback
  for an unclassified error. `interrupted` means the run was stopped.

If cleanup also fails, `cleanup_failed` is true and the original failure
remains visible. The runner omits exception text, service replies, paths
and credentials. It omits nonfinite observations and numbers outside
the exact integer range of common JSON readers.

## Independent privacy checks

The capacity workloads use private torrents on an internal network.
They do not monitor DHT, peer exchange or public tracker traffic.
Run `make go-test` for the
[peer discovery tests](../../internal/anacrolix-torrent/private_guard_test.go)
and [tracker rules](../../internal/library/privacy_test.go). The separate
`make e2e` [tracker canary](run.sh) requires a public control to announce
and checks that the private test torrents stay silent.
