# Releases

[Documentation](../README.md)

Each service has its own release counter. In `YYYY.M.N`, the year and
month have no leading zeros. The count starts at zero each month. Git
tags are annotated and immutable.

| Service | Git and image tag | Image repository |
|---|---|---|
| [Core](../architecture/decisions/0023-core-release-names.md) after `v2026.12.28` | `core-vYYYY.M.N` | `ghcr.io/dezoxy/flodni-core` |
| [Bridge](../bridge/compatibility.md#releasing-bridge) | `bridge-vYYYY.M.N` | `ghcr.io/dezoxy/flodni-bridge` |
| [Dashboard](../dashboard/releasing.md) | `dashboard-vYYYY.M.N` | `ghcr.io/dezoxy/flodni-dashboard` |

Core remains the latest release on GitHub. Its new image receives only
the exact version tag. There is no `latest`, SHA or unprefixed tag and no
parallel publication to the old repository. The binary and API still
report `vYYYY.M.N`.

Each release's notes carry a `Breaking:` line (`Breaking: none` when
nothing breaks). Read it before upgrading. Calendar numbers indicate age
and sequence and offer no compatibility guarantee. Avoid automerging
updates based on a minor or patch increment. See
[ADR 0006](../architecture/decisions/0006-calendar-versioning.md) for
the transition from `v0.3.12` to calendar versioning at `v2026.11.0`.

Torrent readiness shipped on 2026-12-21 in `core-v2026.12.32` and
`bridge-v2026.12.4`. Dashboard needs no upgrade. Both services leave
the feature off by default. Review the
[release pairing](../bridge/compatibility.md),
[scoped endpoint](../reference/file-lifecycle.md#mounted-torrent-header-check)
and [rollout steps](../bridge/readiness.md#enabling-torrent-readiness) before
enabling it.

## File positions for multiple opens

This source pairs [`dashboard-v2027.1.1`](../../dashboard/VERSION)
with the unchanged `core-v2026.12.43` and
[`bridge-v2026.12.8`](../../bridge/VERSION). Verify each release and
image digest before deployment. No configuration change is needed.

[Playback](../dashboard/playback.md#session-timeline) shows the file
ruler for combined reads. The latest read can come from any open handle.
Plex reports the viewer's playback time separately.

## File coverage for multiple opens

The pairing for this feature was `dashboard-v2027.1.0`,
`core-v2026.12.43` and `bridge-v2026.12.8`.

[Playback](../dashboard/playback.md#session-timeline) can show file
coverage when one playing Plex session matches several open handles.

## Live SSD traffic and cached playback ranges

The pairing for this feature was `core-v2026.12.43`,
`dashboard-v2026.12.13` and `bridge-v2026.12.8`.

Core can split [live SSD traffic](../dashboard/traffic.md) into warmup
reads, rolling reads and rolling writes. When the engine piece map is
unavailable, the [playback ruler](../dashboard/playback.md) can show a
lower bound from the longer of two continuous ranges measured from the
read end, one in RAM and one on rolling SSD. Both measurements are
optional. Older summaries still work.

## Private tracker announce timing

The pairing for this fix was `core-v2026.12.42`,
`dashboard-v2026.12.12` and `bridge-v2026.12.8`.

After an allowed
[early announce](../operations/trackers.md#starved-torrent-re-announce)
to a private HTTP or HTTPS tracker, Core wakes the regular timer so a
shorter interval takes effect from completion. Eligibility, tracker
minimums, the client floor and failure handling are unchanged.

## TV episode webhook matching

The pairing for this fix was `core-v2026.12.41`,
`dashboard-v2026.12.12` and `bridge-v2026.12.8`.

When a [webhook](../playback/plex.md#play-webhook) names one TV part and
Core verifies its mapped library link to a warm torrent, only that episode
can receive the play, resume or stop. A conflicting file name or shared
series metadata can no longer select another episode. If the file has yet
to open, Core can hold a play or resume for up to five seconds.

## Shared playback buffers

The pairing for this feature was `core-v2026.12.40`,
`dashboard-v2026.12.12` and `bridge-v2026.12.8`.

Core prefers to keep up to 128 MiB of
[continuous RAM data](../playback/read-ahead.md#read-ahead-cache) at
each active playback position, capped by its share of the RAM budget.
Overlapping ranges count once. For a 3 GiB shared read-ahead budget,
set `read_ahead_budget_mb` to `3072`. Dashboard shows protected bytes and
rolling SSD activity in [Cache](../dashboard/cache.md#reading-the-bars).

Core uses [webhook receipt times](../playback/plex.md#play-webhook) to
distinguish a delayed play from a replay. One identified viewer can stop
while another keeps the shared pump. Simulated tests cover duplicate
stops, delayed confirmations and starts received before a file opens.
Viewers sharing an identifier or a single read can remain indistinguishable.

The [rolling cache](../playback/read-ahead.md#rolling-cache) is off by
default. It saves only verified unread torrent data evicted from RAM.
Payload limits are 4 GiB total, 1 GiB per file and 16 GiB of writes per
rolling 24 hours. Schedule Core restarts outside playback.

- **First use.** With Core stopped, bind a new private directory on
  persistent ext4 storage on a separate device from `warmup_dir`. Create
  the permanent `.flodni-rolling` marker and single-use `.rolling-new`
  marker. Set `rolling_cache_dir` in `config.json`. On first use Core
  renames `.rolling-new` to `.rolling-initialized` before creating the
  write ledger at `.rolling-budget/writes`.
- **Restart, upgrade or rollback.** Keep both `.flodni-rolling` and
  `.rolling-initialized` with the complete `.rolling-budget` directory
  on the same mount. Never recreate `.rolling-new` on an existing store
  or restore an older write allowance. To disable the cache or roll
  back to a build without it, clear `rolling_cache_dir` and restart Core.
- **Migration.** Core leaves rolling storage unavailable if an older
  store lacks its initialized marker or valid ledger. If the current
  records cannot be recovered, leave the cache disabled for at least
  24 hours after all writers stop before provisioning a new directory.

## Usenet catalog upgrade

The pairing for this upgrade was `core-v2026.12.39`,
`bridge-v2026.12.8` and `dashboard-v2026.12.11`.

- **Breaking change for enabled Usenet.** Core requires Linux `openat2`
  and a shared `flock` on the catalog directory. The path must contain
  no symlinks. If Core cannot lock the directory, Usenet stays unavailable.
- Upgrade Core and Bridge before raising the
  [matching quotas](../deploy/usenet.md#state-checks-and-rollback) to
  at most 2 GiB. Core defaults to 128 MiB. It validates manifests at
  startup, then rereads and verifies the manifest on each new file open.
  Core decodes article lists on demand. Allow memory for open files beyond
  the shared cache.
- [Offline maintenance](../deploy/usenet.md#offline-catalog-maintenance)
  is opt-in. Stop all writers and verify a cold backup before applying
  changes. After at least 14 days of observed absence, eligible manifests
  can move to quarantine. There is no purge. Dashboard can show the
  optional [read-only report](../dashboard/usenet.md#catalog-maintenance).

Before rolling back to a 512 MiB build, stop admissions and disable
maintenance automation. Verify the entire active catalog fits within
512 MiB and reduce both quota settings to the same supported value.
Lowering the quota alone cannot shrink the catalog.

## Plex details for multiple opens

The pairing for this feature was `core-v2026.12.37` and
`dashboard-v2026.12.10`, with Bridge unchanged at `bridge-v2026.12.7`.
Both Core and Dashboard need support to show one
[Plex session](../dashboard/playback-api.md#optional-plex-sessions)
across several stable opens of the same torrent file. Reads are combined.
Review who can see viewer and player names under the existing opt-ins.
Verify each release and image digest before deployment.

## Playback reliability and import accuracy

These upgrade steps cover the move from Core `2026.12.35`, Bridge
`2026.12.6` and Dashboard `2026.12.8` to Core `2026.12.36`, Bridge
`2026.12.7` and Dashboard `2026.12.9`. Check the release pages and verify
each image digest separately. Keep previous digests and configuration.

- Pause new admissions, drain jobs and stop **Bridge**. If upgrading
  Core too, do this before taking Core offline.
  [Back up state and staging](../bridge/operations.md) together, preserving
  symlinks and the private `usenet-manifests.json` when present. Run one
  writer on storage that supports file and directory
  [syncs](../bridge/operations.md#job-journal-durability).
  **Breaking change.** If the
  [Usenet journal](../bridge/operations.md#usenet-journal-recovery) is
  invalid, exceeds 16 MiB or cannot be recovered, enabled SAB requests
  return HTTP 503. The existing
  [torrent journal checks](../bridge/operations.md#torrent-journal-recovery)
  can still stop startup. Keep originals intact.
- Wait for playback to stop, then shut down **Core** and
  [back up its state](../operations/backup-and-recovery.md). Include
  the engine database, physical stubs and hidden files, Core state,
  SQLite database and sidecars in one cold backup. Schema 18 adds a
  `tv_replacement` marker paired with `STATE/tv-replacement.json` for
  [recovery](../operations/backup-and-recovery.md#interrupted-tv-replacements).
  Keep both releases if Core reports a hold.
- By default,
  [confirmed torrent history](../dashboard/core.md#anonymous-playback-history)
  keeps up to 30 UTC days of totals and 32 recent incidents in
  `playback-history.json`. Its format is unchanged. The optional
  `playback-failure-timing.json` adds relative times for those same
  incidents. Both files use mode `0600` and contain no paths, titles or
  viewer identifiers. Core can start without either. Restore them together
  to retain timing. A mismatch after rollback leaves timing unknown.
  Keep copies private until the backups expire.
  The state directory must belong to the Core user and deny write access
  to the group and everyone else. The authenticated
  [live reader sample](../operations/logging.md#live-reader-quality)
  requires a separate opt-in with `FLODNI_SESSION_QUALITY=1`.
- When upgrading Core and Bridge together, restart Core and verify its
  health and mount before restarting Bridge. Check client connections
  before resuming admissions.
- Review opt-ins separately. Scheduled Usenet
  [rechecks](../deploy/usenet.md#scheduled-rechecks-for-linked-releases)
  need a fresh list of linked releases. Callers requesting
  [upload confirmation](../deploy/authentication.md#confirming-an-upload)
  must check for `X-Flodni-Save: committed` as well as HTTP 200. Review
  [Bridge queue checks and filing order](../bridge/compatibility.md)
  before enabling either.
- Serve all **Dashboard** [assets](../dashboard/contracts.md#http-contract)
  from the same authenticated origin. Check `GET /share.mjs` and reload
  open tabs. With Bridge configured, allow `GET /api/bridge/imports` and
  preserve `X-Flodni-Page` and `X-Flodni-Batch` on the
  [private proxy](../dashboard/install.md#configure-the-private-https-proxy).
  Check versions and enabled sources in Service health.

**Before rollback**, resolve any pending TV replacement or restore a
consistent pre-operation backup. Older Core builds ignore the marker.
Never downgrade with recovery pending. Review
[interrupted Usenet jobs](../bridge/operations.md#interrupted-submissions)
before starting an older Bridge. It can clear links for paused jobs.
Reconcile newer jobs before restoring any Bridge snapshot. Recheck the
[Core mount](../deploy/upgrades.md), Bridge client connections and
[Dashboard login](../dashboard/install.md#diagnose-and-roll-back).
