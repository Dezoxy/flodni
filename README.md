# Flodni

[![Core CI](https://github.com/Dezoxy/flodni/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Dezoxy/flodni/actions/workflows/ci.yml)
[![Core release](https://img.shields.io/github/v/release/Dezoxy/flodni?label=Core&sort=date&filter=core-v*)](https://github.com/Dezoxy/flodni/releases?q=core-v)
[![Licence](https://img.shields.io/badge/licence-GPL--3.0-blue)](LICENSE.md)

**Play torrents and Usenet videos as ordinary files on Linux.** Point Plex
or another media server at one FUSE mount. Open a file, seek or start
watching without waiting for a full download.

[Quick start](docs/getting-started/quick-start.md) ·
[Documentation](docs/README.md) ·
[Troubleshooting](docs/operations/troubleshooting.md) ·
[Releases](https://github.com/Dezoxy/flodni/releases)

![Flodni Dashboard showing open sessions and transfer rates with sample data](docs/screenshots/dashboard-overview.png)

## How it works

Your tools find and select releases. Flodni fetches the byte ranges the
player requests from peers or a Usenet provider and reuses cached data.
Uncached ranges still need an available source.

- **BitTorrent** files in a season pack share one torrent. Private torrents
  stay off DHT, peer exchange and public tracker fallback.
- **Optional Usenet** exposes supported direct posts and archives under a
  read-only `usenet/` directory.
- **Read-ahead** buffers sequential reads in memory. Optional warmup keeps
  the start and end of a video on disk for faster opens.
- **Plex webhooks** can tell Core when playback starts so it can prioritise
  viewers over background work.
- **Session logs and Prometheus metrics** show first-byte latency, stalls
  and which caches served the reads.

## Components

| Service | Role | Required |
|---|---|---|
| [Core](docs/getting-started/overview.md) | One Go binary for the torrent engine, optional Usenet reader, filesystem and control API. | Yes |
| [Bridge](bridge/README.md) | Accept Sonarr and Radarr jobs and stage links to files on the mount. | No |
| [Dashboard](dashboard/README.md) | Use the [monitoring views](dashboard/README.md#views) to inspect Core and Bridge and manage [settings](docs/dashboard/administration.md) with proxy authorization. | No |

Playback goes directly through Core. Manage it through the
[private service APIs](docs/deploy/authentication.md) or enable
[Dashboard Settings](docs/dashboard/administration.md) for administrators.

## Quick start

On Linux with Docker and `/dev/fuse`,
[run a released Core image](docs/getting-started/quick-start.md)
and check the mount. To try a complete read from a clean checkout with
Bash and Make, run the isolated test instead.

```sh
E2E_ONLY=default make e2e
```

Look for `PASS (default): sha256`. The test builds Core, seeds a generated
private torrent and checks the file through FUSE. It needs no media server
or tracker account. Both paths give the container broad mount privileges.
Use a trusted test host and review [the security policy](SECURITY.md)
before connecting a library.

## Documentation

The [documentation index](docs/README.md) lists all guides and references.
Older bookmarks lead to the corresponding group below.

<!-- Keep the original README fragments beside the guides they now point to. -->

| Task | Guides |
|---|---|
| Choose a source | <a name="choose-a-source"></a><a name="playback-and-caching"></a>[BitTorrent and Usenet](docs/getting-started/overview.md), [Usenet setup and recovery](docs/deploy/usenet.md) |
| Connect Sonarr and Radarr | [Bridge setup](docs/bridge/setup.md), [torrent readiness](docs/bridge/readiness.md), [import troubleshooting](docs/bridge/troubleshooting.md) |
| Deploy Core | <a name="running"></a>[Docker](docs/deploy/docker.md), <a name="fuse-mount-options"></a>[FUSE options](docs/reference/fuse.md), <a name="core-image-migration"></a>[upgrades](docs/deploy/upgrades.md) |
| Control access | <a name="scoped-tokens-auth_tokens_file"></a><a name="the-scopes"></a><a name="one-token-per-caller"></a><a name="finding-a-setting-in-the-control-panel"></a><a name="panel-sign-in-session-cookie"></a><a name="upgrading-from-v02x-to-v030"></a><a name="proxy-signed-identity-idp-mode"></a>[Tokens, proxy identity and browser migration](docs/deploy/authentication.md) |
| Manage a library | <a name="filing-and-naming"></a><a name="engine-add-semantics"></a>[Filing](docs/library/filing.md), <a name="stub-contents-and-the-stub-scrub"></a><a name="listing-stubs"></a><a name="auditing-stubs-against-the-engines-file-list"></a><a name="a-stub-the-engine-does-not-store"></a><a name="a-stub-whose-file-index-is-stale"></a>[stubs](docs/library/stubs.md), <a name="removing-a-title"></a><a name="replacing-a-release"></a>[replacement and removal](docs/library/replacement.md), <a name="cold-releases"></a><a name="file-a-large-tv-pack"></a><a name="change-policy-without-filing-again"></a><a name="what-a-scan-can-still-read"></a><a name="migration-and-rollback"></a>[cold releases](docs/library/cold-releases.md) |
| Tune playback | <a name="foreground-read-deadlines"></a><a name="page-cache-on-a-second-open"></a>[Read deadlines](docs/playback/playback.md), <a name="reader-budget-counting-always-refusal-opt-in-off-by-default"></a>[reader budget](docs/playback/reader-budget.md), <a name="play-webhook"></a><a name="keep-alive"></a>[Play webhook](docs/playback/plex.md#play-webhook), <a name="hide-embedded-subtitles"></a><a name="prepare-an-existing-library-once"></a><a name="playback-priority-during-preparation"></a><a name="recover-a-job-before-downgrading"></a>[subtitles](docs/playback/subtitles.md) |
| Manage caches | <a name="read-ahead-cache"></a><a name="fill-pacing"></a>[Read-ahead and pacing](docs/playback/read-ahead.md), <a name="warmup-cache-eviction"></a><a name="cache-disk"></a><a name="warm-on-add"></a><a name="warm-the-next-episode-built-off-by-default"></a>[warmup, catch-up and eviction](docs/playback/warmup.md) |
| Operate Core | <a name="startup-report"></a>[Health](docs/operations/health.md), <a name="engine-stall-gaps"></a><a name="engine-settings-what-applies-live"></a>[engine](docs/operations/engine.md), <a name="foreign-trackers-in-stored-records"></a><a name="starved-torrent-re-announce"></a><a name="tracker-tls"></a><a name="upgrading-tracker-certificates-are-now-verified"></a>[trackers](docs/operations/trackers.md), <a name="engine-state-and-backup"></a>[backup and recovery](docs/operations/backup-and-recovery.md) |
| Investigate playback | <a name="session-log"></a><a name="logging"></a>[Logging and sessions](docs/operations/logging.md), <a name="metrics"></a>[metrics](docs/operations/metrics.md), <a name="readability-record"></a><a name="per-file-records-experimental"></a><a name="swarm-signal-experimental"></a><a name="tracker-scrape-experimental"></a>[readability](docs/reference/readability.md), <a name="file-lifecycle-api"></a><a name="replace-policy"></a><a name="dry-run"></a><a name="state-of-a-file"></a><a name="checking-swarm-readability"></a><a name="single-file-action-previews-and-dispatch"></a><a name="mounted-torrent-header-check"></a><a name="scoped-swarm-probe"></a><a name="confirming-a-play"></a>[file lifecycle API](docs/reference/file-lifecycle.md) |
| Develop | <a name="building"></a><a name="check-subtitle-startup"></a><a name="viewing-the-model"></a>[Building and testing](docs/development/building.md), <a name="releases"></a>[releases](docs/development/releases.md), [architecture](docs/architecture/README.md) |

## Status

One maintainer develops Flodni for personal use. Expect breaking changes
and no support. The [roadmap](docs/roadmap.md) tracks planned and completed
work. [Ideas](docs/ideas.md) are proposals outside the plan.

Flodni is a hard fork of
[Tiramisu](https://github.com/MrRobotoGit/tiramisu) by Matteo Rancilio,
started on 2026-11-10. It retains Tiramisu's code with this fork's
reliability changes. The Go module, binary, image paths and environment
variables use the Flodni name.
[ADR 0001](docs/architecture/decisions/0001-hard-fork-tiramisu.md)
explains why the project no longer follows upstream.

## Contributing

Issues are welcome. Only the maintainer opens pull requests. See
[CONTRIBUTING.md](CONTRIBUTING.md) and report vulnerabilities
[privately](SECURITY.md).

## Licence

GPL-3.0, see [LICENSE.md](LICENSE.md). Tiramisu is copyright Matteo
Rancilio. Third-party components are listed in [NOTICE](NOTICE).
