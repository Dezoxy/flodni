# 13. Checkpoint one explicit library preparation run

Date: 2026-12-14

## Status

Accepted

Extends [12. Verify local metadata](0012-verify-local-subtitle-metadata.md)

## Context

A library can hold many more titles than fit in the media cache.
Preparing a subtitle plan for an existing file can require peer traffic
even when its first few bytes are already on disk. A restart can interrupt
the operation after a piece request but before a plan is written.

## Decision

Let the daemon own one explicit snapshot of filed movie and TV identities.
Accept commands only from the daemon's own user through an opt-in Unix
socket in its state directory. Keep this operation off the network API.
Keep the current run in a separate, bounded bbolt file in the state
directory. A single worker records identity digests, progress and byte
accounting. It reconstructs paths from the current library and checks the
physical stub and cold policy again before publishing a plan.

Keep local verification independent of peer access. Only the explicit
peer phase can reserve a complete piece and request verified data.
Commit the reservation before the first network operation. Retain the
charge after an interruption. If observed torrent payload exceeds the
reservation for an attempt, charge the excess too. Restart with work
paused and require an explicit resume.

Use the existing planner and disk cache. Treat the job record as history.
Only a current identity match and a validated plan establish readiness.

## Consequences

The checkpoint cannot evict media or replace a plan. Keeping it on the
state volume includes it in any backup that covers that directory. A
restored checkpoint may predate requests already made. Reconcile its
budget with the operator's records before resuming.

The budget limits new requests by piece size. Shared reads can increase
the measured payload. Late replies, peer discovery and transport overhead
make that measurement unsuitable as a hard cap on wire traffic.
The operation does not notify the media server or update swarm verdicts.

## Related

- [Keep releases cold](0009-cold-releases.md)
- [Independent plan retention](0011-retain-subtitle-plans.md)
