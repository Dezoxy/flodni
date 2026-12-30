# Embedded Usenet

**Implemented, opt-in.** A library caller can submit a raw NZB and read
direct posts or supported split RAR videos from the existing FUSE mount.
Stored encrypted RAR videos require a separate archive recovery key.
The provider receives availability requests and article reads over TLS.
Search, category mapping, release ranking and library symlinks belong
to the caller. No extra daemon, WebDAV mount or indexer client runs
inside Flodni.

See [Usenet future improvements](../ideas.md#usenet-future-improvements)
for proposed integration tests, recovery rules and cache experiments.

## Enable on an isolated instance

1. Enable control authentication. Give automation a named token with
   `library` scope. The legacy bearer token also works but grants admin.
2. Create the physical stub root without an entry named `usenet`. Set
   `FLODNI_USENET_CONFIG` to an absolute path to a separate read-only
   secret file outside the physical source. Use a regular file readable by the
   daemon, mode 0600 or 0400. The expected JSON shape is below. Supply
   the provider's actual TLS address and credentials at deployment.
3. Restart the daemon. An unset `FLODNI_USENET_CONFIG` leaves the feature
   off. An invalid provider file or unusable catalog keeps Usenet offline
   while the torrent service starts. Missing API authentication, a
   conflicting physical `usenet` entry or unsafe paths still stop startup.
4. Read [Usenet status](#usenet-status) and validate a permitted fixture
   before adding clients. NNTP connections open on demand. Verify
   provider login and article availability separately from local status.

```json
{
  "address": "news.example.org:563",
  "username": "<account>",
  "password": "<secret>",
  "connections": 4,
  "catalog_quota_bytes": 134217728,
  "identify_obfuscated": false
}
```

Both numeric settings are optional. `connections` accepts integers from
2 through 8 or exactly 12 and defaults to 4. For totals from 2 through 8,
playback gets half the slots rounded up. Setting `"connections": 12` opts
into ten playback slots and two maintenance slots. Admission, rechecks
and prefetch share the maintenance pool.
`catalog_quota_bytes` accepts integers from 1 through 2147483648 (2 GiB)
and defaults to 134217728 (128 MiB). The optional `identify_obfuscated`
setting accepts one JSON boolean and defaults to `false`. See
[Identify an obfuscated direct post](#identify-an-obfuscated-direct-post).
Remove the setting before rolling back to a binary that does not recognize it.

Playback slots govern concurrent article fetches. Multiple viewers can reuse
a cached article or share an in-flight fetch, and uncached reads may queue.
Ten streams averaging 50 Mbit/s each need 500 Mbit/s of aggregate media
throughput before protocol overhead. Provider throughput, network capacity,
bitrate peaks and seeks all affect whether ten viewers can play smoothly.
To roll back to an older binary, set `"connections": 4` in the provider
config before starting it. Versions that accept only 2 through 8 reject 12
and report Usenet as degraded.

TLS requires a trusted certificate matching the host, with TLS 1.2 or
later. Keep the control port private. Use a protected network or HTTPS
proxy for the bearer token and NZB. Serve media only to trusted clients.
Qualification and activation of a signed deployment artifact belong to
the host's deployment process. Use this API to verify local readiness
after activation and keep host and provider identities in private records.

## Enable encrypted archives

1. Generate a random 32-byte archive recovery key and back it up separately
   from the catalog and provider credentials. Use the same key when restoring
   that catalog. This key is independent of the password in an NZB.
2. Store the key as 64 hexadecimal digits, optionally followed by one line
   feed. An all-zero key is rejected. Use a regular file with mode `0400`
   and make it readable by the daemon's user. Keep it outside the physical
   source and daemon state directories, with no symlinks in its path. The
   state directory includes the backed-up Usenet catalog. In a container,
   expose it as a read-only file and use its absolute path inside the
   container for `FLODNI_USENET_ARCHIVE_KEY_FILE`.
3. Restart the daemon and check [Usenet status](#usenet-status). Confirm
   `ready` and `archive_key_ready` are true before testing an encrypted
   fixture. The key is read only at startup. Keep its value out of the
   environment, the provider JSON, Dashboard and diagnostic output.

Leaving the archive key path unset allows direct posts and clear archives.
It also leaves saved encrypted releases locked. An invalid or missing
key file outside the source leaves the clear catalog and torrent service
available when other startup checks pass. A configured path in the source
directory stops startup, including paths that resolve there through an
alias. This guard applies even when Usenet is disabled or the key file is
missing. A key file in daemon state makes encrypted support unavailable
and leaves clear releases readable. Use the original key from outside both
directories to recover sealed entries. Flodni does not rotate keys or
rewrite old manifests automatically.

## File a release

Send `POST /api/library/nzb` with `Authorization: Bearer <token>` and the
raw, uncompressed XML body. Use `Content-Type: application/x-nzb`. The
caller downloads the NZB at the indexer. Flodni accepts no download URL,
indexer key, destination path or multipart form on this route.

A 201 response includes an immutable release ID and the relative mount
path and decoded length of each file. The ID below is abbreviated.

```json
{"id":"…","files":[{"path":"usenet/…/video.mkv","size":734003200}]}
```

Join each path to the mount root. Verify that the result plays before
replacing any working link. Replaying a successful upload probes the
articles again and reuses the same manifest if its contents match.

| Response | Caller action |
|---|---|
| 400, 413, 422 | Reject malformed, oversized or unsupported input, including any confirmed missing selected article. Try another eligible release. |
| 401, 403, 404 | Check credentials, scopes, version and feature flag. |
| 409 | A manifest already occupies the destination. Preserve and inspect it before retrying. |
| 429 | One admission is in flight. Respect Retry-After. |
| 502, 504 | Check provider and storage health. Failures can be temporary. Avoid mass blocklisting. |
| 503 | Usenet is configured and unavailable. Check Usenet status before retrying. |
| 507 | Check catalog usage and state disk capacity. |

### Temporary probe failures

Only `POST /api/library/nzb` can include `X-Flodni-NZB-Failure` on HTTP 502
or 504. This optional header carries one fixed value from an article body
or availability probe.

- `provider_timeout` indicates an NNTP response deadline or a network
  timeout. A local slot wait, dispatch timeout or expired admission budget
  alone does not establish a provider timeout.
- `provider_other` indicates an invalid article body or STAT response,
  a protocol or checksum failure, or an explicit NNTP service fault.

Treat an absent, repeated or unknown value as inconclusive. Older Core
versions omit the header. Authentication, storage and local queue failures
carry no provider classification. The header excludes provider replies,
article IDs and credentials. It does not change the status, body or retry
policy. A confirmed missing article still uses HTTP 422 and the rejection
reason `article_missing`. The library recheck route omits this header.

### Rejection reason header

Flodni includes the optional `X-Flodni-NZB-Reason` response header when it
can classify a rejection. The HTTP status and existing response body keep
their original meaning. The header uses fixed codes and excludes input,
filenames, article IDs, credentials and provider replies. Clients should
handle an absent or unrecognized code using the existing status rules.

| Codes | What Flodni found |
|---|---|
| `nzb_invalid`, `nzb_too_large`, `nzb_body_unreadable`, `nzb_segment_gap` | Invalid or unreadable request, oversized input, or noncontiguous NZB segment numbers. |
| `nzb_subject_unsupported`, `nzb_no_supported_video`, `nzb_mixed_layout`, `nzb_archive_volumes`, `nzb_password_layout` | The NZB declaration does not describe a supported selection. |
| `boundary_geometry`, `boundary_video_signature`, `plaintext_video_unverified` | The verified articles do not prove the expected byte layout, video signature or clear video. |
| `archive_header`, `archive_member`, `archive_compression`, `archive_span`, `archive_tail` | The archive headers, selected member, storage method or byte offsets do not meet admission rules. |
| `archive_encryption`, `archive_password_unavailable`, `archive_password_unverified`, `archive_kdf_limit` | Flodni could not establish supported encrypted access using the NZB password and its configured key. |
| `manifest_layout` | The verified selection does not form a valid manifest. |
| `article_missing` | The provider confirmed at least one required article is absent. |
| `article_unconfirmed`, `article_invalid` | The provider did not establish availability or returned a body that failed validation. Investigate before rejecting the release. |

For two HTTP 422 reasons, Flodni can also send `X-Flodni-NZB-Detail`.
Ignore a missing, repeated, unknown or mismatched detail. It never changes
the parent reason or retry policy.

| Reason | Detail | What Flodni found |
|---|---|---|
| `nzb_no_supported_video` | `samples_only` | The only recognized videos were samples, possibly alongside sidecars. |
| `nzb_no_supported_video` | `sidecars_only` | Only PAR2, SFV or NFO names were recognized and no other names appeared. |
| `nzb_no_supported_video` | `unknown_suffix` | At least one name had an unrecognized suffix. |
| `nzb_no_supported_video` | `opaque_or_ambiguous` | A name was unsafe, lacked a usable suffix or had ambiguous trailing text, or the optional PAR2 identification failed. |
| `archive_header` | `signature` | The prefix did not match a supported RAR signature. |
| `archive_header` | `truncated` | The probed bytes did not contain a complete signature or main header. |
| `archive_header` | `checksum` | The main header failed its checksum. |
| `archive_header` | `unsupported_flags` | The main header flags fall outside the supported split archive format. |
| `archive_header` | `volume_mismatch` | The header's volume marker or number disagrees with the expected position. |

Flodni validates the NZB declaration before any provider request. With
identification enabled, an eligible opaque post can still fail with
`opaque_or_ambiguous` after the index or first media article is read.
Provider errors retain their own classification. Opaque names take
precedence over unknown suffixes, which take precedence over samples.
RAR details use only the existing probes. A short probe alone cannot
establish that an article is missing.

A segment numbering gap is evidence about the NZB declaration. A confirmed
article miss is evidence from the provider. The availability check can also
return the article reason codes while preserving its existing JSON status
and HTTP responses.

## Local manifest lookup

`POST /api/library/nzb/lookup` requires the `library` scope. Send a JSON
object containing only `id`, the 64 lowercase hex characters from admission.
The request limit is 1 KiB. Core returns the same release ID and selected
file paths and sizes as admission, with HTTP 200 and
`Cache-Control: no-store`. This reads the loaded catalog only. It never
submits an NZB, checks articles or contacts a provider.

Only HTTP 404 with `{"status":"absent"}` means the release was absent from
the loaded catalog. An older Core or disabled Usenet can return a different
404. Invalid input returns 400. A missing entry in an incomplete catalog
or an unavailable catalog returns 503. Loaded entries remain visible.
See [Bridge recovery](../bridge/operations.md#interrupted-submissions).

## Availability before and after import

After layout probes, Flodni sends NNTP `STAT` for every required article,
including any already cached. It requires a positive 223 reply naming
the same article. Unselected samples and sidecars are excluded. The
maintenance pool pipelines up to 16 checks per connection. Both the default
and the 12-connection profile allow up to 32 simultaneous checks. A sweep
stops on failure. Only a complete successful sweep allows publication.
A playback read requests the articles that contain the requested bytes.

To check a saved release again, use the same library scope and
`POST /api/library/nzb/check` with a JSON body containing only `id`,
the 64 lowercase hex characters from admission. This operation checks
every selected article without fetching bodies, opening FUSE, changing
the manifest or replacing a file. Only one recheck runs at a time.

| Result | Meaning |
|---|---|
| 200 and `{"status":"available"}` | All selected IDs were present during the check. |
| 200 and `{"status":"missing"}` | The provider confirmed at least one missing article. |
| 400, 401, 403, 404 | Check request, authorization, feature flag and saved ID. |
| 429, 502, 503, 504 | Inconclusive. Check Usenet status and retry later. An outage gives no evidence that an article is missing. |

### Scheduled rechecks for linked releases

**Implemented, off by default.** Set `FLODNI_USENET_SCHEDULED_RECHECKS=1`
and restart Core with the provider and scoped control tokens configured.
The legacy bearer token cannot enable scheduling. Core starts with no
scheduled work, including after every restart. Only enable this if an
existing library caller can verify its current links and refresh the list.
Core neither discovers links nor requests replacements.

Send a complete snapshot to `POST /api/library/nzb/check/schedule` with
the `library` scope. The JSON object has exactly two fields.

- `observed_at` is the UTC time the caller verified the links, in RFC 3339
  format with a trailing `Z` and optional fractional seconds up to nine
  digits. It must follow scheduler startup and the last accepted snapshot,
  including an empty one. Core rejects future times and evidence older
  than five minutes. Keep both clocks synchronized.
- `ids` is an array of up to 256 distinct local release IDs in the same
  format as the manual check. Include only releases the caller verified
  are linked. The request limit is 20 KiB. Send `[]` to stop scheduling
  and interrupt the current scheduled check.

For example, after a successful link scan, let `LINKED_IDS` point to its
JSON array of release IDs and set `OBSERVED_AT` to the scan timestamp.
Use a private curl header file containing the library authorization header.
Run the following after each new scan. Do not refresh the timestamp on
an old scan.

```sh
jq -ec --arg observed_at "$OBSERVED_AT" \
  '{observed_at: $observed_at, ids: .}' "$LINKED_IDS" |
  curl --fail --silent --show-error --header "@$LIBRARY_HEADERS" \
    --header 'Content-Type: application/json' --data-binary @- \
    "$CORE_URL/api/library/nzb/check/schedule"
```

A 204 accepts the whole snapshot. Each snapshot replaces the previous
list and expires 24 hours after observation. Renew before expiry, for
example every 12 hours. Pages do not accumulate. A malformed or oversized
request (400), unknown ID or disabled route (404), or stale or out-of-order
snapshot (409) cannot partially replace the list. A 503 indicates the
scheduler cannot trust its clock or cooldown state.

Core checks once a minute for eligible work. It chooses never-checked
releases first, then the oldest scheduled attempt, breaking ties by ID.
It reserves at most one attempt per hour overall and one per release
every six hours. A continuously renewed 256-ID list needs at least about
11 days for a full sweep. A manual recheck shares the single check slot
and can return 429 while busy. It does not change scheduled cooldowns.

Scheduled checks defer to playback, open Usenet handles, active FUSE
reads and piece-cache pressure. Core checks again every second during a
sweep. It cancels on shutdown, removal from the caller list or expiry.
The deadline is at most 120 seconds. Core verifies the selected manifest
before and after the article check. Confirmed absence is distinct from
an inconclusive check. Consecutive failures increase the global delay
to two, four and then six hours until a definite result or restart.

Core reserves each attempt before contacting the provider. Even an
interrupted reservation consumes its cooldown. Keep the private
`usenet/.scheduled-checks` directory in daemon state with the catalog.
Its mode-0600 `attempts` file holds only the latest scheduled attempt
times and IDs for up to 512 releases. Older Core versions ignore this
directory. One process must own it. A missing file in an existing
directory, an unfinished write, unsafe permissions or clock rollback can
disable scheduling. Inspect the clock and restore trusted state before
restarting. Do not delete the directory to reset cooldowns. Manual checks
remain independent of this file. See [metrics](../operations/metrics.md)
for scheduler readiness and aggregate outcomes.

## Usenet status

Send `GET /api/library/nzb/status` with the `library` scope. It returns
200 with local status and aggregate catalog counts, including when Usenet
is off. The endpoint sends no NNTP requests and returns no credentials,
paths, provider identities or release IDs.

| Field | Meaning |
|---|---|
| `enabled` | An operator supplied a provider config path. |
| `ready` | The local catalog and provider configuration loaded. |
| `archive_key_ready` | An archive recovery key loaded and catalog startup found no locked entries. |
| `degraded` | A configuration, catalog or quota issue needs attention. Healthy releases can still be served when both `ready` and `degraded` are true. |
| `reason` | Present on degradation. Uses the fixed values below. |
| `connections` | The parsed total connection limit, or zero when no configuration could be loaded. |
| `catalog.releases` | Valid releases available in the mount. |
| `catalog.invalid` | Manifest entries skipped during validation. |
| `catalog.locked` | Sealed manifests that could not be opened with the available archive key. Omitted when zero. |
| `catalog.unloaded` | Manifest candidates left unopened and unverified at the absolute startup limit. |
| `catalog.remnants` | Temporary manifest names left by an interrupted publish. |
| `catalog.used_bytes` | Known bytes in regular manifests and publish remnants, including invalid and unopened entries. |
| `catalog.limit_bytes` | The configured admission quota in bytes. |
| `catalog.usage_known` | Whether startup could account for manifest usage. |
| `window_cache` | Readiness, disk usage and counters for [verified video ranges](#verified-video-ranges). Independent of catalog readiness. |
| `window_warmup` | Readiness, queue and outcomes for [new-import warming](#warm-new-imports). |

`provider_config_invalid` and `catalog_unavailable` keep Usenet offline.
`invalid_manifests`, `catalog_load_limit` and `catalog_crash_remnants`
leave healthy loaded releases available.
`archive_key_unavailable` means the configured archive key file could not
be used. `archive_catalog_locked` means at least one saved encrypted release
could not be unlocked. Healthy releases still load. Locked entries keep
`archive_key_ready` false and prevent new encrypted admissions, including
when the configured file passed its format and permission checks.
`catalog_usage_unverified` prevents growth because usage could
not be fully accounted for. `catalog_quota_reached` prevents new writes
at or above the configured limit. Use the startup log and aggregate
`flodni_usenet_*` metrics to diagnose these conditions. Check specific
article availability with the recheck API.

## Identify an obfuscated direct post

Set `"identify_obfuscated": true` in the separate provider file and restart
to allow one extra index article read for eligible submissions. This only
applies when no supported video or archive was selected. The NZB must have
exactly two files and no password tag.

- One extensionless name starts with an ASCII letter or digit and contains
  only ASCII letters, digits, underscores or hyphens.
- One flat non-volume `.par2` name follows the same rules but also allows
  dots. Its only segment may declare at most 1 MiB. The usual 4 MiB article
  read limit still applies if the declaration is missing or inaccurate.
  The decoded index must fit in 1 MiB.
- Each subject must contain just the name, optionally double quoted, with
  optional ` yEnc` or ` yEnc (1/N)` where N matches its segment count.
  Extra labels, sample tags and extra sidecars disqualify this fallback.

Flodni checks the single article's geometry and PAR2 v2 packet checksums.
It accepts one Main, one Creator, one File Description for a single flat,
non-sample ASCII MKV or MP4, and at most one slice checksum table. The
declared size and checksum of the first 16 KiB (the whole file if smaller)
must match the first verified video article. A shorter first part fails
without fetching another part to complete the prefix. Flodni also checks
the whole-file checksum for videos of one or two articles, using the
verified endpoints. It checks every slice fully covered by those endpoints,
including slices across two adjacent articles. It limits zero padding for
a final short slice to 16 KiB.

The identified file must pass the same clear video checks as a tagged
direct post, the endpoint checks and the availability check for every
video article. The index supplies a name only. It cannot authenticate
the post or repair missing data. The ordinary direct manifest stores
neither the opaque name nor the index article ID. Turning identification
off leaves existing imports readable without their indexes.

## What will play

- Direct MKV or MP4 with safe names, recognizable EBML or MP4 headers
  and contiguous numbered parts. Direct manifests keep their IDs.
- One video split across 2–128 stored RAR4 or RAR5 volumes.
  Use one contiguous `.part01.rar` family or `.rar` followed by `.r00`
  through `.r99`. A clear family without a password tag can continue
  after `.r99` with `.s00` through `.s26`. This longer sequence requires
  a byte-identical stem on every volume, no ambiguous embedded suffixes
  and no extra files except flat PAR2, SFV or NFO sidecars.
  Volume names must be flat. A single video member may use a safe
  relative path with no sample components. Its complete path must match byte
  for byte across volumes.
  Flodni exposes only the basename and never creates archive directories.
  The first article holds the main and file
  headers, plus the signature at the start of the video. The last must
  contain the end block. Header CRCs, ordering, split flags, member name
  and total unpacked size must agree. Reads skip archive framing.
- A clear stored RAR5 volume may include one uncompressed Quick Open
  (`QO`) service immediately after its video data. The main header must
  point exactly to that service with a nonzero Quick Open locator and no
  recovery offset. The service and end block must fit in the last article.
  Only a single cache record with a valid CRC and an exact copy of the
  original file header at the correct distance is supported. Flodni
  checks the cache in place and takes the name and byte range from the
  original header. It never fetches extra articles for Quick Open.
- Encrypted members need the archive recovery key and the exact password
  supplied as text in one `<meta type="password">` element under the NZB
  `head`. The password can contain up to 127 Unicode characters and 508
  UTF-8 bytes. RAR4 supports salted AES-128 and RAR5 supports AES-256 with
  password check data. The archive headers may also be encrypted. The
  parser requires consistent member encryption across volumes. RAR5 uses
  at most a KDF exponent of 20, and all key derivations in one admission
  share a budget of 4,194,304 rounds. For RAR4 this allows at most 16
  distinct salts, including header salts. A layout with two new header
  salts per volume and one shared member salt fits at most seven volumes.
  Flodni does not guess passwords or extract archives.
- One password tag can accompany a single direct video or one supported
  stored RAR family. For clear video the tag value is dispensable. Tagged
  posts may include flat PAR2 sidecars, plus up to one flat SFV and one
  flat NFO. Flodni skips those sidecars. Unknown or unsafe sidecars,
  repeated password tags and extra video files cause rejection.
- For a tagged video, Matroska needs its initial video track metadata before
  the first Cluster, without content encodings. MP4 needs conventional
  metadata, a recognized clear video sample entry and nonempty video tables.
  For direct posts requiring this check, Flodni starts with the verified
  endpoints. Only a gap in the metadata read can trigger a further fetch.
  It may fetch up to two interior articles totaling at most 1 MiB of
  decoded video. With a stride above 512 KiB only one fits. Above 1 MiB
  it uses the original endpoint checks alone. Matroska extends the
  contiguous prefix and reuses the verified tail if reached. For MP4
  each article must cover the offset where the parser reached a gap.
  Protected, invalid or still-incomplete metadata fails admission.
  For archives, only the first article of the first volume
  and the last article of the final volume are used, clipped to the member.
  For encrypted members, those endpoints must also cover the ciphertext
  needed to decrypt the metadata.
  RAR4 has no password check field for the member,
  so the video proof is also needed to reject wrong passwords.
- Compressed, solid, multi-member and mixed video and archive posts
  are outside this subset. So are encrypted Quick Open records, other
  service blocks, recovery records and PAR2 reconstruction.
  A valid layout and a complete STAT check establish
  eligibility. They do not authenticate every byte of decrypted media.
- All decoded yEnc parts within each posted file must be uniform except
  the tail. Each read checks position, length, file size and yEnc CRC. A STAT
  reply cannot guarantee later availability or whole-file integrity.
  The [patched decoder](../../internal/nntppool/README.md) accepts an
  explicit zero CRC and a one-byte tail. Each multipart article must
  supply its own matching `pcrc32`. A whole-file `crc32` cannot replace
  it. Missing, malformed or conflicting checksums fail verification.

### NZB subject names

A filename in double quotes can contain spaces. For unquoted posts,
Flodni also recognizes a single filename with a posting counter, a byte
count or both. These examples show the supported forms.

```text
[01/04] clip.mkv yEnc (1/3)
clip.mkv 987 bytes yEnc (1/3)
[02/04] - clip.part01.rar 12345 bytes yEnc (1/20)
```

These forms require a complete yEnc part counter. Use single spaces as
shown. The hyphen after the posting counter is optional. The filename
must start with a letter or number and contain only letters, numbers,
dots, underscores and hyphens, within 255 bytes. Flodni rejects ambiguous
names and paths instead of choosing one filename. An embedded archive
suffix such as `.zip`, `.001` or `.0001` makes the name ambiguous.
Dotted years from 1900 through 2099 and the dotted codec labels `x264`
and `x265` are allowed, for example `clip.2025.x265.mkv`.

A PAR2 sidecar can include the protected filename, for example
`clip.rar.par2`. Unambiguous NFO, SFV and PAR2 sidecars outside the new
syntax retain the previous skip and password rules. This includes names
with spaces and yEnc endings with trailing spaces, bracketed counters or
extra byte counts. The exception does not apply to media or archive names.

Both counters must be positive, with the index no greater than the total.
The posting total is limited to 2,048 and the part total to 200,000. A
displayed byte count must be a positive signed 64-bit decimal integer.
These numbers never determine offsets or ordering. Flodni still uses the
NZB segment numbers, RAR volume names and verified decoded article layout.
The same sample, sidecar and archive checks apply after extraction.

## Primary video duration warning

Core can log one warning when it adds a new release with a direct MKV file.

```text
[Usenet] MKV metadata declares an unusually short primary video relative to audio or container duration
```

The check requires a single recognized video track with a positive duration
of at most 60 seconds and either audio or a container lasting at least
10 minutes. It matches Matroska `DURATION` tags by track UID and reads the
container duration from Segment Info when present. A short container that
contradicts a long audio tag suppresses the warning.

Core uses only the first and last articles already verified during admission.
It follows declared element boundaries or a SeekHead entry pointing to tail
tags. It skips attachments, recognizable still images and cover art, ambiguous
video tracks, MP4 files and archive members. Missing, incomplete or conflicting
timing evidence, unsupported layouts and exhausted parser limits can leave
a mismatch undetected. The warning describes declared metadata only. It
cannot establish whether playback will fail.

The warning includes no input fields. It adds no provider requests or stored
state and leaves admission, file size and byte offsets unchanged.

## Cost and buffering

A 100-volume release may need 200 BODY requests to verify the layout,
plus one bodyless STAT per selected article. The first volume establishes
the file identity. Up to three more volumes can be probed concurrently,
subject to the available maintenance connections.
A small volume can fit entirely in its endpoint articles. Unsupported
or incomplete checks do not publish partial video files.

Limits are 16 MiB per NZB, 2,048 file entries, 64 selected videos and
200,000 segments. Admission has five minutes after upload and a recheck
has two minutes. Playback uses a 15-second article budget, separate
connections and a priority queue.

After consecutive reads on one open file, Flodni can request the next
article on a spare maintenance connection. A read served entirely from
the cached start of the video does not trigger a request beyond it.
If playback continues, the first read past that boundary can wait for
the provider. A player that stops at the boundary avoids that transfer.

Flodni schedules one speculative request at a time with a three-second
deadline. A seek into that article can reuse the transfer. Seeking
elsewhere or closing the file cancels the request when the last reader
loses interest. If the command has already gone out, the provider can
still send the whole reply. One maintenance connection can finish
receiving it while another handles a new request. Both count toward the
configured connection limit.

Each decoded article is at most 4 MiB. The shared first-in, first-out cache
holds eight articles (up to 32 MiB of verified decoded payload) for totals
from 2 through 8. The 12-connection profile holds up to 48 articles within
96 MiB of combined backing-buffer capacity, including unused capacity in
each decoded buffer. The oldest entries are evicted until a new article
fits both limits. In-flight requests, evicted buffers still held by readers,
allocation overhead, manifests and kernel caching add to process or system
memory use. Flodni does not extract an archive to disk.

Encrypted playback reads the complete AES blocks that cover the requested
range and at most one preceding block. A block can span articles or
volumes. Admission probes do not fetch more articles for decryption.

## Verified video ranges

The optional disk cache retains bytes that admission already verified.
For a direct video these come from its first and last articles. For a
stored archive they come from the start and end of the packed member.
An article containing only a volume footer adds no video. Short files
can fit entirely in these ranges. No extra articles are requested to
save them. The full availability check still runs before publication.
Existing releases are not scanned on restart.

Use the daemon configuration file and restart. Leave
`usenet_cache_quota_mib` at zero to disable the cache. To enable it,
prepare the dedicated ext4 mount and its existing index directory as in
[warmup cache eviction](../playback/warmup.md#warmup-cache-eviction). Use a
private directory outside the stub tree and state. One example is

```json
{
  "warmup_dir": "/cache/index",
  "cache_volume_quota_gib": 200,
  "disk_warmup_quota_gb": 190,
  "usenet_cache_quota_mib": 8192
}
```

The Usenet quota counts allocated record blocks, including replacements
while they are being written. The volume guard also accounts for other
files and reserves. Each cache selects only its own eviction candidates.
Flodni evicts the oldest written Usenet records first. Each new write
must fit the quota and the 16,384-record limit. After a quota reduction
the next write makes room. Restarting alone keeps committed data.
A busy or full cache can skip a write. Admission can retain up to 32 MiB
across concurrent imports and waits up to 250 ms for saving after a
successful commit.

A disk lookup has 40 ms, including queue time. On the first read after
restart, Flodni checksums the whole record even for a small request.
A missing, corrupt or slow record falls back to the provider. A ready
store alone cannot guarantee playback during a provider outage.

Files in `warmup_dir/usenet-v1/` are disposable. They contain private
video bytes for clear posts and original ciphertext for encrypted
members. Protect this directory and exclude it from catalog backups.
Record keys bind the exact saved manifest, file ordinal and end of the
video. Checksums detect accidental damage. A cache hit for an encrypted
member still requires the original archive recovery key at startup.
See [ADR 20](../architecture/decisions/0020-cache-verified-usenet-ranges.md).

Check `window_cache.enabled`, `ready` and optional `reason` in
[Usenet status](#usenet-status). Readiness means the cache attached
at startup. After the shared volume check, the optional cache has
three seconds to attach. A late store closes without attaching. Restart
after correcting a startup issue to try again.

| Reason | What to check |
|---|---|
| `invalid_quota` | Use a whole number of MiB. A malformed quota can be saved as `-1` on a configuration update. |
| `quota_exceeds_media_allowance` | Leave space for both media quotas and all shared reserves. |
| `usenet_unavailable` | Check the reader and local catalog. |
| `unsafe_path` | Use an absolute, separate index directory. |
| `volume_unavailable` | Verify the dedicated ext4 volume and volume allowance. |
| `storage_unavailable` | Check directory permissions, storage and exclusive ownership. |
| `startup_timeout` | Check the disk and the time needed to inventory the cache. |

With the cache unavailable a healthy reader can still serve from memory
and the provider. Compare `used_bytes` with
`limit_bytes`. The process counters are `hits`, `misses`, `writes`,
`refusals`, `evictions` and `corrupt`. Hits count record lookups.
Refusals include canceled requests, busy queues and quota failures.
Prometheus uses the `flodni_usenet_window_cache_` prefix for the four
gauges and appends `_total` to counter names.

### Dynamic cache quotas

Set `dynamic_cache_quota` to true in the configuration file and restart.
Both caches must open on the verified volume. Configure positive quotas
with at least 2 GiB left over for working space. Otherwise Flodni keeps
the fixed limits. The startup report shows the requested switch under
`opt_in`. Check the daemon log to confirm activation.

Every five seconds the controller checks whether either cache needs
room. The threshold is 32 MiB or enough for one complete torrent head
and aligned tail if that is larger. Each new loan moves up to 256 MiB
and leaves the donor its own threshold plus 32 MiB. A torrent fill in
progress can defer a transfer. Each cache enforces its own effective
limit. Playback read-ahead and the 16,384-record cap stay unchanged.
A burst can still trigger ordinary eviction before the next check.

If a lender needs space back, the borrower can return unused capacity
or trim its own windows when playback is idle. Torrent reclaim requires
`warm_catchup_evict_never_played` and usable play history. Played,
open and warming files stay protected during reclaim. Usenet returns
the oldest eligible records first. Reclaim can be delayed or refused.
A restart accounts for existing occupancy without a startup purge.

Compare `flodni_warmup_cache_quota_bytes` and
`flodni_usenet_window_cache_limit_bytes` with their starting values.
Their sum can temporarily fall below the configured total during a
transfer. To restore fixed quotas, disable the switch and restart.
Check usage first. The next write may need to evict borrowed windows.

### Warm new imports

Set `usenet_warm_on_add` to `true` in the daemon configuration alongside
a positive `usenet_cache_quota_mib` and restart. The default is off.
Retention alone costs no extra article requests. Warming can use provider
bandwidth even if nobody ever opens the file.

After a new manifest is committed, one worker can fill gaps in the first
and last 4 MiB of each video. It reuses verified ranges and keeps the
original ciphertext for encrypted members. Article boundaries and AES
alignment can increase the bytes fetched. The worker uses spare
maintenance capacity and yields to playback. It opens no additional
provider connections beyond the configured pool.

The worker holds up to 128 waiting files and one active file. Each file
has 20 seconds of active work, at most 128 transfer attempts and a
32 MiB estimated decoded payload budget. Each BODY has at most three
seconds. Paused time does not consume the active work allowance. An
interrupted transfer still counts against both request limits and may
use network bytes after cancellation. A resumed fill can reuse parts
already accepted in memory. A background write gets up to one second
within this budget. Admission keeps its shorter save deadline.

The queue lives in memory. A restart drops pending work and retains
completed disk records. Opening an older release, submitting a duplicate
or rechecking availability does not queue it. An import can succeed
before warming finishes. A full queue, a missing article or a disk
refusal can leave a file partially warm. A fill skipped because the
disk queue was busy does not retry when that queue clears. Reads still
fetch missing bytes on demand.

Check `window_warmup` in [Usenet status](#usenet-status) separately from
the store. For a configured reader with `ready` false, check `reason`
for `disabled`, `cache_unavailable` or `worker_unavailable`.

| Status fields | Meaning |
|---|---|
| `enabled`, `ready` | Configured and started, respectively. |
| `queued`, `inflight`, `paused` | Files waiting, a file in progress and a foreground hold. |
| `enqueued`, `dropped` | Files accepted or dropped at the queue limit. |
| `completed`, `skipped`, `failed` | File outcomes since startup. Already covered files can be skipped. Eviction can remove completed windows. |
| `pauses`, `canceled` | Interruptions of background work. |
| `fetch_starts`, `estimated_bytes` | Attempted BODY transfers and their budgeted payload. |
| `fetched_bytes` | Decoded bytes from successful background fetches. Excludes canceled transfers and wire overhead. |

Prometheus uses the `flodni_usenet_window_warmup_` prefix for the five
gauges and appends `_total` to the cumulative counters. The metrics
exclude file names, release IDs and article IDs.

## State, checks and rollback

Keep `STATE/usenet/` under the daemon's root and outside the physical
stub directory. This protected part of the state volume stores private
article IDs and file names in atomic 0600 manifests. A new manifest must
keep usage within the catalog quota. A manifest larger than the space
left can fail with HTTP 507 before the catalog reaches 100%. At the
limit, Bridge refuses new submissions. Healthy releases remain readable.
Evicting video windows cannot make space for a manifest.

Use one integer in the deployment inventory for both services. For
example, a YAML setting of `catalog_bytes: 2147483648` can supply
`catalog_quota_bytes` in the private Core JSON and the decimal string
`FLODNI_USENET_CATALOG_QUOTA_BYTES` in
[Bridge](../bridge/configuration.md). The deployment renders these values.
Core and Bridge do not read an inventory file directly. Verify both
images accept the value before changing it, then check the reported
limit, used bytes and Bridge readiness after restart.

Startup validates existing manifests up to a separate absolute limit
of 2 GiB of serialized data even when the admission quota is lower.
It retains a directory of names, sizes and content identities. The
reader loads article lists and any decrypted member key on demand,
with at most two concurrent loads and twelve recently decoded releases.
Each new file open checks the saved bytes against the original manifest.
An open handle retains its verified file through cache eviction or a
failed later open. Its article list and any member key can stay in memory
until the handle closes and its reads finish. Allow for active readers
and other memory in addition to the shared cache and the index.

Back up the catalog with the library links and restore them together.
Back up provider credentials separately. A restored manifest still
depends on the provider having its articles. Before returning to a build
limited to 512 MiB, stop admissions and verify that the whole catalog
fits its startup limit. Restore matching configuration on both sides.
Lowering the setting alone cannot shrink the catalog. Keep a compatible
reader if any valid entry would be left out.

Encrypted manifests seal the derived member AES key and initialization
vector under the separate archive recovery key using AES-GCM. The archive
password from the NZB is used only during admission. The catalog still
contains plaintext file names, sizes, article IDs and volume offsets.
Keep its backups private even when the recovery key is stored separately.

Startup counts recognized temporary manifest files toward the quota and
leaves them in place for recovery. A crash after the final hard link was
published can leave two names for the same file. Usage then counts both
names until the operator reviews the remnant.

Virtual videos report mode `0644` to match torrent files. This lets Radarr
remove a library symlink during an upgrade without trying to clear the
read-only attribute on the target. Flodni rejects write access, truncation,
and attribute changes on the virtual video. Replacing a library link
leaves the original Usenet release in the catalog.

The read-only tree has no torrent stubs, torrent warmup, subtitle rewriting
or library removal API. History removal in automation must keep any
still-linked release. [Offline maintenance](#offline-catalog-maintenance)
can quarantine unlinked manifests. Before admitting archives, back up
the catalog and its links. A version limited to direct posts cannot
read range manifests. A version without encrypted archive support cannot
read sealed manifests. For rollback, retain the archive-capable reader
for those links or restore a matching earlier snapshot and link set.
Preserve the current catalog and its recovery key for a later return.

For a trial use a known, authorized fixture. Compare first, middle,
cross-part and final bytes against the original. Restart and repeat.
Simulate an unavailable provider and verify an existing torrent still
plays. Check separate authentication, damaged XML and a missing part.
Record time to first byte, random seek latency and failures separately
from torrent health. Repeat with encrypted media and check that the correct
key brings encrypted releases back after a restart. In the isolated test
instance, verify that an absent or wrong key leaves clear releases readable.
Never include full NZBs, provider replies or archive keys in logs.

To recover locked entries, restore the original key to the protected file
and restart with the same catalog. Check that `archive_key_ready` becomes
true and `catalog.locked` clears. Verify a known release through recheck
and playback. If the original key is unavailable, the sealed entries
cannot be recovered from the catalog alone. Preserve the files and links
before considering a separate catalog and re-admission. Replacing the key
with a new one does not migrate existing entries.

To roll back, stop new grabs, preserve manifests and links, and return
clients to verified alternatives. Unset `FLODNI_USENET_CONFIG` and restart. The
subtree disappears and links into it will be unavailable. Re-enable with
the same state to restore them. A corrupt manifest is skipped and kept
on disk. Re-adding its release cannot overwrite that file. Preserve the
damaged copy for review, restore the matching manifest from a known-good
snapshot and restart to make that release available again.

## Offline catalog maintenance

**Implemented, opt-in.** The `usenet-catalog` command works on a stopped
stack. It never requests an article or purges a manifest. Quarantine
frees active quota and keeps the original bytes on the same filesystem.
Allow disk and backup space for these copies. See
[ADR 27](../architecture/decisions/0027-quarantine-unlinked-manifests.md).

### Prepare a consistent check

1. Hold the deployment's writer lock. Wait for readers to finish, stop
   Core, Bridge and other writers, verify their stopped state and confirm
   that the FUSE mount is gone. Keep this lock until the command exits.
   The command also requires an exclusive catalog directory lock.
2. Verify the complete physical library and staging roots, including
   hidden entries. Supply the actual virtual Usenet prefix used in
   link targets, even when the virtual filesystem is offline. Mount
   these roots and Bridge state read-only. Exclude nested mounts.
   Use the catalog owner, a private 0700 catalog and Bridge directory,
   and private 0600 manifest and journal files. Provide the original
   [archive key](#state-checks-and-rollback) separately when required.
3. Before any change, back up the catalog including `.retirement/`,
   links, staging and Bridge state together. Check the cold backup and
   verify the writers stayed stopped. Only the operator or backup job
   can attest to this with `--backup-verified`. A failed check must skip
   maintenance. Schedule no pass outside the protected window.

For example, set these arguments in Bash with paths inside an isolated
maintenance environment. The default preview works on a read-only
catalog and never starts the grace period.

```bash
args=(--catalog /catalog --library /library --staging /staging
      --bridge /bridge --target-prefix /virtual/usenet
      --quota-bytes 2147483648 --grace-days 14)
flodni usenet-catalog "${args[@]}" --mode preview
```

In the same protected environment, after the backup checks, mount only
the catalog read-write. A daily backup job can run this step before it
restarts the writers.

```bash
flodni usenet-catalog "${args[@]}" --mode apply --backup-verified
```

### Interpret the result

Read the JSON `status` as well as the process exit code. Exit 0 means
`ok` or `deferred`. A populated Bridge Usenet journal defers the whole
pass. Exit 1 means the command failed, including unsafe inputs. Exit 2
means invalid arguments. Check that the maintenance process has exited
before restarting services. Investigate failures before retrying.
Core loads the last saved
[aggregate report](../dashboard/usenet.md#catalog-maintenance) at
startup. A preview prints its own result without publishing it.

- A link to any member protects the whole release. A valid scan needs
  at least one referenced release in the library. Unknown layouts,
  unsafe paths, unreadable files, invalid or locked releases and crash
  remnants block a move. Investigate if over a quarter of manifests
  appear unlinked or the library loses over a quarter of its previously
  referenced releases. Both conditions stop automatic quarantine.
- Only successful apply passes establish absence. The default and
  minimum grace is 14 full days. Increase `--grace-days` up to 36500.
  Relinking or replacing the manifest starts fresh evidence. A missed
  interval longer than 36 hours, a backwards clock or a deferred pass
  can invalidate the history. A skipped backup supplies no observation.
  The checks cannot detect a brief relink between scans. File age gives
  no credit.
- Each UTC day allows at most 50 moves totaling at most 32 MiB. The
  command reserves this allowance and rechecks the inventory before
  moving a batch. An interruption can leave fewer moves than reserved.
  Already moved files stay recoverable. Inspect both locations.

### Recover a quarantined manifest

Under the same lock, with writers stopped and a verified cold backup,
find the private release ID in the quarantine directory. Each held
file is stored at `.retirement/<id>.<digest>/<id>.json`. Keep the
ledger, report and directories private. Never publish these paths.
Use the full 64-character lowercase hexadecimal ID.

```bash
flodni usenet-catalog "${args[@]}" --mode restore \
  --restore-id "$release_id" --backup-verified
```

Restore verifies the saved bytes, layout, key and quota. It never
replaces an active release. A re-admitted ID with an older held copy
stays protected from another automatic move. Confirm `status=ok` and
one restored file, then restart Core, verify the release and its links,
check provider availability and resume imports. Restoring a manifest
cannot recreate lost links or expired articles.

### Reconnect a restored catalog

The private ledger records the device and inode of each input root.
A cold restore to different directories changes those identities.
Ordinary maintenance refuses to trust the new roots automatically.
Keep writers stopped and verify all four trees against one known-good
snapshot, including every held file, both journals if present and the
original archive key from separate recovery storage.

If the restored ledger was initialized and the prefix is unchanged, run
the following command once under the same lock and backup conditions.

```bash
flodni usenet-catalog "${args[@]}" --mode rebind --backup-verified
```

Rebind checks the recovered inventory twice. It moves no manifests.
It preserves the previous link baseline as a floor and keeps reserved
daily capacity. It discards absence history and growth samples.
Confirm success before restoring any linked holds. The next successful
apply starts a new grace period. A missing or corrupt ledger needs
inspection and recovery from backup. Never schedule rebind.

## Sample an NZB without deploying

Build the standalone probe with Docker BuildKit from the checkout root.
It uses the same article reader and NZB admission code as the daemon.
Use a trusted local Docker context and an authorized fixture.

```bash
docker build -f docker/usenet-probe.Dockerfile -t flodni-usenet-probe:local .
(
  cat /private/provider-one-line.json
  printf '\n'
  cat /private/fixture.nzb
) | docker run --rm -i --pull=never --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,nodev,size=32m,mode=1777 \
  --cap-drop=ALL --security-opt=no-new-privileges flodni-usenet-probe:local
```

The first input line must contain compact JSON with `address`,
`username` and `password` only. The standalone probe uses the default
connection limit and a temporary catalog. Keep the input private, outside
the build context. The rest is raw NZB.
The probe spends provider bandwidth on endpoint probes, any direct
metadata continuations and STAT checks for all selected IDs. It samples
up to 4 KiB at the beginning, middle and end of the largest file. It
generates an ephemeral archive key for its temporary catalog, so it needs
no recovery key file or extra input. It cleans up the catalog before
returning and uses no mount.

An `OK` line and exit zero indicate success. Exit 2 means invalid input,
3 means an unsupported layout or missing article and 4 means an I/O,
verification or provider failure. A successful sample does not guarantee
the remaining article payloads are intact.

## Offline regression checks

Run `go test -race ./internal/usenet` for synthetic TLS tests of yEnc,
NZB parsing, seeks, playback during maintenance and catalog recovery.
On Linux with working FUSE permissions, exercise the HTTP handler and a
kernel mount with synthetic articles as well.

```bash
FLODNI_TEST_USENET_FUSE=1 go test -count=1 \
  -run '^TestUsenetKernelMount$' ./internal/daemon
```
