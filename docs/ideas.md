# Ideas

Things that would make Flodni more reliable or easier to maintain, not yet
planned. An idea moves to [roadmap.md](roadmap.md) when it is chosen; until
then nothing here is a commitment. Everything that was listed here moved to
the roadmap's "Ideas round (after v0.1.0)" section on 2026-11-14.

## Later product work

### Usenet future improvements

The [reader](deploy/usenet.md) already verifies the layout, checks every
selected article with STAT and serves direct video or a single video in
stored RAR volumes on demand. The reader can open supported encrypted
members when the NZB includes a password and an archive key is configured.
Playback has separate NNTP connections. Optional disk windows retain
verified media ranges and can warm on new imports. The scoped status
route reports catalog usage, startup degradation and cache activity.
The [roadmap](roadmap.md#embedded-usenet) calls for a trial before
automation. [Playback, imports and Bridge](roadmap.md#playback-imports-and-bridge)
lists the planned compatibility work, including obfuscated file identification
and additional stored RAR headers. The proposals below remain unplanned.

#### Prove the whole path first

1. Combine the two [bridge test suites](../bridge/TESTING.md) in one
   deployment where Sonarr and Radarr read from the real FUSE mount.
   The separate suites already test imports against a simulated daemon
   and mounted reads with simulated clients. Keep real accounts out of CI.
2. Compare bytes at the beginning, middle, end and across volume boundaries
   for direct and clear or encrypted RAR4 and RAR5 fixtures in the mounted
   workflow. Test missing and corrupt middle
   articles separately. A missing article must prevent publication. A
   present but corrupt payload may pass STAT and must fail verification
   when read. Never serve a partial release as a complete import.
3. Use the [standalone probe](deploy/usenet.md#sample-an-nzb-without-deploying)
   with authorized posts on the intended network. Verify indexer searches
   and provider login separately. Count eligible results, admitted posts
   and successful plays for the same titles on each source. Track search
   quota, bytes per play, time to import, first byte, stalls and seek time.
4. Test Plex scans, resume, Direct Play and transcoding, including external
   subtitles, embedded tracks, language selection and multiple audio
   tracks. Repeat with concurrent streams and an active torrent. Rehearse
   rollback with the existing library intact before enabling automation.

#### Keep one release decision per request

For a Seerr request, let Sonarr choose the episode or Radarr the movie.
Prowlarr can sync indexers to both. The app selects a release and sends
it to the appropriate torrent or NZB client. The bridge should expose
the library link only after Flodni admits the release. Plex sees one
file. Keep a combined ranking view as a dry-run diagnostic using the
app's eligible results. A second automatic ranker could duplicate grabs
and disagree with upgrades, blocklists and quality cutoffs.

An example target order is a Hungarian release on a private tracker,
then English from a Usenet indexer, then English on public torrents.
The news provider supplies articles after selection. It has no search
priority. Try the following in disposable profiles before rollout.

- Keep the quality floor. Group qualities only where the operator accepts
  either. Test custom formats for Hungarian audio (+10,000), English
  (+1,000) and a preferred group (+100). A penalty of −10,000 for an
  excluded language could also reject a wanted dual-audio release. Check
  additive scores, minimum score and upgrade cutoff on each profile.
- Try a delay profile preferring Usenet for comparable candidates and
  indexer priorities 1, 10 and 40 respectively, lower first. Quality can
  outrank custom format score, and protocol can outrank indexer priority.
  These examples cannot enforce strict tiers. Keep public indexers
  interactive-only when an automatic public grab would be unacceptable.
- Compare automatic search, interactive search and RSS in both apps.
  Include equal and unequal quality, a misleading language token, a
  season pack, a rejected release and a later same-quality Hungarian
  upgrade. Verify actual audio and one grab per request. Keep fallback
  and retries with the app that owns the request.

#### Detect losses and recover safely

- Start with a report-only rotation of the existing
  [availability check](deploy/usenet.md#availability-before-and-after-import).
  Check linked manifests oldest first. Try one per hour with at least six
  hours between checks of a release. Show the oldest check age so growth
  cannot silently leave the library unchecked. Give playback priority.
- Treat explicit missing replies separately from authentication failures,
  quota limits, timeouts and provider outages. Back off on inconclusive
  checks. Pause retries across the provider during a widespread failure.
  Verify how each app handles failed jobs before allowing automatic
  blocklisting. Exercise an outage followed by recovery without regrabs.
- Trial replacement only after repeated misses on separate sweeps. Start
  with two confirmations and a bounded retry budget. Have the owning app
  find another eligible release. Admit it, sample reads and verify the
  intended audio before switching the link. Retain the previous target
  for rollback and active readers. Apply the same rule to upgrades.
  Never splice different releases into one open stream.

#### Reduce startup cost and buffering

- Measure layout BODY requests separately from pipelined STAT time.
  A hundred volumes can require two hundred endpoint reads before
  publication. Measure pool contention and cancellation before tuning
  concurrency or batching. Preserve the complete availability check.
  Keep the queue pending while it runs. Playback should start from the
  requested range without a fresh sweep or a whole-file download.
- Compare [sequential read-ahead](deploy/usenet.md#cost-and-buffering)
  with an adaptive window based on bitrate, latency and available
  connections. Preserve cancellation on seeks and close, reserved
  playback capacity and shared transfers. Measure peak process memory,
  kernel cache, wasted bytes and p95 seek latency under concurrent load.
- Compare torrent evictions with and without the
  [verified range cache](deploy/usenet.md#verified-video-ranges).
  Measure repeat starts after a restart and after eviction under a
  fixed shared volume allowance.

#### Expand coverage from measured rejection reasons

- Evaluate PAR2 file identification separately from repair. Reject
  ambiguous mappings and verify signatures before naming a video.
- Prioritize RAR layouts with variable part sizes and multi-file season
  packs by observed frequency. Map episodes and sidecars independently.
  Require deterministic paths, random seeks, checksum checks and bounded
  work on malformed or incomplete sets.
- Evaluate small, bounded PAR2 repairs only if measured losses justify
  their bandwidth and CPU cost. Keep compressed, solid and additional
  encryption layouts outside the supported subset until a design can seek
  safely without full extraction or retaining passwords. Test decoder edge
  cases and native library builds on each supported architecture.

#### Make capacity and provider health visible

- Show source, last check, reason for failure, active reads and a manual
  recheck in the control panel. Export aggregate metrics for Grafana by
  source and outcome. Include connection utilization, throughput, RAM,
  cache hits, admission time, start and seek latency, stale checks,
  failed reads and replacement outcomes. Keep credentials, queries,
  titles, article IDs and per-release labels out of telemetry.
- Use the reported catalog usage and quota to guide a retirement design.
  Preview unreferenced manifests, allow a grace period and recheck
  library links, queued jobs and open handles before retirement. Test
  backup and restore of links and manifests together. Recheck availability
  after restore.
- Compare a second indexer for search gaps and a second provider for
  confirmed article gaps. Measure unique recoveries, retention, connection
  limits, quotas, subscription cost and EU data handling. Try a secondary
  provider only for the same article with independent integrity checks.
  Keep credentials and retry budgets separate.

## Must fix

Bugs and data-loss risks.

- **Reject stale warmup buffers after piece repair.** [UNPLANNED]
  The [warmup gate](../internal/warmup/warmup.go) checks the range's current
  verification state. The [synthetic cache test](../internal/warmup/index_test.go)
  `TestStaleBytesPassTheGateOfARepairedPieceToday` shows that bytes copied
  before repair can overwrite verified data. Full playback remains unverified.
  Test a read spanning hash failure and repair through FUSE. Require repaired
  bytes across the affected range and preserve the existing verified disk
  window during a failed refetch.
- **Enforce one Bridge writer per state directory.** [UNPLANNED]
  [Bridge startup](../bridge/flodni_bridge.py) creates staging directories and
  rewrites interrupted torrent rows before binding its listener. Acquire an
  exclusive lock before staging and journal mutations and hold it across
  atomic journal replacements. Start two processes with the same state and
  distinct ports. After the first replaces the journal, check that the second
  still exits without changing journals or staging. Check that retrying
  startup succeeds after the first exits.

## Should improve

- **Evict torrent RAM by bytes released from the active cache.** [UNPLANNED]
  The [eviction loop](../internal/gostorm/torr/storage/torrstor/cache.go)
  estimates how many pieces to drop using the nominal piece length. Use the
  bytes actually released from active pieces to reach capacity. When the
  excess is exactly one whole piece and a whole piece is eligible, require
  exactly one eviction. Test a short final piece and an already released
  candidate while readers protect another piece. Check that eviction
  reaches capacity when enough eligible bytes exist and stops there.
- **Bound concurrent torrent filing jobs.** [UNPLANNED]
  [Bridge filing](../bridge/flodni_bridge.py) starts a thread per claimed
  torrent, including during multi-grab requests. Bound active jobs and test a
  burst of distinct and duplicate submissions with workers blocked. Check
  that active jobs stay within the limit and a hash gets one claim while
  queued or running. Test temporary saturation with Sonarr and Radarr.
  Check that both can retry after capacity returns and that neither
  blocklists the release. Force a worker failure and check that
  resubmission can claim the same hash again.
- **Report Bridge journal and staging discrepancies.** [UNPLANNED]
  The [cleanup failure test](../bridge/tests/test_bridge.py) leaves a staging
  link after its journal row is removed. Compare journals and staging
  directory entries read-only. Report missing and unreferenced staging
  entries without following links or probing media through FUSE. Test
  cleanup residue, missing links, unsafe directory links and a legacy
  folder shared by active rows. The shared folder must stay referenced and
  journals and staging must stay unchanged.
- **Count Bridge submissions, jobs and client history separately.** [UNPLANNED]
  [Bridge admission and polling](../bridge/flodni_bridge.py) deduplicate
  uploads and report job status. Use local aggregate counts with bounded stage
  and outcome labels to distinguish attempts, retries, deduplicated posts,
  distinct jobs and downstream history rows. Report unavailable or unknown
  client outcomes separately and exclude identifiers from labels. Simulate
  duplicate posts, delayed or absent client polling and history, a Bridge
  restart and a season pack. Verify that one job can produce several episode
  rows and that unknown outcomes stay distinct from failures.

From the upstream v1.13.6 to v1.14.4 review (2026-12-02). Each changes the
vendored engine's request scheduling, so each needs the owner (hard rule 4)
and none of the upstream diffs applies as is. Designed upstream, not built
here. Take one only when this host's stalls point at it.

- **A peer that keeps us choked gives up its slot sooner** (upstream
  v1.13.6 to v1.13.8). Would target `swarm` stalls. Upstream changed it five
  times in three days, from learned per-client waits to a fixed table per
  client family, so it is not settled. Evidence first: do choked peers hold
  connection slots during this host's stalls?
- **A silent holder loses its requests once another peer would serve them
  sooner** (upstream v1.13.6), instead of after the fixed 2 s
  (`holderStallAfter` in `steal-request-grace.go`). Would target reads over
  1 s. Needs per-peer delivery and latency estimates the vendored engine
  does not keep.
- **Hedges gated by their outcome** (upstream v1.13.6): stay on while at
  least half of the last 20 arrive first, and go to the peer with the
  shortest expected delivery. The vendored engine hedges without checking
  that a hedge pays off.

## Nice to have

None.

## Enterprise-grade, optional

None.
