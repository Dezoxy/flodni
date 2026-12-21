# 21. Run Flodni Bridge separately

Date: 2026-12-17

## Status

Accepted

## Context

Sonarr and Radarr choose releases. They expect a download client to
accept jobs, report progress and expose a directory for import. Flodni
admits releases and serves byte ranges through FUSE. Once the importer
creates a library link, playback needs no download client.

## Decision drivers

- Keep client credentials and staging permissions outside the daemon.
- Let operators update a client adapter without unmounting active files.
- Test changes to both sides of the HTTP contract in one repository.

## Considered options

1. Embedding the adapters in the daemon saves a process and an HTTP hop
   during admission. It ties client updates to filesystem restarts.
2. A separate repository gives maintainers independent access control.
   It also splits reviews of changes to the admission contract.
3. A companion in this repository has an independent runtime and shares
   source history with the daemon.

## Decision

Choose the companion. Keep the existing Python adapters and import
helper in `bridge/`. Give the bridge its own image and calendar tags.
The core remains usable on its own. In the core views the bridge is
part of external library automation. It calls the scoped HTTP APIs.

The bridge owns its job journals and staging links. Flodni owns torrent
state, manifests and the mount. Removing a completed job must leave the
library target intact. The importer runs with the media application.

## Consequences

Operators maintain one additional service and must map absolute paths
consistently. They can roll back a compatible bridge independently.
The client protocol version responses stay separate from build versions.

## Risks

A restart during admission can interrupt a job. Drain work before an
upgrade. A consumer that loses a rejection code can hide the difference
between a malformed declaration and an unavailable article. Use fixed
codes and test the fallback for older or unfamiliar responses.

## Related

- [Bridge setup](../../bridge/setup.md) and
  [operations and recovery](../../bridge/operations.md)
- [Scoped authentication](0004-scoped-authentication.md)
- [Calendar versioning](0006-calendar-versioning.md)
