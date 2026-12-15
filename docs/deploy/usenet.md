# Embedded Usenet

**Implemented, opt-in.** A library caller can submit a raw NZB and read
directly posted videos from the existing FUSE mount. The provider is
contacted for article bodies only. Search, category mapping, release
ranking and library symlinks belong to the caller. No extra daemon,
WebDAV mount or indexer client runs inside Flodni.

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
| 400, 413, 422 | Reject malformed, oversized or unsupported input, including a confirmed missing endpoint article. Try another eligible release. |
| 401, 403, 404 | Check credentials, scopes, version and feature flag. |
| 429 | One admission is in flight. Respect Retry-After. |
| 502, 504 | Check provider and storage health. Failures can be temporary. Avoid mass blocklisting. |
| 507 | Check catalog and state disk capacity. Stop adding releases until resolved. |

## What will play

- Direct MKV or MP4 with safe, unambiguous filenames in the subject,
  recognizable EBML or MP4 file headers and contiguous numbered parts.
  Sample files are skipped. Password metadata, archive-only posts,
  obfuscated names without a video extension and PAR2 repair are outside
  this version. Any recognized archive volume rejects the whole upload,
  even if a separate clip looks playable.
- Uniform decoded yEnc part sizes except the tail. Each read checks part
  position, length, file size and CRC. A missing or inconsistent middle
  article returns an I/O error. The pinned decoder can reject valid zero
  CRCs and single-byte multipart tails. A successful add checks endpoints
  only. It does not repair or certify the rest of the release.
- At most 16 MiB per NZB, 2,048 file entries, 64 selected videos and
  200,000 segments. Admission has 90 seconds after upload. The provider
  uses four lazy connections, a 15-second article budget, up to 4 MiB
  decoded per part and an eight-article memory cache. Test simultaneous
  seeks before increasing traffic. The cache is separate from index mode.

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
The probe contacts the provider and uses bandwidth. It checks endpoints
of each admitted video and samples up to 4 KiB at the beginning, middle
and end of the largest. It uses a temporary catalog and no mount.

An `OK` line and exit zero indicate success. Exit 2 means invalid input,
3 means an unsupported layout or missing article and 4 means an I/O,
verification or provider failure. A successful sample does not guarantee
the remaining articles are available.

## Offline regression checks

Run `go test -race ./internal/usenet` for a synthetic TLS server, yEnc
checks, NZB parsing, seek boundaries and a cold restart. On Linux with
working FUSE permissions, exercise the HTTP handler and a kernel mount
with synthetic articles as well.

```bash
FLODNI_TEST_USENET_FUSE=1 go test -count=1 \
  -run '^TestUsenetKernelMount$' ./internal/daemon
```
