# Flodni Dashboard

[![Dashboard CI](https://github.com/Dezoxy/flodni/actions/workflows/dashboard.yml/badge.svg?branch=main)](https://github.com/Dezoxy/flodni/actions/workflows/dashboard.yml)
[![Dashboard release](https://img.shields.io/github/v/release/Dezoxy/flodni?label=Dashboard&sort=date&filter=dashboard-v*)](https://github.com/Dezoxy/flodni/releases?q=dashboard-v)
[![Licence](https://img.shields.io/badge/licence-GPL--3.0-blue)](../LICENSE.md)

**Monitor playback, cache use and imports** in a viewer for
[Flodni Core](../README.md) and [Bridge](../bridge/README.md).
Dashboard runs as a separate Go service with its own [module](go.mod)
and release cycle. It needs no database or media mounts. Optional
[Settings](../docs/dashboard/administration.md) requires verified proxy
identity in addition to the viewer login. Core persists the changes.

[Install privately](../docs/dashboard/install.md) ·
[Troubleshooting](../docs/dashboard/troubleshooting.md) ·
[All documentation](../docs/README.md)

![Screening Room showing torrent and Usenet playback, five minutes of traffic and service health](../docs/screenshots/dashboard-overview.png)

*Synthetic sessions with fictional artwork. The two files deliver
50.5 Mbps together. The chart tracks torrent and Usenet downloads
separately.*

## Views

Open Overview for **Screening Room**. It highlights up to two confirmed
file sessions and keeps the full list below traffic and service status.
Select a featured file to inspect its timeline in Playback.

| View | What to check | Source |
|---|---|---|
| [Overview](../docs/dashboard/overview.md) | Open sessions, delivery rates and traffic history | Core |
| [Live network](../docs/dashboard/live-network.md) | How data moves from peers and providers to readers | Core |
| [Playback](../docs/dashboard/playback.md) | Concurrent sessions, stalls and optional Plex progress | Core |
| [Reliability](../docs/dashboard/reliability.md) | Confirmed torrent outcomes by release and anonymous incidents | Core |
| [Cache](../docs/dashboard/cache.md) | Read-ahead memory, disk use and quotas | Core |
| [Usenet](../docs/dashboard/usenet.md) | Reader readiness, catalog issues and import history | Core and Bridge |
| [Import trends](../docs/dashboard/trends.md) | Daily activity by application and protocol | Bridge |
| [Movies and TV](../docs/dashboard/movies-tv.md) | Movie and episode entries in the virtual library | Core |
| [Imports](../docs/dashboard/imports.md) | Current jobs, staging and library import outcomes | Bridge |
| [Service health](../docs/dashboard/interface.md#reading-a-failed-check) | Versions, response times and failed checks | Dashboard and configured sources |
| [Settings](../docs/dashboard/administration.md) | Core and engine settings, restart controls | Core with verified admin access |

## Private listener and login

Set `DASHBOARD_PASSWORD_FILE` to a protected file outside the repository
with a unique viewer password. Start the binary without arguments.
The default listener is `127.0.0.1:8091`. Keep this plain HTTP port private.
Follow the
[proxy and login guide](../docs/dashboard/install.md#private-listener-and-login)
to set up a dedicated HTTPS origin before signing in as `viewer`.

## Optional sources

Connect Core, Bridge or both. The viewer, health and version endpoints
work with neither configured. Dashboard requests data on demand and
contacts each source independently.

Use a separate token file per source. Give the Core token only
the `read` scope. For Bridge, use its private Dashboard API token.
Titles can reveal viewing habits. Restrict viewer access and disable
request logging. Follow the
[source configuration guide](../docs/dashboard/install.md#optional-sources)
for the URL and credential settings.

## HTTP contract

Keep `GET /healthz` private. It checks process liveness without a login.
For proxy rules, see the
[allowed paths](../docs/dashboard/contracts.md#http-contract)
and [viewer navigation](../docs/dashboard/interface.md). A successful
health check alone cannot confirm playback.

## Build and check

Run inside `dashboard/` with Go 1.26.10 or later. This module uses only
the standard library. Run its checks separately from the Core module.

```sh
go test -race ./...
go vet ./...
node --test web-test/*.test.mjs
go run . --version
build_dir=$(mktemp -d)
go build -o "$build_dir/flodni-dashboard" .
```

`--version` prints the embedded Dashboard version and exits without
reading credentials or opening a socket. Rebuild after changing `VERSION`
or the embedded [web assets](assets.go). Browser tests use Node.js 20.19
or later. Running the viewer requires only the Dashboard binary.

## Releases

[Dashboard source 2026.12.13](VERSION) targets Core `2026.12.43` and
Bridge `2026.12.8`. Verify each release and image digest before deployment.
[Cache](../docs/dashboard/cache.md#reading-the-bars) shows protected RAM
at active playback positions and optional rolling SSD activity.
The optional
[catalog maintenance](../docs/dashboard/usenet.md#catalog-maintenance)
report shows counts and growth from Core. It has no cleanup controls.
Inspect a [session timeline](../docs/dashboard/playback.md#session-timeline),
[track an import](../docs/dashboard/imports.md#keep-your-place) across
refreshes or open
[screen sharing](../docs/dashboard/interface.md#screen-sharing) for
aggregate views. Sharing changes the display only. Keep viewer access
private.

[Dashboard 2026.12.4](https://github.com/Dezoxy/flodni/releases/tag/dashboard-v2026.12.4)
introduced the redesigned views and separate rows for concurrent sessions.
Dashboard `2026.12.5` added a live pump marker in Playback when Core
supplies the position. Dashboard `2026.12.6` added selectable
[reader circles](../docs/dashboard/live-network.md#inspect-a-reader)
with measured file delivery, device labels and optional viewer names.

Dashboard `2026.12.7` added
[featured sessions](../docs/dashboard/overview.md#featured-sessions)
and made Dark mode the default for browsers without a saved theme.
Optional [Plex artwork](../docs/dashboard/playback-api.md#optional-plex-artwork)
requires a compatible Core, explicit opt-in and one extra viewer route.
Dashboard needs no Plex credentials.

Dashboard `2026.12.8` refined
[estimated coverage](../docs/dashboard/activity.md#reading-estimated-coverage)
in Playback and Live network. Both views expire slow-read warnings after
30 seconds. Live network keeps active paths connected through FUSE and
the reader split on desktop and narrow screens.

With a compatible Core, [Cache](../docs/dashboard/cache.md) shows engine
memory, waits and read-ahead gaps.
[Reliability](../docs/dashboard/reliability.md) compares confirmed torrent
plays by Core release and lists anonymous incidents. Bridge `2026.12.6`
supplies Usenet admission timings, mounted check results and removals
before staging. The Import trends view separates staging from final
client outcomes. Older sources still work with fewer measurements.

The [browser tests](../docs/dashboard/browser-tests.md) exercise up to
64 synthetic sessions. Verify the
[release pairing](../docs/dashboard/install.md#release-pairing) and
[image provenance](../docs/dashboard/releasing.md) before deploying.
