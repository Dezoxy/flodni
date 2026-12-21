# 22. Run Flodni Dashboard separately

Date: 2026-12-20

## Status

Accepted

This record describes the design. The [roadmap](../../roadmap.md) tracks
implementation and qualification separately.

[ADR 0026](0026-dashboard-administration.md) supersedes the panel
access decision.

## Context

A viewer needs to distinguish an idle swarm from a missing sample and
a staged release from a confirmed import. Core observes streaming and
owns the mount. Bridge observes filing and client history. Neither
service should depend on someone running a dashboard.

## Decision drivers

- Keep viewer access separate from configuration and download credentials.
- Avoid waking dormant media or generating network traffic to measure it.
- Allow a UI upgrade or rollback during playback.

## Considered options

1. Restoring the embedded dashboard would couple UI releases to Core.
   Its previous collector also ran when nobody was watching.
2. A separate service can request bounded observations on demand and
   keep source credentials out of the browser. It adds a process and
   requires compatible HTTP contracts across releases.

## Decision

Run `flodni-dashboard` as a third, optional, unprivileged container.
Use the Go standard library and local assets. Release it independently
as `ghcr.io/dezoxy/flodni-dashboard` with `dashboard-vYYYY.M.N` tags.

Serve a dedicated HTTP Basic viewer behind a private HTTPS proxy.
Dashboard reads Core and optionally Bridge through the
[viewer and source contracts](../../dashboard/contracts.md). Keep
configuration changes in Core's separately authenticated operator panel.

## Consequences

Dashboard needs no mount, journal or provider credentials. Stopping it
leaves playback and imports running. Operators maintain another image,
proxy origin and set of secrets. A missing Bridge must leave Core visible.

## Risks

A viewer can learn what people watch. Restrict the audience and keep
titles and device names out of logs. A stale sample can look current
even after a successful refresh. Display its age and mark missing data
as unknown.

## Related

- [Scoped authentication](0004-scoped-authentication.md)
- [Calendar versioning](0006-calendar-versioning.md)
- [Separate Bridge](0021-separate-bridge.md)
