# Bridge integration with Sonarr and Radarr

Run from the checkout with Docker, Python 3.11 or newer, and FFmpeg with
the `libx264` and AAC encoders.

```sh
python3 bridge/integration/run.py
```

Precache the fixture images before running offline. The runner reads the
Python pin from the [Dockerfile](../Dockerfile) and the LinuxServer image
digests and expected application versions from [run.py](run.py).

```sh
(
  cd bridge/integration
  python3 -B - <<'PY'
import subprocess

from run import DEFAULT_APPS, PYTHON

images = (PYTHON, *(image for image, _, _ in DEFAULT_APPS.values()))
for image in images:
    subprocess.run(["docker", "pull", image], check=True, timeout=300)
PY
)
```

The runner builds the local bridge image, creates an internal Docker
network without published ports, and removes its containers, network,
image tag, and temporary files on exit.

Use `FLODNI_TEST_SONARR_IMAGE`, `FLODNI_TEST_SONARR_VERSION`,
`FLODNI_TEST_RADARR_IMAGE`, and `FLODNI_TEST_RADARR_VERSION` to qualify a
second cached digest pair. Point each image variable at the corresponding
LinuxServer repository by digest. A new application's database schema may
need an update to the fixture metadata seed.

The runner seeds only local media metadata into the disposable databases.
The applications use their actual indexer search, download-client login,
grab history, completed download handling, import script, and cleanup.
The synthetic indexer and Flodni endpoints run inside the same internal
network. Short generated videos on a shared filesystem stand in for the
Flodni mount. Each application reads its imported symlinks and the runner
verifies the file hashes from inside that application's container. The
Flodni core's separate end-to-end harness verifies the actual FUSE reads.

Both clients mount a disposable read-only wrapper around the original
`cloud-import` helper. For torrent staging paths only, it waits one second
before running the helper with the original arguments and environment.
The pinned clients report whole-second timestamps. If the grab shares
the admission second, Bridge requires the import to fall strictly after
the staging second. A fast import within that second can legitimately
leave the outcome unknown. A controlled Radarr run reproduced this
timing, though the original failure log lacked enough detail to prove
its cause. Delaying the transfer also covers automatic client refreshes.
The production helper and history rules are unchanged.

## Enforced torrent imports

Run `python3 -B bridge/integration/run.py --enforce` to start a separate
stack with `BRIDGE_TORRENT_READINESS=enforce`. This run uses the same
pinned applications. It generates PCM audio so the short test videos
exceed Core's size floor. The simulated Core checks the full torrent
hash, file index, size and virtual path for each offset-zero sample.
It returns `unavailable` for the final physical video until the runner
has observed the hold.

Sonarr starts with an imported episode pair. The new pack contains that
pair in one file and a third episode in a second file. Radarr grabs one
movie. For each torrent the runner waits for a client queue refresh and
checks the matching download ID, grab history, blocklist, library and
staging area. Bridge must show a single `checkingDL` job at zero progress
with empty paths and file list. Both reported sizes must equal the
combined length of the physical videos. Each matching application row
must show `queued` with that full length in both `size` and `sizeleft`,
including all three Sonarr rows for the same pack. The runner refreshes
again if the queue still reports stale sizes. The fixture then permits
`sampled` for all matching files. The runner requires fresh samples in
file order after the last unavailable result, waits for the same grab to
import, checks the symlinks and bytes, and verifies cleanup and history.

Only the readiness responses are simulated for this hold. The generated
files remain readable. The [mounted test](../e2e/README.md) exercises
the actual Core helper and FUSE separately. The default application run
retains the saturation, rejection and upgrade cases below.

## Default application run

After the initial Sonarr NZB import, the runner submits eight synthetic
magnets without grab history. Four workers wait for history while the
remaining four jobs fill the queue. Both applications try their torrent
release during saturation. The runner checks for a refusal, no grab
history and no blocklist entry. It then removes the synthetic jobs,
explicitly retries each release and checks the blocklist after import.
After removal, workers stop polling for those jobs at the next check.
The season-pack import uses the same 90-second deadline as other imports.

With Sonarr 4.0.20.3014 and Radarr 7.0.3.10918, a Bridge HTTP 503 surfaced
as HTTP 500 on the application's release API. The runner tests explicit
resubmission. It does not establish automatic retry or a retry interval.

- Radarr imports a torrent, replaces the movie with a higher-quality NZB,
  and retains the upgraded link when Flodni rejects a later NZB.
- Sonarr imports a two-episode NZB and then a higher-quality torrent season
  pack covering three episodes. The pack keeps the joined episode file
  intact as a pair, which Sonarr requires for automatic replacement.
  A rejected NZB pack leaves the existing links in place.
- Both applications remove completed and failed jobs. The runner checks
  their staging folders and bridge journals after cleanup.

The disposable Bridge runs with `BRIDGE_CLIENT_HISTORY=1`. After each
cleanup, the runner checks the actual client history for one grab and one
terminal event per target. It polls the Bridge's read-only `--stats`
command and sums the returned UTC days by category. Each removed fixture
job contributes one outcome, even when it covers multiple episodes.
Overflow is a subset of unavailable jobs. The eight pending queue fillers
must contribute no client outcomes.
