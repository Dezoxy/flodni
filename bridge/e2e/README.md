# Offline bridge and daemon end-to-end test

Run this from the repository root with Python 3.10 or later, an OpenSSL
CLI that supports `req -addext`, and a Docker engine with `/dev/fuse`.
The test uses the same daemon and private seeder images as the core
end-to-end suite. Build the images first. An archive context excludes
local state and untracked files from the core and seeder builds.

```sh
set -o pipefail
git archive HEAD | docker build -f docker/Dockerfile -t flodni:ci -
git archive HEAD | docker build -f docker/Dockerfile \
  --target e2e-seeder -t flodni-e2e-seeder:ci -
docker build -t flodni-bridge:ci bridge/
python3 -B bridge/e2e/run.py
```

The build commands may fetch base images and dependencies. The test only
uses local images, creates an internal Docker network with no published
ports, and uses isolated Docker volumes and temporary credentials.
Docker resolves service aliases inside that network. DNS forwarding for
other names is directed to container loopback. The harness
removes its own containers, volumes, and network at exit. Only the Flodni
container receives the FUSE device and mount capability. The harness uses
Core's default mount at `/mnt/flodni-virtual` and sets `CLOUD_ROOT` to
that path for both the bridge and the import helper.

The existing Go seeder serves the tracker and torrent peer. A fixture
HTTP service captures the `.torrent` the seeder generates and supplies
Radarr grab metadata. The test uploads that private torrent to the real
bridge qBittorrent API. A local UDP canary confirms that the bridge
avoids configured public trackers for the private torrent. The SAB API
uploads generated NZBs to the real bridge. Flodni connects to a local
TLS NNTP service with a fresh certificate and checks generated yEnc data.

Before the first torrent import, the harness matches the seeder's full
info hash to the fixture and qBittorrent job. It checks the release,
staging folder, file listing and exact movie link target before following
the link. The reported and mounted lengths must match the seeder's video.
Two separate opens through the staged link must each return the seeder's
first 4,096 bytes. After each read the harness waits for a new Core
`RELEASE VIRTUAL` line for the fixture in Docker's log tail, then checks
the tracker canary again. Raw log lines stay out of the report.

These are ordinary FUSE reads inside the disposable Core container.
They can affect reader accounting, caching and fetches. The release
marker shows that Core received the handle release. It does not prove
session cleanup, a cold second read or successful playback. Bridge
already reported completion when the test began these reads.

### Enforced torrent readiness

Run `python3 -B bridge/e2e/run.py --enforce` with freshly built current
images. This separate run creates new volumes and excludes
`--previous-bridge`. It enables Core's `torrent_import_readiness` and
`warm_on_add` with a 1 GiB cache under `/state/warmup`, and starts Bridge
with `BRIDGE_TORRENT_READINESS=enforce`. The Bridge token, container
permissions and mount layout stay the same.

For each unfinished row the harness observes, it requires zero progress,
no completion timestamp and empty import paths. At completion it checks
that Bridge logged successful verification and Core received a scoped
readiness request. Before the first ordinary open, the fixture repeats
the request using the seeder's full hash, video length, Core file index
and expected mount path. The exact target must return `sampled`. Changing
the hash while preserving the name suffix or selecting the readme's
index must return `mismatch`. No ordinary handle release may precede the
staged reads. The test then compares both staged headers, runs the
import helper and checks the imported torrent byte ranges. It ends
before the Usenet and replacement tests. Polling can miss a short hold.
This check does not exercise a live media application.

CI also runs `TestReadinessMountedHelper` in a separate disposable Linux
container. That test blocks a synthetic resident read behind real FUSE,
checks the caller deadline and same-torrent limit, then verifies a
different torrent and recovery after the blocked callback returns.

### Default and replacement runs

The real `cloud-import` helper moves the torrent link and recreates the
Usenet link from a read-only staging mount. Reads inside the daemon
container traverse the real FUSE mount. The test compares beginning,
middle and ending bytes for both protocols, including a read across a
Usenet article boundary, and compares the entire Usenet file. It checks
that an NZB numbering gap and a confirmed provider miss reach SAB as
different terminal failures. A corrupt endpoint leaves a held job. A
corrupt middle article passes availability checking and fails closed at
the FUSE read. The fixture posts contain synthetic bytes and a signature,
so the result measures byte delivery rather than codec playback.

The test replaces the bridge while keeping its volumes, upgrades an
imported Usenet link to another release, cleans both clients' staging and
history, and recreates Flodni. Library links must keep serving the same
bytes from the persisted core state. To exercise a bridge image update
and rollback, pass a compatible prebuilt image as `--previous-bridge`.
The images must resolve to different image IDs. The previous image
creates the original jobs. The current image admits the Usenet upgrade
and re-submits the same private torrent after the old qBittorrent history
and staging are cleared. The rollback must expose the current image's
completed jobs and serve the staged torrent link through FUSE. The
tracker canary is checked again after the daemon restart. Omitting the
flag exercises recreation with one image. Running Sonarr and Radarr is
the separate integration suite.
