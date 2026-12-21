# 9. Let the library keep a release cold until read

Date: 2026-12-12

## Status

Accepted

Extends [2. Readability evidence](0002-readability-evidence-in-engine.md),
[3. File lifecycle API](0003-file-lifecycle-api.md) and
[8. Catch-up eviction](0008-catch-up-eviction.md).

## Context

One torrent can contain more episodes than the warmer's 4,096 file slots.
With two 4 MiB windows per file, 5,228 episodes would need about 40.84 GiB
before alignment, overlap and filesystem overhead. Filing the pack can
displace useful windows before anybody watches it. Skipping the add queue
alone leaves catch-up, retries, next-episode warming and automatic tail
completion free to request the same data.

The mount also serves scanners. A directory walk can use local metadata.
Opening a file has been enough to wake its torrent and start read-ahead.
Analysis may read a header, seek to an index or consume the entire file.
At the first read even a real player can lack a matching play webhook.

## Decision drivers

- Keep ordinary releases and existing clients working with their defaults.
- Give a caller one durable choice for a whole pack, including after a
  restart, without rewriting thousands of stubs on a policy change.
- Never reject a legitimate read based on a process name or a late webhook.
- Keep the engine's file identity, replacement checks and private tracker
  rules intact.

## Considered options

1. A series rule would follow a replacement. A stable series identifier
   is absent from many existing stubs. Matching titles risks applying one
   show's rule to another.
2. A flag per stub would make each file self-contained. Changing a pack
   would require thousands of writes and could leave siblings disagreeing
   after interruption.
3. A release rule uses the full info hash already shared by the library,
   engine and warmer. All files of one hash share the choice. Automation
   needs to repeat it for a different hash.

## Decision

Choose option 3. Store cold overrides in the existing SQLite state database
under the canonical hash. An absent override means normal operation. Load
them into memory before serving files. Use the existing library authority
for selecting the policy at add time and for changing a filed release.
Commit a cold override before its first stub can become a warming candidate.

Keep scheduling policy separate from the record of bytes actually served.
Exclude cold releases before recording queue entries, assessing catch-up
eligibility or requesting automatic fills. A cold episode cannot start a
next-episode fill or be its target. Invalidate outstanding work on a switch
to cold. Removal has separate semantics because it can delete cache data.
Switching back makes the release eligible under the existing settings.

Defer activation for a cold open until data is requested. Limit speculative
reads while the handle has no playback evidence. A probe can use existing
windows. Writing misses to the SSD before playback could trigger additional
requests to verify whole pieces, so skip that write. Keep the playback path,
including caching, seeking, playback protection and streaming read-ahead.
No new tracker, discovery mechanism or service participates.

Keep absolute episode numbering a separate import option. It maps an
explicit episode number into the requested season. The engine's file index
still identifies the bytes. Choosing a catalogue order belongs to the caller.

## Consequences

Cold files take up stubs, registry entries and torrent metadata. They do
not reserve cache space or count as a warming backlog. A first play may
wait for the swarm. Requests already issued to the engine can transfer data
after a switch. Clearing shared piece priorities could disrupt playback.
Real reads and failures remain observable even for cold files.

Discovery remains enabled. Analysis, an explicit probe, or the safety check
for a replacement can still fetch data. A long sequential analysis can
look like playback. No byte budget based on a scanner's name can reliably
separate them.

The policy depends on the state database. A binary that predates this
decision ignores the overrides and can warm the pack. See the
[operator guide](../../library/cold-releases.md#cold-releases) for migration,
scanner settings, retries and rollback.
