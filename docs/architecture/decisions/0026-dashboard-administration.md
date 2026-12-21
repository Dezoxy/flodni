# 26. Consolidate browser access in Dashboard

Date: 2026-12-21

## Status

Accepted

Supersedes the choice of a separate operator panel in
[ADR 0022](0022-separate-dashboard.md) and the panel login design in
[ADR 0004](0004-scoped-authentication.md). Their independent releases
and scoped service tokens still apply.

## Context

Operators need to monitor playback, check all Bridge jobs and change
settings from one place. A title list capped at 200 jobs cannot supply
complete journal totals. A proxy admitting viewers to Dashboard can
admit more people than should be allowed to restart Core.

## Decision

Keep Dashboard optional and independently released. Serve the viewer
interface and the settings forms there. Bridge provides complete grouped
counts through its private read API. Core owns the settings, validation,
persistence and restart behaviour.

Require Dashboard's viewer login for everyone. For administration,
forward the proxy assertion only to fixed Core administration routes.
Core must verify the assertion on every operation against its startup
configuration, including a nonempty list of allowed email addresses.
Deny administration when that verification is unavailable. Check the
origin and restrict writes to JSON. Never put a Core admin token in
Dashboard or the browser.

A second password would leave Dashboard responsible for an additional
privileged credential. A proxy audience alone could grant every viewer
administrative access. Requiring a separate admin deployment would
increase operational work.

## Consequences

Changing the admin list requires restarting Core. Losing the proxy can
interrupt administration while the viewer and service APIs remain
available. Scoped tokens remain available to automation and recovery
tools on the private service network.

Qualify the replacement before retiring the Core panel and its login
cookie and the Bridge status page and its login. Deploy compatible
service versions before retiring the old entry points. Switch health
checks to liveness probes. A rollback must restore a compatible set
of images and access rules.
