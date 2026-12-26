# Ideas

Nothing here is planned. An idea moves to [roadmap.md](roadmap.md) when
the owner chooses it. The original list moved to the roadmap's "Ideas
round (after v0.1.0)" section on 2026-11-14.

## Release qualification

These are optional experiments beyond the
[playback reliability roadmap](roadmap.md#playback-reliability-and-import-accuracy).
Use synthetic media and disposable state. No result or capacity guarantee
is implied.

- **Run for a full day.** [DESIGNED] Extend the
  [six-hour soak](../tests/e2e/capacity.md#six-hour-soak) to 24 hours of
  playback, imports and idle periods. Track retained memory, leaked readers,
  open files, failed starts and stalls per confirmed playback hour.
- **Mix sources and background work.** [DESIGNED] Run torrent and Usenet
  playback together during metadata scans and import bursts. Measure each
  viewer's progress, admission refusals and time spent waiting for slots.
- **Interrupt state writes and fill a test disk.** [DESIGNED] Cap a scratch
  volume, stop a write mid-flight and restart. Check the original journal,
  cached bytes and retry behavior before considering automatic recovery.
- **Compare a candidate against the deployed release.** [DESIGNED] Replay
  identical workloads on the same host. Compare startup, steady reads,
  failures, idle growth and recovery. Keep the results separate from the
  Dashboard's observational release trends.
- **Reproduce a mount startup freeze.** [DESIGNED] Trace process startup
  and concurrent FUSE requests before changing mount initialization.
- **Try stricter cache checks under damage.** [DESIGNED] Compare startup,
  offline behavior and repair on damaged windows before changing defaults.

## Engine reliability options

Use the [engine reliability and capacity tests][capacity] and the planned
[memory and cache work][playback] to decide which problems remain.

### Integrity and playback

- **Wait for verified pieces.** Responsive reads can return bytes before
  the piece hash is known. A later cache drop cannot recall those bytes.
  If that exposure matters, compare new streams with `ResponsiveMode` on
  and off under slow delivery and piece failure. Check exact bytes across
  FUSE, time to first byte, seek latency and stalls per confirmed hour.
  Require evidence across all read paths before promising verified playback.

### Capacity and fairness on one host

- **Limit new viewers under memory pressure.** If deferring background
  work still leaves too little headroom, consider queuing or refusing new
  viewers. Agree on a maximum wait and a visible failure first. Check that
  existing streams keep making progress and queued work resumes when
  pressure falls.
- **Protect two viewers of the same file.** Revisit the
  [second reader measurements][second] if secondary readers exceed 10% of
  play stalls. Replay a subtitle scan and two genuine players seeking apart.
  Compare each reader's longest wait and throughput. A blanket delay can
  starve the second player and tie up FUSE workers.
- **Pause speculative reads.** [Fill pacing](playback/read-ahead.md#fill-pacing)
  already meters bulk pump traffic. If stalls coincide with background
  fills, trial [upstream's pause][pause] on other torrents when contiguous
  playable bytes run low. Resume at a higher threshold. Keep demand reads
  moving and compare stalls per confirmed hour and background completion
  times against pacing alone.
- **Change peer scheduling only with evidence.** The
  [three scheduler ideas](#should-improve) need full slots with persistently
  choking peers, willing peers sitting idle or a low hedge win rate,
  respectively. Check the [peer counters][peers] first. Trial one change
  at a time with owner approval for any vendored engine work.

### What would justify another upstream trial

Tiramisu's latest release as of 2026-12-21, [v1.14.9][release] (2026-12-20),
only redesigned the Devices card. Flodni already corrects resume reads.
A [Cues test](../internal/daemon/engine_bridge_test.go) checks that a
read from the head to the MKV index in the tail and back stays in warmup.
Keep the library cursor deferred pending measured demand. Skip synthetic
stall videos because they change the bytes a reader receives.

[ADR 0007](architecture/decisions/0007-stay-off-tentacle.md) assessed
v1.13.1. On 2026-11-24 upstream [excluded default public trackers][trackers]
for known private torrents and added [DHT and PEX guards][discovery].
Parity remains unproven. Reconsider Tentacle only for reproducible playback
gains on Flodni workloads. Across add, wake, refresh and restart, prove
that stored private trackers win and private torrents never use DHT, PEX,
public tracker fallback or holepunch.
Prove API compatibility or a migration for existing callers, then rehearse
state migration and rollback. Budget for maintaining the diverged engine.
Preserve GPL-3.0 and Tiramisu attribution, check each component's licence
and update [NOTICE](../NOTICE) for any code under another licence.

### Support beyond one installation

- If incidents require sharing raw logs, design a local diagnostic report
  with an allowlist of versions, limits, aggregate pressure and error
  counts. Test redaction with seeded secrets, paths, titles, hashes, peer
  addresses and tracker URLs. Let the operator inspect it before sharing.
- Before promising support, publish tested version combinations, host
  limits and workloads, plus upgrade and rollback instructions. Inventory
  each shipped build's source, dependencies, licences and notices.
- For independent operators or customers, isolate state, mounts, secrets
  and resource limits per instance. Count the extra memory and operating
  cost. Consider a fenced standby only if a restore rehearsal misses an
  agreed recovery target. Test that only one instance can write.
- If accountability requires an audit trail, decide which actions need
  attribution, who can read them and when records expire. Test expiry
  and avoid retaining viewing history by default.

[playback]: roadmap.md#playback-startup-recovery-and-cache-integrity
[capacity]: roadmap.md#engine-reliability-and-capacity-qualification
[second]: roadmap.md#a-second-reader-on-a-playing-file-after-v2026113
[peers]: roadmap.md#stall-peer-evidence-after-v2026118
[pause]: https://github.com/MrRobotoGit/tiramisu/commit/bf3d688f7
[release]: https://github.com/MrRobotoGit/tiramisu/releases/tag/v1.14.9
[trackers]: https://github.com/MrRobotoGit/tiramisu/commit/903668b90e
[discovery]: https://github.com/MrRobotoGit/tiramisu/commit/0379553520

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
  recheck in an administrator view. Export aggregate metrics for Grafana by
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

The two must-fix items are now steps 10 and 11 in
[Playback, imports and Bridge](roadmap.md#playback-imports-and-bridge).

## Should improve

From the upstream v1.13.6 to v1.14.4 review (2026-12-02). Each changes the
vendored engine's request scheduling, so each needs the owner (hard rule 4)
and none of the upstream diffs applies as is. Designed upstream, not built
here. Take one only when this host's stalls point at it.

- **A peer that keeps us choked gives up its slot sooner** ([upstream][choke]
  v1.13.6 to v1.13.8). Would target `swarm` stalls. Upstream changed it five
  times in three days, from learned per-client waits to a fixed table per
  client family, so it is not settled. Evidence first: do choked peers hold
  connection slots during this host's stalls?
- **A silent holder loses its requests once another peer would serve them
  sooner** ([upstream][silent] v1.13.6), instead of after the fixed 2 s
  (`holderStallAfter` in `steal-request-grace.go`). Would target reads over
  1 s. Needs per-peer delivery and latency estimates the vendored engine
  does not keep.
- **Hedges gated by their outcome** ([upstream][hedge] v1.13.6) stay on
  while at least half of the last 20 arrive first, and go to the peer with the
  shortest expected delivery. The vendored engine hedges without checking
  that a hedge pays off.

[choke]: https://github.com/MrRobotoGit/tiramisu/commit/c8962aebe
[silent]: https://github.com/MrRobotoGit/tiramisu/commit/f66db3f3a
[hedge]: https://github.com/MrRobotoGit/tiramisu/commit/a5b859e65

## Nice to have

None.

## Enterprise-grade, optional

See [support beyond one installation](#support-beyond-one-installation).
