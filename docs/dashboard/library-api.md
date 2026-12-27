# Dashboard library API

**Implemented in source.** With
[Core configured](install.md#optional-sources), Dashboard
serves two read-only routes behind its viewer login.

| Viewer request | Fixed Core request |
|---|---|
| `GET /api/movies` | `GET /api/library/list?type=movies` |
| `GET /api/tv` | `GET /api/library/list?type=tv` |

Dashboard accepts no viewer query parameters. It sends its dedicated Core
`read` bearer to the same private origin used for summaries. A request
lists stubs on demand. No browser credentials travel upstream. There is
no background collection, artwork lookup, media read or torrent wake.
Responses use `Cache-Control: no-store`.

## Response

A synthetic TV response shows the available fields.

```json
{
  "items": [
    {
      "title": "North Wind S01E02",
      "size_bytes": 2147483648,
      "season": 1,
      "episode": 2,
      "linked": null,
      "warm_policy": "normal",
      "windows": "partial",
      "readability": "warmed",
      "read_age": "older"
    }
  ],
  "truncated": false
}
```

- Each entry represents one stub in Core list order. Dashboard accepts
  recognized movie or episode names only when the identifying suffix
  matches the stub. It strips the suffix, movie quality tags and extension.
  Unsafe, unrecognized or oversized labels become `Hidden title`. Labels
  are limited to 160 UTF-8 bytes. No fallback uses a directory name.
- `size_bytes`, `season` and `episode` are nonnegative, JavaScript-safe
  integers. Missing season or episode numbers become zero.
- `linked` reports whether a library symlink points at the stub. It is
  null when Core has no link inventory.
- `warm_policy` is `normal` or `cold`. An absent or unfamiliar policy
  string becomes `unknown`. Policy does not indicate cache occupancy.

Three optional fields retain only fixed values from the
[Core list](../library/stubs.md#listing-stubs). They require a positive
size, a hash in the expected format and an explicit positive file index.
Dashboard discards paths, hashes, indices and exact times.

| Field | Values |
|---|---|
| `windows` | `complete` or `partial` for the indexed start and end windows, `size_mismatch` on a size conflict |
| `readability` | `warmed` for a recorded swarm delivery, `present` for previously complete windows without a delivery time, `failed` for a failed warmup attempt |
| `read_age` | `under_day` or `older` for the last delivery with `warmed`, or the last attempt with `failed`. Exactly 24 hours counts as `older`. |

A size conflict suppresses history and age. Missing or unfamiliar values
give no evidence for that field. Older Core versions still work. These are
observations at list load. They make no claim of current playback readiness.

## Limits and failures

Movies and TV share one library request slot. Concurrent list requests
fail immediately. Core's five-second HTTP timeout and 16 KiB header limit
apply. The [library projection](../../dashboard/library.go) consumes a
JSON array of at most 32 MiB, with up to 64 KiB per encoded stub object.
Only the first 50,000 entries are returned. Further entries set
`truncated` to true. Dashboard validates the full list before responding.

An unconfigured Core leaves both routes absent (`404`). A busy slot,
redirect, timeout, malformed list or size limit violation returns a fixed
`502` response. No partial data or upstream error text is returned on
failure. A successful empty list has `items: []` and `truncated: false`.

Run `cd dashboard && go test -race ./...` for synthetic checks.
