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
