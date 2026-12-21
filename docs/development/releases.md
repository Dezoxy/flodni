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
