# Dashboard library API

**Implemented in source.** With
[Core configured](../../dashboard/README.md#optional-sources), Dashboard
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
      "warm_policy": "normal"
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
