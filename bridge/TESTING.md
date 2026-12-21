# Testing Flodni Bridge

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

### Torrent mapping and simulated header reads

Run `python3 -B -m unittest discover -s bridge/tests -p 'test_readiness*.py'`
for the focused checks. The simulated reader receives a Core file index,
expected size, offset zero and a byte limit of at most 4096. It receives
no user path. Core assigns positive indices after sorting files. The
zero-based positions in qBittorrent's file list are separate.

The fixture can return bytes, report a different size or raise a timeout.
This tests how Bridge interprets evidence. It does not impose a deadline
on a blocked system call. The running observer never supplies a reader.
A successful sample says nothing about the tail or the rest of the file.

The [mounted observer tests](tests/test_mounted_observer.py) exercise
Bridge scheduling and the HTTP contract with simulated Core responses.
Core owns the actual [mounted check](../README.md#mounted-torrent-header-check).
Observations leave completion unchanged.

## Application imports and mounted reads

1. Follow the [application setup](integration/README.md) to cache the
   pinned images. Run `python3 -B bridge/integration/run.py`. Check the
   reported versions, successful upgrades, cleanup and preservation of
   existing links after a failed candidate.
2. Follow the [FUSE setup](e2e/README.md) to build the daemon and seeder
   from committed sources. Run `python3 -B bridge/e2e/run.py`. Use
   `--previous-bridge IMAGE` to start with a compatible local baseline.
   Without that flag, replacing the bridge tests the same build twice.
   Release CI rebuilds a prior annotated bridge tag when available.
   This checks compatibility with the earlier source. Verify the actual
   deployed digest and saved state separately before a migration.
   The mounted-read rollback case uses a single video. Older builds
   that require identical link and target names can leave a staging
   link behind when removing a combined episode job. Check for these
   jobs before reverting and reconcile staging against both journals.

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
