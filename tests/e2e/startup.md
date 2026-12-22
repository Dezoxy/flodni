# Compare mounted playback starts and resumes

Run this manual test from the repository root with Python 3, a local Docker
context and Linux FUSE on the Docker host. Use trusted images. Core gets
`/dev/fuse`, `SYS_ADMIN` and `apparmor:unconfined` in the test containers.

Choose a baseline Core revision and a clean candidate checkout that
includes the test. Build all three images for the same Linux architecture.
Use the candidate's seeder for both sides. The builds below take only
committed files. Set `BASE_REF` to the baseline commit or tag first.

```bash
set -eo pipefail
git archive "${BASE_REF:?set BASE_REF}" | docker build -f docker/Dockerfile -t flodni:base -
git archive HEAD | docker build -f docker/Dockerfile -t flodni:candidate -
git archive HEAD | docker build -f docker/Dockerfile --target e2e-seeder -t flodni-e2e-seeder:startup -
```

By default the runner requires three distinct local image IDs. It pulls
no images.
Save the compared revisions alongside the results. The output omits image
IDs. Run one smoke pair or use `--pairs 10` (the default) for the full run.

```bash
python3 -B tests/e2e/startup.py flodni:base flodni:candidate flodni-e2e-seeder:startup --pairs 1
python3 -B tests/e2e/startup.py flodni:base flodni:candidate flodni-e2e-seeder:startup
```

For an off/on comparison of `verify_cache_blocks`, repeat the same Core
reference and put `--verify-candidate` last. Only the candidate's cached
header case enables it. The movie and TV cases remain unchanged. The
candidate must produce a head proof before measurement. The final summary
includes `verify_candidate: true`. For damage, repair and an actual older
image, use the [strict restart test](repair.md#strict-upgrade-and-downgrade).

```bash
python3 -B tests/e2e/startup.py flodni:candidate flodni:candidate flodni-e2e-seeder:startup --pairs 1 --verify-candidate
```

## What is timed

Each pair runs three fresh stacks per Core image using synthetic private
torrents on internal Docker networks. The reader checks the bytes through
FUSE. The movie and TV cases disable `pump_on_open` and `warm_on_add` and
set the read-ahead budget to 2,048 MiB.

- `movie_first_ms` and `movie_reopen_ms` cover opening A through reading
  its first 128 KiB, then repeating the read after reopening. The
  [mixed baseline](capacity.md#mixed-four-viewer-workload) also measures
  B's open through its first read at 80 MiB (`resume_ms`) and D's seek to
  the final 128 KiB (`seek_ms`). The source releases the tail immediately.
- `tv_first_ms` and `tv_reopen_ms` measure the first 128 KiB of a synthetic
  episode on two separate opens. After timing, the reader checks the full
  episode's checksum and compares both headers with that copy.
- `cache_first_ms` and `cache_reopen_ms` measure the same read size after
  the [repair fixture](repair.md) fills a verified head, both seeders stop
  and Core restarts with the cache intact. The first read must record
  at least 128 KiB from the cached head. Both checks require zero bytes
  from other Core sources. Kernel read-ahead and page reuse can affect
  both readings. This test introduces no offline damage.

The TV and cache timings include starting `dd`, opening, reading, writing
to tmpfs and closing inside the container. They exclude Docker startup and
byte comparisons. Compare each metric across images. A first open can
use warm pages and a reopen can miss the cache. These are mounted read
times. The test runs no player and cannot measure time to first frame.

## Reading the results

Standard output is JSON Lines. Each validated `pair` records its number,
which image ran `first` (base on odd pairs), and `base`, `candidate` and
`delta` in milliseconds for every metric. The runner subtracts base from
candidate, so a positive delta means the candidate took longer. Require
exit zero and a final `summary` with the expected pair count. A `failed`
event makes the comparison incomplete.

For each metric, the summary reports the median and nearest-rank p95 for
each image and for the paired differences. At ten pairs the p95 is the
largest sample. A smoke pair checks the harness only. There is no latency
pass threshold or claim about performance on other hosts.
