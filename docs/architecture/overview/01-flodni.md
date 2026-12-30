## Architecture Overview

### Purpose

Flodni presents torrents and optional Usenet videos as ordinary files on
one FUSE mount. A media server can scan, play and seek within the files
without downloading a whole release first.

### Context

A media server (Plex) reads files from a FUSE mount that Flodni
provides. Each torrent file is backed by a small stub on the host that names a
torrent and a file inside it. When the media server reads a byte range, Flodni
asks its torrent engine for the pieces that hold it. The optional read-only
`usenet/` tree uses a persisted manifest to map file ranges to articles
on the news provider.

An operator or external automation selects releases, manages torrent
stubs and submits NZBs through the control API. The caller manages
library links to admitted Usenet files.

![System context view: what Flodni depends on, and who depends on it](embed:SystemContext)

### What runs

Flodni runs as one Go process. It uses the stub library, engine state,
configuration and, when enabled, private Usenet manifests and a separate
provider secret file. Encrypted archive support uses an additional archive
recovery key file.

![Container view: the daemon and the stores it owns](embed:Containers)

### Inside the daemon

The optional [Usenet reader](../decisions/0017-embed-usenet.md) accepts
authenticated NZB uploads. It probes file and volume endpoints, checks
every selected article with NNTP STAT and saves a manifest. For stored
RAR volumes the manifest maps logical video offsets to payload ranges.
The optional [archive recovery key](../decisions/0019-seal-usenet-archive-keys.md)
protects the member decryption material needed to resume encrypted reads
after restart. During a read, Flodni decrypts only the necessary ciphertext
blocks. The NZB password is used during admission and excluded from saved
state. Locked manifests stay on disk while readable releases load.
The optional [Usenet cache](../decisions/0020-cache-verified-usenet-ranges.md)
retains verified bytes at the ends of admitted files. Encrypted members
retain only ciphertext. Usenet evicts its own records under the shared
volume guard. Reads fetch missing ranges as verified yEnc articles over
TLS using a separate playback pool. Admission, rechecks and prefetch
share a maintenance pool with one optional worker that fills startup
ranges for new imports. The worker yields to playback and never queues
the saved catalog on restart. Each open file tracks sequential reads.
A seek or close drops its interest in speculative work. Other readers
can keep a shared transfer running. Rechecks use the saved IDs without
fetching bodies.
[Usenet startup isolation](../decisions/0018-isolate-usenet-startup-failures.md)
keeps torrents available when the provider configuration or catalog is
unusable. A scoped route reports local readiness and catalog usage.

The reader validates manifests at startup and loads article maps on
demand. A separate [offline command](../decisions/0027-quarantine-unlinked-manifests.md)
can quarantine a manifest after repeated complete checks find no
references. Quarantined copies stay on the state volume. Core reads
the last aggregate report at startup for Dashboard.

For torrents, a read enters through the virtual filesystem. Head and index
bytes can come from the on-disk index cache. The torrent engine fetches
missing data from the swarm. The library manager owns the stubs and
per-release warm policy. The warmer can fill eligible files on add
and a catch-up pass covers the existing library. Catch-up uses free cache
space by default and can optionally evict windows of files with no recorded
play. [Cold releases](../decisions/0009-cold-releases.md) skip automatic
fills. They can still cache data during playback. A scan can read existing
windows and request missing ranges from the engine.

Torrent pumps share a bounded [read-ahead cache](../../playback/read-ahead.md)
in RAM. Eviction protects continuous bytes at each active position,
including separate positions on one file. Independent reads can share
the same chunks. An optional
[rolling cache](../../playback/read-ahead.md#rolling-cache) keeps
displaced unread ranges on a separate mount when the engine can still
verify the bytes in memory. Payload files are anonymous and last at
most one process lifetime. Write accounting survives restarts.

A pump can repair a gap behind its cursor one chunk at a time when RAM,
the rolling cache and verified engine pieces all lack data. It checks a
bounded window before extending its lead. Without warmup windows,
confirmed playback can qualify for nearby repairs while the primary
is still in warmup. These startup repairs and distant streaming repairs
yield to demand and piece pressure. Core measures whether contiguous
coverage grew after publication because a gap can still separate a
cached chunk from the reader.

With embedded subtitle hiding enabled, the virtual filesystem builds a
length-preserving overlay for Matroska and supported MOV_TEXT in
conventional self-contained, nonfragmented MP4. MP4 changes only the
four-byte `trak` type of eligible tracks to `free`. Unsupported MP4
layouts pass through unchanged. An active read drives preparation under
its normal limits. Reusable scans use verified torrent metadata even
when persistence is disabled. Another read can resume work after an
interruption. Completed plans can
optionally survive restarts in a bounded cache alongside the on-disk
index. The virtual filesystem checks each cached plan against the resolved
torrent file identity before use.
[ADR 0010](../decisions/0010-reuse-subtitle-preparation.md)

The control API's library probe asks
the engine for a bounded range of an existing file without starting a
mount session or preparing subtitles. The probe records evidence of
swarm readability. The caller decides when to retry or replace a release.

![Component view: the parts of the daemon](embed:Daemon)

### Preparing an existing library

An eligible new import can prepare its subtitle plan during warm on add.
For existing files an operator can request a separate, one-time pass.
The `subtitle-plans` command uses a private Unix socket in the state
directory. Only the daemon's user can connect. The command adds no
HTTP route or credential.
The daemon snapshots filed movie and TV identities, checks the local
cache and saves its progress in the state directory. A separately
requested phase can fetch missing pieces under a recorded budget.
A charged strict piece read defers automatic idle expiry while it is
in progress, up to the item's existing deadline. Explicit closure can
interrupt the read.
During steady confirmed playback with enough data buffered ahead, that
phase can request pieces from unrelated torrents at a reduced rate. It
yields when playback needs the resources for a start, seek or refill.
See [ADR 0015](../decisions/0015-prepare-subtitles-during-steady-playback.md).
When idle, two workers can prepare files from different torrents under
the same budget and scheduling limits. The checkpoint tracks any later
files completed ahead of the ordered cursor. A temporary marker keeps
older readers from opening such a checkpoint for maintenance.
See [ADR 0016](../decisions/0016-prepare-subtitles-in-parallel.md).
Restarting leaves unfinished work paused. The checkpoint and the reusable
plans have [different lifetimes](../decisions/0013-checkpoint-subtitle-preparation.md).

![Preparing and checking saved plans](embed:LibraryPreparation)

### Who may call it

One auth gate wraps both HTTP servers, the control API and the engine's
server on port 8090. Every request is checked against one route-to-scope
table, and a route with no registered scope is refused. Callers hold named
tokens, kept as hashes in a token file that is read at start. A token carries
only the scopes its caller needs, and `admin` implies all of them. Only the
health and liveness probes are open on the authenticated control port.
Only the two webhook routes accept `?token=`. A legacy `api_token` holds
all scopes. Without credentials, open-port refusals still apply.

Dashboard hosts the browser interface. It uses a dedicated read token for
monitoring. Administration requires the viewer login and a signed proxy
assertion. Core checks that assertion against a nonempty admin email list
on each operation. Open and legacy modes cannot serve these requests.
See [ADR 0004](../decisions/0004-scoped-authentication.md) and
[ADR 0026](../decisions/0026-dashboard-administration.md).

![Component view: the auth gate, the token file and who calls the control API](embed:Authentication)

### Status

Implemented, inherited from Tiramisu and running. Authentication is opt-in
and scoped (see "Who may call it"); with no token configured the control API
and the engine's server are open and meant to be reachable only from the host
and a trusted network. Planned changes are in the repository's `docs/roadmap.md`;
ideas not yet planned are in `docs/ideas.md`.
