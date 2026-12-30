# Versions and compatibility

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

The bridge reports its own [build version](../../bridge/VERSION) with
`--version`. The versions advertised by its qBittorrent and SABnzbd endpoints
describe protocol compatibility and stay independent of that build.

[Bridge source 2026.12.8](../../bridge/VERSION) targets Core `2026.12.42`
and optional [Dashboard `2026.12.12`](../dashboard/install.md#release-pairing).
Verify each release and image digest before deployment. Older viewers
can still use the existing summary.
[Full import pages](dashboard.md#full-import-pages) need support in both
Bridge and Dashboard.

For a [catalog quota](../deploy/usenet.md#state-checks-and-rollback) up to
2 GiB, upgrade Core and Bridge and match `FLODNI_USENET_CATALOG_QUOTA_BYTES`
to Core's `catalog_quota_bytes`. Core defaults to 128 MiB. Check the
[rollback limits](../development/releases.md#usenet-catalog-upgrade)
before increasing the quota.

**Usenet breaking change in Bridge 2026.12.7.** Enabled SAB requests
return HTTP 503 if `usenet.json` fails
[validation or recovery](operations.md#usenet-journal-recovery).
The file must fit within 16 MiB. Duplicate IDs, repeated fields and
colliding staging folders fail validation. Torrent service can continue.
Preserve the original and repair a copy offline.

[Interrupted Usenet submissions](operations.md#interrupted-submissions)
stay on hold with existing links intact, even when the evidence matches.
Older builds can clear those links on restart. Before rollback, stop
Bridge and back up state, including `usenet-manifests.json`, with staging
and its symlinks. Reconcile newer jobs before restoring a snapshot.

[Queue reasons](history.md#live-queue-reasons) require both
`BRIDGE_CLIENT_HISTORY=1` and `BRIDGE_CLIENT_QUEUE=1`.
[Alternating torrent filings](admission.md#torrent-filing-order) requires
`BRIDGE_TORRENT_FAIRNESS=1`. Both options default to off.

Bridge
[2026.12.6](https://github.com/Dezoxy/flodni/releases/tag/bridge-v2026.12.6)
is published. It checks `torrents.json` before recovery and stops on
invalid state or files over 16 MiB. Keep the original intact. Follow
[torrent journal recovery](operations.md#torrent-journal-recovery)
to repair a copy offline or restore a matching backup.

- [Sonarr matching](matching.md#sonarr-episode-matching) rejects conflicting
  grab evidence and counts repeated episode IDs once. Keep clocks in sync.
- [Magnet admission](admission.md) treats base32 and hex forms of a BTIH
  as one identity. Hybrid magnets must list the v1 BTIH first.
- [Mounted observations](readiness.md#mounted-torrent-observations) can
  recheck a transient result once after at least 60 seconds without
  delaying staging.
- The private Dashboard API adds optional counters for
  [mounted checks](dashboard.md#mounted-activity),
  [Usenet timing and failure causes](dashboard.md#usenet-activity) and
  [removals before staging](history.md#removed-before-staging). These reset
  on restart and leave daily history unchanged.

Bridge 2026.12.5 retired the standalone HTML page. Check
[migration requirements](status.md) if upgrading from an earlier version.
The readiness pairing below predates that change.

The torrent readiness pairing is
[`bridge-v2026.12.4`](https://github.com/Dezoxy/flodni/releases/tag/bridge-v2026.12.4)
with
[`core-v2026.12.32`](https://github.com/Dezoxy/flodni/releases/tag/core-v2026.12.32).
Both releases were published on 21 December 2026. Dashboard needs no change.
Verify the images by digest before deployment.

The previous pairing used the published releases `bridge-v2026.12.3` with
`core-v2026.12.29` and optional `dashboard-v2026.12.1`. That Core version moved
to `ghcr.io/dezoxy/flodni-core`. Its binary and API reported `v2026.12.29`.
Migrating to the new image repository requires no changes
to service DNS names, `FLODNI_URL`, `GOSTORM_URL` or API paths.

The [isolated tests](../../bridge/TESTING.md#torrent-readiness) below cover
each version's source. They do not qualify release images or a deployment.
The mounted and application tests ran separately. The automated application
runs cover recovery before expiry.

In an additional local run outside CI, simulated Core kept one header
unavailable for the full 30 minutes. After nine attempts the pinned
Sonarr and Radarr versions both showed a paused job with its full size
remaining. Over the next 90 seconds neither requested a replacement,
blocklisted, imported or removed the job. Bridge made no more checks
and created no staging links. This run used the Bridge code from
[PR #475](https://github.com/Dezoxy/flodni/pull/475).

The `2026.12.2` candidate used the Bridge code tested in
[PR #414](https://github.com/Dezoxy/flodni/pull/414) at `47e7b79`.
Bridge tests passed on Linux amd64 and arm64. The `arr`, `mounted-reads`
and `extended` suites passed with the repository fixtures. The earlier
`2026.12.1` results come from
[PR #399](https://github.com/Dezoxy/flodni/pull/399).

| Bridge | Counterpart | Coverage |
|---|---|---|
| [2026.12.6 release workflow](https://github.com/Dezoxy/flodni/actions/runs/51943251420) | Sonarr 4.0.20.3014 and Radarr 7.0.3.10918 | The initial Sonarr season-pack import timed out in default mode. The rerun passed in both default and enforced readiness modes. |
| 2026.12.4 source candidate | Linux Core and FUSE | Enforced completion passed with a private local seeder and warm-on-add. The harness checked the scoped sample, rejected two changed identities, compared staged headers and verified imported byte ranges. Application requests were simulated. |
| 2026.12.4 source candidate | Sonarr 4.0.20.3014 and Radarr 7.0.3.10918 | A simulated Core withheld one header. Three Sonarr queue rows shared one two-file pack. Radarr queued one movie. Both applications showed the full size remaining and imported the same grabs after fresh samples succeeded. The generated media stayed readable. |
| 2026.12.4 pending journal | Bridge rebuilt from `bridge-v2026.12.3` | The older binary retained `checkingDL` and showed fallback paths without staging links. |
| 2026.12.2 source candidate | Flodni Core source `47e7b79` | Isolated daemon and FUSE reads with local torrent and news fixtures, including same-build Bridge recovery. |
| 2026.12.2 source candidate | Sonarr 4.0.20.3014 | Multi-episode NZB import, torrent season upgrade, rejected replacement, cleanup and job and episode history counts. |
| 2026.12.2 source candidate | Radarr 7.0.3.10918 | Torrent import, NZB upgrade, rejected replacement, cleanup and job and movie history counts. |
| 2026.12.2 source candidate | [Dashboard API](dashboard.md#dashboard-api) | Synthetic loopback and history tests covered access controls, title filtering, current jobs and bounded UTC counters. They did not qualify a Dashboard image pairing. |
| 2026.12.1 source candidate | Flodni Core source `749cecb` | Isolated daemon and FUSE reads with local torrent and news fixtures. |
| 2026.12.1 source candidate | Sonarr 4.0.20.3014 | Multi-episode NZB import, torrent season upgrade, rejected replacement, cleanup and verification of job and episode history counts. |
| 2026.12.1 source candidate | Radarr 7.0.3.10918 | Torrent import, NZB upgrade, rejected replacement, cleanup and verification of job and movie history counts. |
| 2026.12.0 source candidate | Flodni v2026.12.26 source | Real daemon, private local seeder, TLS news fixture, FUSE reads, rejection codes and restart. |
| 2026.12.0 source candidate | Sonarr 4.0.20.3014 and 4.0.19.2979 | Multi-episode NZB import, torrent season upgrade, rejected replacement and cleanup. |
| 2026.12.0 source candidate | Radarr 7.0.3.10918 and 6.1.1.10360 | Torrent import, NZB upgrade, rejected replacement and cleanup. |

The application tests use simulated Flodni responses and generated
videos. The separate mounted-read suite uses simulated client requests
and a real Flodni daemon. To check candidate builds with both real clients
and Core before an upgrade, use the optional local
[full import chain](../../bridge/integration/README.md#full-import-chain).
See the [test matrix](../../bridge/TESTING.md).

## qBittorrent category limits

[IMPLEMENTED] Bridge keeps one job per torrent hash. While the job is queued,
running or filed, adding that hash again returns HTTP 200 `Ok.` in either
configured category. Only the original category lists the job. A duplicate
starts no new filing. If the job reaches `error`, a [new add](admission.md)
can replace the failed job and file the same hash in the other category.

[IMPLEMENTED] In source, look for `Torrent category warning` in the Bridge
log. An accepted add with a duplicate owned by the other category produces
one warning per request. It names the requesting and owning categories
without the hash or title. In a mixed batch, new torrents still queue
normally. Polling and same-category duplicates produce no warning.

Sonarr and Radarr poll `/api/v2/torrents/info` by category. If a grab appears
to be missing, check the hash in the unfiltered list and verify the original
category against the client's settings. Avoid relying on post-import category
switching. Bridge returns HTTP 200 for `/api/v2/torrents/setCategory` and
leaves the category and staging folder unchanged.

[SIMULATED] The [loopback tests](../../bridge/tests/test_torrent_categories.py)
cover both category orders, warnings for queued and filed duplicates,
mixed batches, refusals, a retry after failure and a journal reload.

## Releasing Bridge

Bridge releases use `bridge-vYYYY.M.N` tags and the separate
`ghcr.io/dezoxy/flodni-bridge` image. Pin a qualified image by digest.
Matching the core's calendar version is unnecessary. See
[ADR 21](../architecture/decisions/0021-separate-bridge.md)
for the process and release boundaries.

Before enabling releases, protect the `bridge-v*` tag pattern and
restrict the `bridge-release` environment to those tags with maintainer
approval. Only then set the repository variable `BRIDGE_RELEASE_ENABLED`
to `true`. The [release workflow](../../.github/workflows/bridge.yml)
requires an annotated tag on a commit reachable from `main`. Its numeric
part must match `VERSION`. Include a `Breaking:` line in the tag message.
The workflow tests both Linux architectures and checks provenance before
assigning the image tag. A bridge release leaves the latest core release
in place. Check package visibility and verify an unauthenticated pull
of the qualified digest before advertising public availability.
