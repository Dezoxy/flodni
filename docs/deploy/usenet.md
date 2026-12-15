# Embedded Usenet

**Implemented, opt-in.** A library caller can submit a raw NZB and read
direct posts or supported split RAR videos from the existing FUSE mount.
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
3. Restart the daemon. A missing setting leaves the feature off.
   An invalid setting or an open API with Usenet enabled stops startup.
   The pool connects on demand. A healthy daemon does not establish that
   the account works.

```json
{"address":"news.example.org:563","username":"<account>","password":"<secret>"}
```

TLS requires a trusted certificate matching the host, with TLS 1.2 or
later. Keep the control port private. Use a protected network or HTTPS
proxy for the bearer token and NZB. Serve media only to trusted clients.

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
| 429 | One admission is in flight. Respect Retry-After. |
| 502, 504 | Check provider and storage health. Failures can be temporary. Avoid mass blocklisting. |
| 507 | Check catalog and state disk capacity. Stop adding releases until resolved. |

## Availability before and after import

After layout probes, Flodni sends NNTP `STAT` for every required article,
including any already cached. It requires a positive 223 reply naming
the same article. Unselected samples and sidecars are excluded. The
pool pipelines up to 16 checks on each of four connections. A sweep
stops on failure. Only a complete successful sweep allows publication.
No full availability sweep runs on a playback read.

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
| 429, 502, 504 | Inconclusive. Retry later. Never infer missing data from an outage. |

## What will play

- Direct MKV or MP4 with safe names, recognizable EBML or MP4 headers
  and contiguous numbered parts. Direct manifests keep their IDs.
- One video split across 2–128 stored, unencrypted RAR4 or RAR5 volumes.
  Use one contiguous `.part01.rar` family or `.rar`, `.r00` through
  `.r99`. Names must be flat. The first article holds the main and file
  headers, plus the signature at the start of the video. The last must
  contain the end block. Header CRCs, ordering, split flags, member name
  and total unpacked size must agree. Reads skip archive framing.
- Compressed, encrypted, solid, multi-member, nested and mixed video
  and archive posts are outside this subset. So are service and recovery
  blocks, password metadata and PAR2 reconstruction.
- All decoded yEnc parts within each posted file must be uniform except
  the tail. Each read checks position, length, file size and CRC. A STAT
  reply cannot guarantee later availability or whole-file integrity.
  The pinned decoder can reject valid zero CRCs and single-byte tails.

## Cost and buffering

A 100-volume release may need 200 BODY requests to verify the layout,
plus one bodyless STAT per selected article. The first volume establishes
the file identity. Up to three more volumes are checked concurrently.
A small volume can fit entirely in its endpoint articles. Unsupported
or incomplete checks do not publish partial video files.

Limits are 16 MiB per NZB, 2,048 file entries, 64 selected videos and
200,000 segments. Admission has five minutes after upload and a recheck
has two minutes. Playback uses a 15-second article budget. Two contiguous
successful FUSE reads can trigger a single best-effort next article with
a three-second deadline. It shares the four connection slots and eight
cached articles. Each decoded article is at most 4 MiB. The 32 MiB
payload ceiling excludes active requests, allocator overhead, manifests
and kernel caching. No video or extracted archive is staged on disk.

## State, checks and rollback

Keep `STATE/usenet/` under the daemon's root and outside the physical
stub directory. This protected part of the state volume stores private
article IDs and file names in atomic 0600 manifests, up to 128 MiB of
serialized manifests altogether. Memory use also includes decoded JSON
and lookup structures. Back it up with the library links and restore
them together. Back up provider credentials separately. A restored
manifest does not restore expired articles.

The read-only tree has no torrent stubs, warmup, subtitle rewriting,
automatic cleanup or library removal API. History removal in automation
must keep any still-linked release. Monitor manifest usage. Stop admissions
before reaching the limit. Review orphan retention before a large rollout.
Before admitting archives, back up the catalog and its links. A version
limited to direct posts cannot load the new range manifests. Roll back
with a matching snapshot or retain the new reader for existing links.

For a trial use a known, authorized fixture. Compare first, middle,
cross-part and final bytes against the original. Restart and repeat.
Simulate an unavailable provider and verify an existing torrent still
plays. Check separate authentication, damaged XML and a missing part.
Record time to first byte, random seek latency and failures separately
from torrent health. Never include full NZBs or provider replies in logs.

To roll back, stop new grabs, preserve manifests and links, and return
clients to verified alternatives. Unset the variable and restart. The
subtree disappears and links into it will be unavailable. Re-enable with
the same state to restore them. If a manifest fails validation, restore
from a known-good snapshot before enabling the mount again.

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

The first input line must contain the compact provider JSON described
above. Keep it private, outside the build context. The rest is raw NZB.
The probe spends provider bandwidth on endpoint probes and checks all
selected IDs with STAT. It samples up to 4 KiB at the beginning, middle
and end of the largest. It uses a temporary catalog and no mount.

An `OK` line and exit zero indicate success. Exit 2 means invalid input,
3 means an unsupported layout or missing article and 4 means an I/O,
verification or provider failure. A successful sample does not guarantee
the remaining article payloads are intact.

## Offline regression checks

Run `go test -race ./internal/usenet` for a synthetic TLS server, yEnc
checks, NZB parsing, seek boundaries and a cold restart. On Linux with
working FUSE permissions, exercise the HTTP handler and a kernel mount
with synthetic articles as well.

```bash
FLODNI_TEST_USENET_FUSE=1 go test -count=1 \
  -run '^TestUsenetKernelMount$' ./internal/daemon
```
