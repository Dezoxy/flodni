# Dashboard review of Tiramisu v1.14.8

**Finished source review.** This compares the
[upstream release](https://github.com/MrRobotoGit/tiramisu/tree/v1.14.8)
with Flodni. No upstream code ran and no code or assets were imported.
The [dashboard roadmap](../roadmap.md#dashboard) tracks implementation.

**Implemented in source.** [Flodni Dashboard](contracts.md) is a third
service with its own version and release cycle. Its original, read-only
[interface](interface.md) takes visual cues from Tiramisu.

## What upstream does

| Feature | Source at v1.14.8 | Implication for Flodni |
|---|---|---|
| Speed history, torrent list, active streams, piece strips, services and logs | [Dashboard page][page] and [handlers][handlers] | The page also offers scheduler controls, stream termination and library cleanup. Keep writes and raw logs out of the viewer. |
| Animated swarm and client view | [Swarm renderer][swarm] and [route wiring][wiring] | [Live network](live-network.md) shows aggregate flow without peer addresses and separate circles for visible confirmed file sessions. |
| Periodic health and speed collection | [Collector][collector] and [media server discovery][discovery] | The collector starts with the app and ticks every 2.5 seconds. Depending on configuration it can query a public IP service, send LAN broadcasts and fetch Plex sessions. Keep that collector out of Flodni. |
| Shared navigation, theme and settings | [Navigation][rail], [embedded assets][assets] and [settings][settings] | Reuse the idea of consistent navigation across screen sizes. Preserve separate viewer and operator permissions. |
| Visual catalog and artwork | [Library routes][library] and [poster cache][posters] | Displaying artwork can cause remote requests and local cache writes. Plan for missing artwork without contacting providers. |

## Flodni sources considered during the review

The earlier [dashboard removal](../roadmap.md#trim-to-the-streaming-core)
still applies to the upstream collector. These were candidate inputs.
An existing [route](../../internal/daemon/routes.go) can do work
or include sensitive fields even when it accepts only a GET.

| Question | Existing source | Limit on interpretation or use |
|---|---|---|
| Is Core active? | [Prometheus counters](../../internal/daemon/metrics_prom.go), [JSON metrics](../../internal/daemon/main.go) and [health checks](../../internal/daemon/health.go) | Select individual counters. JSON metrics walk active torrents and include the config path. Health checks probe the mount, engine and state database. A dashboard refresh must not trigger those probes. |
| Is the swarm delivering? | [Swarm snapshot](../../internal/daemon/swarm_signal.go) | The existing 15-second snapshot covers open torrents. Missing observations or unknown seeder counts must stay unknown. A peer count cannot establish playback. |
| Where did a read stall? | [Sessions](../../internal/daemon/sessions_api.go) and [bytes ahead](../../internal/daemon/session_ahead.go) | Use first-byte delay, confirmation, stalls, last read and frontier. The contiguous scan is capped at 1 GiB. Keep paths and hashes out of viewer responses. |
| How much is cached? | [Warmup gauges](../../internal/daemon/metrics_prom.go) and [file health](../../internal/daemon/torrents_health.go) | Separate RAM, tracked disk bytes, reserved space and window readiness. Disk usage is approximate. Eviction changes cached coverage independently of swarm readability. |
| Did the client import it? | [Bridge job status](../bridge/dashboard.md#current-journal-status) and [daily counts](../bridge/history.md#daily-bridge-counts) | Staging only prepares links. One final job can have several history rows. The existing 30 UTC days of counts cannot explain an individual release. |
| Is Usenet ready? | [Usenet status](../../internal/daemon/usenet_status.go) and [catalog totals](../../internal/usenet/catalog.go) | Local state describes readiness and pressure. It cannot prove article availability. Show trends only for recorded observations and never initiate article checks or downloads. |
| What is in the library? | [Library list](../../internal/library/manager.go) and [Dashboard Settings](administration.md) | Listing walks disk stubs and returns paths and identifiers. Keep enumeration out of live refresh. Full titles and episode names need a view that excludes raw paths and hashes. |

## Asset provenance

The [upstream licence][licence] identifies GPLv3 and refers to
[NOTICE][notice] for vendored components. The [bundled fonts][assets]
have separate SIL Open Font License 1.1 texts for [Inter][inter] and
[Source Code Pro][source]. They specify copyright and licence notices for
redistribution. The latter reserves the name `Source`. The optional
[peer geolocation data][geo] is DB-IP Lite under CC BY 4.0.

Use original graphics, local styles and system fonts. Leave out upstream
branding, screenshots, scripts, fonts, location databases and fetched
artwork. Keep [Flodni's attribution](../../NOTICE) intact. Review the
source and terms of any proposed asset before including it.

## Boundaries in Flodni Dashboard

- Use HTTP Basic authentication for the read-only viewer behind a private
  HTTPS proxy. Require a verified, allowlisted proxy identity for
  [administration](administration.md). Preserve
  [scoped access](../deploy/authentication.md#the-scopes).
  The existing `library` scope also permits writes.
- The [library](movies-tv.md) shows recognized stored labels with local
  placeholders. [Imports](imports.md) uses fixed reasons. Raw addresses,
  paths, hashes, tracker URLs, secrets and management actions stay private.
- [Player labels](playback-api.md) are off by default. When enabled on
  Core, they come from authenticated Plex webhooks. Core stops returning
  each label 30 minutes after its event. The next session sweep clears
  the expired label from RAM unless a summary read clears it first.
  No extra Plex queries or discovery run.
- Add no background collectors, active probes, LAN broadcasts, public IP
  lookups, external analytics or CDN dependencies. Viewing the dashboard
  must not wake torrents, scrape trackers, open media or fetch articles.
  [Optional backdrops](playback-api.md#optional-plex-artwork) come from
  Core's in-memory results. Plex can fetch artwork from its providers as
  part of Core's separate opt-in background work.
- [Dashboard releases](releasing.md) are separate from the
  [independent Core and Bridge releases][separate]. The bounded
  [projection](projection.md) accepts older summaries without optional
  fields. [Live network](live-network.md) clears stale swarm figures.

[separate]: ../architecture/decisions/0021-separate-bridge.md
[page]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/monitor/dashboard/dashboard.html
[handlers]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/monitor/dashboard/handler.go
[swarm]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/webui/swarm.js
[wiring]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/app/run.go
[collector]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/monitor/collector/collector.go
[discovery]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/catalog/mediaserver/discovery.go
[rail]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/webui/rail.html
[assets]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/webui/webui.go
[settings]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/app/settings.html
[library]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/libraryview/handler.go
[posters]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/libraryview/poster.go
[licence]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/LICENSE.md
[notice]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/NOTICE
[inter]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/webui/fonts/LICENSE-Inter.txt
[source]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/webui/fonts/LICENSE-SourceCodePro.txt
[geo]: https://github.com/MrRobotoGit/tiramisu/blob/v1.14.8/internal/geoip/geoip.go
