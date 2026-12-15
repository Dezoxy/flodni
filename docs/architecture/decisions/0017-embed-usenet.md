# 17. Embed an optional Usenet reader

Date: 2026-12-15

## Status

Accepted

## Context

The operator wants a second on-demand source behind the same mount and
binary. Indexer search, language, release choice and fallback remain with
library automation under [ADR 2](0002-readability-evidence-in-engine.md).
A torrent has an info hash and pieces. An NZB names articles. Its segment
byte counts include encoding overhead, so they cannot locate a playback
offset in decoded media.

## Decision drivers

- Keep torrent discovery, privacy, cache identity and recovery independent.
- Preserve seekable reads without downloading or unpacking an entire post.
- Keep provider credentials and message IDs out of links and panel settings.

## Considered options

| Project | Fit for this deployment |
|---|---|
| [nntppool v5.0.2](https://github.com/javi11/nntppool/tree/v5.0.2) | MIT Go module. Exposes pooled TLS, cancellation, writer output, part metadata and CRC. Flodni owns the mapping to files. |
| [AltMount](https://github.com/kipsilabs/altmount/tree/v0.4.0) | MIT Go application with archive handling, a SAB-compatible API and WebDAV. Best standalone alternative. It needs another catalog and service. Its current main branch also uses nntppool v5. |
| [Nuvio Usenet Engine](https://github.com/NuvioMedia/nuvio-usenet-engine/tree/aaaf67ef1fd08db4c8e6202816f7a2d51ae10452) | GPLv3. Its session API supports seekable streams and archives. Its engine lives under Go's internal boundary and depends on local module replacements. |
| [Decypharr](https://github.com/sirrobot01/decypharr/tree/v2.7.2) | MIT gateway with several protocols and storage backends. Duplicates the automation bridge and mount. |

## Decision

Use the pinned pool in a dedicated package. Parse a small subset of NZB
with Go's XML decoder to bound the number of records and reject ambiguous
input before calling the provider. Store immutable manifests keyed by
SHA-256 of their normalized contents. Publish the entire release after
the endpoint articles validate and STAT confirms every selected article.
Verify each part when read. A missing part fails that read. Changing to another
release under an open file could splice different cuts of a movie.

## Consequences

The mounted namespace stays stable across restarts without network access.
Torrent-only APIs and jobs have no synthetic hashes to interpret. Usenet
does not inherit their warmup, repair, subtitle or playback controls.

The pinned yEnc wrapper depends on native archives. Review their provenance
and test each target architecture when upgrading the Go module. The first
version accepts a subset of posts. Measure admission and playback success
before making this the normal route.

## Risks

A provider may expire individual articles. A checked prefix and tail do
not guarantee complete playback. A corrupt manifest stops enabled startup.
The [operator guide](../../deploy/usenet.md) covers recovery and rollback.
