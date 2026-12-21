# 23. Name Core releases and images explicitly

Date: 2026-12-20

## Status

Accepted

Supersedes only the Core tag format in
[6. Number releases by calendar](0006-calendar-versioning.md).
The calendar, monthly counter, immutable tags and `Breaking:` line remain
in force.

## Context

Core, Bridge and Dashboard share a repository and release independently.
Bridge and Dashboard identify the service in both their Git tags and
their image names. Through `v2026.12.28`, Core used the project name alone
for the image and a bare version for the tag. The binary also reports that
version to API clients and monitoring.

## Decision drivers

- Make the service identifiable in a tag list or a deployment manifest.
- Preserve the version format that API clients and monitoring consume.
- Keep existing image pins usable for rollback.

## Considered options

1. Keep the unprefixed Core tags and package. Existing deployments would
   need no edit, but Core would remain the exception among three services.
2. Give Core a service-specific tag and package. Consumers must update
   their image references once.

## Decision

Use option 2. The first planned annotated Git tag is `core-v2026.12.29`.
Its release title is `Flodni Core 2026.12.29`. The Core release remains
GitHub's latest release for the project.

Publish to `ghcr.io/dezoxy/flodni-core` with the exact `core-vYYYY.M.N`
tag after verifying the image digest and provenance. Publish no `latest`,
commit SHA or bare version aliases and no copy to the former package.
Keep the binary and API version at `vYYYY.M.N` by removing only the
`core-` prefix from the release tag.

## Consequences

The [Core workflow](../../../.github/workflows/ci.yml) must recognize
`core-v*` for new releases. Protect those tags and allow them in the
existing `release` environment alongside the protected historical `v*`
pattern. Leave all earlier tags and images intact. The naming change
requires no runtime configuration, mount or state migration.

## Risks

A consumer watching only the former package will miss new releases.
Follow the [Core image migration](../../deploy/upgrades.md#core-image-migration)
to verify the new digest, adjust update rules and retain a rollback pin.
The first release under this convention still needs publication and
verification before deployment.

## Related

- [Separate Bridge](0021-separate-bridge.md)
- [Separate Dashboard](0022-separate-dashboard.md)
