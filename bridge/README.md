# Flodni Bridge

[![Bridge CI](https://github.com/Dezoxy/flodni/actions/workflows/bridge.yml/badge.svg?branch=main)](https://github.com/Dezoxy/flodni/actions/workflows/bridge.yml)
[![Bridge release](https://img.shields.io/github/v/release/Dezoxy/flodni?label=Bridge&sort=date&filter=bridge-v*)](https://github.com/Dezoxy/flodni/releases?q=bridge-v)
[![Licence](https://img.shields.io/badge/licence-GPL--3.0-blue)](../LICENSE.md)

**Connect Sonarr and Radarr to [Flodni Core](../README.md).** Bridge
implements the download client operations these applications use for
torrents and optional NZB uploads. Once Core accepts a release, Bridge
stages symlinks for import. The media server reads the linked files through
Core's FUSE mount. Existing library links keep working while Bridge is offline.

[Setup](../docs/bridge/setup.md) ·
[Configuration](../docs/bridge/configuration.md) ·
[Troubleshooting](../docs/bridge/troubleshooting.md) ·
[All documentation](../docs/README.md)

Open [Dashboard Imports](../docs/dashboard/imports.md) for current jobs and
[Import trends](../docs/dashboard/trends.md) for 30 UTC days of counts.
**Staged** means links are ready. Client history checks can confirm
imports. [Migrate from the former Bridge page](../docs/bridge/status.md)
before upgrading. Dashboard viewers can see release titles.

## Quick start

Use a private network for Core, Bridge and the media applications.
Keep the download API on HTTP port `8080` off the public internet.
Bridge itself needs no FUSE device, privileged container or news account.

1. Give Bridge a dedicated Core token with `library` and `upload` scopes.
   Mount the [secret files](../docs/bridge/configuration.md#secret-files)
   read-only. Keep provider credentials and archive keys in Core.
2. [Build the image](#build-and-test) and follow the
   [container example](../docs/bridge/setup.md#example-container).
   Give one Bridge instance persistent private state and writable staging.
   Mount staging at the same path in each importer. The virtual media path
   must resolve in the applications and player.
3. Install [cloud-import](cloud-import) in each application. Configure
   the download client below and test its connection before searching.

| Source | Client | Sonarr category | Radarr category |
|---|---|---|---|
| Torrent | qBittorrent | `sonarr-cloud` | `radarr-cloud` |
| [Usenet](../docs/deploy/usenet.md), opt-in | SABnzbd | `sonarr-usenet` | `radarr-usenet` |

For private releases, submit the original torrent file. A magnet alone
cannot establish privacy before Core obtains metadata. Optional
[readiness checks](../docs/bridge/readiness.md) can hold completion until
Core samples every selected video's header. These checks are off by default.

## Guides

<!-- Keep previous Bridge README fragments beside their destination guides. -->

| Task | Guides |
|---|---|
| Set up the clients | <a name="connect-the-services"></a><a name="example-container"></a>[Shared paths and Docker](../docs/bridge/setup.md), <a name="secret-files"></a><a name="environment"></a>[secrets and environment](../docs/bridge/configuration.md) |
| Review an import | <a name="privacy-and-admission"></a>[Privacy and admission](../docs/bridge/admission.md), <a name="radarr-movie-title-warnings"></a>[episode matching and title warnings](../docs/bridge/matching.md) |
| Check files before completion | <a name="enabling-torrent-readiness"></a><a name="torrent-mapping-observations"></a><a name="mounted-torrent-observations"></a><a name="torrent-readiness-enforcement"></a>[Torrent readiness, enforcement and rollback](../docs/bridge/readiness.md) |
| Monitor jobs | <a name="read-only-status-page"></a>[Move Bridge status to Dashboard](../docs/bridge/status.md), <a name="daily-bridge-counts"></a><a name="client-history-checks"></a>[counts and client history](../docs/bridge/history.md) |
| Connect [Dashboard](../dashboard/README.md) | <a name="dashboard-api"></a><a name="dashboard-history"></a>[Private API and history](../docs/bridge/dashboard.md). Dashboard viewers can see release titles. |
| Diagnose an issue | [Troubleshooting](../docs/bridge/troubleshooting.md), <a name="check-staging"></a>[staging checks](../docs/bridge/staging.md), <a name="operate-and-recover"></a>[operations and recovery](../docs/bridge/operations.md) |
| Plan an upgrade | <a name="versions-and-compatibility"></a>[Compatibility matrix and releases](../docs/bridge/compatibility.md) |

## Build and test

From the repository root, use Python 3.15 or the container image.
The application and unit tests use the Python standard library. The
import helper also needs a POSIX shell and standard file utilities.

```sh
python3 -m unittest discover -s bridge/tests
docker build -t flodni-bridge:dev bridge/
docker run --rm --network none flodni-bridge:dev --version
```

The tests use temporary directories, synthetic metadata and loopback
servers. They need no indexer, swarm, news account or application key.
When the Go sources are present, the contract test also checks the
bridge's allowlist against the rejection codes declared by Flodni.
See [Testing](TESTING.md) for the separate coverage thresholds, isolated
application imports, mounted reads and recovery checks.

## Releases and licence

[Bridge source 2026.12.8](VERSION) targets Core `2026.12.41` and optional
Dashboard `2026.12.12`. Check [compatibility](../docs/bridge/compatibility.md)
and verify each release and image digest before deployment. Upgrade Core
and Bridge together before raising their matching
[Usenet catalog quota](../docs/deploy/usenet.md#state-checks-and-rollback)
above 512 MiB, up to 2 GiB.

**Breaking change in Bridge 2026.12.7.** An invalid or oversized
[Usenet journal](../docs/bridge/operations.md#usenet-journal-recovery)
can leave SAB requests returning HTTP 503. Back up state and staging
together. Review [interrupted jobs](../docs/bridge/operations.md#interrupted-submissions)
before rollback. Older builds can clear their links.

Bridge 2026.12.6 added strict
[torrent journal checks](../docs/bridge/operations.md#torrent-journal-recovery).
An invalid or oversized torrent journal can prevent Bridge from starting.
Bridge 2026.12.5 removed the standalone [Bridge page](../docs/bridge/status.md).

Torrent readiness first shipped in
[Bridge 2026.12.4](https://github.com/Dezoxy/flodni/releases/tag/bridge-v2026.12.4)
and
[Core 2026.12.32](https://github.com/Dezoxy/flodni/releases/tag/core-v2026.12.32).
Verify both images by digest. Bridge's first public release was
[2026.12.0](https://github.com/Dezoxy/flodni/releases/tag/bridge-v2026.12.0).
Check the [isolated test coverage](../docs/bridge/compatibility.md) and
qualify production paths, permissions and saved jobs before migration.

Bridge and the import helper use the repository's
[GPL-3.0 licence](../LICENSE.md).
