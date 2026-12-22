# Trace piece repair through offline restarts

This opt-in test uses a real Core and a synthetic private torrent. It runs
separately from the default end-to-end suite. Use a local Docker context
with Linux FUSE and Python 3. Run from the repository root with a clean,
committed checkout that includes this test. Both builds take only the files
in `HEAD`, keeping ignored private files out of the image layers.

```bash
set -o pipefail
git archive HEAD | docker build -f docker/Dockerfile -t flodni:repair -
git archive HEAD | docker build -f docker/Dockerfile --target e2e-seeder -t flodni-e2e-seeder:repair -
```

The default command runs both the repair and the separate SSD change.

```bash
python3 -B tests/e2e/repair.py flodni:repair flodni-e2e-seeder:repair
```

To check repair alone, run the following command separately. It stops
after the first offline restart and read. It never creates the helper
that changes the SSD cache. A successful check and cleanup emit
`repair_only_complete` and exit zero. This mode leaves the same-size
change untested and never emits `complete`.

```bash
python3 -B tests/e2e/repair.py --repair-only flodni:repair flodni-e2e-seeder:repair
```

The runner creates a private internal Docker network, a disposable Core
with FUSE access and two seeders on separate private IPv4 addresses. It
publishes no ports and mounts no host media. The only tracker runs in the
first seeder. The runner cleans up containers, volumes and the network by a
unique label, including on failure.

## What the events prove

1. Both seeders generate the same fixture. After local verification the
   first flips one bit of byte zero on every upload of that block. Warm on
   add starts the download. The runner requires Core's first-pass hash
   failure for the fixture's first 1 MiB piece before emitting `hash_failed`
   and starting the good peer. The tracker gives the good peer Core's
   announced port so it can dial without waiting for a reannounce.
2. The runner checks good-peer upload and a warmed fill before any mounted
   read. It stops both seeders and restarts Core with the same state and
   disk cache. It reads all 4 MiB of the head through FUSE with direct I/O
   to avoid kernel read-ahead. `repair_verified` requires a byte-for-byte
   match and exactly 4 MiB served from the SSD head, with zero bytes from
   RAM, the tail and engine fetches. Responsive reads **may serve bytes
   before verification**. This test makes no claim about those reads.
3. In the full run, Core stops again. A networkless helper checks that the
   synthetic head matches the reference, flips one bit at offset 4096 and
   verifies the complete modified window without changing its size. Core
   restarts offline again. `same_size_change` records whether Core indexed
   a head before the read and what the mounted read returned.

Output is JSON Lines. `served_modified` means the mount returned the exact
altered bytes. `served_different` means neither reference matched. Each
fails the command even if repair succeeded. A short read, read error or
timeout also fails and cannot alone establish corruption detection. The
index count indicates presence, without proving integrity. The full run
requires `served_original` and successful cleanup to emit `complete` and
exit zero.

## Observed synthetic result

Two initial full runs and one repeat reproduced a first-pass hash failure
for piece zero. With both seeders offline, the first restart returned all
4,194,304 original bytes from the repaired SSD head. A separate
`--repair-only` run stopped here and passed.

After a separate one-bit change at offset 4096, the second offline restart
indexed the head and returned the exact modified window through FUSE.
All three full runs exited 1 with these final events.

```jsonl
{"event": "same_size_change", "indexed": true, "outcome": "served_modified"}
{"event": "failed", "reason": "served modified SSD bytes"}
```

This observation covers one fixture and one cache change. It does not
establish how often corruption occurs, whether other changes are detected,
or whether a player can read an entire title. The test leaves the disk
format and production verification policy unchanged.

## Strict upgrade and downgrade

Run the separate strict test from a clean checkout with Linux FUSE on the
local Docker host. Use trusted Linux images of the same architecture.
Set `OLDER_REF` to an earlier Core revision that supports the repair
fixture and predates the verification setting. The runner requires three
distinct local image IDs and pulls nothing. Record the revisions alongside
the results. Image IDs alone do not establish which revision came first.

```bash
set -eo pipefail
git archive "${OLDER_REF:?set OLDER_REF}" | docker build -f docker/Dockerfile -t flodni:older -
git archive HEAD | docker build -f docker/Dockerfile -t flodni:current -
git archive HEAD | docker build -f docker/Dockerfile --target e2e-seeder -t flodni-e2e-seeder:verify -
python3 -B tests/e2e/verify.py flodni:current flodni:older flodni-e2e-seeder:verify
```

Core receives `/dev/fuse`, `SYS_ADMIN` and `apparmor:unconfined`.
Fresh containers reuse the same disposable state, stubs, cache and
reference volumes. Online steps use a private internal Docker network.
Offline Core containers and the helper that changes one byte have no
network. There are no host media mounts or published ports.

1. The older image runs the bad-piece fixture with warm on add. It must
   leave the exact original 4 MiB head without a proof. All subsequent
   starts disable warm on add. Only the current image sets
   `verify_cache_blocks` to true.
2. Offline, the strict build must return a read error and zero bytes
   for the first 128 KiB. Online, a fresh verified peer and tracker serve
   the same private torrent without filing it again. The entire head must
   match the reference, then pass again offline from the SSD head alone.
3. With Core stopped, the helper flips a bit at byte 4096 and records the
   proof. After restart the next block still serves its first 128 KiB
   offline. The damaged header must fail with zero bytes. A new peer then
   supplies recovery data for a 128 KiB request within the first block.
   Both online recoveries require fresh upload evidence and Core delivery
   counters. For either denial, `dd` must exit 1 with an empty output
   file and an exact read error for the fixture. The runner reports
   `eio` or `etimedout` for the FUSE read. A failed open, a partial read
   or the outer watchdog expiring fails the test.
4. Offline, first the current image and then the actual older image must
   return the original head through FUSE. The media and all four proof
   slots must match the clean copies. This checks preserved contents,
   without measuring physical write volume or exercising a full library.

Require exit zero and a final `complete` event after label-scoped cleanup.
A `failed` event means the run is incomplete. The runner covers this
one indexed head. It cannot establish playback success or compatibility
with other releases. See the [startup comparison](startup.md) for timings.
