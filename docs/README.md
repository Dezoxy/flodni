# Flodni documentation

[Project home](../README.md) · [Quick start](getting-started/quick-start.md) ·
[Troubleshooting](operations/troubleshooting.md) ·
[Report a vulnerability](../SECURITY.md)

Start with [how Flodni works](getting-started/overview.md) to choose between
BitTorrent and Usenet. Core runs the filesystem. Bridge and Dashboard are
optional and can be upgraded independently.

## Install and configure Core

| Task | Guide |
|---|---|
| Try Core without a media library | [Run a verified release or read a generated file](getting-started/quick-start.md) |
| Configure the container | [Paths and shutdown](deploy/docker.md), [configuration example](../config.json.example), [FUSE options](reference/fuse.md) |
| Secure the control and engine ports | [Scoped tokens and proxy identity](deploy/authentication.md), [security policy](../SECURITY.md) |
| Review container privileges | [Narrower AppArmor profile](deploy/least-privilege.md), designed and awaiting host verification |
| Enable Usenet | [Configuration, scoped routes, import formats, status and recovery](deploy/usenet.md) |
| Upgrade or roll back | [Image verification and migration](deploy/upgrades.md), [engine state and backup](operations/backup-and-recovery.md) |

## Manage a library

| Task | Guide |
|---|---|
| Add a torrent | [Filing, naming and engine behaviour](library/filing.md) |
| Inspect library entries | [List, audit and scrub stubs](library/stubs.md) |
| Change a release | [Replacement and removal](library/replacement.md) |
| Keep large packs out of automatic warmup | [Cold releases and policy changes](library/cold-releases.md) |
| Integrate with Core | [File lifecycle API](reference/file-lifecycle.md), [readability records](reference/readability.md) |

## Connect Sonarr and Radarr

[Flodni Bridge](../bridge/README.md) accepts download jobs and stages
links to Core's virtual files. Start with [setup](bridge/setup.md) or
[troubleshoot a failed import](bridge/troubleshooting.md).

| Task | Guides |
|---|---|
| Configure Bridge | [Secrets and environment](bridge/configuration.md), [privacy and admission](bridge/admission.md) |
| Check a release | [Episode matching and movie title warnings](bridge/matching.md), [torrent readiness](bridge/readiness.md) |
| Monitor jobs | [Move Bridge status to Dashboard](bridge/status.md), [counts and client history](bridge/history.md), [Dashboard API](bridge/dashboard.md) |
| Operate Bridge | [Check staging](bridge/staging.md), [operations and recovery](bridge/operations.md) |
| Test and upgrade | [Test suites](../bridge/TESTING.md), [compatibility and releases](bridge/compatibility.md) |

## Tune playback

| Task | Guide |
|---|---|
| Understand the first and subsequent opens | [Read deadlines and page cache](playback/playback.md) |
| Identify a viewer and keep a torrent awake | [Plex webhooks and keep-alive](playback/plex.md) |
| Limit unconfirmed reads | [Reader budget and opt-in refusal](playback/reader-budget.md) |
| Buffer sequential reads | [Read-ahead and fill pacing](playback/read-ahead.md) |
| Prepare new files and manage disk use | [Warmup, next episodes and eviction](playback/warmup.md) |
| Change which subtitle tracks appear | [Embedded subtitles and preparation jobs](playback/subtitles.md) |

## Operate and diagnose Core

Start with the [symptom guide](operations/troubleshooting.md) if something
has stopped working.

- Check [health and startup alarms](operations/health.md).
- Read [session records and logs](operations/logging.md) or look up a
  [Prometheus metric](operations/metrics.md).
- Investigate [engine stalls and live settings](operations/engine.md) or
  [tracker records, re-announces and TLS](operations/trackers.md).

## Use Dashboard

[Flodni Dashboard](../dashboard/README.md) reads Core and Bridge
independently. Follow the [private installation guide](dashboard/install.md)
or [troubleshoot a failed check](dashboard/troubleshooting.md).

| Area | Pages |
|---|---|
| Manage settings | [Dashboard administration](dashboard/administration.md) |
| Configure access | [Listener and login](dashboard/install.md#private-listener-and-login), [optional sources](dashboard/install.md#optional-sources), [HTTP contract](dashboard/contracts.md#http-contract) |
| Navigate | [Interface and service health](dashboard/interface.md), [overview](dashboard/overview.md) |
| Inspect playback | [Playback](dashboard/playback.md), [session delivery and stalls](dashboard/activity.md), [live network](dashboard/live-network.md) |
| Compare confirmed torrent plays by release | [Reliability and recent incidents](dashboard/reliability.md) |
| Inspect storage | [Cache](dashboard/cache.md), [movies and TV](dashboard/movies-tv.md), [Usenet](dashboard/usenet.md) |
| Follow imports | [Imports](dashboard/imports.md), [trends](dashboard/trends.md) |
| Understand the data | [Contracts](dashboard/contracts.md), [Core summary](dashboard/core.md), [optional fields](dashboard/projection.md) |
| Read API details | [Playback](dashboard/playback-api.md), [traffic](dashboard/traffic.md), [library](dashboard/library-api.md), [storage and Usenet](dashboard/storage-api.md) |
| Test and release | [Browser tests](dashboard/browser-tests.md), [performance](dashboard/performance.md), [release pairing](dashboard/install.md#release-pairing), [rollback](dashboard/install.md#diagnose-and-roll-back), [releases](dashboard/releasing.md), [upstream review](dashboard/upstream.md) |

## Develop and plan

- [Build and test Core](development/building.md) or review the
  [release conventions](development/releases.md).
- Explore the [C4 model, views and decisions](architecture/README.md).
- Check the [roadmap](roadmap.md) for completed and planned work.
  [Ideas](ideas.md) are possibilities outside the plan.
- Read [Tiramisu's inherited user guide](../README.upstream.md) for the
  original installation, configuration and API documentation.
- See [how to contribute](../CONTRIBUTING.md).
