# File lifecycle API

[Documentation](../README.md)

The library routes on the control port use the existing authentication gate.
[ADR 3](../architecture/decisions/0003-file-lifecycle-api.md) covers the
file lifecycle. [ADR 9](../architecture/decisions/0009-cold-releases.md)
adds a [per-release warm policy](../library/cold-releases.md#cold-releases).

**Existing clients keep their defaults.** A legacy add of a normal release
without `replace` or `dry_run` keeps the v0.1.0 body with `hash`, `title`,
`type`, `files`, `already_present`, nothing else (a golden test pins it).

## Replace policy

`POST /api/library/add` takes `replace`:

| `replace` | When the registry already holds a different release of the episode |
|---|---|
| omitted, `always` | Replace it, after the readability read below. This is what an add did before. |
| `never` | Keep it; answer `kept`. |
| `if-better` | Replace only when the request's `quality_score` is greater than the stored one. A score of 0 is never better, so a caller that sends none cannot replace by accident. |

Flodni compares that one number and nothing else; which release is better
stays with the caller. A movie never replaces: a second release is a second
stub, whatever `replace` says. An unknown value is a 400.

The readability gate is not a policy: a replacing release that delivers no
data is a 422 under `always` and `if-better`, and the old files stay.

Two TV releases can share a filename when their full torrent hashes
start with the same eight characters. The same replacement rules and
[readability check](../library/replacement.md#replacing-a-release)
apply even when the path stays the same. A dry run reports the policy
decision without reading the incoming release. If an occupied path
belongs to a different release and its stub and registry entry do
not agree, the call returns 409. A concurrent change to that entry
or removal of the previous release can also cause a 409.

A single episode is decided under its episode lock before the engine is
contacted: a refused add makes no upload, no add, no metadata wait and no read,
so it never announces a private torrent. A season pack is decided per episode
once the torrent's file list is known, so a refused pack has paid the metadata
wait; it writes the allowed episodes and lists the refused ones.

A request that names `replace` or `dry_run` also gets:

| Field | Meaning |
|---|---|
| `decision` | `added`, `already_present`, `replaced` or `kept`. |
| `replaced` | The stubs this add replaced (or, in a dry run, would): `path`, `hash`, `file_index`. Omitted when empty. |
| `skipped` | Episodes the policy refused: `season`, `episode`, `reason`. Omitted when empty. |

`files` lists what this request wrote or, for `already_present`, what was
already there. A [pack retry](../library/cold-releases.md#file-a-large-tv-pack)
also includes matching entries from the previous attempt, including a
[verified legacy episode](../library/filing.md#filing-and-naming) kept
when the season folder contradicts a numeric guess. Callers can link each
`fuse_path` once.
A refused episode is in `skipped`, never in `files`. A `kept` answer is 200
with `"files": []`, including a pack with every episode refused. Status is
201 only when something was written. An unchanged retry, `kept` and a dry
run are 200.

After a replacement, `replaced[].path` can also occur in `files[].path`.
Use the previous `hash` and `file_index` to identify the displaced file.
Never delete a path just because it appears in `replaced`. It can already
serve the new release.

If a new pack has no identifiable episode after conflicting guesses are
excluded, the add returns 422. An add returns 409 if the verified legacy
choice changes between planning and writing. Check the existing mapping
before retrying.

## Dry run

`dry_run: true` answers the decision from the stubs on disk and the registry
and does nothing else: no engine call at all (no `.torrent` upload, no add, no
metadata wait, no read), no stub or registry row written, no warm on add, no
media-server scan. The answer carries `"dry_run": true` and
`"readability": "unchecked"`, because it never asks the swarm, so a plan can
still fail the real add's readability gate. No `files` entry has a `fuse_path`;
each names the path the stub would get, with the request's `file_index` and a
size of 0. It works for a single episode or a movie; a season pack is a 400,
because its episodes are known only from the torrent's file list.

## State of a file

`GET /api/library/file?hash=&file_index=` reads one file. It combines the
stub, the registry row, the release policy and the daemon's file state.

```json
{"hash": "...", "file_index": 3, "state": "played", "warm_policy": "normal",
 "stub": {"path": "...", "fuse_path": "...", "size": 1234, "type": "tv",
          "season": 1, "episode": 2},
 "registry": {"episode_key": "...", "quality_score": 42, "source": "api"},
 "warm": {"readability": "warmed", "cache": "cached", "queued": false,
          "failed_attempts": 0},
 "played_at": "2026-11-14T08:00:00Z", "protected": true,
 "evicted": false, "confirmed": false}
```

The facts are independent (a file is warm and played at once); `state` is one
word for the first that applies: `confirmed` (a session is open on the file and
a webhook confirmed it), `evicted` (the windows were evicted), `played` (a play
inside the protection window), `warm` (readability `warmed` or `present` and
cache `cached`), `warming` (queued, no outcome yet), `added`. `registry` is
`null` for a movie. A file no stub links to is a 404: replaced and removed
files are not kept, their rows go with their torrent. The state reads three
stores written at different times, so a file can be `added` a moment before it
is `warm`.

## Checking swarm readability

### Single-file action previews and dispatch

`POST /api/library/file-action/preview` needs the `read` scope. It looks up one
existing physical stub without opening the mount, waking the torrent or reading
the swarm. Its JSON body contains `action` (see below), `hash` (40 lowercase
hexadecimal digits), `file_index` (the current 1-based GoStorm ID) and `path`
(the exact mount-relative MKV stub path, with its `movies/` or `tv/` prefix).
The response echoes the identity and gives `size`, `eligible`, `reason` and a
`preview_id` stable across unchanged inputs and observed state. For a repair
it also gives the candidate `replacement_file_index` when one is eligible.

Use `POST /api/library/file-action/<action>` with the same identity and
`preview_id` to dispatch. Omit `action` from this body. Both routes require
scoped authentication mode and dispatch requires the `file_action` scope.
The receipt binds the request to the previewed identity, stub and observed
state. It is reproducible and is not an approval credential. A changed or
ineligible target returns 409. A competing operation may return 429.

| Action | Eligibility and outcome |
| --- | --- |
| `retry-warmup` | A normal-policy file with the exact stored index and size can enter the existing warmer queue when warm on add is enabled. `status: "queued"` confirms admission only. The worker may warm just its head and tail windows, and may give up if the quota has no room without evicting other files. |
| `evict-cache` | Removes the named file's existing head and tail windows, subject to open-handle, play and fill protection. Returns `status: "evicted"` and the allocated bytes removed. If one window is removed and the other unlink fails, returns `status: "partial"` with the bytes removed. |
| `repair` | Repairs index drift within the same stored torrent when the current index is missing or has the wrong length and exactly one stored file matches the stub's size and its normalized basename matches the stub. Dispatch requires a verified scoped read of the candidate at the same live engine path and index and repeats the identity and state checks before atomically replacing the stub. An inconclusive read, including a cache-only result, leaves the stub in place. `status: "repaired"` confirms the new index was published. |

These routes operate on the physical Flodni stub and its cache windows.
Repair cannot recreate a missing stub or Arr link, change the torrent, choose
between ambiguous candidates, or prove a complete file is readable. The live
probe reads a bounded range to verify the candidate.

### Mounted torrent header check

`POST /api/library/readiness` is off by default. To enable it, set
`torrent_import_readiness` to `true` in `config.json` and restart Core.
It requires scoped authentication and the `library` scope. After the
normal control gate, the route returns 404 when disabled or running in
open or legacy token mode. Set the switch back to `false` and restart
to disable it. Enabling this route allows every scoped library caller
to request checks against matching filed torrents.

The [Core helper](../architecture/decisions/0025-torrent-import-readiness.md)
needs Linux with `openat2`, access to `/proc`, an absolute mount and
stub root without symlinks, and a writable state directory supporting
file locks. Core creates up to two empty `readiness-*.lock` files
there. Leave them in place. A running helper inherits its slot lock
so restarting Core cannot replace a stuck child with another reader.
An earlier Core ignores the switch and can drop it on a config save.

Send one JSON object per physical video, at most 4,096 bytes. Use the
full lower-case hash and the matching file's one-based `file_index`,
`size` in bytes and relative `fuse_path` from the Core add response.
Use the original virtual name even for a combined episode staging alias.
Invalid requests, including duplicate or unknown keys, return 400.

```json
{"hash":"0123456789abcdef0123456789abcdef01234567","file_index":1,"size":52428800,"fuse_path":"movies/Example_1080p_01234567.mkv"}
```

A valid request returns HTTP 200 with one field, for example
`{"outcome":"sampled"}`. Core checks the filed identity and asks a
local helper for the first 4,096 bytes through the mount, or the whole
file if smaller. The special FUSE handle uses verified local data only.
It starts no playback session, warmup or swarm fetch. No media bytes
leave Core. Subtitle filtering can require additional local metadata.

| Outcome | Meaning |
| --- | --- |
| `sampled` | The requested header was readable at the time of the check. |
| `busy` | A check for this hash or the two available slots were already in use. |
| `timeout` | The five-second deadline elapsed or the caller cancelled. A blocked helper holds its slot until reaped. |
| `mismatch` | Core could not confirm the requested file identity or length. |
| `unavailable` | Core could not sample the header, for example during playback or when verified data was absent. |

Only `unavailable` can include the optional `X-Flodni-Readiness-Reason`
response header. The JSON body still has just the outcome.

- `playback_guard` means the playback check stopped the open or read.
- `missing_header` means Core could not supply verified local header
  bytes. Data may be absent or fail local verification.
- `helper_failure` means Core could not set up or run the helper, for
  example when its mount root was unavailable or was not a FUSE mount.

Older versions and failures without a known cause omit the header.
Missing metadata for a subtitle overlay alone does not establish a
missing header. No reason contains a file identifier or error text.

An inconclusive result cannot establish swarm failure. A successful
sample cannot confirm a later import, complete playback or the path
mapping inside a separate client container. Cold files can remain
unavailable until another operation supplies verified local data.
This check never turns on warming or overrides a cold policy.

### Scoped swarm probe

`POST /api/library/probe` on the control port tests whether the swarm
can supply data for a filed torrent. It requires the `engine` scope or
the legacy bearer token. Without authentication configured it refuses
the request. Send the full hash and relative `fuse_path` from the same
entry of `GET /api/library/list`.

```json
{"hash":"0123456789abcdef0123456789abcdef01234567","fuse_path":"movies/Example.mkv"}
```

Flodni checks the stub against the hash and uses only the stored torrent.
It reads up to 1 MiB near the middle of the file through the engine.
The probe skips the mount and embedded subtitle processing. It starts no
playback session and returns no media bytes. Check playback through the
mount separately if you need to verify the view a player receives.

The server admits up to three concurrent probes and one per torrent.
It returns HTTP 429 when busy. Allow 75 seconds for the stored wake and
read. A failed verdict requires 25 seconds waiting for data without
progress. A completed check returns HTTP 200 with the hash, an `outcome`
and a `reason`.

| Outcome | Meaning |
|---|---|
| `served` | The range verified with fresh swarm delivery (`verified`). Clears the failure streak. |
| `failed` | The engine recorded a stalled read with `no_peers` or `timeout`. The failure source is `probe`. |
| `inconclusive` | No reliable verdict. Examples include an already cached range, partial progress, missing state or a cancelled request. |

Treat a rejected request, transport error or unrecognised response as
inconclusive. Back off before retrying. An inconclusive result provides
no reason to replace a release.

## Confirming a play

`POST /api/library/confirm` with `{"hash": "...", "file_index": 3}` records a
play of the file by hand: it clears the file's eviction mark and writes the same
played mark a play webhook writes, so the file is protected from the first
rounds of quota eviction for `played_protection_days`. It answers with the
file's state. A repeat is a 200 and renews the played time. An unknown file is a 404.

It records the play and nothing else: it confirms no session and counts no
playback start, so the reader budget's hold on an unconfirmed session is not
lifted (only a webhook does that). `flodni_played_marks_total{source}` counts it
as `manual`, the webhook's marks as `webhook`.

**It fails closed.** With `api_token` unset the control port is open to anyone
who can reach it, and a play mark changes what eviction protects, so the route
answers 403 and records nothing. With a token, anyone holding it can protect
any file. The library probe also requires authentication.

The gate is the token the control server was started with, the same value the
bearer middleware enforces, including the `FLODNI_API_TOKEN` override: never the
live config. With no token at start, `POST /api/config` refuses to set or
change `api_token` (403), so confirm stays 403 until the service is started
with a token. Other settings still save on an open port, so set `api_token`
before exposing it.
