# 8. Allow catch-up to evict never-played files

Date: 2026-12-12

## Status

Accepted

Amends [2. Record readability in Flodni, choose releases outside it](0002-readability-evidence-in-engine.md)

## Context

Catch-up fills windows for eligible files already in the library. With a
full cache, a catch-up pass stops even if the cached files have no recorded
plays and the remaining work includes a file with a confirmed play.

## Decision

Keep free-space-only catch-up as the default. The opt-in setting
`warm_catchup_evict_never_played` lets catch-up evict windows of files with
no recorded play. It requires the state database and at least one confirmed
play in the library. A play confirmed by the webhook or library confirm API
protects its file from catch-up eviction, including after the protection
period other cache writers use has expired.

Before waking a torrent, catch-up checks whether free space and eligible
victims can cover the missing windows without evicting or reserving space.
The fill waits for its first verified chunk before evicting. It evicts only
the whole files needed to fit the missing windows within the quota. Later
writes enforce the quota without further evictions.

## Consequences

Opted-in catch-up can continue past a full cache while enough eligible space
remains. Evicted windows may need to be fetched from the swarm on a later
play. Catch-up stops when it cannot make room under this policy.
