# Optional Dashboard fields

**Implemented in the Dashboard source client.** The
[projection](../../dashboard/sources_projection.go) rebuilds the response
from allowed fields. It accepts older snapshots without these additions.
Unknown object fields stay private. Required snapshot validation and the
256 KiB source response limit still apply.

## Core

Dashboard 2026.12.1 accepts a Core Git tag in the source `version` field
and returns the [binary version](core.md) through `GET /api/core`. For
example, `core-v2026.12.29` becomes `v2026.12.29` before Overview and
Service health read it. Existing `vYYYY.M.N` and `YYYY.M.N` versions pass
through unchanged. Development builds still appear as `dev`. Malformed
tags and other product prefixes fail validation. Bridge continues to
require an unprefixed version.

With opt-in support in Core, a visible, confirmed torrent session can
include a `player_label` string of up to 64 UTF-8 bytes. Dashboard applies
the session title character and privacy rules and rejects configured
credentials. A missing, malformed or unsafe label is omitted from the row.
[Playback](playback.md) and [Live network](live-network.md) use the current
sample only. Dashboard makes no additional request and saves no label
history. Anyone with viewer access to `GET /api/core` can see these labels.

The [storage projection](../../dashboard/projection_storage.go) adds
`cache` and `usenet` independently to `GET /api/core`. A malformed block
is omitted without hiding valid RAM, swarm, session or other storage
data. A missing block cannot establish that a component is disabled.

- `cache` reports disk quota, warm heads and tails, fill outcomes,
  evictions, drops and the volume guard. Tracked bytes require a ready
  cache. Whole-volume usage remains null.
- `usenet` reports local readiness, the configured connection limit,
  catalog, window cache and warmup. A ready library can also be degraded.
  Catalog usage requires `usage_known`. Window usage requires a ready
  cache. Unknown byte counts remain null and measured zeros stay zero.

## Bridge

The [history projection](../../dashboard/projection_history.go) adds
optional [Bridge history](../../bridge/README.md#dashboard-history) to
`GET /api/bridge`. It accepts at most 120 rows across 30 UTC dates ending
on Bridge's `today`. Rows run newest first, with one per date, application
and protocol. Each counter must be positive, valid for that protocol
and exactly representable as a JavaScript safe integer.

Only `ok` history can report observations. A malformed history object with
a valid date produces `degraded` with no rows. Without a valid date the
object is omitted. Either way, current jobs remain available. An empty
`busy` or `degraded` result cannot establish that no events occurred.

The [tests](../../dashboard/projection_test.go) use synthetic responses
for both sources. Run `go test -race ./...` from `dashboard/`.
