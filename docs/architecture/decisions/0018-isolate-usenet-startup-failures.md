# 18. Isolate Usenet startup failures

Date: 2026-12-15

## Status

Accepted

Amends the startup and manifest recovery provisions of
[ADR 17](0017-embed-usenet.md). The reader formats, admission checks and
release selection boundary in that decision remain in effect.

## Context

Usenet and torrents share a daemon. The initial Usenet design could stop
the whole daemon on a bad provider file or corrupt saved manifest. A
failure in the optional reader should leave the existing torrent library
available when the daemon can safely start.

## Decision drivers

- Keep torrent playback available during local Usenet failures.
- Keep provider credentials and manifest data private.
- Keep healthy Usenet releases readable and retain damaged files for
  operator recovery.

## Considered options

1. Stop the daemon on any Usenet initialization failure.
2. Isolate Usenet initialization failures and retain the startup guards
   for authentication, reserved namespace collisions and unsafe paths.

## Decision

Use the second option. An unusable provider file or catalog disables the
Usenet subtree for that run. Skip individual invalid manifest entries
and serve the valid ones. Preserve the skipped entries on disk. Publish
new manifests atomically without replacing a path already on disk.

Apply the configurable catalog quota to new admissions and count regular
manifest files and temporary publish remnants toward it. Startup can load
existing valid manifests up to a separate absolute limit even if the
admission quota was lowered. Leave candidates that do not fit unopened.
Preserve recognized remnants for recovery. Report degradation and catalog
totals in the scoped API, startup log and aggregate metrics.

## Consequences

- Usenet startup status describes local readiness. Provider connections
  are lazy, so article checks and reads still establish availability.
- A damaged manifest needs operator recovery. Re-admission cannot replace
  it. Reaching the quota prevents new writes and keeps existing files.
- The host deployment process qualifies the signed artifact and controls
  activation. The reader's status contains no host, provider or release
  identifiers.

## Related

- [Usenet status and recovery](../../deploy/usenet.md#state-checks-and-rollback)
