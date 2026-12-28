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

## Full import chain

[IMPLEMENTED] This separate opt-in check runs the pinned Sonarr and Radarr
versions against Bridge and a real Core FUSE mount. Cache the clients
above and [build the three local images](../e2e/README.md) first. Use a
local Linux Docker engine or Docker Desktop with Linux containers,
`/dev/fuse`, OpenSSL with `req -addext` and FFmpeg with `pcm_s16le`.

```sh
python3 -B -m unittest bridge.integration.test_mounted
python3 -B bridge/integration/mounted.py --run
```

The runner resolves `flodni:ci`, `flodni-bridge:ci`, `flodni-e2e-seeder:ci`
and both pinned clients to local image IDs. Use `--core`, `--bridge` and
`--seeder` to select other trusted local builds. Preparation compiles a
test helper offline in the seeder build stage. The four cases run one at
a time on fresh internal networks without published ports. To cancel,
send `SIGTERM` and let the runner check removal of its containers and
network before exiting with a nonzero status. A forced kill can leave
fixtures behind.

Each client grabs one generated video by direct NZB and, in a fresh
stack, one by private torrent. Only the metadata, indexer and media sources
are synthetic. The sources use TLS news articles or a private tracker
and seeder. As in the application suite, a wrapper delays torrent
transfers by one second before running the Bridge image's `cloud-import`.

The runner starts Core's binary and mount helper with their own loader
inside the disposable client container. Only that container gets the
FUSE device, `SYS_ADMIN` and relaxed AppArmor. This test arrangement
avoids submount propagation across Docker Desktop bind mounts. Keep
these privileges out of deployed clients.

Before and after restarting Core and Bridge, the runner requires a
healthy FUSE mount, one grab and import, one staged and removed job,
an empty queue and clean staging. It compares the entire file through
the same library symlink as the configured client user. No grab is
replayed. This checks same-build restarts with disposable state.
It cannot qualify an in-place upgrade or production mount layout.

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

## Optional SAB retry experiment

[IMPLEMENTED] Run the [retry harness](client_retry.py) separately with
the cached default pins above, a local Docker Unix socket and the default
builder. It creates a fresh internal stack for each fault. It runs outside
the default and enforced import tests.

```sh
python3 -B bridge/integration/client_retry.py
```

[SIMULATED] Each stack uses the pinned Sonarr and Radarr applications.
Each application makes one release API grab through its SAB adapter.
A [test entry point](retry_fixture.py) intercepts the first NZB upload
per client while retaining Bridge authentication, workers and journals.

- `busy` occupies both upload slots for that request. Bridge returns HTTP
  503 without a retry hint.
- `hint` repeats that case with a test-only `Retry-After` of five seconds.
- `lost` closes the connection without a reply after Bridge accepts the
  NZB and the fixture verifies the saved job.

The fixture requires a completed response write except for `lost`. This
cannot prove the client received or acted on a reply. The fixture times
serialized SAB upload dispatches on one monotonic clock.
After the release API returns, a helper starts a ten-second observation
window inside the Bridge container. `before_window` includes retries during
the API call or helper startup. `in_window` covers the next ten seconds.
Together they count as `automatic_retries`. Later client attempts through
client shutdown count separately as `late`. Each `gap_ms` measures time
since the preceding dispatch, including any intervening replay. The first
gap is zero. An empty window cannot rule out later retries.

After the window, the helper makes two direct SAB uploads marked
`explicit` over loopback. These reuse the original NZB bytes. If the busy
response was never retried, the first replay creates the job. The second
must always deduplicate. A lost reply can leave a committed job even when
the application records no grab.

The runner queries up to 100 client history rows once, after both replays
and before stopping the client. `client_grabs_at_query` counts grabs in
that response. Every observed grab must match the release, target and job.
Multiple grabs fail the test. A successful release API call requires one
matching grab.

`client_attempts` counts client dispatches through shutdown, excluding the
two replays. A retry can succeed after the history query, so zero observed
grabs cannot establish a final zero. Even a matching grab identifies only
the shared job. The report sets `retry_grab_match` to `inconclusive` for
any retry, including late attempts, or `no_retry` for a single dispatch.

The report identifies the first accepted upload in `claim_origin`.
`initial_client` covers the lost reply. After a refusal, `automatic_retry`
means a client retry before the window closed, `late_client` means a later
client request, and `explicit_replay` means the helper created the job.

The synthetic upstream holds the probe for up to 120 seconds. The runner
checks client history and stops the application before releasing the probe
so import cleanup cannot race the journal check. It requires the same
upload digest, one stable job ID, one staged job and matching Bridge
counts. More than 32 attempts per client fails the check. Each JSON line
reports both clients after cleanup of that stack. Only a successful exit
covers all three cases. This experiment measures submission behavior
without testing imports or changing production retry or admission rules.

Sending `SIGTERM` to this runner cancels the experiment. During setup it
can wait for resource registration. Allow cleanup to finish. Repeated
signals do not interrupt teardown. The runner exits nonzero and withholds
the interrupted case's measurements. A `cleanup` failure takes precedence
over `cancelled`. Check for leftover disposable resources in that case.
