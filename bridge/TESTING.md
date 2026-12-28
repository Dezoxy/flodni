# Testing Flodni Bridge

[Bridge](README.md) · [Documentation](../docs/README.md) ·
[Versions and compatibility](../docs/bridge/compatibility.md)

Run from the repository root in a disposable development environment.
Use Docker locally and keep production paths, jobs and credentials out
of these tests. The image builds need dependencies. The test services
run on internal Docker networks or loopback without a real indexer,
news account or public swarm.

## What each suite proves

| Suite | Real components | Simulated components |
|---|---|---|
| [Unit and contract](tests/) | Python handlers, journals, staging and shell importer | Upstream responses and selected failure paths |
| [Application imports](integration/run.py) | Sonarr, Radarr, Bridge and import script | Indexer results, library metadata, Flodni API and virtual media files |
| [Mounted reads](e2e/run.py) | Bridge, import script, Flodni, FUSE, local torrent seeder and TLS news protocol | Application requests, grab history and news articles |
| [Full import chain](integration/README.md#full-import-chain) | One pinned application at a time, Bridge, importer, Core and FUSE | Metadata, indexer, generated video and local news or private torrent source |
| [Recovery and load](extended/run.py) | Bridge subprocess, HTTP clients, persisted state and process termination | Upstream services and media targets |

The application and mounted-read suites overlap at the client API,
staging and importer. They run separately so the applications need no
mount privileges. Neither proves a production deployment's path mappings
or the availability of an article on a commercial provider.

## Unit tests and coverage

Use Python 3.15. Run the tests on Linux for the kernel's full-device
error path. The Go contract check needs the two Go source files in this
checkout. It checks which rejection codes may reach the client and which
require a temporary hold.

The coverage thresholds are **90% of statements** and **85% of branches**
in [flodni_bridge.py](flodni_bridge.py). Both must pass independently.
These numbers exclude the shell helper, Go code and test harnesses.
Check the explicit tracker, authentication, journal rollback and staging
cases even when the aggregate numbers pass.

Install Coverage.py in a disposable virtual environment. The packaged
bridge does not depend on it. Keep the report outside the checkout.

```sh
work=$(mktemp -d)
python3 -m venv "$work/env"
"$work/env/bin/python" -m pip install coverage==7.18.0
export COVERAGE_FILE="$work/.coverage"
"$work/env/bin/coverage" run --branch --include=bridge/flodni_bridge.py \
  -m unittest discover -s bridge/tests
"$work/env/bin/coverage" json -o "$work/coverage.json"
python3 bridge/coverage_gate.py "$work/coverage.json"
"$work/env/bin/coverage" html -d "$work/html"
```

### Usenet admission burst

Run the [local replay](tests/test_usenet_admission.py) from the root.

```sh
python3 -B bridge/tests/test_usenet_admission.py -k controlled_burst
```

**Simulated workload.** The same 27 attempts exercise real workers,
journal saves and slot checks against synthetic probes on a virtual clock.
First a probe fails in 7 ms. Then one probe holds the gate for 40 ms
while the other requests arrive. Later probes take 13 ms each. Both
cases use one serial probe, drain the burst, admit a retry and drain
again. Only the test raises the total job limit from two to four.

| Result | Two slots | Four slots |
|---|---:|---:|
| New jobs / accepted retries / duplicates | 3 / 1 / 1 | 5 / 1 / 1 |
| Job slot refusals, including one refused retry | 21 | 19 |
| Upload refusals | 1 | 1 |
| Completed / rejected / still queued | 3 / 1 / 0 | 5 / 1 / 0 |
| Timing samples | 4 | 6 |
| Wait p95 / p99 | 40 / 40 ms | 66 / 66 ms |
| Probe p95 / p99 | 40 / 40 ms | 40 / 40 ms |
| Burst drain before final retry | 53 ms | 79 ms |
| Admitted NZB payload ceiling | 32 MiB | 64 MiB |

Two extra waiters save two refusals and add 26 ms to the simulated
drain. The ceiling assumes 16 MiB per admitted job. It excludes uploads,
copies and other overhead. The test measures neither resident memory nor
provider capacity. With so few samples both reported percentiles select
the maximum. Keep the two-slot limit until representative measurements
justify a change.

The [admission tests](tests/test_usenet_admission.py) also exercise a
periodic flush, normal server-loop return, `KeyboardInterrupt` and a
blocked final write. Run the stop checks from the repository root.

```sh
python3 -B bridge/tests/test_usenet_admission.py -k sigterm
```

The test starts a loopback-only Bridge child with a pending synthetic
batch. It sends `SIGTERM` to that child, repeats the signal during the
final write and requires a clean exit within five seconds. A fresh
reader checks the
[saved counts](../docs/bridge/history.md#usenet-admission-counts).
This deadline applies to the isolated test. It gives no guarantee for
stalled storage, forced termination or events recorded after the final
snapshot.

### Torrent readiness

See [readiness modes](../docs/bridge/readiness.md) for what each check
establishes before staging.

Run the focused Python checks from the repository root.

```sh
python3 -B -m unittest discover -s bridge/tests -p 'test*readiness*.py'
```

The simulated header reader receives a Core file index, expected size,
offset zero and a byte limit of at most 4096. It receives no user path.
Core assigns positive indices after sorting files. The zero-based
positions in qBittorrent's file list are separate. A combined episode
file needs one sample even when it represents multiple episodes.

The Python fixture can return bytes, report a different size or raise
a timeout. These tests check how Bridge interprets the evidence. They
cannot measure the lifetime of a blocked kernel read.

For the mounted helper tests, use a disposable Linux Docker engine with
`/dev/fuse` and build from the commit under test. Both tests mount real
Core nodes and run the real helper with simulated resident bytes.

- `TestReadinessMountedHelper` holds a callback past the five-second
  deadline. The same torrent stays busy, another torrent makes progress
  and the original recovers after cleanup.
- [`TestReadinessShutdown`](../internal/daemon/readiness_shutdown_test.go)
  holds a read until the shutdown coordinator reaches unmount. It checks
  the active helper's lease, releases the read and verifies that Core
  reaps the helper and frees its slot. A fresh supervisor samples the
  same file after remount with the other lease still occupied. This
  covers a mount and supervisor restart. The test simulates session,
  state and engine steps and leaves full daemon restart untested.

Run this opt-in check in Bash. Both tests must report `PASS`. A skipped
test or a failed command fails the check.

```bash
set -euo pipefail
git archive HEAD | docker build -f docker/Dockerfile --target src -t flodni-readiness:ci -
docker run --rm --network none --device /dev/fuse --cap-add SYS_ADMIN \
  --security-opt apparmor=unconfined -e FLODNI_TEST_READINESS_FUSE=1 \
  flodni-readiness:ci go test ./internal/daemon \
    -run '^TestReadiness(MountedHelper|Shutdown)$' -count=1 -v | awk '
      /^--- PASS: TestReadinessMountedHelper / { mounted = 1; print }
      /^--- PASS: TestReadinessShutdown / { shutdown = 1; print }
      END { exit !(mounted && shutdown) }
    '
```

## Application imports and mounted reads

Run each default suite and its separate enforcement case. Follow the
[application setup](integration/README.md) to cache the pinned images
and the [FUSE setup](e2e/README.md) to build the daemon and seeder.

```sh
python3 -B bridge/integration/run.py
python3 -B bridge/integration/run.py --enforce
python3 -B bridge/e2e/run.py
python3 -B bridge/e2e/run.py --enforce
```

- **Application imports.** The default run checks upgrades, cleanup
  and preservation of existing links after a failed candidate. With
  `--enforce`, a simulated Core reports one unavailable header. The
  harness checks the real Sonarr and Radarr queues, grab history,
  blocklists, library links and Bridge staging before permitting the
  sample to succeed. It then checks import and cleanup of the same
  grab. The media files are readable throughout this simulation.
- **Mounted reads.** With `--enforce`, a fresh stack uses the production
  Core binary, a private local seeder, warm-on-add and the FUSE mount.
  The harness checks Bridge's verification log and Core's scoped route
  log before independently asking Core to sample the exact video and
  reject two altered identities. It checks ordinary handle releases,
  compares staged headers, runs the importer and compares imported byte
  ranges. The application requests and grab history are simulated.
  Polling can miss a short hold.

For the real applications and Core mount together, run the separate
[full import chain](integration/README.md#full-import-chain) locally.
It verifies the complete imported files before and after restart.
A successful header sample alone cannot establish tail availability,
eventual playback or import.
Core can already have changed a TV stub during filing. Seeing an
unchanged application link during a hold does not prove that the old
stub still serves its original content.

### Mixed playback and imports

The manual
[mixed-day qualification](../tests/e2e/capacity.md#mixed-24-hour-qualification)
reuses the mounted-read images and simulated services. It keeps Core and
Bridge running across repeated torrent and Usenet reads, concurrent
imports, a scan, pressure and idle checks. Start with the two-cycle smoke
profile. Only a separate, complete 24-hour run qualifies a full day.

### Image rollback

The default mounted run recreates Bridge with the same build. Pass
`--previous-bridge IMAGE` to exercise a compatible earlier build.
Release CI rebuilds a prior annotated Bridge tag when available. That
run checks completed jobs including a single-video torrent. It cannot
qualify an older reader for a journal containing pending enforcement
checks. The harness excludes `--previous-bridge` from `--enforce`.

Before reverting, drain pending checks and verify the actual deployed
digest, configuration and saved state. Older builds that require
identical link and target names can leave a staging link behind when
removing a combined episode job. Check for these jobs and reconcile
staging against both journals.

### Episode associations

See [Sonarr episode matching](../docs/bridge/matching.md#sonarr-episode-matching)
for how Bridge associates files with episodes.

The Sonarr fixture upgrades a two-episode file with a season pack that
keeps those episodes together and adds a third episode. The uploaded
torrent names both episodes, but the simulated daemon names just the
first in the mounted path. It returns files in a different order from
the torrent so a match by position would be wrong. During testing,
Sonarr declined to split an existing pair into separate files in one
upgrade. A successful grab alone does not establish that all episodes
were replaced. Check the episode-to-file associations after import.

To repeat the older application pair, cache these public images first.

```sh
export FLODNI_TEST_SONARR_IMAGE=lscr.io/linuxserver/sonarr@sha256:82172b363f9eddc02aca544f880a044f2ceb9aaf190bc87e4454e2f705eb91d0
export FLODNI_TEST_RADARR_IMAGE=lscr.io/linuxserver/radarr@sha256:c0a4335d4249b46102f64cf6fa27ffc3bddfd9138fac1e4ddf238afd37f02d1f
export FLODNI_TEST_SONARR_VERSION=4.0.19.2979
export FLODNI_TEST_RADARR_VERSION=6.1.1.10360
docker pull "$FLODNI_TEST_SONARR_IMAGE"
docker pull "$FLODNI_TEST_RADARR_IMAGE"
python3 -B bridge/integration/run.py
```

## Recovery and load

The extended suite requires Docker on Linux with loopback as its only
active network interface. It refuses to start on a normal host network.
Change `--seed` to explore other job sequences. Save the seed to repeat
a failure.
Run the longer profile with the local bridge image.

```sh
docker run --rm --network none --read-only --tmpfs /tmp:mode=1777 \
  -v "$PWD/bridge:/bridge:ro" --entrypoint python3 flodni-bridge:ci \
  -B /bridge/extended/run.py --cycles 250 --fuzz-cases 1500 --large-mib 8
```

The process is killed with both protocols awaiting admission. The suite
checks recovery before running a sequence of randomized operations and
comparing jobs and staging links with the expected state. It also checks
generated bencode and multipart inputs. Separate unit tests exercise
simultaneous claims, deletion during admission and rollback on failure.
Linux RSS samples catch large memory regressions between operations.
Short peaks can fall between samples. Submission timings describe the
local synthetic service. They do not predict provider performance.
