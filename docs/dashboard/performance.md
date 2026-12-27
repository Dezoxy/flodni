# Dashboard source qualification

**Implemented test, simulated sources.** The
[qualification test and benchmarks](../../dashboard/qualification_test.go)
run the Dashboard Go server and two synthetic HTTP sources on loopback.
They require no live credentials, media, provider requests or mounts.

## What the test checks

The test opens four authenticated Core requests. The synthetic source
sends the first byte of each JSON body and waits. With all four slots
occupied, another Core request returns the fixed 502 error without an
upstream call. Bridge still serves 200 jobs and Dashboard still reports
its version. Canceling the four viewer requests closes all four upstream
streams. All four viewer requests and upstream cancellations share one
two-second deadline. Only this test extends the Core request timeout
to 30 seconds so it cannot mask failed cancellation. The benchmarks
retain the production timeout of five seconds.

A subsequent chunked Core response padded to 256 KiB succeeds with 64
session rows. One byte over the limit returns the fixed 502 error. Bridge
continues to serve jobs. Each snapshot contains a private test field on
every row and one unsafe title. The viewer must receive the right row
count, one hidden title, no private marker and no upstream cookie.

The test checks the source counts at startup, during saturation and
after recovery. It expects exactly six Core and two Bridge calls. Health,
version and rejected query requests add none. This covers the test
interval only. It cannot rule out periodic requests on longer timescales.

## Reproduce

From the repository root, build the Dashboard source stage. Docker may
need to retrieve the pinned builder before the isolated run.

```sh
set -e
image=$(docker build --network=none --pull=false --target source -q dashboard/)
docker run --rm --network=none --cpus=4 --memory=2g -e GOMAXPROCS=4 "$image" sh -ec '
  go version
  cat VERSION
  test -z "$(gofmt -l .)"
  go vet ./...
  go test -race -count=1 ./...
  go test -run "^$" -bench "^BenchmarkDashboard" -benchmem -benchtime=1000x -count=3 .
'
```

## Compare Bridge job projections

From `dashboard/`, run the serial benchmarks on the same host and Go
version before and after a change. Compare median time, bytes allocated
and allocations per snapshot across the three runs.

```sh
GOMAXPROCS=4 go test -run '^$' -bench '^BenchmarkDashboardProjection$/^Bridge' \
  -benchmem -benchtime=1000x -count=3 .
```

`Bridge200` retains the historical rejected-job input. `BridgeMixed200`
uses 100 torrent jobs followed by 100 Usenet jobs, including partial and
mixed packs, confirmed movies, holds and rejections. `BridgeEvidence200`
adds ages to those same jobs and target counts to the 120 staged rows.
Both mixed fixtures check the full projected JSON before timing begins.

## Measured Linux run

Dashboard source version 2026.12.0, Go 1.27.5, Linux arm64 in a local
Docker VM. The container had a four-CPU quota, four Go processors,
a 2 GiB memory limit and only loopback networking. Formatting, vet and
race tests passed. The benchmarks ran separately without the race detector.

The serial projection benchmark validates, filters and re-encodes one
snapshot per operation. These figures are the median of three runs of
1,000 operations each. Sizes are JSON body bytes, excluding HTTP headers.

| Snapshot | Input | Output | Mean ms/op | Snapshots/s | B/op | Allocations/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Core, 64 confirmed sessions | 26,757 | 24,891 | 1.548 | 646.2 | 699,700 | 12,293 |
| Bridge, 200 current jobs | 37,475 | 33,452 | 2.739 | 365.0 | 730,047 | 12,278 |

The HTTP benchmark uses the same unpadded fixtures. Four callers each
issue 250 requests in sequence, two callers per source. Each run checks
for exactly 500 upstream requests per source. Viewer connections can be
reused. Dashboard opens a fresh connection per source request. Latency
covers viewer request construction through reading the complete response.
The table reports individual round trips across both sources. Go's
parallel `ns/op` instead divides wall time by total completed requests.

| Run | Requests/s | Median ms | 95th percentile ms | B/request | Allocations/request |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 | 791.9 | 3.929 | 6.373 | 1,007,636 | 12,641 |
| 2 | 794.7 | 3.977 | 6.175 | 1,011,848 | 12,642 |
| 3 | 801.2 | 3.980 | 6.087 | 1,012,163 | 12,643 |

## Mounted Linux check

The separate [`late-confirm` test](../../tests/e2e/run.sh) pauses a FUSE
read after 24 MiB with one file open. After a synthetic play webhook, it
makes one loopback `GET /api/dashboard/v1` directly to Core. Authentication
is off on this test listener. The response must report one open session,
`sessions_visible: false` and an empty array of session details.

In one Linux run the aggregate response body was **1,263 bytes** and the
request took **968 microseconds**. Timing covers opening the connection
through reading the response inside the container. It excludes Docker
command startup and JSON validation. The read resumed and the completed
file's SHA-256 matched the expected checksum.

This single observation covers a paused reader. It leaves the impact of
polling during sustained playback unmeasured. The check did not exercise
authenticated session details, Dashboard or the browser.

The `warm-on-add` variant checks accuracy with a synthetic torrent on
a real Linux FUSE mount. It waits for a zero-delivery baseline before
reading the warmed 8 MiB head and 4 MiB tail with the seeder stopped.
It checks both hashes, requires at least 12 MiB of successful torrent
delivery attributed to disk and looks for a matching positive interval
in [traffic history](traffic.md). Kernel read-ahead can add bytes. The
latest interval may already be idle by the time the test reads history.
This test exercises Core directly and makes no live provider requests.

## Benchmark limits

HTTP allocations include the viewer, Dashboard and synthetic sources in
one Go process. They measure cumulative allocations per operation. They
cannot establish retained memory, peak resident size or a deployment
budget. The fixtures exercise the row limits with repeated labels and
fixed counters. They omit optional storage and daily history data.

The benchmark sources return prepared responses. No Core sampling,
Bridge processing, TLS proxy, browser rendering or external network is
involved. These results provide a local regression baseline. Production
capacity and the cost of checking Dashboard during playback remain
unmeasured.
