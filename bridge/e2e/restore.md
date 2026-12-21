# Rehearse a cold restore and a full Bridge journal

[Documentation](../../docs/README.md) · [Bridge test setup](README.md)

Use the local Core, Bridge and seeder images from the Bridge test setup.
Select a local Linux Docker engine with FUSE and use Python 3.10 or later
and an OpenSSL CLI with `req -addext`. Run both cases from the repository
root, or select `--case restore` or `--case disk-full` for one case.

```sh
python3 -B bridge/e2e/restore.py --core flodni:ci \
  --bridge flodni-bridge:ci --seeder flodni-e2e-seeder:ci
```

Each case starts fresh local services on its own internal Docker network.
The runner disables image pulls and publishes no ports. It uses synthetic
media, generated credentials, scratch volumes and the same scoped access
as the [Bridge end-to-end test](README.md). Only Core receives the FUSE
device and mount capability. The runner disables Docker logging for all
services and temporary helpers, including the token generator. It directs
Core's local log to the null device. It reports a fixed stage on failure
and selects resources for cleanup with a random per-case label.
Require a zero exit and a `PASS` line for each selected
case. A forced runner termination or an unavailable Docker engine can
prevent cleanup.

## Cold restore

The runner stages one private torrent and one Usenet job. It reads the
torrent through FUSE, imports the Usenet link with the Bridge script and
checks the bytes. It stops Bridge and Core, rejects a forced kill, and
copies all five volumes into fresh volumes with a networkless helper.
These cover Core's `config.db`, SQLite application state and Usenet
catalog, physical stubs, Bridge journals, staging and the imported library
link. The source mounts are read-only. The runner compares file contents,
ownership, modes and symlink targets, checks SQLite integrity and requires
the previous swarm read record for the exact torrent.

New Core and Bridge containers mount only the restored data volumes.
The seeder, tracker, local NNTP fixtures and generated credentials remain
available. No job is resubmitted. The original jobs must appear exactly
once with unchanged identities, an empty SAB queue and a clean staging
audit. The runner verifies the staged torrent target and compares the
first 4,096 bytes through FUSE to the seeder. `first_correct_read_ms`
measures elapsed time from the start of shutdown through copying,
startup, reconciliation and that first correct read. It then samples
other torrent ranges, verifies the full synthetic Usenet file and checks
the private torrent's public tracker canary against its positive control.

## Full Bridge journal

Only the second stack's Bridge state directory uses a 1 MiB tmpfs.
After one completed SAB job the helper checks the mount type, exact
capacity, Bridge UID and state directory. A bounded write to a new file
must hit `ENOSPC` with no space available. The next distinct SAB submission
must return HTTP 500 and the fixed Bridge failure response. The prior
journal must remain byte-identical with no additional queued job.
Removing the filler must let that same submission succeed. The prior
record must be unchanged, both jobs must be complete, and both files
must match the fixture through FUSE.

This exercises Bridge's journal replacement under space pressure.
It leaves Core's memory-mapped database, Docker storage and host filesystems
out of the fill test. The rehearsal covers a stopped copy with available
local sources. It makes no claim about crash consistency, power loss,
an offline swarm or the behavior of a full Core database.
