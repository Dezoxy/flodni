# Roadmap

What is being worked on, in order. A step may span independently tested pull
requests. Each merges only after review and all required checks pass.
[ideas.md](ideas.md) holds what is not planned yet.

## Shared playback buffers

**[IMPLEMENTED]** Core protects [continuous RAM ranges](playback/read-ahead.md)
by byte capacity at distinct playback positions. Viewers of the same
file can share cached bytes and receive independent read-ahead. A
[matched stop](playback/plex.md#play-webhook) can leave a second viewer
playing. An optional [rolling cache](playback/read-ahead.md#rolling-cache)
saves verified unread evictions on a separate mount. Dashboard shows
the protected payload and rolling cache activity.

**[SIMULATED]** The [pump replay](../internal/daemon/pump_gap_replay_test.go)
exercises up to 3 GiB of RAM with staggered readers. It measures
continuous coverage and requests to a synthetic source. It excludes
disk spill, retained engine pieces, FUSE and player buffering.

## Usenet catalog capacity

**[IMPLEMENTED]** Core and Bridge accept a matching
[catalog quota](deploy/usenet.md#state-checks-and-rollback) up to
2 GiB. The default stays at 128 MiB. Core validates saved manifests
on startup and loads full article maps on demand. The quota counts
serialized metadata independently of the rolling video cache.

**[SIMULATED]** A private synthetic catalog filled exactly 2 GiB.
All 9,321 releases loaded on two starts. Sampled reads at the start,
across article boundaries and at the end matched. Further admission
failed without changing the catalog. This measures a local fixture
with a simulated source. It does not establish provider availability.

**[IMPLEMENTED]**
[Offline maintenance](deploy/usenet.md#offline-catalog-maintenance)
checks library links, staging and Bridge jobs. A backup job can run
it with all writers stopped after verifying a cold backup. At least
14 days of observed absence precede a reversible move. Quarantined
copies stay available for explicit restore.
[Dashboard](dashboard/usenet.md#catalog-maintenance)
shows aggregate counts, sizes and growth from the last saved report.
It has no maintenance controls.

## Plex details for a file opened more than once

**[IMPLEMENTED]** One fresh
[Plex match](dashboard/playback-api.md#optional-plex-sessions)
can show the viewer, device, state and progress when the same torrent
file stays open through several handles. Overview, Live network and
Playback label combined file reads and withhold individual measurements.
Multiple matching Plex sessions supply no names. The existing display
settings, numeric screen sharing and playback controls stay in place.

**[SIMULATED]** With a private test torrent and two real FUSE opens,
one simulated paused session showed its details in both APIs. A second
Plex session removed the names. Closing one handle restored individual
measurements on the next unique match. Tests cover stale samples, new
opens, opt-outs and old device labels.

## Core, Dashboard and Bridge reliability plan

All 30 items below are implemented in source. The numbers follow the
approved plan. [SIMULATED] describes tests with synthetic inputs and
disposable state. Release and deployment are separate decisions.

### Core recovery and playback

1. **Recover interrupted TV replacements.** [IMPLEMENTED] A private
   [journal](operations/backup-and-recovery.md#interrupted-tv-replacements)
   and a SQLite marker identify a committed batch or prove which partial
   writes to undo. Ambiguity preserves both releases and pauses library
   changes and cleanup. Playback and browsing remain available.
2. **Explain read timeouts.** [IMPLEMENTED] Separate counters distinguish
   the two torrent
   [read deadlines](playback/playback.md#foreground-read-deadlines)
   from immediate retry refusals. The existing expiry total still covers
   torrents and Usenet.
3. **Record where playback failed.** [IMPLEMENTED] The
   [incident history](dashboard/core.md#anonymous-playback-history)
   can show relative first and last failure times, an estimated phase
   and recovery. The private timing file must match the bounded history.
4. **Verify the file on immediate reopen.** [IMPLEMENTED] TV adds request
   [name invalidation](reference/fuse.md) after releasing library locks.
   [SIMULATED] A Linux mount returned the old file on 12 of 12 immediate
   reopens with a one-second entry timeout. After the change, all 12
   returned the new inode, size and bytes. Global timeouts are unchanged.
5. **Audit the SSD cache offline.** [IMPLEMENTED] The
   [read-only audit](playback/warmup.md#offline-ssd-block-audit)
   checks an offline snapshot against existing block records. It
   separates mismatches, missing proof and incomplete scans.
6. **Track failed cache repairs.** [IMPLEMENTED] Core
   [counts failed writes](operations/metrics.md#checked-cache-repairs)
   even when peer delivery succeeds. An eligible zero-byte failure can
   get one bounded retry with the verified bytes.
7. **Cancel obsolete episode warming.** [IMPLEMENTED] A skip or stop can
   withdraw queued [next-episode work](playback/warmup.md) attributable
   to one viewer. Shared, manual and already running work is protected.
8. **Confirm a torrent upload is saved.** [IMPLEMENTED] The optional
   [save confirmation](deploy/authentication.md#confirming-an-upload)
   requires a successful response and a commit header. Other callers
   retain the asynchronous default.
9. **Schedule rechecks for linked Usenet releases.** [IMPLEMENTED] The
   [opt-in scheduler](deploy/usenet.md#scheduled-rechecks-for-linked-releases)
   needs a fresh caller list. It defers to playback and backs off during
   outages. Limits of one per hour overall and one per six hours per
   release survive restart. Core never regrabs.
   [SIMULATED] A local server saw one scheduled check of five articles.
   After restart, it saw no repeat in two 64-second intervals, first
   without a caller list and then with a fresh one.
10. **Accept valid Usenet edge cases.** [IMPLEMENTED] A
    [pinned decoder patch](../internal/nntppool/reader.go)
    distinguishes zero checksums and one-byte parts from missing data.
    [SIMULATED] Local article fixtures cover corruption, invalid spans
    and missing required checksums.

### Dashboard investigations and daily use

11. **Investigate a buffering event in one view.** [IMPLEMENTED] The
    [session timeline](dashboard/playback.md#session-timeline) separates
    player reports, slow and pending reads, seeks and failures. Missing
    data and uncertain matches stay visible.
12. **Show what Plex is converting.** [IMPLEMENTED] Playback separates
    [stream decisions](dashboard/playback-api.md#plex-stream-decisions)
    for video, audio and subtitles. It shows speed and throttling when
    reported.
13. **Compare two snapshots.** [IMPLEMENTED] Pin a
    [baseline](dashboard/interface.md#compare-two-samples) in five
    live views. Restarts, counter resets and stale samples can invalidate
    a comparison. The baseline stays in memory.
14. **Search the entire import backlog.** [IMPLEMENTED] An explicit
    [full snapshot](dashboard/imports.md#reading-the-snapshot)
    retrieves screened pages beyond the default 200 jobs. An expired
    batch requires a new load.
15. **Keep your place on refresh.** [IMPLEMENTED] In
    [Imports](dashboard/imports.md#keep-your-place), a manual refresh
    keeps the query, filters, order and position when possible. A unique
    live match preserves selection. Changed outcomes show the previous
    label. Sharing clears private details. [SIMULATED] A browser test
    found one matching job on the last of 251 pages, followed the job
    across two refreshes and kept the filter when no outcome changed.
16. **Show time in each import stage.** [IMPLEMENTED] The
    [stage intervals](bridge/dashboard.md#import-stage-times)
    distinguish admission, preparation and observed client confirmation.
    Confirmation includes polling delay. Restored jobs have no live clock.
17. **Measure imports by submission date.** [IMPLEMENTED]
    [Import trends](dashboard/trends.md) tracks each job on the UTC
    day Bridge accepted it. The view spans 30 days. Duplicate replays
    add no claim. Mixed, partial and unknown outcomes stay distinct.
    The separate statistics writer can miss recent observations.
18. **Show effective settings.** [IMPLEMENTED] Administrators can
    [compare values](dashboard/administration.md)
    in saved and running settings and identify environment overrides
    and pending restarts. Secret values stay hidden.
19. **Highlight library changes.** [IMPLEMENTED] The Movies and TV view
    [compares complete scans](dashboard/movies-tv.md#comparing-scans)
    for link and cache changes. An incomplete list cannot prove removal.
20. **Add a screen-sharing mode.** [IMPLEMENTED]
    [Shared views](dashboard/interface.md#screen-sharing) show aggregate
    numbers and copy only screened summaries. The browser still receives
    authenticated data. A confirmed exit restores private views.

### Bridge durability and import evidence

21. **Validate the Usenet journal strictly.** [IMPLEMENTED] Before
    [recovery](bridge/operations.md#usenet-journal-recovery), Bridge
    checks size, duplicate IDs and staging paths. New jobs avoid occupied
    staging directories.
22. **Protect accepted job records against power loss.** [IMPLEMENTED]
    Bridge [syncs](bridge/operations.md#job-journal-durability) each
    journal file and its containing directory. If a visible rename
    cannot be confirmed durable, writes to that journal stop until
    restart.
23. **Reconcile interrupted submissions.** [IMPLEMENTED] The
    [interruption report](bridge/operations.md#interrupted-submissions)
    compares private manifest evidence, Core's local catalog and staging
    links. Interrupted Usenet jobs stay on hold and retain existing
    links regardless of the match. Bridge never resumes those imports
    automatically. [SIMULATED] Across six abrupt exits, two restarts
    per case preserved all existing links. Core replies were synthetic.
    Process exits do not model a power cut.
24. **Explain invisible duplicate grabs.** [IMPLEMENTED] Bridge warns
    once per accepted request when a torrent belongs to the
    [other category](bridge/compatibility.md#qbittorrent-category-limits).
    Ownership, visibility and client responses stay unchanged.
25. **Show why Sonarr or Radarr is waiting.** [IMPLEMENTED] Optional
    [live queue checks](bridge/history.md#live-queue-reasons) require
    client history. Only a recent match can supply a reason. Bridge
    keeps raw queue replies out of storage.
26. **Find individual missing Usenet links.** [IMPLEMENTED] The
    [offline preview](bridge/staging.md#usenet-link-preview) reports
    counts by default. Only a single selected job can reveal verified
    missing filenames. It makes no changes.
27. **Detect repeated NZB work.** [IMPLEMENTED] The offline
    [repeat report](bridge/history.md#repeated-nzb-work) groups uploads
    by matched manifest evidence. It leaves individual jobs separate.
28. **Retry inconclusive history checks.** [IMPLEMENTED] A timed-out
    final [client check](bridge/history.md#client-history-checks)
    can retry once within the same budget using the original cutoff.
    Later grabs cannot receive credit.
29. **Keep movie and TV imports moving.** [IMPLEMENTED] Optional
    [alternation](bridge/admission.md#torrent-filing-order) shares
    eligible torrent dispatches under contention. The default order,
    admission and worker limits are unchanged.
30. **Test the whole import chain before upgrades.** [IMPLEMENTED] The
    [opt-in check](../bridge/integration/README.md#full-import-chain)
    runs the pinned clients with Bridge and a real Core FUSE mount.
    [SIMULATED] Sonarr and Radarr each imported a generated video from
    a private torrent and a local news fixture. All four cases verified
    the complete file through its library link before and after a
    same-build Core and Bridge restart.

## Live investigations, TV seasons and client retry tests

[IMPLEMENTED] describes source. [SIMULATED] covers isolated tests with
synthetic inputs. Deployment and production measurements are separate.

1. **Pause live Dashboard views.** [IMPLEMENTED] In Overview, Live
   network, Playback, Cache and Usenet,
   [Pause updates](dashboard/interface.md#pause-updates) cancels active
   checks and freezes the current sample and motion. **Update once**
   checks each source and stays paused. **Resume** restarts polling.
   Switching views or reloading clears the pause.
2. **Inspect one day in Reliability.** [IMPLEMENTED] On the
   [heatmap](dashboard/reliability.md#read-the-daily-heatmap),
   **Investigate this day** filters the incident list by UTC date while
   keeping the release filter. The 30-day counts include all retained
   releases. The list holds at most 32 examples before filtering.
3. **Group TV episodes by season.** [IMPLEMENTED] The
   [season view](dashboard/movies-tv.md#browsing-by-season) groups
   screened entries from the loaded list, keeps links and warm evidence
   visible and flags duplicates and incomplete results. A gap does not
   prove that an episode is missing. The view makes no extra requests.
4. **Replay Core's starvation watchdog.** [SIMULATED] In the
   [timing replay](playback/read-ahead.md#starvation-watchdog-timing),
   the latest 16 visits at 500 ms intervals span only 7.5 seconds.
   Revival needs at least nine. A 15-second window kept enough samples
   at the fast and sparse intervals tested. A blocked read still delays
   evaluation. Runtime policy is unchanged.
5. **Compare pump positions during demand reads.** [SIMULATED] The
   [demand replay](operations/metrics.md#stall-origin) checks positions
   across a two-second wait. A pump can advance and still finish behind
   demand. A pump just past the read or a replacement already ahead
   can give the same `swarm` label. The read path is unchanged.
6. **Measure client retries against Bridge.** [IMPLEMENTED] The
   [replay](../bridge/integration/README.md#optional-sab-retry-experiment)
   counts requests from pinned Sonarr and Radarr, then checks deliberate
   replays separately. Bridge admission limits and responses are unchanged.
   [SIMULATED] Neither client retried a busy upload, a busy upload with
   a retry hint or a lost acknowledgement during the measured interval.
   The check included ten seconds after the initial call and tracked
   uploads through client shutdown. After two explicit replays, each
   case had one saved claim. Client history was sampled before shutdown.

## Bounded health checks and filing compatibility

1. **Bound stuck Core health checks.** [IMPLEMENTED] Concurrent
   [health requests](operations/health.md#health-and-liveness) share
   one running check per component. Each caller has its own deadline.
   A stuck check keeps its slot until it returns. [SIMULATED] Tests
   cover concurrent reports, repeated timeouts, independent components
   and recovery. The HTTP response format is unchanged.
2. **Skip contradictory numeric episode guesses.** [IMPLEMENTED] Core
   skips a [numeric guess](reference/file-lifecycle.md#replace-policy)
   that conflicts with its season folder, including season zero.
   Explicit episode labels still apply. Resubmitting the
   same pack preserves the existing conflicting choice if the stub and
   registry still identify it. An unchanged retry reports
   `already_present`. Existing files require no migration.
3. **Record Bridge category compatibility.** [SIMULATED] The
   [category tests](bridge/compatibility.md#qbittorrent-category-limits)
   cover both orders, mixed batches and journal reload. Submitting
   one active torrent in two categories can return success twice while
   only the first category lists the job. A category change can succeed
   without moving it. Responses, routing and ownership are unchanged.
4. **Check the full release ID before replacing TV episodes.**
   [IMPLEMENTED] The
   [replace policy](reference/file-lifecycle.md#replace-policy)
   uses full torrent hashes for single episodes and packs, even when
   the filename is identical. A permitted replacement must pass the
   [readability check](library/replacement.md#replacing-a-release).
   A preview reports policy only. [SIMULATED] Tests cover refusals,
   unreadable releases, rollback, metadata refresh and siblings behind
   a linked media directory. Existing filenames stay valid.

## Playback diagnostics, import reliability and Dashboard design

The order sets implementation priority. Independent tests can run in
parallel. [IMPLEMENTED] describes source. [SIMULATED] covers isolated
tests with synthetic inputs. The optional 24-hour mixed workload falls
outside this plan. Release and deployment remain pending.

1. **Match buffering to reader evidence.** [IMPLEMENTED] Core's opt-in
   [reader sample](operations/logging.md#live-reader-quality) can report the
   age of the oldest pending read. It defaults off. The playback guard
   is unchanged.
   [SIMULATED] A separate comparison sampler outside Flodni matches
   one player to one reader and exports only aggregates. It uses player
   data and stalls after seeks to exclude seek intervals from attribution.
   It compares Plex buffering with stalls and with pending or failed
   reads during startup and steady playback. Isolated checks with
   synthetic player states, Core and FUSE covered startup, playback,
   seeks, ambiguity and gaps.
   Coincidence cannot establish cause.
2. **Follow a session from Overview to Playback.** [IMPLEMENTED]
   [Overview](dashboard/overview.md) pairs featured sessions with service
   status and traffic. A unique match opens the
   [timeline](dashboard/playback.md#session-timeline) with first byte,
   recent slow reads and estimated coverage when available. A matched
   timeline can also show a read offset jump, the latest failure and
   the oldest pending request. A jump alone cannot establish that the
   viewer sought. [SIMULATED] The
   [browser tests](dashboard/browser-tests.md) cover both themes, phones,
   desktops, keyboard use and missing samples.
3. **Explain mounted readiness.** [IMPLEMENTED] Bridge separates first and
   follow-up [checks](bridge/dashboard.md#mounted-activity), including
   discarded passes for removed or replaced jobs. Known reasons for an
   unavailable result include playback guards, missing verified header
   bytes and helper failures. Checks and enforcement default off.
4. **Measure Usenet admission bursts.** [IMPLEMENTED] Bridge retains
   [event counts](bridge/dashboard.md#usenet-admission-window) by cause
   across restarts, including saturation. Wait and probe p95 and p99 use
   up to 256 completed probes since startup. [SIMULATED] The
   [burst replay](../bridge/TESTING.md#usenet-admission-burst) separates
   new jobs from retries and checks that the queue empties. Extra slots
   reduced refusals but took longer to drain. Queue and concurrency
   limits stay unchanged pending representative evidence.
5. **Account for staging and import evidence.** [IMPLEMENTED] The
   [offline report](bridge/staging.md) groups entries by age, category,
   journal match and confirmed library link matches. Other references
   remain unknown. It deletes nothing. [Imports](dashboard/imports.md)
   shows job age and target counts for partial or mixed outcomes. Ignored
   events alone establish neither import nor failure.
6. **Measure two viewers on one file.** [IMPLEMENTED] The
   [shared file test](../tests/e2e/capacity.md#two-viewers-seeking-apart)
   checks bytes and progress as two viewers seek apart with and without
   a simulated subtitle scan. It compares each viewer's longest wait,
   throughput, slow reads and stalls per observed hour. Read-ahead gaps
   are sampled by file region. Samples cannot identify a viewer or prove
   a stall. Scheduling is unchanged.
7. **Complete the other nine Dashboard views.** [IMPLEMENTED] The
   [Dashboard](dashboard/interface.md) highlights a reader's path and
   potential bottlenecks in Live network. Cache shows allocation, warmup
   and integrity. Reliability pairs its heatmap and gaps with incident
   severity and release comparisons. Usenet shows provider activity and
   admission causes. Imports shows readiness. Import trends compares
   staging and confirmed imports by period. Movies and TV offers title
   search, file details, warm policy and coverage evidence. Settings
   compares each normalized submission with loaded values and explains
   restart impact. Administrators can check environment overrides and
   pending restarts. Service health shows aggregate timing, last success
   and a bounded history of failure classes per route without identifiers.

   [IMPLEMENTED] Dashboard strictly validates Bridge jobs and screens
   titles before encoding typed results for Imports. The JSON keeps
   missing values distinct from zero. [SIMULATED] Three 200-job
   [benchmarks](dashboard/performance.md#compare-bridge-job-projections)
   include the same jobs with and without optional fields. Median
   allocations fell by 27–36% with unchanged JSON across three runs
   of 1,000 iterations per build on Linux arm64 with Go 1.27.5.
8. **Trace integrity and warmup outcomes.** [IMPLEMENTED]
   [Cache](dashboard/cache.md#integrity-and-warmup) separates repeat piece
   failures, affected file spans, later passes in RAM and overlapping
   reads. It also tracks warmup failures and retries. [SIMULATED] A
   [boundary test](../internal/daemon/piece_drop_metrics_test.go) checks
   recovery across two files. A pass cannot verify bytes already served.
9. **Expand Usenet compatibility safely.** [IMPLEMENTED] The
   [reader](deploy/usenet.md#what-will-play) accepts eligible clear RAR
   sets beyond `.r99` and can read up to two extra articles to verify
   metadata on tagged direct posts. It rejects ambiguous sets and
   unverified video metadata when proof is required.
   [SIMULATED] Synthetic NZB and RAR fixtures check rejection cases and
   byte-exact seeks across boundaries.
10. **Test mixed traffic over time.** [IMPLEMENTED] The
    [mixed workload](../tests/e2e/capacity.md#mixed-24-hour-qualification)
    combines torrent and Usenet reads, imports, scans, pressure and idle
    periods. It checks bytes, imports and idle resources and reports
    waits, refusals, failed starts, stalls per confirmed torrent hour,
    viewer latency and memory growth.

    [SIMULATED] Isolated smoke, one-hour and 12-hour runs on merged code
    passed through cleanup. The one-hour run completed 23 cycles. The
    separate 12-hour run completed 275 cycles, 550 imports and 275 scans
    in 43,298.40 seconds of wall time, including 130 seconds of idle time
    per cycle. It recorded 6,665.08 seconds of confirmed torrent playback
    with zero failed starts, confirmed stalls or Usenet failures. A separate
    four-viewer smoke run verified 96 MiB over two cycles with no reads
    over 500 ms. These results establish neither sustained capacity nor
    full-day qualification.

[diagnostics]: #playback-diagnostics-import-reliability-and-dashboard-design

## Playback reliability and import accuracy

These numbers preserve the work order across Core, Bridge and Dashboard.
The [remaining qualification ideas](ideas.md#release-qualification) are
optional.

### Must fix

1. **Scope Sonarr grabs to one attempt.** [IMPLEMENTED] Bridge filters
   [grab history](bridge/matching.md#sonarr-episode-matching) by admission
   time, counts each episode once and checks pack metadata. Conflicting
   series or seasons stop filing before Core changes the library.
2. **Interrupt a stream that is still opening.** [IMPLEMENTED] During a
   hard seek, the reader checks for an interrupt, invalidation or close
   as soon as the new stream opens. A seek keeps partial bytes. Invalidation
   discards them. The
   [reader tests](../internal/gostorm/native/invalidate_test.go) cover
   cleanup and the next read.
3. **Validate the torrent journal before recovery.** [IMPLEMENTED] Bridge
   checks the entire journal before writing. If validation fails, startup
   stops and the original stays intact. See
   [torrent journal recovery](bridge/operations.md#torrent-journal-recovery).
4. **Count failed playback starts.** [IMPLEMENTED] Core records one
   [outcome](operations/metrics.md#confirmed-play-outcomes) per confirmed
   torrent play, including zero-byte failures. SSD headers alone cannot
   establish progress. Core separates failed reads from stalls and estimates
   time to first swarm delivery. On resume, the pump rechecks the live
   file, playback record and saved offset. It uses compare-and-swap to
   preserve a newer read position. Repairs clear only the matching offset.

**Dashboard rendering fix.** [IMPLEMENTED] Active paths in
[Live network](dashboard/live-network.md) stay connected through FUSE
and the reader split on wide and narrow screens.

### Should improve

5. **Forward aggregate engine metrics.** [IMPLEMENTED] Core's
   [Prometheus exporter](operations/metrics.md) exposes aggregate metrics.
   The optional authenticated
   [live reader sample](operations/logging.md#live-reader-quality) supports
   local matching. The external Grafana configuration and playback sampler
   were reviewed for aggregate reporting. Rollout is a separate step.
6. **Measure Usenet and temporary Bridge failures.** [IMPLEMENTED] Core
   separates local read failures, provider errors and slow Usenet reads.
   The [Usenet view](dashboard/usenet.md#bridge-admission) shows Bridge
   slot use, wait and probe times, retries and refusals. Explicit provider
   timeouts and missing articles appear separately from Core and storage
   problems.
7. **Warn only about active readers.** [IMPLEMENTED] Core's
   [buffer gauges](operations/metrics.md) require current playback and
   recent or pending reads on a live handle. The minimum reports the fewest
   known bytes ahead among active torrent sessions open for at least 60
   seconds. A measured gap can report zero. Unknown coverage is excluded.
8. **Exercise resume on a slow swarm.** [SIMULATED] A
   [blocked source](../internal/daemon/pump_resume_test.go) holds the old
   pump read across index and header probes. The resumed reader and a
   second reader both fetch the expected bytes before the pump resumes.
   Cancellation policy is unchanged.
9. **Keep a bounded playback incident history.** [IMPLEMENTED] Core saves
   up to 32 anonymous [incidents](dashboard/core.md#anonymous-playback-history)
   from confirmed torrent plays across restarts. Authenticated readers
   can inspect failed reads and stalls in
   [Reliability](dashboard/reliability.md#inspect-recent-incidents).
10. **Observe readiness after warming.** [IMPLEMENTED] Bridge can repeat
    a [mounted check](bridge/readiness.md#mounted-torrent-observations)
    once after a busy, timeout or unavailable result. The delay is at
    least 60 seconds. Up to four jobs can wait without delaying staging.
    Bridge discards late results for removed or replaced jobs.
    [Imports](dashboard/imports.md#since-bridge-started) shows both passes.
11. **Trace repeated piece failures at file boundaries.** [IMPLEMENTED]
    Core counts [piece failures](operations/metrics.md#piece-failures),
    repeats and affected file spans separately. A later passing check
    verifies only that piece in RAM.
12. **Accept Base32 magnet hashes consistently.** [IMPLEMENTED] Bridge and
    the library [normalize BTIH forms](library/filing.md#engine-add-semantics)
    before an add. Conflicting identities are refused. Private torrent
    discovery rules are unchanged.

### Nice to have

13. **Show engine memory and contention.** [IMPLEMENTED] Dashboard's
    [Cache view](dashboard/cache.md#engine-memory-and-waits) compares
    payload with retained buffer capacity and shows demand fetches,
    retries, waiting callers and mean waits.
14. **Compare releases.** [IMPLEMENTED] [Reliability](dashboard/reliability.md)
    compares confirmed torrent attempts by Core release over 30 UTC days.
    It shows observed days, gaps and incomplete history. The stall rate
    uses only plays eligible for stall measurement.
15. **Chart read-ahead and pump gaps.** [IMPLEMENTED] The
    [Cache chart](dashboard/cache.md#read-ahead-and-pump-gaps) shows up to
    60 samples from the last hour. It separates coverage, readers with
    gaps, repair attempts and accepted fills. Missing samples stay blank.
16. **Estimate playable seconds.** [IMPLEMENTED] Playback and Live network
    [estimate coverage](dashboard/activity.md#reading-estimated-coverage)
    for torrents from contiguous bytes and recent FUSE delivery. A pause
    or missing rate hides the estimate. It excludes the player's own buffer.
17. **Expire slow-read warnings consistently.** [IMPLEMENTED]
    [Playback](dashboard/playback.md#reading-the-sample) and
    [Live network](dashboard/live-network.md#inspect-a-reader) expire
    slow-read warnings after 30 seconds, including time spent waiting
    for a response.
18. **Clarify import outcomes.** [IMPLEMENTED] The
    [Import trends](dashboard/trends.md#reading-the-counters) view separates
    staging from final client outcomes, including partial and unknown
    results. [Imports](dashboard/imports.md#since-bridge-started) counts
    eligible jobs only when Bridge saves a client-requested removal before
    staging. A pack counts once. Counts reset at restart. Age alone cannot
    prove removal, and removal cannot prove abandonment.

## Playback startup, recovery and cache integrity

Each step is a separate pull request, in order.

1. **Compare startup and resume.** [IMPLEMENTED] The manual
   [startup comparison](../tests/e2e/startup.md) pairs two Core images
   on synthetic FUSE reads. It measures movie and TV opens and reopens,
   a resume, a tail seek and reads from a cached head after an offline
   restart. Timings describe the test host. They set no speed threshold.
2. **Vary source outages.** [IMPLEMENTED] The manual
   [reconnect test](../tests/e2e/capacity.md#source-withdrawal-and-reconnect)
   withdraws one viewer's source for two or four seconds. It checks the
   interrupted read and progress on the other three streams with playback
   confirmation and peer redial independently on or off. The original
   four-second test exposed a missed reconnect.
3. **Bound reconnects during playback.** [IMPLEMENTED] With
   [peer redial](operations/engine.md#engine-stall-gaps) enabled, a
   private torrent may retry the same tracker peer once after the
   engine accepts the first addition. The retry needs active confirmed
   playback and a waiting foreground read on the same file. The switch
   stays off by default.
4. **Measure memory pressure.** [IMPLEMENTED] The manual
   [pressure test](../tests/e2e/capacity.md#memory-pressure) compares
   16 synthetic readers sharing a file or reading separate files. It
   measures the effect of starting the pump on open and trying a
   1,500 MiB Go memory target on separate files. It records CPU, memory
   and read timings. The test leaves Core's defaults unchanged.
5. **Account for memory across torrents.** [IMPLEMENTED] The optional
   [shared piece cache budget](operations/engine.md#shared-piece-cache-budget)
   releases spare buffers across open torrents. If pressure persists,
   Core defers background warming and skips optional predictions until
   pressure clears. Playback reads and near repairs during streaming
   continue. Pressure defers
   [gap repairs](playback/read-ahead.md#read-ahead-cache) during startup
   without an SSD cache and beyond the near range during streaming.
6. **Verify persistent SSD data efficiently.** [IMPLEMENTED] The internal
   [index cache checks](playback/warmup.md#index-cache-block-checks) can
   record verified writes and validate individual blocks after restart.
   The [original experiment](../tests/e2e/repair.md) reproduced a same-size
   change reaching a reader with checks off.
7. **Repair affected cache data.** [IMPLEMENTED] `verify_cache_blocks`
   opts mounted torrent reads into strict checks and targeted repair.
   Missing proofs or damaged data can prevent an offline start. The
   [restart test](../tests/e2e/repair.md#strict-upgrade-and-downgrade)
   covers an image upgrade, recovery and downgrade. The
   [startup comparison](../tests/e2e/startup.md) can time cached headers
   with the setting off and on.

## Engine reliability and capacity qualification

PRs #482–#486 merged, including pump budgeting, gap detection and repair,
and [early play recovery](../internal/daemon/plex_early_test.go). Each
remaining item is one proposed PR, in suggested order. Effort estimates
are in engineering days. See the
[longer-term options](ideas.md#engine-reliability-options).

1. **Guard delayed RAM writes after replacement.** [IMPLEMENTED]
   [Synthetic tests](../internal/daemon/ram_writes_test.go) reproduced old
   bytes entering the RAM cache after a same-size replacement at the same
   path. Core now rejects late writes from the old file. If a replacement
   overtakes an unresolved request, the open or first read returns `EIO`
   unless Core can confirm the same file.
   [Cache tests](../internal/readahead/source_test.go) cover progressive
   fills across same-file reopens and verify that an unrelated fill on the
   same shard continues through replacement.

2. **Distinguish stored record failures.** [IMPLEMENTED] A failed bbolt
   read could stay cached as a missing torrent. Only a confirmed absence
   now prompts a re-add. [Stored wakes](../internal/gostorm/torr/lifecycle.go)
   reject missing, malformed or mismatched metainfo before activation.
   [Store tests](../internal/gostorm/settings/torrent_bounded_test.go) cover
   bounded reads and recovery on the next request.
   [Mount tests](../internal/daemon/wake_refused_test.go) check that local
   errors leave the swarm record alone.
   [Playback tests](../internal/gostorm/web/api/stream_test.go)
   check that neither a temporary failure nor an invalid record adds a link.

3. **Cancel queued playback wakes.** [IMPLEMENTED]
   A cancelled native wake releases its slot while the lifecycle lock is
   still held. [Wake tests](../internal/gostorm/native/wakestored_test.go)
   cover playback, stored wakes and probes. [Web playback
   tests](../internal/gostorm/web/api/stream_test.go) cover cancellation of
   stored wakes and the final check before an authorized link add.
   [Lifecycle tests](../internal/gostorm/torr/lifecycle_test.go) check that
   the cancelled wake never activates, a removal stays effective and a
   surviving wake proceeds. In-progress kernel I/O can still block.

4. **Measure cache memory and fetch contention.** [IMPLEMENTED]
   Core exposes backing capacity by holder alongside accounted payload,
   including partial pieces, reusable buffers and active loans. The existing
   Prometheus endpoint reports outstanding demand fetches, actual retries,
   discarded fills and waits for read slots and stored wake admission.
   [Lifecycle tests](../internal/gostorm/torr/wait_metrics_test.go) separate
   time in the queue from work after admission.
   [Synthetic tests](../internal/daemon/engine_cache_prom_test.go) cover
   saturation, cancellation, release and the fixed label set. Adapted from
   [Tiramisu](https://github.com/MrRobotoGit/tiramisu/commit/da1fd4f68).

5. **Establish a single-host capacity baseline.**
   [IMPLEMENTED] The manual [four-viewer check](../tests/e2e/capacity.md)
   runs five short baseline and outage pairs at 25 Mbps per viewer. During
   D's two-second source interruption, each other viewer must complete at
   least two verified reads. The runner reports per-viewer results and
   compares healthy p95 latencies against the matching baseline.

   [IMPLEMENTED] The
   [short matrix](../tests/e2e/capacity.md#short-capacity-matrix)
   runs five repeats at 8, 25 and 80 Mbps per viewer for 1, 2, 4 and 8
   viewers. It checks separate files and, for multiple viewers, a shared
   file. Each run reports verified reads, sampled seeder payload rate,
   memory, cache activity, retries and waits.

   [IMPLEMENTED] The
   [mixed workload](../tests/e2e/capacity.md#mixed-four-viewer-workload)
   measures a cold open and immediate reopen, a concurrent scan, a resume
   and a tail seek to Matroska Cues. Five repeats compare a baseline,
   delayed delivery and withdrawal of one torrent from its only seeder.
   The test enables `redial_dropped_peer` in all three cases and requires
   a recorded redial in the withdrawal case. A separate `--mixed-default`
   diagnostic leaves redial off and requires a zero count. The first
   local default-off run failed on the interrupted tail read.
   Other viewers must progress and the interrupted viewer must recover.
   Private peer discovery tests and the tracker canary run separately.

   [IMPLEMENTED] The manual
   [overload matrix](../tests/e2e/capacity.md#overload-matrix) runs 16 and
   32 viewers at the same rates on separate and shared files with five
   fresh repeats. It records container memory pressure alongside Core
   counters. The [six-hour soak](../tests/e2e/capacity.md#six-hour-soak)
   repeats four-viewer batches on one stack and measures idle growth after
   each batch. These are test harnesses. A smoke run cannot establish
   sustained capacity.

   [SIMULATED] A separate six-hour run on an earlier build completed
   160 cycles with four readers on separate files. The 640 bursts
   verified 7.5 GiB. No measured wait crossed 500 ms. The longest was
   359.93 ms. Core's median idle resident memory increased from 682.85
   to 702.47 MiB between the first and last 40 cycles. Tracked buffers
   grew from 112 to 128 MiB over the same windows. These measures can
   overlap. This run cannot establish a leak or sustained capacity.

   [IMPLEMENTED] The
   [background polling check](../tests/e2e/capacity.md#background-polling)
   compares four viewers at 25 Mbps with and without local requests to
   Core's dashboard and Prometheus endpoints. It requires verified reads
   between two request pairs and compares each viewer's steady p95.

   [IMPLEMENTED] The [mixed workload][diagnostics] also offers an
   optional manual 24-hour profile. It was not run.

   Aim for first-byte p95 below 250 ms warm and 3 s cold, and steady read
   p99 below 500 ms. During an unrelated outage, aim for less than a 20%
   rise in each healthy viewer's p95 read latency against the same load.
   These targets establish no capacity or SLA. Track peak RSS, retained
   buffers and memory after each run. Require bounded memory under
   load, no growth across idle periods after repeated runs and cleanup of
   readers, fetches and helpers.

6. **Share retries only if duplicate work hurts playback.** [DESIGNED]
   2–4 days, conditional on measured contention or stalls from duplicate
   retries. After a failed or incomplete fetch, elect one replacement per
   equivalent missing range. Grouping by chunk alone risks blocking other
   offsets. Extend the [read tests](../internal/daemon/engine_bridge_test.go)
   with simultaneous followers. Verify one retry for identical misses,
   independent progress at other offsets, prompt cancellation, no leaked
   waiters and lower contention on the same workload.

7. **Trace bad pieces through repair and restart.** [IMPLEMENTED]
   The manual [repair experiment](../tests/e2e/repair.md) uses a synthetic
   private torrent and real Linux FUSE. In three full runs, Core rejected the
   first piece on a hash failure and a second seeder supplied a healthy
   copy. After Core restarted with both seeders offline, all 4 MiB read
   from the repaired SSD head matched the reference. The separate
   `--repair-only` run stopped here and passed.

   **All three full runs failed the safety check.** After a separate one-bit
   change that preserved the cached file's size, Core indexed the head
   on the next offline restart and served the exact modified bytes through
   FUSE. The experiment leaves the disk format unchanged. It gives no
   assurance for live responsive reads, which may serve unverified bytes.

8. **Rehearse restore and restart in isolation.** [IMPLEMENTED]
   The manual [cold restore](../bridge/e2e/restore.md#cold-restore) stops
   Core and Bridge and copies synthetic data into fresh volumes. It restores
   [engine state](operations/backup-and-recovery.md#engine-state-and-backup),
   application and Usenet data, stubs, Bridge journals and staging.
   It checks committed records, requires each job exactly once and times
   recovery through the first correct torrent read on a real Linux FUSE
   mount. Local sources remain available.

   The [full journal test](../bridge/e2e/restore.md#full-bridge-journal)
   fills only Bridge's disposable 1 MiB tmpfs. It requires HTTP 500 for
   the failed SAB submission, an unchanged journal and a successful retry
   after freeing space. The tests cover neither a full filesystem for
   Core's bbolt database nor power loss.

   The opt-in [shutdown test](../internal/daemon/readiness_shutdown_test.go)
   exercises the shutdown coordinator with a real helper process active
   at unmount. It checks helper cleanup and slot reuse after remounting
   a disposable Linux FUSE filesystem. [SIMULATED] The test supplies
   resident bytes and simulates session closure, state persistence,
   background shutdown and engine closure.

## Playback, imports and Bridge

1. **Torrent resume reads.** [FINISHED] With a saved position at 400 MiB,
   [synthetic reads](../internal/daemon/engine_bridge_test.go) near 380 and
   420 MiB both left the pump fetching at 404 MiB. The
   [pump](../internal/daemon/pump.go) now corrects the saved start once,
   using the primary player's latest eligible read. Opening probes and
   secondary readers leave it alone. The reader budget checks the selected
   chunk before fetching.
   [Upstream resume fix](https://github.com/MrRobotoGit/tiramisu/commit/d274cad)
2. **NZB and RAR failure reasons.** [IMPLEMENTED] Flodni reports optional
   [fixed details](deploy/usenet.md#rejection-reason-header) for unsupported
   NZB selections and RAR header failures. Bridge checks each detail against
   its parent reason before showing it. Synthetic tests cover both formats,
   rejection before provider access and separate article failures.
3. **Primary video duration warning.** [IMPLEMENTED] Core logs a
   [duration warning](deploy/usenet.md#primary-video-duration-warning) when
   verified direct MKV metadata shows a single video of at most 60 seconds
   alongside audio or a container of at least 10 minutes. Synthetic tests
   cover uncertain metadata, cover art, unchanged provider calls, admission
   and byte offsets.
4. **Movie title conflicts.** [IMPLEMENTED] Bridge checks Radarr torrent
   release titles and unambiguous video filenames before naming and staging.
   [Fixed warnings](bridge/matching.md#radarr-movie-title-warnings) leave
   the import unchanged. Synthetic tests cover aliases, years, unclear
   names, log privacy and warning order.
   [Upstream filename check](https://github.com/MrRobotoGit/tiramisu/pull/44)
   and [release-title check](https://github.com/MrRobotoGit/tiramisu/pull/47).
5. **NZB subject extraction.** [IMPLEMENTED] Flodni recognizes
   [unquoted filenames](deploy/usenet.md#nzb-subject-names) with a posting
   counter or byte count and a complete yEnc part counter. Synthetic tests
   cover ambiguous and unsafe names before provider access, RAR ordering
   and exact reads across articles and volumes.
6. **Bridge status page.** [RETIRED] The separate page grouped current
   jobs and showed 30 UTC days of client history.
   [Move monitoring to Dashboard](bridge/status.md). The optional
   [Bridge API](bridge/dashboard.md) now serves only the private snapshot.
   [Loopback tests](../bridge/tests/test_dashboard_api.py) cover access
   and journal status.
7. **Obfuscated file identification.** [IMPLEMENTED] The
   [opt-in PAR2 check](deploy/usenet.md#identify-an-obfuscated-direct-post)
   matches one extensionless direct post by size and verified prefix. It
   requires one bounded index and clear video proof. Extra files, ambiguous
   subjects and inconsistent evidence fail closed.
   [Synthetic tests](../internal/usenet/obfuscated_test.go) cover provider
   calls, rejection before publication, restart and cross-article reads.
8. **Additional stored RAR headers.** [IMPLEMENTED] Flodni rejected a
   [synthetic stored RAR5 split](../internal/usenet/rar5_quick_open_test.go)
   that libarchive 3.7.4 read back byte for byte. The
   [parser](../internal/usenet/rar5.go) now verifies one clear Quick Open
   service per volume against the original header using only the endpoint
   articles. Tests cover exact seeks across both volume boundaries, corrupt
   records and wrong volume order. See the
   [format limits](deploy/usenet.md#what-will-play).
9. **Incremental library sync.** [SIMULATED] Full scans on test data. The
   [cursor](https://github.com/MrRobotoGit/tiramisu/commit/048afaa) is deferred,
   with no API change. No recurring HTTP caller was found in this repository.
   Audit, startup policy inventory and optional warming call `Manager.List`
   directly. Revisit for measured pressure, for example if a client's 95th
   percentile refresh time approaches its polling interval. For parity with
   a full walk, track external stub changes and removals, link changes and
   warm policy updates. A stale cursor must trigger a full refresh.

   The [benchmark](../internal/library/list_bench_test.go) scanned unchanged
   synthetic stubs on Linux arm64 with Go 1.27.5 in Docker's local `/tmp`.
   Each time is the median (range) of five samples of five calls, in ms per
   call. The handler includes the walk and JSON encoding into a reused buffer.
   Other work shared the machine during these separate runs. Times varied,
   so subtracting the medians cannot isolate encoding cost. Allocations are
   medians per handler call. Path lengths affect response sizes. Cold reads,
   network transfer and client processing were outside the test.

   | Stubs | Manager ms | Handler ms | JSON bytes | Allocated MB | Allocations |
   |---|---:|---:|---:|---:|---:|
   | 100 movies | 2.9 (1.5–7.3) | 1.8 (1.2–2.6) | 27,902 | 0.29 | 2,239 |
   | 1,000 movies | 21.3 (14.7–39.1) | 23.1 (14.9–26.9) | 281,002 | 3.35 | 22,065 |
   | 10,000 movies | 310.5 (195.5–1,113.1) | 220.8 (164.3–359.4) | 2,810,002 | 47.07 | 220,140 |
   | 100 TV episodes | 1.6 (1.5–1.9) | 1.7 (1.6–1.8) | 34,322 | 0.33 | 2,815 |
   | 1,000 TV episodes | 26.7 (19.3–41.3) | 26.1 (23.7–49.7) | 343,202 | 3.53 | 27,860 |
   | 10,000 TV episodes | 184.2 (164.2–434.8) | 189.7 (169.0–209.5) | 3,452,002 | 55.82 | 278,144 |

   ```sh
   GOMAXPROCS=2 TMPDIR=/tmp go test -buildvcs=false -p 1 ./internal/library \
     -run '^$' -bench '^BenchmarkLibraryList$' -benchmem -benchtime=5x -count=5
   ```

10. **Reject stale warmup buffers after piece repair.** [IMPLEMENTED]
    The [warmup gate](../internal/warmup/warmup.go) copies verified bytes
    from resident pieces. A missing or changed piece leaves existing head
    and tail coverage intact. The
    [FUSE regression](../internal/daemon/warmup_repair_test.go) simulates
    a hash failure and repair during read-ahead and checks the full affected
    range through the read handler. Set `FLODNI_TEST_REPAIR_FUSE=1` to run
    `TestWarmupReadAcrossPieceRepair` through a Linux kernel mount. The
    engine is simulated in both cases. Full playback remains unverified.
11. **Enforce one Bridge writer per state directory.** [FINISHED]
    [Bridge startup](../bridge/flodni_bridge.py) locks the state directory
    before staging and journal recovery. The lock survives atomic journal
    replacements. A [two-process test](../bridge/tests/test_bridge_boundaries.py)
    checks that a second writer on another port exits without touching either
    journal or creating staging, the first keeps serving, and a replacement
    can start after it exits.
12. **Evict torrent RAM by bytes released from the active cache.** [IMPLEMENTED]
    The [eviction loop](../internal/gostorm/torr/storage/torrstor/cache.go)
    counts active bytes released and stops at capacity or when no eligible
    pieces remain. For an excess of exactly one whole piece it prefers one
    whole piece over a short tail.
    [Tests](../internal/gostorm/torr/storage/torrstor/eviction_bytes_test.go)
    cover a short final piece, stale candidates, partial refetches and
    reader protection. Reusable buffers can remain allocated after eviction.
13. **Bound concurrent torrent filing jobs.** [IMPLEMENTED]
    [Bridge filing](bridge/admission.md#privacy-and-admission) runs at most
    four jobs and holds at most eight including queued work. Admission is
    atomic per request. A re-grab waits for a running call on the same hash.
    Synthetic tests cover duplicate submissions, saturation and retries
    after worker failure. The [application tests](../bridge/integration/README.md)
    check explicit retries and blocklists in Sonarr and Radarr.
14. **Report Bridge journal and staging discrepancies.** [FINISHED]
    The read-only [Bridge check](bridge/staging.md#check-staging) reports
    aggregate counts for missing and unreferenced staging entries and flags
    incomplete scans. Usenet records folders without filenames, so only
    torrent links can be compared individually.
    [Synthetic tests](../bridge/tests/test_staging_audit.py) cover cleanup
    residue, missing links, unsafe directories and shared legacy folders.
    They check that journals and staging stay unchanged and media links
    are never followed.
15. **Count Bridge posts, jobs and client history separately.** [IMPLEMENTED]
    [Daily Bridge counts](bridge/history.md#daily-bridge-counts) cover
    submissions, duplicate items and posts, observed retries, committed jobs,
    filing outcomes and client polls. The read-only `--stats` command shows
    up to 30 UTC days of local aggregates. Optional
    [client history checks](bridge/history.md#client-history-checks) count
    final job outcomes and matching history rows separately after removal.
    [Synthetic tests](../bridge/tests/test_counts.py) cover duplicate posts,
    absent and delayed polling and retries. The
    [observer tests](../bridge/tests/test_client_history.py) and
    [lifecycle tests](../bridge/tests/test_client_history_wiring.py) cover
    a season pack with multiple episode rows, ambiguous and unavailable
    evidence, restart and removal during a slow lookup.

## Dashboard

16. **Review the upstream dashboard.** [FINISHED] The
    [source review](dashboard/upstream.md) compares Tiramisu v1.14.8 with
    Flodni, inventories asset licences and identifies passive data sources.
    The review added no runtime code or assets.
17. **Dashboard architecture and data contracts.** [IMPLEMENTED] The
    [separate viewer](dashboard/contracts.md) has its own release cycle.
    It uses HTTP Basic behind a [private HTTPS proxy](dashboard/install.md)
    and optional read connections to Core and Bridge. Administration
    requires a verified proxy identity in addition to the viewer login.
18. **Visual system, navigation and responsive layout.** [IMPLEMENTED]
    The [interface](dashboard/interface.md) uses local assets, keyboard
    search, a mobile drawer and reduced motion. Service health shows
    each API's version, response time and recent checks in this tab.
19. **Core overview.** [IMPLEMENTED] [Overview](dashboard/overview.md)
    opens by default. It shows Core reachability, RAM and open sessions,
    flags stale data and supports the older five-minute swarm chart.
20. **Live streaming and swarm visualization.** [IMPLEMENTED] The
    [Live network](dashboard/live-network.md) diagram shows aggregate
    torrent intake and possible routes through RAM and FUSE to readers.
    [Player labels](dashboard/playback-api.md) are opt-in. Core takes
    them from authenticated Plex webhooks and stops returning each label
    30 minutes after its event. The next session sweep or an earlier
    summary read clears the expired label from RAM.
    Webhook labels alone need no additional Plex requests.
    Peer addresses and individual connection rates stay private.
21. **Detailed playback diagnostics.** [IMPLEMENTED] The
    [Playback view](dashboard/playback.md) shows first-byte delay, stalls
    including those after seeks, buffer coverage up to 1 GiB ahead and
    playback confirmation for up to 64 torrent sessions and Usenet
    handles combined. Scans can open files too.
22. **RAM, disk cache and warmup visualization.** [IMPLEMENTED] The
    [Cache view](dashboard/cache.md) separates RAM use, estimated disk
    allocation, warm heads and tails, queues and reservations. Core can
    sample a verified filesystem independently of Dashboard refreshes.
23. **Bridge status and import analytics.** [IMPLEMENTED]
    [Imports](dashboard/imports.md) shows grouped totals for all current
    jobs and up to 200 titles with fixed reasons.
    [Import trends](dashboard/trends.md) separates posts, jobs, staging,
    client outcomes and history rows over 30 UTC dates.
24. **Usenet diagnostics and failure trends.** [IMPLEMENTED]
    [Usenet](dashboard/usenet.md) shows local readiness, catalog and
    window pressure, warmup and five categories of daily events. Detailed
    rejection codes belong to current jobs only. No provider checks run.
25. **Visual media library.** [IMPLEMENTED] The
    [Movies and TV view](dashboard/movies-tv.md) lists bounded
    [stub metadata](dashboard/library-api.md) on demand.
    Episode labels come from recognized stored names without enrichment.
    Local illustrations stand in for artwork. Cold policy describes
    automatic warming and cannot establish current cache usage.
26. **Unify browser access.** [IMPLEMENTED] [Dashboard Settings](dashboard/administration.md)
    provides Core and engine settings, keyboard search, validation and
    separate save controls. Core verifies the signed identity against a
    nonempty admin email list. Core no longer serves a panel or accepts
    a login cookie. Health checks use `/api/live`.
27. **Browser tests, performance and release qualification.** [IMPLEMENTED]
    [Chrome checks in CI](dashboard/browser-tests.md) cover the nine viewer pages and Settings
    with synthetic sources at three widths.
    [Measurements](dashboard/performance.md) cover simulated load and one
    aggregate Core request with a mounted file held open. Sustained
    playback impact remains unmeasured.
    [Release gates](dashboard/releasing.md) are implemented. The
    [redesigned viewer](dashboard/install.md#release-pairing) shipped in
    `dashboard-v2026.12.4`. Dashboard source `2026.12.5` adds a
    [pump marker](dashboard/playback.md) when Core supplies the cursor.

## Dashboard measurements

The [measurement releases](dashboard/install.md#release-pairing) were
`core-v2026.12.30` and `dashboard-v2026.12.2`. The status labels below
describe source code and test fixtures. Deployment and live playback
verification remain separate steps.

1. **Torrent counters.** [IMPLEMENTED] Core counts useful payload received
   before piece verification across torrents.
2. **File delivery.** [IMPLEMENTED] Successful FUSE replies count toward
   torrent and Usenet totals, including scans and rereads.
3. **Usenet handles.** [IMPLEMENTED] Each open handle has its own
   [playback row](dashboard/playback-api.md) until release.
4. **Provider activity.** [IMPLEMENTED] Core counts verified article bytes,
   successful downloads, connected sockets and outstanding transfers.
5. **In-memory history.** [IMPLEMENTED] Core retains up to one hour of
   [traffic](dashboard/traffic.md) in at most 256 rows. Restart clears it.
6. **Read-only API.** [IMPLEMENTED] The [Core summary](dashboard/core.md)
   carries optional measurements. Dashboard filters the response.
7. **Visible polling.** [IMPLEMENTED] Five monitoring views refresh Core
   every two seconds while visible. Bridge history loads on demand.
8. **Overview series.** [IMPLEMENTED] [Overview](dashboard/overview.md)
   charts both download sources and file delivery independently.
9. **Live network.** [IMPLEMENTED] The [graph](dashboard/live-network.md)
   distinguishes measured flows from connections without a known rate.
10. **Session rates.** [IMPLEMENTED] [Activity](dashboard/activity.md)
    includes delivery and a recent average. Known bytes ahead and positive
    rates allow an estimate of buffer duration.
11. **Plex sessions.** [IMPLEMENTED] Optional polling adds playback details
    for [exact matches](dashboard/playback-api.md#optional-plex-sessions).
    Player labels require a separate opt-in.
12. **Playback cards.** [IMPLEMENTED] [Playback](dashboard/playback.md)
    separates Plex time from file offsets. Measured read boundaries let
    the ruler distinguish verified pieces and additional available bytes.
13. **Filesystem space.** [IMPLEMENTED] A background check on a verified
    cache filesystem measures capacity, free space and available space.
14. **Cache attribution.** [IMPLEMENTED] Torrent replies have byte counts
    by source. Usenet reports library read sources and cache hit ratios.
15. **Cache view.** [IMPLEMENTED] [Cache](dashboard/cache.md) separates
    RAM budget, managed disk quota, guard reservations and filesystem use.
16. **Stall diagnostics.** [IMPLEMENTED] Each row can show the eight most
    recent slow reads, their duration and whether they followed a seek.
17. **Historical statistics.** [IMPLEMENTED] Five-minute and one-hour
    charts show peaks and time-weighted averages across observed periods.
18. **Freshness.** [IMPLEMENTED] The views distinguish missing and stale
    measurements from an observed idle interval.
19. **Responsive layout.** [IMPLEMENTED] The [viewer](dashboard/interface.md)
    adapts monitors, controls and session cards to desktop and phone widths.
20. **End-to-end accuracy tests.** [SIMULATED] The
    [browser suite](dashboard/browser-tests.md) checks synthetic data.
    The [mounted Linux test](dashboard/performance.md#mounted-linux-check)
    compares a synthetic fixture read with Core delivery and history.

## Flodni Bridge

1. **Optional companion.** [IMPLEMENTED] Keep the Sonarr and Radarr
   download client adapters, job journals and import helper in the
   [bridge project](../bridge/README.md). Package it separately from the
   Go daemon. Use synthetic fixtures for rejection and tracker handling.
2. **Isolated qualification.** [IMPLEMENTED] Exercise imports, upgrades,
   failed replacements and cleanup in both applications. Test mounted
   reads, restart and bridge rollback separately. The
   [test matrix](../bridge/TESTING.md) records which services are simulated.
3. **First release.** [FINISHED] Published `bridge-v2026.12.0` on 2026-12-17.
   [Release](https://github.com/Dezoxy/flodni/releases/tag/bridge-v2026.12.0).
4. **Torrent import readiness.** [IMPLEMENTED] Optional
   [Bridge enforcement](bridge/readiness.md#torrent-readiness-enforcement)
   waits for a
   [mounted header check](reference/file-lifecycle.md#mounted-torrent-header-check)
   on every selected video before staging. Core uses verified local data.
   Cold files can remain on hold. The
   [isolated tests](bridge/compatibility.md#versions-and-compatibility) cover
   real FUSE reads separately from application imports with simulated Core
   responses. The planned releases `bridge-v2026.12.4` and
   `core-v2026.12.32` [shipped on 2026-12-21](development/releases.md).
   Both sides default to off.

## Embedded Usenet

See [Usenet future improvements](ideas.md#usenet-future-improvements)
for the trial matrix, source selection, recovery and performance ideas.

1. **Direct and stored video.** [IMPLEMENTED] Optional authenticated NZB
   admission, immutable manifests and read-only FUSE ranges over TLS.
   Supports direct posts and one video across stored RAR4 or RAR5 volumes.
   Checks every selected article before admission and on explicit recheck.
   See the [operator guide](deploy/usenet.md).
2. **Startup isolation and playback capacity.** [IMPLEMENTED] Usenet
   provider and catalog failures keep torrents available when the hard
   guards pass. Healthy manifests survive a lowered admission quota, and
   invalid entries are preserved for review. Separate NNTP pools protect
   playback from admission and STAT contention. Scoped status and metrics
   report local readiness and capacity. See
   [ADR 18](architecture/decisions/0018-isolate-usenet-startup-failures.md).
3. **Tagged and encrypted stored archives.** [IMPLEMENTED] Admit a single
   video from supported RAR4 or RAR5 volumes using verified endpoint
   metadata. Encrypted members need the password in the submitted NZB and
   an opt-in archive recovery key. Only the derived member key and IV are
   sealed in the manifest. See
   [ADR 19](architecture/decisions/0019-seal-usenet-archive-keys.md).
4. **Cache verified video ranges.** [IMPLEMENTED] Save verified endpoint
   bytes after publication with an opt-in disk allowance. Keep encrypted
   media in its original packed form and use the shared volume guard.
   See [ADR 20](architecture/decisions/0020-cache-verified-usenet-ranges.md).
5. **Warm new imports.** [IMPLEMENTED] One opt-in worker fills the
   remaining startup windows. It yields to playback, bounds provider
   work and leaves the existing catalog alone. See
   [new-import warming](deploy/usenet.md#warm-new-imports).
6. **Sequential playback.** [IMPLEMENTED] Track consecutive reads per
   open file. Skip speculative reads inside the cached head and request
   at most one article ahead. Seeks and closes release unused requests.
   See [buffering and cancellation](deploy/usenet.md#cost-and-buffering)
   for what can still cross the network.
7. **Admission and playback trial.** [PLANNED] Measure unsupported layouts,
   missing articles, STAT time, start latency and random seeks. Test
   concurrent playback and restore before changing defaults. The opt-in
   12-connection profile gives playback ten slots. Synthetic loopback tests
   cover ten concurrent playback article requests while maintenance is busy.
   Live viewer capacity and restore remain to be verified. See the
   [operator guide](deploy/usenet.md) for sizing and rollback.
8. **Reference-aware retirement.** [DESIGNED] Retire releases only after
   checking for references. The
   [Playback, imports and Bridge](#playback-imports-and-bridge) plan schedules
   per-release diagnostics, NZB subject extraction, obfuscated file
   identification and additional stored RAR headers.

## Trim to the streaming core

Flodni keeps what streams a torrent through the FUSE mount: the virtual file
system and read pump, the embedded GoStorm engine, the library add and remove
API, the index cache, the playback webhook, the control panel and the
streaming metrics. Everything else is removed, starting with what runs without
a switch or calls out to third parties.

1. **Stop calling home and close open endpoints.** [FINISHED] Remove telemetry
   (on by default, posts to the upstream project's endpoint), the update check
   (polls the upstream repository), the MCP server (unauthenticated, always on)
   and the `net/http/pprof` import (unauthenticated debug endpoints).
2. **Remove the dashboard.** [FINISHED] `/dashboard` and its API routes, the
   collector (polls every 5 s, looks up the public IP, broadcasts on the LAN)
   and the macOS toolbar app that wraps it.
3. **Remove dead and switched-off code.** [FINISHED] NAT-PMP (and `iptables` in
   the image), the IP blocklist, index seeding, the Samba watchdog,
   `internal/preload`, `internal/syncer/statestore`, `Config.EngineScripts` and
   the configuration keys nothing reads.
4. **Remove upstream packaging.** [FINISHED] `docker-windows/`, `install.sh`,
   `tiramisu.service`. The container image is the only supported install.
5. **End-to-end streaming test.** [FINISHED] A local tracker seeds a small
   torrent, Flodni mounts it and the test reads the file back and compares
   hashes. It must pass before steps 7 and 8, which touch the read path.
6. **Keep private torrents private.** [FINISHED] A library add without a magnet
   merges public UDP trackers into every release, private or not, and GoStorm's
   default retracker mode appends public trackers to every torrent; a DHT
   announce may also start before the private flag is known. Fix all three and
   pin them with unit tests at those seams. The end-to-end test's private
   fixture then guards that streaming still works.
7. **Remove catalogue sync.** [FINISHED] The scheduler, the movie, TV and
   watchlist engines, the TMDB, Torrentio and Rotten Tomatoes clients, the
   built-in Prowlarr client, their control panel cards and `Config.LogDir`,
   which only the engines' log files use.
8. **Remove music and audiobooks.** [FINISHED] `internal/musicimport`,
   `cmd/musicimport`, `internal/audio` and the audio parts of
   `internal/library`, `internal/metadb`, `internal/daemon/startup.go` and
   `internal/daemon/main.go`, then
   `internal/prowlarr`, `Config.Prowlarr` and `music_discovery`, which only the
   music import still uses.

## Own identity and must-fix bugs

1. **Rename to Flodni.** [FINISHED] Go module, binary, image default paths,
   `FLODNI_*` environment variables with the old names kept as aliases.
   Persisted file names stay, so existing state carries over.
2. **Keep working stubs when a pack replaces them.** [FINISHED] Replacing a pack
   deletes stubs that played before the new release is known to be readable
   (`internal/library/manager.go`). A pack still wins, but the old stubs go only
   once the new ones are confirmed readable.

3. **Atomic writes and bounded servers.** [FINISHED] Stub and config writes go
   through a temporary file, sync and rename; the control HTTP server gets read,
   write and idle timeouts.

Releases and deployment are scheduled separately.

## Maintainability

1. **Clear the dependency backlog.** [FINISHED] Merge or supersede the open
   Dependabot pull requests, align the vendored engine's `go.mod` with patched
   versions, and run the engine's private-torrent tests in CI.
2. **End-to-end coverage for replacement.** [FINISHED] A second fixture filed
   over the first as the same TV episode, so the readability check before a
   replacement runs against the real engine.
3. **Break up `main.go`.** [FINISHED] Phase a: split it into files by concern in
   the same package, as a pure move. Phase b: move the read-ahead cache into its
   own package with unit tests, and give the HTTP routes their own mux. The
   `App` struct that replaces the shared package-level maps waits for tests on
   the read path (Hardening step 2); the move is Ideas round, step 21.
4. **Make failures visible.** [FINISHED] Phase a: triage every unchecked error,
   fix the ones that hide failures, and gate new ones with errcheck. Phase b:
   report sessions where a file was opened but never served bytes through the
   API. Structured logging with `slog` is Ideas round, step 20.

## Hardening

1. **Opt-in token on the control API.** [FINISHED] `api_token` or
   `FLODNI_API_TOKEN` enables bearer-token auth on every control route except
   health and liveness probes. Webhooks can take a token in the URL.
   Dashboard administration requires scoped mode and proxy identity.
2. **Unit tests on the read path.** [FINISHED] Cover the read decision tree in
   `internal/daemon/handle.go` and the pump's decision helpers, the
   prerequisite for the `App` struct.
3. **Stubs land where the mount serves them.** [FINISHED] The library writes
   stubs under the configured `physical_source_path` while FUSE serves the path
   given on the command line; make them one value, or refuse to start when they
   differ.
4. **Bound and protect GoStorm's server.** [FINISHED] Read-header and idle
   timeouts on port 8090, and the same opt-in token, since it exposes torrent
   control and shutdown.

## Reliability

1. **A health endpoint.** [FINISHED] `GET /api/health` reports the mount, the
   engine and the state database, each with a status and a reason, and the
   container health check uses it instead of `mountpoint` alone.
2. **A shutdown deadline.** [FINISHED] Shutdown saves state and unmounts within
   a bounded time and exits even when the unmount hangs, so a restart cannot
   block forever.
3. **Reads against slow seeders.** [FINISHED] Reproduce in the end-to-end test
   the stalls seen against a seeder with a shallow request pipeline, then fix
   the leecher's request timeouts so a sequential read completes.
4. **Characterization tests for the library.** [FINISHED] Pin stub naming, stub
   contents and one-stub-per-episode filing for movies, episodes and season
   packs, so later restructuring cannot change them unnoticed.
5. **An interface for the native bridge.** [FINISHED] The read path calls the
   engine through an interface instead of the concrete client, and tests cover
   the fetch, prefetch and pump branches that only the end-to-end test reaches
   today. This is the last prerequisite for the `App` struct.
6. **No stall after a tail probe.** [FINISHED] A read that follows a tail
   read stalled for about 34 s, and in some runs about 58 s, in the
   end-to-end test. Both causes were in the cache and are fixed (see the
   Done list); what the engine still leaves open is Ideas round,
   step 25.
7. **Say when no play webhook arrives.** [FINISHED] Three features act only
   on a playback the media server's webhook confirmed: played-file
   protection, the reader budget's refusal and the keep-alive below.
   Without a webhook configured and reachable they silently do nothing.
   Flodni logs at start whether a play webhook has matched and which of the
   built features are active, and warns when readers play through the mount
   but no play webhook has matched for `playback_webhook_warn_days`: a log
   line, `warnings` in `/api/health` (advisory, never a status change) and
   `flodni_warning{name="no_play_webhook"}`. The
   [Play webhook guide](playback/plex.md#play-webhook) explains why these
   features need the webhook. The keep-alive is part of step 8.
8. **Keep a playing torrent connected.** [FINISHED] The engine closes a
   torrent that has had no reader for its idle timeout
   (`TorrentDisconnectTimeout`, 15 s by default), which keeps idle titles
   cheap: they neither leech nor seed. A media server reads in bursts, and a
   direct play or a throttled transcoder can wait longer than that between
   reads. The torrent then closes and the next read reopens it, with a new
   announce and a new search for peers; on a swarm of a few seeders each
   reopening costs seconds. A play webhook used to mark the torrent as not to
   expire, but the mark sat on the engine's torrent object: it was set only
   if the torrent was loaded when the webhook arrived, and a reopened torrent
   came back without it. Phase a counts the engine's idle closes, the
   reopens of a closed torrent for a read, and the reads slower than one
   second, each split by whether a file of the torrent had a
   webhook-confirmed playback, and adds them to the session record. Phase b
   is built (2026-11-13): while a file has a confirmed playback its torrent is
   not closed for idleness. The hold is decided at the moment of expiry from
   the playback state, so it survives a reopening, and it replaces the old
   mark for the idle timeout. A stop webhook ends it at once; otherwise it
   ends 15 minutes after the last read or play or resume webhook
   (`playback_keepalive_minutes`, the one off switch: 0 is off), and a pause
   does not extend it. At most 4 torrents are held at once
   (`playback_keepalive_max_torrents`; the cap times the engine's
   per-torrent cache must stay well under the memory limit), and a torrent
   over the cap falls back to the plain idle close. Releases are counted by
   reason and losses to the cap are counted. It is on by default, and the
   effective settings are logged at start next to the webhook status of step
   7. A reader with no confirmed playback, a scan, warm on add and catch-up
   keep the plain idle close, and a held torrent gets no tracker or peer
   source it would not have had. Tested by unit tests and the end-to-end
   `keep-alive` variant; the 15 minute ceiling is unit-tested only.

## Readability evidence

Flodni records facts about bytes: did a file read, is it cached, who reads
it. Which release to replace, and when, is decided by tools outside it.
These steps do not touch the read path and do not wait for Reliability
step 6.

1. **Record the decision.** [FINISHED] An ADR: Flodni fills and protects its own
   cache and records whether its files read; choosing and replacing releases
   stays outside. It weighs an external reader through the mount, warming in
   process and warming on the media server's first scan, and names what outside
   tools may rely on. Everything in it is labelled designed until the step that
   builds it lands.
2. **A readability record over the API.** [FINISHED] The state database already
   counts sessions that ended with a failed read and nothing served, per
   torrent, but no endpoint reads it back. Add the time of the last read the
   swarm served and the reason and source of the last failure, keep the rule
   that only bytes from the swarm clear it, and serve it read-only at `GET
   /api/torrents/health` with the full hash, so outside tools stop parsing logs
   and stub names. Rows of torrents that left the library are pruned at startup,
   the endpoint answers 503 when the state database is off, and the
   [readability reference](reference/readability.md) documents the fields as
   the supported contract.
3. **One log line per closed session.** [FINISHED] A JSON line with the hash,
   file index, path, outcome, bytes served by serving path, whether the swarm
   served a read, time to first byte and duration, so a log store keeps what the
   200-entry ring behind `/api/sessions` forgets. The existing `[DeadSwarm]` and
   `[TTFF]` lines stay as they are.
4. **Scrapeable metrics.** [FINISHED] Prometheus text exposition on its own
   path, next to the JSON the panel reads: the time-to-first-byte histograms,
   dead-swarm verdicts, warmup cache hits by source, cache bytes and evictions.
   Later steps add their own series in their own pull requests.

## Readiness and protection

A file should start from the SSD the first time it is opened, and a reader
that is not playback should not pull a whole file through the swarm. These
steps build on index mode (`warmup_dir` set, `pump_on_open` off), where
only hash-checked data reaches the cache and tail coverage survives a
restart. Steps 2 and 3 waited on Reliability step 6, which is now
finished.

1. **Honest cache state and eviction.** [FINISHED] Phase a: the cache
   remembers per file when a playback confirmed by the media server's
   webhook last played it, and whether the quota evicted it; the state
   database keeps both across restarts. A scanner's read does not mark a
   file played, and one webhook marks at most one file (an episode only when
   series title, season and episode all match; with several equally good
   candidates, none). A play protects its file for 90 days from the last play
   (`played_protection_days`); after that it ranks as never played. Eviction
   takes a file's head and tail together: files never played first, oldest
   written first, then played files, oldest first. It removes bytes only;
   the readability record stays. Each eviction is logged, and two counters
   report how many plays started on a file the quota had evicted, out of how
   many plays. Phase b: one internal call lists which files have their head
   and tail windows on disk now, without a `stat` per file. It is not
   served; it feeds a gauge of warm files by window, next to the cache
   bytes, quota and evictions. A gauge of torrents by readability (ok,
   failed, never read) is built on the readability record. Evicting the
   least recently read file is built opt-in as Ideas round, step 22, which
   waits for those counters to decide whether to switch it on.
2. **Warm on add.** [FINISHED] After a library add returns, a background
   queue with a small fixed worker pool fills the head and tail windows of
   each new file through the verified path, straight from the engine and not
   through the mount. At a full quota it may evict only files never played,
   oldest first, and it checks for room before it fetches; with none left,
   or with no evidence of plays (state database off, or no play ever
   recorded), it drops the new file and counts it. It is off by default
   (`warm_on_add`), pauses while a playback session is open and records each
   outcome per file in the readability record; only pieces the swarm
   delivered count as success. The end-to-end test (`warm-on-add`) adds a
   fixture with the switch on and reads nothing through the mount, waits for
   the fill, checks the metric, the `[Warm]` line, the per-file row and the
   torrent record, stops the seeder and reads both windows back from the
   SSD against the seeder's hashes. Pause, wake of a closed torrent and
   removal while queued rest on unit tests here; the `warm-lifecycle`
   variant (Ideas round, step 10) covers them end to end.
3. **Catch-up and retries.** [FINISHED] A pass one pace interval after
   start, then every 6 hours, feeds the library files the warmer has never
   warmed to it, at a configurable pace, so a bulk import is worked off
   across restarts without a persistent queue. Catch-up never evicts: at
   a full quota it stops and counts what it left. A file the cache has
   evicted is not warmed again; it is left to its next play. A failed warm
   is retried no sooner than most of a day later and a capped number of
   times; after that the record keeps the evidence and the warmer leaves the
   file alone. The end-to-end test (`catch-up`) adds a fixture with the switch
   off and sees no catch-up, turns it on and restarts the daemon, waits for the
   pass to warm the title with no read through the mount, restarts again and
   sees a pass with nothing to do, then stops the seeder and reads both windows
   back from the SSD. The quota stop, the exclusion of evicted files, the
   overwrite of a stale eviction mark and the 20-hour rule rest on unit tests.
4. **A byte budget for readers that are not playback.** [FINISHED] Phase a is
   built: Flodni counts the bytes a file serves, from the engine or the
   read-ahead cache, to a session with no confirmed playback, past its two
   windows, and logs each session once when it crosses a margin
   (`unconfirmed_read_margin_mb`); it measures only and refuses nothing.
   Phase b is built, opt-in and off by default (`refuse_unconfirmed_reads`):
   past the budget it stops fetching from the swarm for such a reader and
   serves only what is cached; a refused read waits 15 s for a webhook, then
   fails with EIO, and the pump is parked, not cancelled. It is tested against
   a fake engine and end to end (`budget-refusal`, below); the pump park is
   fake-engine only. The budget lifts as soon as a session registers, applies
   only once a matched playback webhook has been seen since start
   (`flodni_playback_webhooks_received_total{matched="true"}`), and a refusal
   never counts as a failed read in the readability record. Entry condition
   for phase b: the end-to-end test sends a play webhook in the middle of an
   unconfirmed read that has crossed the margin, and shows the read
   completes, `flodni_unconfirmed_read_sessions_total{outcome="confirmed_late"}`
   counts it and `flodni_playback_webhooks_received_total{matched="true"}`
   counts the webhook. That condition is met: the end-to-end variant
   `late-confirm` does exactly that. The end-to-end variant `budget-refusal`
   runs the refusal against the real mount: a scan is cut with EIO at the
   windows plus the margin (20 to 32 MiB of a 150 MiB file), with one
   `refused` line and no failed read, the seeder is asked for nothing more,
   a late play lifts the hold, and a stop gives the next reader a fresh
   margin; while a reader is held, other opens and reads of the file answer
   in under 1 s. The pump park rests on fake-engine tests only. The step is
   finished; the switch stays off by default, and the owner turns it on after
   reading `late_ms` and `matched="false"` on the host.

## Before a deployment relies on it

These came out of reviews of the removal path, the cache directory and the
file mapping. Steps 1 to 4 should land before a deployment depends on
Flodni; steps 5 to 7 and 9 can land at any time. Step 8 is owner-ordered
ahead of the move to a deployment. The steps marked [FINISHED] are built, the
others are designed, not built.

1. **One wake path, and removals that stay removed.** [FINISHED] The mount's
   open and its read-time rewake used to wake a closed torrent from a bare
   magnet without checking that the engine still stores it; only warm on
   add's `WakeStored` checked. A handle left open across a removal could then
   re-add the hash on its next read, with no stored metainfo, so a private
   torrent got DHT and PEX until its metainfo arrived (hard rule 3), and a
   removed torrent could be stored again. Built (unit-tested; tests that need
   the engine or the mount run on Linux only): unlinking one episode of a pack
   through the mount follows the library's reference check (#138); a library add
   is saved at once and the startup counts the stubs the engine does not store
   (#136); every wake goes through one path, `torr.LoadStored`, that adds a
   torrent from the engine's stored record alone and refuses a hash with no
   record or no metainfo. Both return `EIO`. Only a missing record counts
   toward `flodni_wake_refused_total` and records `not_stored`. Neither
   signals a dead swarm. The engine serialises loads, saves and removals,
   so a removal racing a wake leaves the torrent neither loaded nor stored.
   Explicit adds (`add`, upload) stay adds; `GET /stream` adds only with a
   token (Durable records step 10). The end-to-end
   variant `removal` runs it against the real mount and engine: four movies are
   filed, one is read in the background, a descriptor is open on a second, and
   two are removed through the library API back to back and the third with `rm`
   through the mount. The read title keeps its sha256, the engine answers 404
   for the three at once and again after its idle timeout, the read on the open
   descriptor at an uncached offset fails with `EIO` and is counted as a
   refused wake (not a failed read, no dead-swarm verdict, reason `not_stored`),
   and no index-cache file of the three remains.
2. **A missing cache disk means no cache.** [FINISHED] With `warmup_dir` on
   a separately mounted disk that is absent at start, Flodni used to create
   the directory on the filesystem underneath and fill it to the quota, and
   to re-create it at runtime if it vanished. Now it warns when `warmup_dir`
   is set but the cache did not start, never re-creates the directory after
   start, does not count a failed deletion as an eviction (and keeps the old
   total when the quota walk cannot read the directory), serves reads from a
   read-only directory without writing, has a fill check the directory before
   it fetches (a distinct error, counted as write_failed), and warns when
   `warmup_dir` shares a filesystem with its parent. A missing
   `.dense-migrated` next to a populated cache no longer drops every head:
   each head is checked for holes and only those go. The startup inode prune
   has the same "the walk was whole" guard as the other prunes. The
   [Cache disk guide](playback/warmup.md#cache-disk) explains the deployment
   side. A disk that is absent at start still gets a cache on the filesystem
   underneath, with at most a WARNING. Keeping it off that filesystem is the
   deployment's job.
3. **Never serve another file's bytes.** [FINISHED] An open trusted the
   stub's file index when a warm head existed under it, and otherwise
   resolved the file by size and name, so a stub whose index was stale could
   be served from the wrong file. Flodni's own stubs resolve to themselves; a
   stale index needs a stub from elsewhere or a rare tie in the file order.
   `flodni_stub_index_mismatch_total` counts the paths whose resolved index
   differs from the stub's, once each. The warmer (warm on add and catch-up)
   refuses a file whose engine length differs from the stub's size
   (outcome `index_mismatch`, not retried, no swarm evidence). With the
   torrent in the engine, or its saved record (read without a wake) lists the
   files, a warm head is used only when the file at the stub's index has the
   stub's length; otherwise the open resolves by size and name against that
   list, and fails with `EIO` when no file has the stub's length. With no
   list, the head is trusted only if it is no longer than the stub's file.
   File ids come from the engine's own list, and hashes are lower-cased. One
   hole stays; `GET /api/library/audit` (Ideas round, step 8) finds its stubs.
4. **Align the tail window to a page.** [FINISHED] The kernel reads whole
   4 KiB pages, so a read of exactly the last N MiB of a file whose size is
   not page-aligned starts a page before an N MiB tail window, and that page
   came from the engine instead of the cache. The end-to-end test measured
   12 KiB so. The tail window's start is rounded down to a page boundary
   (`warmup.TailStart`, used by the writers, the readers, the fills and the
   reader budget), so the window grows by up to 4095 bytes. Covers written
   before (exactly the configured size from the end) still load and serve
   their own window as complete; they lack the leading page, which comes from
   the engine as before.
5. **End-to-end variants as parallel jobs.** [FINISHED] CI runs each variant
   on its own runner, so wall time stays near the longest variant as variants
   are added, and variants can no longer collide on container names.
6. **Free cache space on request.** [FINISHED] The quota is read once at
   start, and a lower quota evicts only when a new head is written.
   `POST /api/warmup/evict` evicts down to a given size now, in the normal
   order: never-played files first, oldest first, and played files only after
   them.
7. **Remove by the full hash.** [FINISHED] Removal by hash matched stub names
   on eight hex digits; stubs from older tools carry the first or the last
   eight, so some were missed, and a stub of another torrent could match. It
   matches the full hash in the stub's own link instead, as do the
   already-present check of an add and the reference check before a torrent is
   dropped.
8. **Catch-up scope: retries only.** [FINISHED] `warm_catchup_scope` is
   `"all"` (the default: every library file not warm, evicted or failing) or
   `"retries"`. With warm on add on and no backlog to walk, a file warm on add
   timed out on, dropped for quota, failed to wake or lost to a restart was
   never tried again. With `"retries"`, catch-up feeds only files warm on add
   attempted and did not finish: a failed read (the same 20 hour wait and 4
   failed attempts), `dropped_quota`, `dropped_no_evidence`, `lost`,
   `write_failed`, and a file warm on add queued over an hour ago with no
   outcome recorded (a restart mid-warm, a wake error, a full queue). The
   queued time is `file_state.queued_at` (schema 16), written when warm on add
   enqueues and cleared when any attempt records an outcome. Files never
   attempted are left alone. The evidence rules do not change: a retried read
   the swarm served, failed or not, counts as today; `dropped_quota`,
   `write_failed`, `lost` and a refused wake never count as swarm evidence and
   never touch the readability or the per-torrent streak.
9. **Match webhooks through library symlinks.** [FINISHED] The media
   server reports the path of its own library, and a library of Sonarr or
   Radarr named symlinks into the mount never shares a base name with the
   stub, so those webhooks fell to the IMDb id or a fuzzy title guess. The
   opt-in `plex_path_map` maps a media server path prefix to a path in the
   container; when no file name matched, the longest prefix is applied, the
   path is read with one `lstat` and `readlink`, and the target's base name is
   matched exactly. The same name picks the file a play marks played and a
   stop releases. A missing path or a regular file changes nothing. New:
   `flodni_playback_webhook_match_rule_total{rule}`. Unit-tested against
   symlinks in a temporary folder; not run against a media server.

## Ideas round (after v0.1.0)

The owner moved every entry of [ideas.md](ideas.md) here on 2026-11-14.
Waves 1 to 3 are built in that order; steps 22 to 25 are gated and were built
opt-in and off by default, so the measurement they name decides whether to
switch them on. Steps 1 to 26 are merged.

**Wave 1**

1. **Config file permissions.** [FINISHED] `POST /api/config` writes
    `config.json` with mode 0644, though the file holds `api_token` and
    `plex.token`. Keep the existing file's mode on a rewrite and use 0600 when
    the file is created. The [authentication guide](deploy/authentication.md)
    recommends `FLODNI_API_TOKEN` and
    `FLODNI_PLEX_TOKEN` for secrets. Built (#169).
2. **Prune guards.** [FINISHED] The periodic inode prune in
    `internal/daemon/cleanup.go` prunes ghost inodes after its own walk, without
    the "the walk was whole" guard the start-up prune has; the walk adds the
    root path itself, so an empty or unmounted library still leaves a non-empty
    set. Give it the same check. At start-up, a stub that parses but has a size
    outside the valid range is counted and logged separately and no longer
    blocks the prunes, while a real walk error (I/O, permission) still does.
    Built (#167).
3. **Keep verdicts across a shutdown.** [FINISHED] Sessions still open at
    shutdown never reach a verdict; only the release path and the cleanup loop
    close them, so a stop within two minutes of a session loses its evidence and
    its `[Session]` log line is never written. Close them in the shutdown path.
    Built (#170).
4. **Warmup accounting drift sources, and quota by allocated blocks.**
    [FINISHED] The head write and removal race is closed, and
    `GetAvailableRange` no longer stores a stale-low size over a writer's newer
    one. `totalSize` can still drift: the eviction walk stores an absolute total
    outside `tailMu`; `dropResidue` unlinks and subtracts without `tailMu`; a
    CORRUPT CACHE removal never subtracts; and the head create's `handles.Store`
    should be a `Swap` that closes the old descriptor, or it leaks one.
    `flodni_warmup_cache_bytes` exports this total as approximate. Separately,
    the quota counts apparent file sizes, so sparse files make it count more
    than the disk holds; count allocated blocks. Built (#174).
5. **More Prometheus series** [FINISHED] on `/metrics/prometheus`. Now: short
    reads (`native.ShortReadCounts`, `ShortReadRepairCounts`, already
    per-process atomic counters with no engine lock, so two families and their
    [metrics rows](operations/metrics.md)); Go runtime and process gauges
    (goroutines, memory, descriptors) and a gauge of open sessions, in the
    hand-written encoder in
    `internal/promtext` (a private `client_golang` registry would add a
    dependency); and `promtool check metrics` in the end-to-end test, which
    needs a new image pin in the `Makefile`. Later parts of this step, each for
    its own reason: engine and peer series (hedge, eject, churn, the gradient
    loop), because the JSON `/metrics` sums them over active torrents under
    engine locks and the sums fall when a torrent expires, which a counter must
    not do, so they need per-process counters in the engine first; read-ahead
    evictions, which need a counter inside `Put` under the shard lock; the
    head-fill duration histogram (`warmupDurationBuckets`), which has no sum and
    cannot be a Prometheus histogram without a new counter; and sub-millisecond
    precision, since the histograms keep whole milliseconds and cache hits add
    nothing to `_sum` (it means storing microseconds). All built: the Now parts
    in #166, the later parts afterwards. Engine and peer series are per-process
    atomics in the engine (`process-counters.go`, bumped where each event
    happens) exported as counters; read-ahead evictions count inside `Put`; the
    head-fill histogram has its sum; the histograms keep microseconds and export
    seconds with the same bucket bounds.
6. **Two flaky tests under full-suite load.** [FINISHED] `internal/warmup`
    `TestHookFiresOnceFromWriteChunkAndWriteTail` (a race) and `internal/daemon`
    `TestClosedTorrentStoredLengthDisagreeingMakesTheHeadSuspect` (a timeout
    waiting for the head write). Find the cause of each and fix the test or the
    code. Fixed (#171 and #184): the warmup test was a test-only race; the
    daemon test exposed a real race in the warmup read path.
7. **Docs and CI.** [FINISHED] A threat model for the control API and its opt-in
    token. CodeQL, with a manual cgo build step because the FUSE build may
    defeat the automatic one. Stale comments: `Open` in
    `internal/daemon/fuse_nodes.go` says it needs head and tail ready, but its
    warm path uses `headReady` only and `tailReady` feeds the `[TTFF]` log line;
    comments in other packages name `main.go` or `webhook_status.go` where the
    code has moved. The settings page hints about a Media Server card, sessions
    and posters that no code provides. Built (#165).
8. **Close the stale-stub hole.** [FINISHED] An open of a stub whose index is
    stale, on a torrent the engine has closed and whose record has no file list
    (saved before the metadata), still takes the warm head under that index when
    it is no longer than the stub's file; a sibling's head of a plausible length
    passes. The audit that closes it walks every stub's `link=` and `index=`
    against the file list in the engine's record and reports each stub whose
    index names a file of another length than the stub's size, for a library
    remove and add to repair; records with no list need one wake to be read.
    Built (#172).
9. **Dead packs: a pack-level give-up.** [FINISHED] After the head file of a
    pack gives up (4 failed attempts), the next file becomes the head and gets
    its own four attempts, so a dead pack costs one wake a day for days per
    file. Bounded, and it announces only to the stored trackers; a pack-level
    give-up ends it. Built (#168).
10. **Warm on add in the end-to-end test.** [FINISHED] The `warm-on-add` variant
    files one title. A canary public tracker for the wake of a closed private
    torrent, and a removal while a title is queued or paused, need a second
    title held open; the seeder has no such mode. Add one. Built (#173).

**Wave 2**

11. **Count a metainfo that never arrives.** [FINISHED] A torrent whose metainfo
    times out fails the open with EIO before any session exists, and `Wake`
    never condemns it, so the readability record shows nothing for it. Give it a
    failure reason of its own; weigh the retries of a player counting several
    times for one occasion. Built (#176).
12. **Count reads after a session closes.** [FINISHED] A session closes after 60
    s idle (30 s once it is older than 30 minutes), or when a probe releases
    while a player without a pump slot has read nothing. Reads on a handle that
    is still open then find no session and are counted nowhere, so a paused
    playback is cut short in `/api/sessions` and the `[Session]` line. Open a
    session on the first read after a close; weigh a new session per pause
    against one long one. Built (#180).
13. **Stop replaced torrents leaving an entry behind.** [FINISHED] A session
    still open on a replaced torrent writes its readability entry back after the
    library cleared it. Close the session where the stub is invalidated
    (`invalidateSyncRemovedPath`), before the library clears the row, to fix
    replacement; clear the row in the FUSE unlink path to cover deleted stubs.
    If `movies` and `tv` can be separate mounts, the start-up prune also needs a
    per-directory non-empty guard. Built (#178).
14. **Library naming and filing quirks.** [FINISHED] Pinned as they are by the
    characterization tests (`internal/library/*_char_test.go`), so each change
    is a deliberate one. Built (#183); only new adds change, existing stubs
    are never renamed or re-keyed:
    - A pack file named `S00E01` (a special) is filed under the requested
      season as that season's episode 1 and competes with the real one.
    - Samples are dropped only when a larger file names the same episode; a
      lone sample is filed as the episode.
    - A year in the title is read as the release year when no date is given
      (`Blade_Runner_2049_2049_...`, `Dune_2021_2021_...`); a title with no
      ASCII letters starts with `_`.
    - `EpisodeKey` drops non-ASCII letters (an accented leading letter is
      lost), so two shows can share a key.
15. **Per-file replacement check for packs.** [FINISHED] The check before a
    replacement reads one file of the release; a pack whose other episodes do
    not read passes. Weigh the extra reads against the risk. Built (#179).
16. **A swarm signal from the engine.** [FINISHED] For awake torrents: peers
    connected, time of the last piece received, observed rate; what the swarm
    does, as opposed to what a tracker reports. It covers only torrents that are
    awake. Built (#177).
17. **Less container privilege.** [FINISHED] The image runs with `SYS_ADMIN` and
    AppArmor unconfined for the FUSE mount; a narrower profile may be enough.
    Built as an opt-in profile and a guide (#175), not verified on a host.
18. **Warm again after eviction.** [FINISHED] The catch-up leaves evicted files
    to their next play; warming them again needs a quota that fits the library,
    or a rule for which files deserve it. Built (#182).
19. **A proper file-lifecycle API.** [FINISHED] Add, replace with a policy,
    confirm and remove, as explicit operations instead of side effects. Built
    (#181 and #189): ADR 3 is Accepted.

**Wave 3 (cross-cutting, last)**

20. **Structured logging with `slog`.** [FINISHED] 222 log call sites use
    `log.Printf`. Moving them to `slog` with fields helps log search, but each
    line needs its own key choices; it pays when logs ship to a central store.
    Built: part a, the machine-readable startup report (#185), and 20b, the
    `slog` migration (#193).
21. **An `App` struct instead of package-level state.** [FINISHED] The FUSE
    handle, the pump, the webhook and the cleanup manager share seven
    package-level maps (`activeHandles`, `activePumps`, `playbackRegistry`,
    `pumpTimers`, `priorityTimers`, `inFlightFetches`, `inFlightPrefetches`).
    The move was gated on unit tests of the read path; those now cover the
    decision helpers, the cache hit, short-read repair, `Release`, and the
    fetch, prefetch and pump branches through a fake engine behind the
    `engineBridge` interface, so the prerequisites are met. Built: those seven
    maps, the control token, the startup reporter and all nine reader-budget
    counters are fields of `App` (the last four moved in #212). The `App` is
    created once in `Run()`; tests install a fresh one with `newTestApp`.

**Gated on measurement (built opt-in, off by default)**

22. **Evict the least recently read file.** [FINISHED] Eviction takes files
    never played first, then the oldest written. Whether read recency would keep
    more starts warm is measured first: `flodni_warmup_cold_reopen_total` with
    `previously_played="true"` over `flodni_playback_starts_total`. Build it if
    that share reaches 5% of plays over a few weeks at a full quota. The
    `previously_played="false"` series is a different problem: warm data evicted
    before its first play points at the quota or the eviction order, not at
    recency. Built opt-in, off by default (#187).
23. **Warm the next episode during playback.** [FINISHED] While episode N plays,
    fill episode N+1's windows so a binge starts at once. A second reader on the
    playing torrent splits the engine's read-ahead, so this needs warm on add in
    place and a measurement that the playing stream does not slow down. Built
    opt-in, off by default (#187).
24. **Reader budget follow-ups.** [FINISHED] Measure the read-ahead overshoot
    first: a miss inside a window is never refused, and its read-ahead can
    extend past the window edge into the middle the budget is meant to protect;
    then decide whether to clamp it. Attribute pump and prefetch fills to the
    reader that caused them, after Reliability step 6. Built opt-in, off by
    default (#190).
25. **The two engine-side stall gaps.** [FINISHED] Both stalls after a tail
    probe are fixed in the cache (see the Done lines below); two gaps stay open.
    An order-only change wakes no idle peer: in the engine a priority or
    request-order change that leaves the pending set as it was triggers no
    request update. The stale cache priorities exposed it; an engine-side wake
    removed the 34 s stall too (0 of 11 runs) but was not shipped, since fixes
    belong in Flodni's own code. Another producer of an order-only change could
    expose it again. An earlier note that waking peers did not help came from an
    attempt that was never committed; unverified. A dropped only peer waits for
    the next announce: the engine floors a tracker's announce interval at one
    minute (`internal/anacrolix-torrent/tracker_scraper.go`) and does not keep a
    dropped peer to redial, so a private torrent with one seeder and one tracker
    that loses its peer waits up to a minute. Not covered: a cache over capacity
    with nothing evictable (everything sits in a reader window or a file guard)
    can still reach "have all". To measure, reapply the instrumentation: `git
    apply docs/ideas/stall-dump.patch` ([patch](ideas/stall-dump.patch)) on
    `main` adds a dump at the first fetch timeout; set `FLODNI_STALL_DUMP=<n>`
    for the dump and `FLODNI_STALL_POKE=1` for the wake experiment (`tests/e2e`
    passes them through as `E2E_STALL_DUMP` and `E2E_STALL_POKE`). Built opt-in,
    off by default (#190).
26. **Tracker scrape in `/api/torrents/health`.** [FINISHED] Built (#186): a
    periodic and on-demand scrape of each stored torrent's own trackers (BEP 48
    over HTTP, BEP 15 over UDP) in `internal/scrape`, one worker per tracker
    host with its own pacing and backoff, reported per torrent as `scrape` plus
    a top-level `scrape_pass`, `POST /api/torrents/scrape` and `GET
    /api/torrents/scrape/status`, settings `tracker_scrape_hours`,
    `tracker_scrape_batch` and `tracker_scrape_pace_ms`, and four metrics. A
    private torrent is asked at its own trackers only; no log, field or metric
    holds an announce URL. Experimental in the
    [readability reference](reference/readability.md) until a consumer runs
    against it; tested against local fake trackers only.

The vendored engine stays as it is apart from fixes, and advisories for
`anacrolix/torrent` are watched.

## After v0.2.0

Requests from running v0.2.0 on a real host.

1. **Pick the linked file when a webhook matches several.** [FINISHED] Built
    (#199). Plex Media Server's
    own webhook names no file, so a play is matched by IMDb id, the library-type
    bootstrap or a fuzzy title. In a library of Sonarr or Radarr symlinks into
    the mount, several stubs can share one IMDb id: a release an upgrade
    replaced stays as its own stub, and no symlink points at it any more. The
    `imdb` rule can then confirm a play, protect a file and hold a torrent for
    the wrong stub. The owner keeps Plex as the sender and gives Flodni no Plex
    token. Design: the targets `plex_path_map` already declares are the library
    roots. A background walker, never the webhook handler, reads them with
    `lstat` and `readlink` only (no following, no file reads) and builds the set
    of stub base names some library symlink points at. It rebuilds every few
    minutes, and early when a webhook finds several candidates. When a rule
    yields more than one candidate, only the linked ones are kept; exactly one
    left is the match, counted as `rule="linked"`. With no candidate linked, or
    no roots set, matching is as today. A test holds two stubs sharing an IMDb
    id, one linked: the linked one wins, for a play and for a stop. Not urgent:
    an IMDb match is exact while one stub holds the id.

## Durable records (after v0.2.2)

From a review after v0.2.2 and from running it. Steps 1 to 3 were must-fix:
data loss and an open-port gap. Steps 1 to 20 and 22 are built; 21 is
designed, not built.

1. **Make the engine database durable.** [FINISHED] The engine's `config.db` is
    opened with `NoSync` and mode 0666, and is neither synced nor closed at
    shutdown. Since the strict wake it holds the only copy of every torrent's
    metainfo, so an OS crash or power loss that corrupts it leaves every stub
    answering EIO until each torrent is re-added. Open it with fsync and mode
    0600, sync and close it at shutdown, and measure wake latency during a
    library scan before and after. If the fsync shows, keep `NoSync` and write a
    periodic hot snapshot (`tx.WriteTo` to a temporary file, fsync, rename)
    instead. Document a restore. A test kills the process mid-save and reopens
    the file. Built (#202): fsync on every commit (two fdatasyncs), mode 0600
    with a wider file tightened at start, a clean close at shutdown, the read
    cache holding committed data only, and an unchanged record not rewritten;
    #213 made a failed commit reach its caller.
2. **Remove the engine's `wipe` action.** [FINISHED] `POST /torrents` with
    `"action":"wipe"` removes every stored torrent in one request, and nothing
    calls it. Delete the case and the function; a test pins that the action is
    refused. Built (#204); `GET /shutdown` and the play webhook became POST-only
    in the same change.
3. **Refuse cross-origin requests on an open port.** [FINISHED] With no token
    set, both servers pass every request, the engine allows all origins and
    private-network CORS, and the JSON handlers do not check `Content-Type`, so
    a page in a browser on the network can post to the library and engine
    routes. With no token set, refuse a request whose `Origin` does not match
    its `Host` (a request without `Origin`, such as a media server's webhook or
    a script, is unchanged), and drop the permissive CORS. The threat model
    gains the browser actor. Tests pin the refusal and the unchanged cases.
    Built (#204): the check compares host names only, because a TLS-terminating
    tunnel keeps the original Host; #209 added the Host allowlist (step 11).
4. **Keep tracker passkeys out of stubs.** [FINISHED] Each stub stores the
    request's magnet or the `.torrent`'s announce list, passkeys included, at
    mode 0644, and nothing reads the field. A new stub carries the bare info
    hash only. An opt-in scrub, run by the owner, rewrites existing stubs and
    restores each file's mtime, so the media server sees no change. Confirm
    first that no external tool reads the field. Built (#207), with `flodni
    scrub-stubs`: it sets the times and owner on its own temporary file before
    the rename, re-checks the stub just before it, and refuses root without
    `--allow-root`.
5. **Tell "engine not ready" from "not stored".** [FINISHED] A wake before the
    engine is up is reported as not stored, recorded as `not_stored` and latched
    by the warmer, which can tell an operator to re-add a healthy torrent. It
    gets its own error that records and latches nothing, and the fixed start-up
    sleep becomes a bounded wait for readiness. The start-up warning that says
    an unstored torrent is re-added from its bare magnet is corrected. Built
    (#206).
6. **Keep a torrent when a stub could not be read.** [FINISHED] The check
    whether a torrent is still used skips a stub it cannot read, so removing one
    episode can drop the record its sibling episodes still need. An unreadable
    stub keeps the torrent; a test injects the read error. Built (#203).
7. **Report what nothing links to.** [FINISHED] The library list says whether a
    library symlink points at each stub (true, false, or null before the first
    walk), with a count gauge, and the audit lists engine records no stub uses.
    Report only: what to remove stays the deployment's decision. The new fields
    are additive. Built (#203).
8. **One fuzzy matcher for play and stop.** [FINISHED] The webhook handler
    carries the same fuzzy pass twice and logs every registered path at INFO on
    each play. Extract one tie-finding function with table tests, log the
    registry at DEBUG, and cache a webhook's IMDb id only on an exact match.
    Built (#205).
9. **Evict to a low-water mark, and fuzz the bencode decoder.** [FINISHED] At
    quota, eviction frees exactly enough, so every new head walks the cache
    directory again; evict a little under the quota instead. The hand-written
    bencode decoder that parses tracker responses gets a fuzz target seeded from
    its test vectors. Built (#208): eviction goes down to 95% of the quota, the
    headroom from never-played files only.
10. **`GET /stream` never adds from a link.** [FINISHED] With no token, a GET or
    HEAD `/stream` refuses a link whose hash the engine does not hold, any link
    without an inline hash (`http(s)`, `file:`), and `&save` or `&preload`, so a
    page cannot make Flodni add, fetch or download. A stored hash wakes from its
    record in both modes, so a link's trackers never reach it; `/play` takes a
    strict hash and never fetches. Built (#210).
11. **An optional Host allowlist against DNS rebinding.** [FINISHED]
    `allowed_hosts` (empty means off) refuses a request whose Host is not
    listed, on both servers; IP literals, `localhost`, the machine's name and
    the engine URL's host always pass; an all-invalid or mistyped list keeps the
    check on. With no token, `Sec-Fetch-Site: cross-site` is refused except on
    the open routes, and the API cannot change the effective list. Built (#209).
12. **Keep tracker passkeys out of logs.** [FINISHED] One redactor keeps only
    scheme and host of every URL in a log line, including URLs inside errors,
    and the engine's own logger is routed through it, so the vendored code is
    untouched; the media server token is redacted at the source of its request
    errors. Built (#211).
13. **A stored private torrent's own trackers win over an add's (hard rule 3).**
    [FINISHED] An add of a hash the engine stores or holds no longer merges the
    request's trackers into a record or a live torrent that is not known public;
    a record without metainfo counts as private, and changing trackers is
    remove, then add. Built (#214).
14. **Audit and remove foreign trackers in stored records.** [FINISHED] `flodni
    trackers audit` lists, per stored record, the tracker hosts outside its
    primary tracker's domain (hosts and hashes only, never a URL), and `flodni
    trackers remove-host` removes one named host, refusing a record's primary;
    both run with the daemon stopped. Built (#215).
15. **Keep the media server token out of the API.** [FINISHED] `GET /api/config`
    blanks the Plex token, an empty post keeps the file's, an environment token
    is never written to the file, a changed `plex.url` needs the token typed
    again, and an open port cannot change either. Built (#216).
16. **A failed engine-database commit reaches its caller.** [FINISHED] A failed
    save no longer stamps the debounce, the read cache never holds an
    uncommitted value through the router, and
    `flodni_engine_db_write_errors_total{op}` counts failures. Built (#213).
17. **Make the `App` test isolation enforced.** [FINISHED] The last four
    counters moved onto `App`, and a test that leaves pumps, prefetches or
    timers registered on its `App` fails. Built (#212).
18. **Harden the fetches an add makes.** [FINISHED] `POST /torrents` refuses
    `file:` links, caps an `http(s)` body at 10 MiB, follows at most 3
    redirects and only on the host it started at, and the poster check has one
    10 s deadline for its HEAD and GET. Built (#235).
19. **Answer an add once its record exists.** [FINISHED] With `save_to_db`,
    `POST /torrents` answers only after the record is committed: 504 when no
    metadata arrived, 500 when the save failed. The default for
    `POST /torrent/upload` with `save` alone remains a background save.
    The library add maps the engine's 504 to its own 504 and
    its `metadata_wait` bounds the engine add. Built (#235).
20. **A string-aware comment stripper for `config.json`.** [FINISHED] The `//`
    stripper was line-based, so a hand-edited line holding two URLs was cut at
    the second; panel saves write one value per line and were unaffected.
    Built (#225).
21. **An opt-in private-address block for add fetches.** A config option,
    default off, that refuses a first URL resolving to a loopback, private or
    link-local address, and checks the dialled IP so DNS rebinding does not get
    around it. It is opt-in because a link to a LAN indexer is a legitimate
    use. Designed, not built. Not worth building, the owner decided on
    2026-12-04: the deployment's callers send the torrent file or a magnet to
    the add, never a URL for Flodni to fetch, so the block would guard a path
    nothing uses. Look again if a caller starts sending URLs, or the control
    API is opened to anyone but the owner.
22. **A body cap on `/torrent/upload`.** [FINISHED] Built (#293): a
    `MaxBytesReader` at 32 MiB on the upload route, with a handler test that
    drives the real upload and add handlers together. An upload with no usable
    torrent answers 400 instead of panicking (#295).

## Authentication (v0.3.0)

This section records the original rollout. [ADR 0026](architecture/decisions/0026-dashboard-administration.md)
supersedes the panel login and browser access described below.

Scoped tokens, a hashed token file and a panel sign-in that needs no token in
the browser. Design: [ADR 0004](architecture/decisions/0004-scoped-authentication.md).
With no token configured, behaviour stays as v0.2.6, except that a
`config.json` that exists but cannot be read now stops the start. All steps are
built in v0.3.0; ADR 0004 is Accepted and implemented.

1. **One route-to-scope table, a registrar, and no silent open mode.** Every
   route on both servers gets a scope in one table (unknown routes and methods
   mean `admin`), the control mux is built through a registrar that records
   its patterns, `GET /api/live` is added, and an unreadable or unparsable
   `config.json` refuses to start (only `main` exits; a save over it is 409).
   A test fails on any route without a scope, and a hand-written golden file
   catches a silent change. Enforcement came with step 3. Done, #225.
2. **The token file, its loader and `flodni auth new-token`.** JSON with names,
   scopes and SHA-256 hashes, read once at start and refused if anything is
   wrong (never open mode; `auth_jwt` without a file, a non-loopback
   `gostorm_url`, `api_token` together with a tokens file, and duplicate or
   reserved entries refuse too); the CLI prints
   a token once and the entry to add; the `[Startup] report` gains an additive
   `auth` section. Done, #224.
3. **Enforce scopes on both ports.** Hash lookup in constant time with the
   token shape checked first, deny by default, `?token=` on the webhook routes
   for webhook-only tokens, the engine's body `action`
   read after authentication with a handler cross-check, `/stream` adds only
   for `admin`, auth settings startup-only, Flodni's own engine calls through
   an in-process `RoundTripper` with no credential, the library add and
   inspect accepting only an anchored `magnet:` hash before any engine call,
   `api_token` plus a tokens file refusing to start, and
   `flodni_auth_refusals_total{route,scope,reason}`. The scope matrix runs on
   both ports. Done, #227.
4. **Keep tokens out of every log.** A `token=` rule in the redactor, the
   engine's request logger routed through it, the engine's recovery handler
   replaced (it dumps headers and cookies), refusal paths quoted, and a test
   that no log, metric or refusal line holds a token. Done, #222.
5. **Verify a proxy-signed identity for the panel.** Optional `auth_jwt`: RS256
   and ES256 only, issuer, audience and expiry checked, keys from the provider's
   JWKS with a strict parser, a cache, one refresh in flight and a fail-closed
   outage, an optional email list. Standard-library verifier. Done, #223.
6. **A panel sign-in cookie.** `POST /control/login` with an `admin` token sets
   an HttpOnly, SameSite=Strict, HMAC-signed session cookie; logout revokes
   every session; the panel stops keeping a token in local storage and stops
   sending an empty bearer; cookie and proxy-header requests need a same-origin
   `Origin` (host and port), `Sec-Fetch-Site` and a JSON content type. Done, #226.
7. **Documentation and the threat model.** README, `SECURITY.md`, the changed
   threat-model rows and four new ones, the upgrade notes (the config-parse
   alarm, the stricter keys), a gitleaks rule for the token shape (it arrived
   with step 2), the panel's `frame-ancestors` header, and an end-to-end
   scoped start on both ports. A deployment then moves from `api_token` to the tokens file
   in one restart, each caller on its own token. Done, #228.

## Engine hardening from upstream (after v0.3.0)

From a review of upstream Tiramisu v1.11.9 to v1.11.11 (eleven commits) against
Flodni's diverged tree. Each step says whether Flodni still has the code path
upstream fixed; that is a read of the code, not a reproduction. Port with
upstream's tests where they exist, test first. Steps 1 to 7 are built.

Order. The step numbers stay stable because other changes refer to them; the
order of work follows what a deployment gains. Step 1 first (a peer port
reachable from the internet), then step 6 (a media server's analysis during
playback). Steps 5 and 3 next, but measured first (see their counters). Then
step 4, then step 2 (low priority where libraries reach the mount through
symlinks from a real filesystem; kept for correctness), and step 7 last.

1. **Refuse malformed input from peers and trackers.** [FINISHED] A peer can
   send a negative metadata piece index, which panics on the request table; a
   chunk is not checked against the request it answers, so a misaligned one is
   written past the piece; `validateInfo` has no bounds on piece or file
   lengths; a tracker response is read without a size cap (cap it at 4 MiB); a
   bad webseed URL panics instead of failing the request; every `Port` message
   sends a DHT ping to a port the peer picks (ping on the first only); and the
   client fails to start where IPv6 is unavailable instead of skipping it. One
   PR, with the `-std=gnu17` cgo flag in CI so the build survives the runner's
   move to a C23-default compiler. Flodni has every one of these paths. Built
   (#234).
2. **Real directory times.** [FINISHED] `fillAttrFromStat` gives every directory
   `time.Now()`, so a library scanner sees every folder modified on each stat
   and re-walks everything. Take the time from the physical directory. A test
   shows a stub add changes the directory time and nothing else does. Built
   (#232).
3. **Keep the whole readahead safe from eviction.** [FINISHED] The protected
   window still uses the old percentage split, so pieces between the two bands
   are fetched with deadlines and then evicted (about 11% re-download with 4 to
   8 MB pieces). Port upstream's `protectedWindow` and its test. Add a counter
   of bytes fetched twice for the same piece, to measure before and after. Built
   (#240).
4. **Write a stub only when it changes; save on wake only without metadata.**
   [FINISHED] An identical stub rewrite still bumps its time and makes the media
   server re-analyse it: compare before the atomic write. A wake still snapshots
   the torrent to the database under the client lock during playback: save only
   while its metadata is missing. Built (#232).
5. **Free partial pieces a seek abandons.** [FINISHED] Seek-heavy playback
   strands partially written in-memory pieces until eviction of complete ones
   reaches them (upstream measured 40 seeks holding 480 MB in a 128 MB cache).
   Port `ForgetPartialPiece` with its guards (wanted, hashing, queued, pending
   writes, outstanding requests) and a sweep at most every 5 s, after step 3,
   once the diverged `piece` fields it needs are confirmed. Add a metric of
   partial-piece bytes held after a seek, alertable; measure before porting.
   Built (#241).
6. **Keep probe reads from moving the pump.** [FINISHED] A media server's probe
   and analysis reads on a file someone is watching move the pump and take the
   primary stream. First the two small safety parts: an idempotent handle
   release and interrupting the pump reader when the request context ends. The
   header-read and takeover logic only behind a simulator seam that drives the
   handle and pump code without the engine; Flodni's pump has diverged and
   resume positions depend on it. Built (#237).
7. **Measure first, then decide.** [FINISHED] Request refill (a candidate cap,
   stealing from stalled holders, half-queue refill) touches the same functions
   as Flodni's adaptive pipeline, so it is a performance project with a
   benchmark on a real swarm. Mount tuning (1 MB kernel readahead, longer
   attribute and entry TTLs with kernel invalidation, splice off) needs
   privileges and changes the live mount. Flodni never writes sysfs: it logs the
   mount's BDI id once at start and exposes `read_ahead_kb` as the gauge
   `flodni_fuse_read_ahead_bytes` (observe only, built), so the host can tune it
   and the effect can be seen. The TTLs and splice come only as config options
   with defaults unchanged: the ADR is
   [0005](architecture/decisions/0005-fuse-timeouts-splice-readahead.md); the
   options exist (`attr_timeout_seconds`, `entry_timeout_seconds`,
   `fuse_disable_splice`, startup-only, a timeout outside 0 to 60 s refuses the
   start), defaults unchanged. A TTL above 1 s warns at start until kernel
   dentry invalidation is built. Raising them is for the deployment to A/B with
   numbers. Built (#233, #238, #239).

Not needed: the cold-open wake grace (`StartWake` exists), disabling WebTorrent
(already off), and the TV-sync duplicate-name fix (no syncer in this tree).

## Ideas from upstream v1.11.12 to v1.11.15 (after v0.3.5)

From a review of upstream Tiramisu v1.11.12 to v1.11.15 against Flodni's
tree, and from a field report: a private-tracker season pack whose only
connected seeder dropped mid-play left 0 peers for about 8 minutes, and
episode starts whose middle was not cached stalled 10 to 12 times per
session, up to 20 s each, with no failed reads. The order puts the
measurement before the change it is meant to measure. Steps 1 to 4 are built.

1. **Panel security headers.** [FINISHED] The panel sets only `frame-ancestors
   'none'` and `X-Frame-Options: DENY`. Add `X-Content-Type-Options: nosniff`
   and a `Referrer-Policy` on the panel and the control API's responses, and
   `Strict-Transport-Security` only when the panel is known to be https (TLS,
   `X-Forwarded-Proto`, or `auth_panel_https`). Upstream 53aa761. Built (#244).
2. **Tell the end of a file apart from an early pump exit.** [FINISHED] The V306
   check warns whenever a pump exits during confirmed playback, including when
   it simply read the file to the end; upstream found most of its warnings were
   that. Record a reached-end-of-file flag and log the end of the file as
   information, keeping the warning for a real early exit. Upstream c32cd25.
   Built (#246).
3. **Show how far ahead of the player data is ready.** [FINISHED] During a stall
   the operator cannot tell how much of the file past the player's position is
   already cached or verified, or where the download frontier is. Add both to
   each open session in `GET /api/sessions` and as metrics: bytes contiguously
   available ahead of the last read offset (cache plus verified pieces) and the
   download frontier offset. Bounded labels only. This is also how steps 4 and
   the request-refill switch get measured. Inspired by upstream 7eb7000 (a piece
   map in its UI); no UI here. Built (#247).
4. **A connection boost at cold start, opt-in.** [FINISHED] On a player's first
   read past the file header (never a scan, a probe or warm-on-add), when the
   per-torrent connection limit is below 35, raise it to 35 until 1 MiB of
   useful data has arrived or 30 s have passed, then restore the configured
   limit. It helps swarms with more peers than the limit and does little for
   small private swarms, so it ships behind a switch, default off, measured with
   step 3. A test pins the raise and the restore, including a torrent closed
   during the boost. Upstream 2b0df97. Built (#248).

Not needed: upstream's season-pack name parsing (Flodni's), its shield and
sign-in changes (Flodni has both, broader), and the commits for parts Flodni
removed (UI, themes, macOS, music).

## Where it hurts (after v2026.11.1)

From two days of production metrics on one host and a code review of the
read path. CPU is not the problem (0.06 cores on average). What hurts:

- Confirmed playback stalls, about 70 a day. They cluster in the busy
  evening hours, when the engine re-downloads pieces it had completed and
  evicted (`flodni_readahead_refetched_bytes_total`: up to 27 GiB in one
  hour, 20 to 160 MiB per pump stream reconnect).
- Heap peaks of 5 to 8 GiB against about 3 GiB of configured caches.
- Slow starts cannot be judged yet: about 98 % of the sessions in
  `flodni_session_first_deep_read_seconds` are scans or analysis, and the
  histogram stops at 10 s.

The mechanism behind the refetch is in the code (designed, not yet
measured): each open reader shrinks every reader's protected window at once
(`capacity / readers`) while the engine's read-ahead is corrected only on the
next tick, eviction takes the oldest `Accessed` first so unread read-ahead
goes before pieces just read, and a pump reconnect or a per-read probe stream
briefly leaves the window unprotected. Measurement comes before each change.

1. **Say why a piece was evicted, a stream ended and a read stalled.**
   [FINISHED] No behaviour change. Add `flodni_engine_cache_evictions_total{zone,readers}`
   (zone `behind`, `ahead_unread` or `no_reader`; readers `0`, `1`, `2+`),
   `flodni_engine_stream_ends_total{reason}` (`eof`, `timeout`, `read_error`,
   `cancel`), split the refetched bytes by an open-ended or bounded reader, add
   an `origin` label to `flodni_read_stalls_total` (`evicted`: a piece in the
   read span had completed before; `pump_behind`; `no_pump`; `swarm`), and
   give `flodni_session_first_deep_read_seconds` a `confirmed` label, buckets
   at 30, 60 and 120 s, and a sibling histogram of the time actually blocked
   in reads before the first deep read. Read-only atomics, no engine lock.
   Built (#275): `evicted` means a piece in the read's span completed a second
   time since the read began.
2. **Keep a playing stream's unread read-ahead in the engine cache.** [FINISHED]
   Count only open-ended readers in the protected-window divisor (a bounded
   reader protects its own range), evict by class before age (behind a reader or
   unrelated first, an open-ended reader's unread read-ahead last), and keep a
   closed reader's window for about 2 s so a reconnect inherits it. An ordering
   preference, not hard protection, so a full cache can still evict; RAM only;
   lock order unchanged. A test evicts while a second reader attaches. Judged on
   step 1: `zone="ahead_unread"` near 0 and refetch under 5 % of pump fill.
   Built (#277), with review fixes: bounded readers share only the 15 % slack, a
   parked reader takes no share, a bounded reader's engine read-ahead is clamped
   to its range, a new reader's first read ends the grace (so a seek frees the
   old window at once), and the cleaner tick drops priorities a grace kept on a
   silent swarm.
3. **End a pump stream on idleness, not age.** [FINISHED] The open-ended
   stream's timeout counts from the stream's start; make it reset on progress so
   a long play does not reconnect (and drop its window) on a timer. Extends the
   idle-close tests; no tracker or wake change. Judged on
   `flodni_engine_stream_ends_total{reason="timeout"}`. Built (#276): one timer
   per open-ended GET, reset on every engine read that returned bytes; bounded
   ranges and HEAD keep the absolute deadline.
4. **Count what the engine cache really holds.** A partial piece allocates a
   whole piece buffer on its first chunk but counts only written bytes toward
   capacity, so a probe storm leaves many partial pieces outside eviction until
   the stranded sweep. Count a partial piece at its full length, cap the
   read-ahead cache's idle buffer pool at a quarter of its budget, and add a
   gauge of allocated piece-buffer bytes. Judged on the heap peak. The
   deployment side (a lower `GOGC`, a `GOMEMLIMIT` near the real need) goes in
   the deployment tuning notes, not in code.
   Measured 2026-12-04, not worth building: `evicted` stalls were 2.8 % of the
   stalls of 174 plays, and the deployment already sets `GOMEMLIMIT`; the
   container's daily memory peak stayed at or under 9.8 GiB from 2026-11-27,
   with no OOM kill. Look again if `evicted` passes 10 % (see "Value check"
   below).
5. **Break down the stalls at a stream's start.** Measured 2026-11-23 over 33.7
   playback hours: a stream's first 5 minutes are about 14 % of playback minutes
   and hold 38 % of the confirmed stalls (162 of 430), 34.8 an hour against 8.8
   later. Split them by `origin`, `role` and `cause`, and separate the stalls
   that delayed the picture from those a client's buffer absorbed. Queries
   first, no code, and no fix until the split shows what viewers actually see.
   Designed, not run. Answered another way on 2026-12-04 (see "Value check"
   below): most stalls came from a few plays the swarm could not keep up
   with, each abandoned within 22 minutes; a play's first byte took 261 ms at
   p90, and 3.9 % of confirmed stalls followed a seek.

Needs the owner's decision, not ordered yet:

- A second reader on a playing file (another viewer, or a probe) gets one
  engine stream per FUSE read today. Is a second viewer first-class, with its
  own lead, or kept as a probe with one reused reader? The next section
  covers a second reader that is not a viewer (subtitle extraction); a
  second real viewer stays open here.
- Warm the first 16 MiB instead of 4 MiB for next episodes and recent adds,
  if step 1 shows confirmed starts waiting past the warm head. Costs warmup
  quota.
- A smaller engine cache for an unconfirmed open (scans and probes).

## A second reader on a playing file (after v2026.11.3)

From production evidence on one host, 2026-11-18 to 2026-11-22 (v2026.11.1
to v2026.11.3). A step is designed until it says built; measurement comes
before each change.

- About half of the confirmed stalls under v2026.11.3 (159 of 324 in about
  30 watch-hours) came from six sessions that read the whole file in 3 to 16
  minutes while the viewer was a few minutes in. The reader is the media
  server's subtitle extraction: for a direct play with an embedded text
  subtitle selected on a client that cannot read it from the stream, Plex runs
  its transcoder with `-map 0:<subtitle> -codec copy -f segment
  -segment_format srt`, which demuxes the whole container as fast as reads
  return. Through Flodni that is the whole torrent at link rate (up to about
  480 Mbit/s), so every stream on the host stalls (`origin` `pump_behind` and
  `swarm`) and TailHedge trips its "saturated link" breaker.
- The extractor opens a new handle every few seconds, each further into the
  file. `[V284]` promotes each one to primary after 3 sequential reads, so
  the pump follows the extractor, not the player.
- Those jumps arrive on fresh handles, so `cause` labels their stalls
  `playback`, not `seek`.
- `origin="evicted"` is still 21 % of confirmed stalls under v2026.11.3 (62 of
  300), although step 2 of the previous section aimed at it.
- `flodni_playing_pumps` changed meaning with v2026.11.3's pump lifetime, so
  stalls per watch-hour can only be compared across releases with an outside
  source of watch time.

Flodni knows no play position or duration: the play webhook carries titles,
indices and the file path only. So the player cannot be picked by position,
and `player_off` is written by the handle that already won the primary role.
The steps below measure per reader first, then tighten the guard that exists.

1. **Label stalls by reader role and log why a handle became primary.**
   [FINISHED] Add a `role` label (`primary` or `second`) to the stall counters
   and a log line naming the promotion path. Stall `cause` is tracked per
   path, `confirmed` per torrent, and probe reads count too, so some of the
   159 may be extractor reads no viewer waited on. This is the measurement
   for steps 4 and 5. Relabelling such a jump as `seek` instead would hide
   real stalls. Built (#288); promotion decisions did not change.
2. **Count watch time.** [FINISHED] A `flodni_confirmed_playback_seconds_total`
   counter, so stalls per watch-hour can be compared across releases without
   an outside source. Built (#289): it credits the time between a session's
   served reads, at most 30 s per gap, because players read in bursts and
   "seconds with a read" would depend on the client.
3. **Find what still evicts ahead of the player.** Break the `evicted` stalls
   since v2026.11.3 down by `flodni_engine_cache_evictions_total` zone,
   readers and whole-file sessions, as queries, before changing eviction
   again. First pass, 2026-11-23, about 64 hours: of 102,918 evictions, 90 %
   were behind a reader, 6 % had no reader and 4 % were `ahead_unread`. Two
   thirds of the `ahead_unread` ones had one reader, so the second reader does
   not explain them all. The whole-file split waits for step 1's data.
   Measured 2026-12-04, not worth continuing: `evicted` was 2.8 % of play
   stalls (54 of 1,959), and 1.8 % of confirmed playback stalls in seven days
   of metrics.
4. **Close the holes in the primary-promotion guard** (`pump.go`). The
   incumbent counts only if it read within the last 6 s; once a usurper
   releases no primary exists and the proof drops to 3 reads, which a reader
   running flat out wins; a handle opened before the play webhook counts as
   the player's successor; and some promotion paths skip the proof. Keep the
   long-proof escape hatch: a player misjudged as a second reader is served
   like a probe, with no read-ahead and no pump. Tests, each a scenario: the
   extractor opens before the webhook; the player is quiet past the active
   window (buffering or paused); the player's own reopen near its position
   promotes quickly; a usurper's release leaves no primary; a transcoder
   that is the player reads ahead of real time; a forward seek on a new
   handle still promotes. Judged on step 1's role split.
   Deferred 2026-12-04: second readers held 6.6 % of play stalls (129 of
   1,959), between the 3 % drop line and the 10 % build line set before the
   count. Look again if it passes 10 %.
5. **Pace a second reader, only if the link still saturates after step 4.**
   The `bulk` fill class paces pump fills only; a second reader fetches per
   FUSE read. Pacing it means a wait in `Read()`, capped at a multiple of the
   primary's measured read rate with a floor, and the wait must not count as
   a stall. It holds FUSE threads while it waits.
   Not built: it waits on step 4, deferred 2026-12-04.

Order across this section, the next one and "Where it hurts": steps 1 to 3
here; step 4; the inode guard (next section, step 1); "Where it hurts" step 4,
after step 3 here because it changes eviction pressure; step 5 here if still
needed; then the upstream checks. Since the value check of 2026-12-04
(below), none of these steps is ordered.

## Ideas from upstream v1.11.16 to v1.13.1 (after v2026.11.3)

From a review of upstream Tiramisu's release notes v1.11.16 to v1.13.1
(2026-11-17 to 2026-11-22) against Flodni's tree. Ordered at the end of the
previous section; each step first checks what Flodni already does. A step is
designed until it says built.

1. **Keep the inode map after a failed load.** [FINISHED] File inodes are a
   hash of the infohash and file index, and the map shrinks only through the
   guarded prune, so a large removal is not the risk. The risk is a load that
   fails with only a warning, followed by `InodeMap.saveToDB`
   (`internal/vfs/inodemap.go`), which deletes every row before it rewrites.
   Refuse a save after a failed load, and refuse writing zero file rows over
   stored rows; no ratio threshold, so a large removal still saves. Built
   (#287). Upstream v1.12.0.
2. **Check the pause of other torrents' speculative reads.** Checked
   2026-11-23: warm on add and catch-up pause while any playback is open.
   Next-episode warming deliberately does not (`noPause`, one fill at a time),
   and nothing checks the playing stream's buffer while it runs. Upstream's
   floor (pause below 10 s of runway, resume at 20 s) would close that gap.
   Measured 2026-11-23, not worth building for now: over 33.7 playback hours
   three next-episode fills moved about 10 MiB, and at most 14 of 430 confirmed
   stalls (3.3 %) fell within a minute of one. All 14 were around a single
   1.1 MiB fill at a stream's start, when stalls are about four times as common
   anyway. Not built. Look again if `warm_next_episode_same_torrent` is turned
   on or these fills become common. Upstream v1.13.1.
3. **Warm cache eviction by last use, never under an open handle; keep
   complete tails across restarts.** The open-handle part is built (#294):
   quota eviction skips a file a handle holds open, a new head is not cached
   when open files hold the quota, and a read racing a close is a cache miss.
   The other two are open, checked 2026-11-23: eviction takes never-played
   files first, then the oldest write; last use needs
   `warmup_eviction_order=read` and is lost at a restart. Complete tails
   survive a restart in index mode only. Upstream v1.13.1.
   Remainder measured 2026-12-04, not worth building: 15 of 174 plays
   started without a warm head, and their median start was about 0.2 s
   slower than a warm one.
4. **Release a torrent only when nothing references it.** [FINISHED] Already
   built: `dropTorrentIfUnused` (`internal/library/manager.go`) keeps a torrent
   while any stub links to it or a stub cannot be read. It checks stubs on
   disk only, not database records. Upstream v1.12.01.
5. **Never read an engine error response as file data.** [FINISHED] The native
   path makes no network call, but its in-process response writer dropped the
   status, so the text of a 404 or 403 could reach a reader as file bytes and
   the warm tail. Built (#290): a non-2xx status now fails the read. Upstream
   v1.12.03.

Not taken: HTTPS on the panel port, MCP tokens, peer GeoIP, the UI changes
and the move of settings into SQLite. Flodni has its own records and scoped
auth.

**Moving to Tentacle: investigated, stay on Flodni's engine.** From a code
read of upstream v1.12.03 and v1.13.1 on 2026-11-23, nothing run; recorded in
[ADR 0007](architecture/decisions/0007-stay-off-tentacle.md).

- Tentacle reshapes GoStorm's bridge and engine, rewrites the piece store and
  adds a new streamer. The FUSE pump and primary promotion stay.
- It breaks hard rule 3: in the default tracker mode the public tracker list
  is added to every torrent with no private check, DHT and PEX are
  client-wide switches, and none of the six privacy tests has an equivalent.
  Its vendored engine lacks Flodni's private guard and forced announce.
- On this host's evidence it would not help `pump_behind` (the pump and the
  promotion stay, and nothing paces a same-file reader) or `swarm` (same
  engine). It could help `evicted`: windows are hard exclusions, and window
  and read-ahead come from one pass, at the cost of the cache overshooting.
- A rebase is a re-port of Flodni's changes, weeks of work: it refuses to
  start on an unimported `config.db` and removes `:8090`. The benchmarks are
  not reproducible from the release, and their sub-millisecond gains are not
  Flodni's problem, which is reads over 1 s.
- Techniques worth a trial, each after step 3 of the previous section: one
  pass for window and read-ahead, hard window protection, oldest-wait-first
  pins. Its stream cursors and piece exclusion would add features to the
  vendored engine, which hard rule 4 does not allow without the owner.
- Reopen if step 3 shows read-ahead evictions the current cache cannot fix
  and upstream gains per-torrent private guards.

## Upstream v1.13.2 to v1.13.5: nothing taken (after v2026.11.5)

From a review of upstream Tiramisu's release notes v1.13.2 to v1.13.5
(2026-11-24) against Flodni's tree on 2026-11-25. Nothing here is a step;
every fix that applies is already built.

- **A stored Plex secret does not follow a changed URL** (v1.13.3). Already
  built: a save that changes `plex.url` without a typed token is refused
  (`internal/daemon/control_api.go`), and the check sees an environment
  token because `LoadConfig` applies the environment first. Flodni has no
  Prowlarr secret and no poster proxy, the other half of that release.
- **Private torrents announce only to their own trackers** (v1.13.4).
  Already hard rule 3, pinned by the privacy tests.
- **Verify https tracker certificates** (v1.13.5). Already the default;
  skipping verification is opt-in.
- **Concurrent tail creates do not truncate each other; heads recreate only
  from offset 0** (v1.13.5). Already built in `internal/warmup/warmup.go`
  (`tailMu`, and the offset-0 check on a missing head).
- **Not taken:** Friends (v1.13.2). Trusted nodes share warm caches, help each
  other's playback and can push a library; that moves private-torrent data
  to other machines (hard rule 3), and a master can add any torrent to a
  slave's library. Also not taken: the MP4 bitrate fix (Flodni reads no
  bitrate), the PeerEject removal (Flodni never had it) and the move of
  `package main` into `internal/app`.
- **A file bitrate estimate: designed, not built.** Size over duration, with
  the duration from the container header the warm head already holds. It
  would give the promotion guard of the second-reader section a real signal
  (a reader far above the bitrate for many seconds is not the player) and
  let read-ahead and pacing be set in seconds. Not built: on this host's
  evidence from 2026-11-23 to 2026-11-25, no whole-file read recurred and
  the stall alert fired only for the promoted reader. Reopen with that guard,
  if a non-player reader is promoted again.

## Scrape on failure evidence (after v2026.11.5)

Today the tracker scrape runs on its schedule or by the manual route, so a
torrent that just failed a play keeps a seeder count up to a day old.

1. **Scrape a torrent's own trackers on failure evidence.** [FINISHED]
   Opt-in `scrape_on_failure` (default off): a dead-swarm verdict, a metainfo
   timeout or a failed warm starts a one-torrent pass with trigger `evidence`,
   at most once per torrent per hour and never while a pass runs. It reuses
   the scrape pass, so a private torrent is asked only on its own trackers;
   `flodni_tracker_scrape_evidence_total{result}` counts what it did. Built;
   off on the owner's deployment, whose scrape consumer reads only the full
   pass it started and would see an evidence pass as the latest one.

## Per-play record (after v2026.11.5)

From the owner's wish to know, per viewing, whether the viewer waited and why,
without one-off log analysis. Sessions, stalls by origin and role, and the
time to first byte were already counted; this joins them per play.

1. **One `[Play]` line per confirmed play.** [FINISHED] Built. When a
   confirmed play ends (the stop webhook, a session's usual idle close with
   no handle on the file open, or shutdown) the daemon logs one line with the
   start time, the confirmed watch seconds, the stalls in total and by origin
   and role, their summed duration, the sessions merged and whether the play
   resumed an earlier one, and the bytes per serving path (`play_record.go`
   in `internal/daemon`). A release and reopen on a seek does not end it.
   It is written once however the play ends. Counted by
   `flodni_plays_total{stalled}` and `flodni_play_start_seconds`.
   Observability only: no read, pump or cache decision changes.

## Upstream v1.13.6 to v1.14.4: one fix taken (after v2026.11.8)

From a review of upstream Tiramisu's release notes and commits v1.13.6 to
v1.14.4 (2026-11-25 to 2026-12-02) against Flodni's tree on 2026-12-02.

- **Drop `router.bitcomet.com` from the DHT bootstrap hosts** (v1.13.7).
  [FINISHED] It no longer resolves; removed from `dhtBootstrapHosts`
  (`internal/gostorm/torr/btserver.go`). Public torrents only: a private
  torrent uses no DHT.
- **Already built:** bencode refuses nesting deeper than 256 levels
  (v1.13.6, `decode_depth_test.go`); a webseed 206 reply is read only up to
  the requested range (v1.13.6, `webseed/client.go`); stubs match on the hash
  inside them, base32 keyed as hex (v1.14.2, `scanByHash` in
  `internal/library/manager.go`); a magnet's `ws`, `xs`, `as` and `x.pe`
  never reach the engine (v1.14.2: `fromMagnet` in
  `internal/gostorm/web/api/utils/link.go` keeps only hash, name and
  trackers); a transport error does not carry a secret from the URL query
  (v1.14.2: Flodni has no TMDB key, and the Plex token is redacted by
  `redactedError` in `internal/catalog/mediaserver/client.go`).
- **Engine scheduling changes: moved to [ideas.md](ideas.md).** Unchoke
  deadlines, a silent holder losing its requests sooner and hedges gated by
  their outcome. None of the upstream diffs applies to the vendored engine
  (`git apply --check` fails on each), so each is a port that hard rule 4
  leaves to the owner.
- **Not taken:** the Library page and its TMDB, Deezer and MusicBrainz search,
  the watchlist, Prowlarr, TV and music sync and Friends, which Flodni does
  not have. The stall notice (v1.13.7), which writes a synthetic video into a
  stream when the swarm cannot carry it: bytes that are not the file's in a
  FUSE read, and upstream already had to fix one real byte inside it.
  Refusing magnet trackers on loopback or private addresses (v1.14.2): it
  would refuse the local tracker `make e2e` seeds through. The move off
  `trackers.txt` and the CI and release changes.

## Stall peer evidence (after v2026.11.8)

A confirmed stall is labelled by where Flodni waited (`origin`), not by why
the bytes were late. The three engine ideas under "Should improve" in
[ideas.md](ideas.md) only pay off if late bytes come from scheduling (a
willing peer had the piece) rather than capacity (nobody willing had it).

1. **Record the peers of each stall and which hedge copy won.** [FINISHED]
   Observation only; no engine decision changes. The engine reports, for the
   first piece of a slow read and over the window of the read, how many
   connected peers had it, how many were willing, how many had choked us for
   30 s or more and how many delivered; the daemon turns that into
   `flodni_read_stall_peers_total{confirmed,origin,verdict,slots}` and the
   `stalls_peers_*` and `stalls_slots_full` fields of the `[Play]` line.
   `flodni_engine_hedge_outcomes_total{winner}` counts whether the hedge or
   the original request delivered first. Additive changes in the vendored
   engine, approved by the owner for this step only (hard rule 4). Per-stall
   sums of connected, holding, willing, long-choking and delivering peers
   (`flodni_read_stall_peer_sum_total`) and the stalls where willing peers
   sent nothing (`flodni_read_stall_willing_idle_total`) go with the
   verdicts. Evidence for, not a decision on, the ideas: the first ("a peer
   that keeps us choked gives up its slot sooner") needs full slots with
   long-choking peers; the second (a silent holder losing its requests
   sooner) needs willing-idle stalls, not willing peers that were sending
   and slow, which is capacity; the third ("hedges gated by their outcome")
   needs a low hedge win rate. The data starts with the first release that
   carries it on the owner's deployment, and a week of viewing is the
   planned read.

## Upstream v1.14.5 and dev (after v2026.12.0)

From a review of upstream Tiramisu v1.14.5 (five commits) and four later
commits on its `dev` branch against Flodni's tree on 2026-12-03. A read of the
code, not a reproduction. In merge order, one pull request each:

1. **Engine hardening.** [FINISHED] Ported by hand into the vendored engine,
   test first. A repeated UDP tracker response no longer blocks the
   dispatcher every UDP announce shares. An extended peer message with no id
   is refused instead of wrapping its length to a 4 GiB allocation. Before the
   info arrives, a peer's piece availability counts only the pieces it
   claimed. Holepunch replies go only to peers that advertised it, an invalid
   address gets one error reply, and connect requests stop at the half-open
   limits. From `dev`: peer-chosen request lengths share one counter key unless
   they are a power of two, and bencode errors quote at most 64 bytes of input.
2. **Metadata readiness.** [FINISHED] `Info()` is set before the file list is
   built, so a status read in between could dereference a nil file list; and a
   failed metadata attempt replaced the channel earlier callers wait on, so a
   later success left them waiting until their timeout. Now the vendored
   engine keeps that channel through a failed attempt, and the gostorm guards
   that go on to the files, the length or the pieces (`Files()`, `Length()`,
   `Status()`, file spans, verify, preload and the wake's metadata wait) ask
   whether `GotInfo()` has closed instead of whether `Info()` is set. Tests
   first: a waiter that took the channel before a wrong-hash attempt is woken
   by the retry, and a storage callback inside the install sees the wrapper
   report no files and no length. Residual: no test reaches the instant
   between the info pointer and the file list, which has no callback; the
   tests pin the guard that closes it. Upstream 130a9ad.
3. **A piece that fails its hash.** [FINISHED] With responsive reads (on by
   default) bytes reach the read-ahead cache before their piece is checked,
   and nothing dropped them when it failed. Tests first showed where the bad
   bytes travel: a stale RAM chunk reaches the SSD through the pump's
   covered-skip once the piece is repaired (index mode's gate checks the
   piece, not the bytes), and legacy mode writes unverified bytes. Now a
   failed piece that held data drops its RAM chunks for every path of the
   file, ends pump reads over it and restarts a stream positioned on it, and
   drops again after the fetch bound. Only legacy mode cuts the SSD: index
   mode holds only verified bytes, the one good copy a failed refetch must
   not take. At this step the gate still trusted caller buffers across a
   failure and repair. [Step 10](#playback-imports-and-bridge) closes that
   gap. No test drives a live engine's hash failure end to end. Adapted from
   upstream 71393a5 and its `piecedrop` design.
4. **Short read-ahead chunks.** [FINISHED] A chunk under half the base size,
   such as a partial fill at the end of a file, uses a buffer sized to its
   data and bypasses the pool. Full adaptive chunks still use pooled buffers.
   Adapted from upstream 8283d88.
5. **No holepunch on a private torrent.** [FINISHED] The owner's decision of
   2026-12-04, after the review above left it open. A private torrent's peers
   are no longer offered `ut_holepunch`, so a peer cannot relay it an address
   to dial; a holepunch message on a private torrent is dropped and counted
   (it neither dials a relayed address nor relays one), and a failed dial
   asks no peer for a rendezvous. The last two cover a peer that saw the
   extension before the metadata said private. Public torrents keep it. Costs
   reach to peers behind NAT, which matters little while the peer port is
   reachable. Pinned by four `TestPrivate*` tests in
   `internal/anacrolix-torrent/private_guard_test.go`.

Not taken: the vendored magnet fixes for padded base32 hashes and `xs` and
`as` sources (`fromMagnet` already keeps only hash, name and trackers); TV
sync and the UI; the in-place decryption change on `dev`, until profiling
shows a need. Holepunch on a private torrent was a separate decision, made
afterwards: step 5.

## Value check (after v2026.12.0)

What the open steps above would gain, measured on 2026-12-04 from one
deployment's log (2026-11-27 to 2026-12-04: 174 confirmed plays, 59.6 watch
hours) and seven days of its metrics. Each step was scored against a build
line and a drop line set before the data was read. A measurement, not a
reproduction.

- **Where the stalls are.** 1,959 play stalls, 1.7 % of watch time. Four
  plays, abandoned after 3 to 22 minutes, hold 59 % of them, nearly all
  `pump_behind` with almost no direct fetch: the swarm could not feed the
  play's bitrate. The worst 17 plays hold 83 %; the other 157 stalled for
  0.4 % of their watch time.
  By origin: `pump_behind` 69 %, `swarm` 26 %, `evicted` 2.8 %, `no_pump`
  2.3 %; by role, second readers 6.6 %.
- **Verdicts.** Not worth building: "Where it hurts" 4 and 5, "A second
  reader" 3 and 5, and the rest of step 3 in "Ideas from upstream v1.11.16 to
  v1.13.1". Deferred: "A second reader" 4. Each step above says why. No
  handle was swept by the idle collector in the week, so the swept-handle
  case needs no fix. Durable records 21 is not a question of data; the owner
  dropped it the same day, since no caller sends the add a URL to fetch.
- **What no step covers.** Plays the swarm cannot keep up with. The peer
  verdicts so far (124 stalls) mostly found several willing peers and slots
  free, which points at per-peer throughput or request depth rather than
  refusals, but most of the bad plays predate them. Next, a measurement
  only: a week of `[Play]` lines from v2026.12.0, peer verdicts of the
  `pump_behind` stalls alone. Designed, not run.
- **Re-download volume.** The engine fetched 168 GB again in seven days, for
  pieces it had completed and evicted. It rarely costs a stall, so it matters
  only where download volume counts, as on a private tracker's downloaded total.
  Not measured further.

## Beyond the read path (after v2026.12.2)

From the owner's question of 2026-12-04: what would make Flodni better
besides fewer stalls. The value check above found little left to gain in the
read path: outside four abandoned plays 0.4 % of watch time stalled, and
those four had a swarm too slow for the file, which no change to reading
repairs. These steps aim at knowing sooner, downloading less and maintaining
less. Every step is designed, not built, and each measures before it changes
anything. In order:

1. **A report that can be run again.** [PLANNED] The value check was a
   one-off: a script outside this repository read a week of `[Play]` and
   `[Session]` lines and seven days of metrics. Make it a tracked tool that
   reads a log file and prints the same table: plays, watch hours, stalls per
   watch hour by origin and role, the share the worst plays hold, and, from a
   Prometheus address given on the command line, the bytes fetched again and
   the bytes readers without a confirmed play took. It reads only: no route
   and no change to the daemon. Its first run is the measurement the value
   check left designed, the peer verdicts of the `pump_behind` stalls alone.
   A dashboard and alerts on the same series belong to a deployment, not to
   this repository.
2. **The rate a warm fill reached, on the record.** [PLANNED] Four plays held
   59 % of a week's stalls, and nothing said before the viewer pressed play
   that their swarm was too slow. Flodni knows no duration, so it cannot
   judge a bitrate; a tool outside that knows the runtime can, given a rate.
   The warmer records every attempt
   [per file](reference/readability.md#per-file-records-experimental) but
   not how fast it went. Add what the fill measured: its bytes, its seconds
   and the peers connected when it ended. Measure first, from one week: did
   the files of the worst plays fill more slowly than the rest? If the rate
   at add does not tell the bad plays apart, the step ends there and says so.
   Flodni gives no verdict (the ADR of "Readability evidence", step 1): the
   rate is a fact about one fill, not about the swarm now.
3. **Download volume on a private tracker.** [PLANNED] In seven days the
   engine fetched 168 GB again for pieces it had completed and evicted, and
   readers without a confirmed play read 75 GB past the windows (bytes read,
   not bytes downloaded). An idle torrent is closed, so it uploads nothing
   back. This counts only where a tracker counts the downloaded total, which
   is the owner's call per deployment. Phase a, no code: turn
   `refuse_unconfirmed_reads` on for a week on one deployment (built and
   tested end to end, off by default) and compare both counters and the
   stalls with the week before, using step 1's report. A refused scan ends
   with EIO at the margin, so what the media server's analysis loses is part
   of the result. Phase b, only if the refetch stays large: a design for
   keeping completed pieces longer than the engine's cache does, with its
   disk cost, before any code. Neither phase gives a torrent a tracker or a
   peer source it would not have had (hard rule 3).
4. **Warm the next episode against real plays.** [PLANNED]
   `warm_next_episode` is built, off by default and has not run against real
   plays. Turn it on for a week on one deployment (it needs `warm_on_add` and
   `warmup_dir`) and read `flodni_warm_next_episode_total` and step 1's
   report: how many next episodes were filled, how many of those were then
   played, and how their first byte compares. It downloads the windows of
   episodes nobody goes on to watch, which pulls against step 3; the week's
   numbers decide whether it stays on. No code unless the run finds a defect.
5. **Less to maintain.** (a) [PLANNED] Three parts of
   `GET /api/torrents/health` are still marked experimental: `files`, `swarm`
   and the part of `scrape` outside its stable fields. For each, name its
   consumer and make it part of the contract, or remove it; a removal goes on
   the release's `Breaking:` line. (b) [IMPLEMENTED] The [README](../README.md)
   introduces Flodni and links to setup and the
   [documentation index](README.md). The reference sections moved to guides
   under `docs/` with their technical content preserved.
6. **Left over from v2026.12.2.** [PLANNED] Two small things.
   - A pump with no live handle. A Release that lands just after a pump
     registers, during a confirmed playback, skips the grace timer (V306).
     The pump then parks at its lead limit and holds a slot until a stop
     webhook, the idle timeout or the 15 minute sweep ends it.
     `TestAReleaseRacingPumpCreationLeavesNoCountAndNoPump` fails on it about
     1 to 5 times in 100 under the race detector. Decide whether such a pump
     ends sooner; either way the test stops depending on the race.
   - Hard rule 3 in `CLAUDE.md` and `AGENTS.md` names DHT, PEX and public
     trackers. Since step 5 of "Upstream v1.14.5 and dev" the guard also
     covers holepunch. The wording is the owner's.

## Embedded subtitle presentation

**[FINISHED]** `hide_embedded_subtitles` is off by default and applies after
a restart. Torrent-backed Matroska files in the mount present embedded
subtitle tracks as opaque metadata, with the original file length, media
blocks and offsets. The first read identifies the container and prepares
the view before FUSE returns bytes. Flodni uses the Matroska seek index
where possible and extends layout discovery for recordings that need a
walk of the EBML element headers. That walk can fetch much of a torrent
before playback and can be interrupted. Plex can re-analyze existing items
whose parts all resolve to Flodni stubs and restore its stream list after
rollback. The [operator guide](playback/subtitles.md#hide-embedded-subtitles)
covers metadata limits, Plex path and credential requirements, and progress
reporting.

1. **Indirect SeekHead compatibility.** [FINISHED] Recognize a single
   leading pointer to a small terminal index in a known-size Segment when
   it covers the observed prefix and indexes a contiguous metadata suffix.
   Plan from the observed early Tracks. This relies on index completeness
   for Tracks copies in the skipped range. Ambiguous layouts use the
   structural walk, and transient source errors remain retryable.
2. **Bounded reusable preparation.** [FINISHED] Share one preparation per
   resolved torrent file. Later reads can resume work interrupted by
   cancellation or a temporary source failure. Keep at most eight idle
   preparations for five minutes. Only an active reader drives metadata
   fetches, using its own deadline and reader budget. Reusable scans
   verify metadata against completed RAM pieces even with persistence
   disabled. A cold first open can take longer or need peers on a miss.
3. **Persistent projection cache.** [FINISHED] With `persist_subtitle_plans`
   enabled, store completed plans in a private, size-limited cache under
   `warmup_dir`. Keys identify the torrent hash, file index and size.
   A miss, incompatible version or invalid entry uses normal preparation.
4. **MP4 timed text.** [FINISHED] Hide eligible `sbtl`/`tx3g` MOV_TEXT
   tracks in conventional self-contained, nonfragmented MP4 by overlaying
   the four-byte `trak` type with `free`. Preserve file length and offsets.
   Unsupported layouts pass through unchanged. Version-two cache records
   carry MP4 edits. Recheck old no-op records on access and retain valid
   version-one Matroska edits. Run Plex's per-item **Analyze** for affected
   MP4 items after deployment and restart.

[ADR 0010](architecture/decisions/0010-reuse-subtitle-preparation.md) records
the lifetime of resumable work and the persistent cache boundary.

## Done

- 2026-11-11, trim step 1: telemetry, the update check, the MCP server and
  the pprof endpoints are removed.
- 2026-11-11, trim step 2: the dashboard, its collector and LAN discovery,
  and the macOS toolbar app are removed. Done before the dead-code step
  because the collector read NAT-PMP and blocklist state.
- 2026-11-11, trim step 3: NAT-PMP and `iptables` in the image, the IP
  blocklist, index seeding, the Samba watchdog, the never-filled preload
  cache, `syncer/statestore`, `EngineScripts` and seven unread
  configuration keys are removed.
- 2026-11-11, trim step 4: the Windows installer, `install.sh` and the
  systemd unit are removed; the container image is the only install.
- 2026-11-11, trim step 5: `make e2e` and the CI image job seed a private
  torrent locally and read it back through FUSE in two configurations.
- 2026-11-11, trim step 6: private torrents get no public trackers from the
  library, GoStorm's retrackers or a stored spec on wake, and the engine
  knows a torrent is private before its DHT announcer can run.
- 2026-11-11, trim step 7: the scheduler, the movie, TV and watchlist
  engines, the TMDB, Torrentio and Rotten Tomatoes clients, the sync caches,
  their control panel cards and `Config.LogDir` are removed. The Prowlarr
  client and `prowlarr` config key stay for `cmd/musicimport` until step 8;
  the control panel no longer exposes them. The GoStorm client moved into
  `internal/library`.
- 2026-11-11, trim step 8: music and audiobooks (import, cue splitting,
  audio library API, projections and their FUSE paths), the Prowlarr client
  and the music-only configuration are removed. Existing `music/` and
  `audiobooks/` folders stay on disk; the mount lists them as directories
  without their audio files. Trim to the streaming core is complete.
- 2026-11-11, own identity step 1: the module, binary, image paths and
  environment variables are named Flodni; old names still work.
- 2026-11-11, own identity step 2: a release that replaces existing stubs
  must deliver data first; if it does not, the existing files stay.
- 2026-11-11, own identity step 3: stub and config writes are atomic, and
  the control server has read, write and idle timeouts.
- 2026-11-11, maintainability step 1: the vendored engine's `go.mod` is
  aligned with patched versions (gRPC, OpenTelemetry, x/crypto, websocket),
  its private-torrent tests run in `make go-test` and CI, and the Dependabot
  backlog is merged or superseded.
- 2026-11-11, maintainability step 2: the end-to-end test files a second
  release over a TV episode and a third that never delivers, checking that
  the first replaces and the second is refused.
- 2026-11-11, maintainability step 3a: `main.go` is split into nine files
  by concern (FUSE nodes, handle, pump, read-ahead cache, playback, webhook,
  profiling, inode map, wiring); a line-multiset check proves no code
  changed.
- 2026-11-11, maintainability step 3b: the read-ahead cache is
  `internal/readahead` with unit tests, and the control routes have their own
  mux; `/debug/vars` is no longer served.
- 2026-11-11, maintainability step 4a: 43 unchecked errors that could hide
  failures now return or log; the rest are marked intentional, and errcheck
  gates new ones in `make go-check` and CI.
- 2026-11-11, maintainability step 4b: `GET /api/sessions` lists open
  sessions and the last 200 closed ones, each with bytes served, time to first
  byte and an outcome (`served`, `probe`, `dead_swarm`, `unserved`).
- 2026-11-11, hardening step 1: opt-in bearer-token auth on the control API;
  the panel asks for the token, webhooks may pass it in the URL.
- 2026-11-11, hardening step 2: table tests pin the pump and handle decision
  helpers, and unit tests cover the read path's cache hit, short-read repair
  and release; handle.go and pump.go coverage went from 0.6% to 32.0%.
- 2026-11-11, hardening step 3: the library writes stubs under the path the
  mount serves; a different path in config.json is logged and overridden.
- 2026-11-11, hardening step 4: GoStorm's server on 8090 has read-header and
  idle timeouts and honours the same opt-in token (except `/echo`).
- 2026-11-11, reliability step 1: `GET /api/health` reports the mount, engine
  and state database, and the image's health check runs `flodni healthcheck`
  against it.
- 2026-11-11, reliability step 2: shutdown saves state, then unmounts with a
  lazy detach after 5 s and exits by 8 s at the latest, inside Docker's
  default 10 s grace period.
- 2026-11-11, reliability step 3: the engine's upload side waited on a request
  it could not yet allocate buffer for while granted requests went unread, so a
  seeder at the default 1 MiB per-peer allowance sent nothing until the
  leecher's ~35 s timeout; it now skips ungranted requests and restarts on a
  release; the end-to-end test gains a slow-seeder variant.
- 2026-11-11, reliability step 4: characterization tests pin stub naming,
  stub contents, movie, episode and season-pack filing, replacement and
  removal; internal/library coverage went from 48.1% to 68.9%.
- 2026-11-11, reliability step 5: the read path reaches the engine through an
  interface, and tests with a fake engine cover fetch, singleflight, prefetch
  and the pump; handle.go and pump.go coverage went from 32% to 80%.
- 2026-11-12, readability evidence step 1: ADR 0002 records that Flodni
  fills and protects its cache and records readability while the choice of
  release stays outside; what is not built yet is labelled designed.
- 2026-11-12, readability evidence step 2: `GET /api/torrents/health` serves
  the readability record (state database schema 12): consecutive failures,
  first and last failure, reason and source of the last failure and the
  close time of the last swarm-served read. A success keeps the row and
  resets the count. Rows of torrents that left the library are pruned at
  startup after a complete library scan. See the
  [readability fields](reference/readability.md).
- 2026-11-12, readability evidence step 3: Flodni logs one JSON line per
  closed session with bytes by serving path and whether the swarm served a
  read (`swarm_served`), plus the file index and failure reason; the same
  fields join `/api/sessions`. The bytes are split by the path that
  answered, not into swarm and cache. See the
  [session log](operations/logging.md#session-log).
- 2026-11-12, readability evidence step 4: `GET /metrics/prometheus` serves
  the time-to-first-byte and read histograms, read counts and bytes by
  serving path, session outcomes, dead-swarm verdicts, warmup cache size,
  evictions and drops, behind the control token. See the
  [metrics reference](operations/metrics.md).
- 2026-11-12, readiness step 1, phase a: the cache keeps per file the time of
  the last play a media server webhook confirmed and whether the quota
  evicted it (state database schema 13). Eviction takes head and tail
  together, files never played first, then played files, oldest first; a
  play protects for `played_protection_days` (default 90) from the last play.
  Each eviction logs one `[WarmupEvict]` line, and
  `flodni_playback_starts_total` and `flodni_warmup_cold_reopen_total`
  report plays and plays that opened on an evicted file. The per-file listing
  and its gauges (phase b), warm on add and catch-up are not built.
- 2026-11-12, readiness step 1, phase b: the cache keeps an internal
  in-memory list of which files have their head and tail windows on disk (not
  served), and a tail of a file shorter than the tail window can now complete.
  `flodni_warmup_files{window}` counts warm heads and fully covered tails, and
  `flodni_readability_torrents{state}` counts library torrents that read, that
  failed and that were never read, refreshed every 60 s. A head recreated at
  offset 0 over a stale size entry no longer leaves a hole. Warm on add and
  catch-up are not built.
- 2026-11-12, readiness step 2, phase a: the per-file warm record. The engine
  stamps each piece with the time it completed (RAM storage, so a stamp is a
  swarm delivery), and a read through the mount that leaves a file's head
  and tail windows complete records the file in the state database (schema
  14) as `warmed` with the delivery time, or `cached` when no stamp exists.
  `GET /api/torrents/health` serves the records as an experimental `files`
  array, and `flodni_warm_fills_total{trigger="mount"}` counts them. Nothing
  fills windows on its own yet: the warmer, its `warm_on_add` setting and its
  outcomes are not built.
- 2026-11-12, readiness step 2, PR 3b: the warmer. With `warm_on_add` (off by
  default, needs `warmup_dir`) a library add that wrote stubs queues each new
  file; two workers fill its head and tail windows in the background, pause
  while a playback is open, wake a closed torrent only if the engine still
  stores it, evict only never-played files and only with evidence of plays, and
  record each outcome per file (`present`, `failed`, `dropped_quota`,
  `dropped_no_evidence`, `evicted`, `lost`, `write_failed`; `warmed` also stamps
  `last_swarm_read_at`). Cache-side failures retry in memory at 10 minutes, 1
  hour and 6 hours. New series: `flodni_warm_fills_total{trigger="add"}`,
  `flodni_warm_fill_bytes_total`, `flodni_warm_cache_failures_total`,
  `flodni_warm_queue_files`, `flodni_warm_paused`. Tested against fakes; the
  end-to-end test (PR 4) is not written, so step 2 is not finished.
- 2026-11-13, readiness step 2, PR 4: the end-to-end variant `warm-on-add`
  runs the warmer against the real engine and the real FUSE mount (a 16 MiB
  head window and an 8 MiB tail window). Before any mount read the warm fill
  is counted as `warmed` and `flodni_read_bytes_total` is 0; after the seeder
  is killed an 8 MiB head read and a 4 MiB tail read match the seeder's
  sha256 and are served from `warmup_head` and `warmup_tail` only. Quota
  pressure, the pause and the wake of a closed torrent, and removal while
  queued stay on unit tests. Step 2 is finished.
- 2026-11-13, readiness step 3, PR A: the seams of catch-up in the warmer, with
  no caller: a room-only fill that asks the cache for room before anything is
  fetched, a per-file trigger so a catch-up file never evicts, the feeder that
  hands one title at a time to an idle warmer, and a refusal the feeder can tell
  from a busy engine.
- 2026-11-13, readiness step 3, PR B: catch-up is wired. With `warm_on_add`,
  `warmup_dir` and the state database in place, a pass one pace interval after
  start and every 6 hours lists the stubs and feeds the files that are not warm
  on disk, not evicted and not failing, newest first, at `warm_catchup_per_hour`
  (default 20, 0 off, read on each feed). It never evicts and ends the pass at
  a full cache; a failed file waits 20 hours and is given up after 4 failed
  attempts, computed from the record with no new state. New series:
  `flodni_warm_fills_total{trigger="catchup"}`,
  `flodni_warm_fill_bytes_total{trigger="catchup"}` and
  `flodni_warm_catchup_files{state}`. Tested against fakes; the end-to-end
  variant (PR C) is not written, so step 3 is not finished.
- 2026-11-13, readiness step 3, PR C: the end-to-end variant `catch-up` runs
  catch-up against the real engine across daemon restarts. With `warm_on_add`
  off nothing is logged and every series is 0. After `config.json` is
  rewritten and the daemon restarted, the first pass warms the title: one
  `trigger="catchup"` fill, every `trigger="add"` outcome 0, bytes above 0,
  `flodni_read_bytes_total` 0, one `[Warm]` line and a `warmed`, `cached` row.
  A second restart finds `pending` 0, feeds nothing and leaves the row alone;
  with the seeder killed, the windows read back from the SSD match the
  seeder's sha256. The quota stop, the eviction exclusion, the stale-mark
  overwrite and the 20-hour rule stay on unit tests. Step 3 is finished.
- 2026-11-12, readiness step 4, phase a: Flodni counts bytes past the head and
  tail windows that the engine or the read-ahead cache serve to a session with
  no confirmed playback, logs each session once at the margin
  (`unconfirmed_read_margin_mb`, default 64) and exports
  `flodni_unconfirmed_read_bytes_total`,
  `flodni_unconfirmed_read_sessions_total` and
  `flodni_playback_webhooks_received_total`. Counting only; refusal (phase b)
  is designed, not built.
- 2026-11-12, reliability step 6, part one: the 34 s stall after a tail probe
  is fixed in the cache. `torrstor` raised piece priorities but never dropped
  them on completion, so stale complete pieces used the engine's storage cap
  and the wanted piece was never requested; `MarkComplete` now drops the
  priority. 0 of 38 e2e runs stalled at 34 s, against 15 of 17 before. A 58 s
  peer-drop stall remains open.
- 2026-11-12, reliability step 6, part two: the 58 s stall is fixed in the
  cache. When the last piece completed, the capped cache briefly held every
  piece (it evicted at most once a second), so the engine advertised every
  piece and the seeder closed the connection as mutually complete; with
  that seeder the only peer and tracker, the reader waited for the next
  announce, a minute later. `MarkComplete` now evicts down to capacity
  before the engine records the piece. 0 of 40 `default` runs stalled,
  against 4 of 24 before.
- 2026-11-13, readiness step 4, entry condition for phase b: the end-to-end
  variant `late-confirm` (`make e2e`) holds a full read of the fixture half
  way once it has crossed an 8 MiB margin, posts a play webhook for the file
  in the middle of the read, and lets the read finish. The sha256 matches,
  `flodni_playback_webhooks_received_total{matched="true"}` counts the
  webhook, and when the session closes
  `flodni_unconfirmed_read_sessions_total{outcome="confirmed_late"}` counts
  it, with the `confirmed_late` `[ReaderBudget]` line. Test only; phase b is
  designed, not built.
- 2026-11-13, reliability step 7: Flodni says when no play webhook arrives. The
  state database (schema 15, `daemon_marks`) keeps the last matched webhook, the
  last unmatched webhook and the last unconfirmed reader session, written at
  most hourly. At start a `[Webhook]` line states the last matched webhook,
  whether played-file protection has a recorded play and whether the reader
  budget refusal is on. When a reader session closed unconfirmed within
  `playback_webhook_warn_days` (default 7, 0 = off) and no play webhook matched
  in that time, a `WARNING: [Webhook]` line (marked as possibly false when
  every caller was a known hasher or analysis tool), `warnings` in
  `/api/health` (never changes the status or the HTTP code) and
  `flodni_warning{name="no_play_webhook"}` report it. See the
  [Play webhook guide](playback/plex.md#play-webhook). The keep-alive remains
  designed, not built.
- 2026-11-13, reliability step 8, phase a: `flodni_torrent_idle_closes_total`,
  `flodni_torrent_reopens_total` and `flodni_read_stalls_total`, each split
  by `confirmed`, and `reopens`, `stalls`, `max_stall_ms` and `confirmed` on
  the session record. No behaviour change. Phase b (the hold) stays designed,
  not built, so the step is not finished. Its entry condition is met: the new
  keep-alive end-to-end variant asserts the known leak, a confirmed idle
  close after a webhook that arrived while the torrent was closed
  (`idle_closes{confirmed="true"}` at least 1). Phase b flips that
  assertion to 0.
- 2026-11-13, bug fix: a new open of a file no longer waits for a slow read
  of that file. The mount returned open flags 0, so the kernel dropped the
  file's cached pages at every open and waited for each page a read in flight
  held (a 15 s budget hold, a 30 s slot wait, fetch retries). Open now returns
  `FOPEN_KEEP_CACHE` when another handle of the path is live; the first open
  still drops the cache. Unit tests pin the flag; the real-kernel check is the
  `budget-refusal` variant (item 9: opens and reads under 1 s during a hold).
- 2026-11-13, readiness step 4: the opt-in refusal is tested end to end. The
  variant `budget-refusal` (`make e2e`) cuts a scan with EIO at the windows plus
  the margin after a 15 s hold, with no failed read and no dead-swarm verdict,
  asks the seeder for nothing more, lifts the hold with a late play, gives the
  next reader a fresh margin after a stop, and keeps other opens and reads of
  the file under 1 s while a reader is held. The test found that a held read
  froze every new open of the file; #133 fixed it. The pump park rests on
  fake-engine tests only.
- 2026-11-13, readiness step 5: CI runs each end-to-end variant on its own
  runner (a matrix after the image job, which hands over both images as an
  artifact), and one job named `End-to-end` fails if any variant failed; it is
  the check to require.
- 2026-11-13, before a deployment relies on it, step 4: the tail window's start
  is rounded down to a 4 KiB boundary, so a read of exactly the last N MiB of
  a file that is not page-aligned stays inside the window. Existing tail covers
  keep loading. The `warm-on-add` end-to-end variant is back to a 4 MiB tail
  window with the same assertion: 0 bytes through `fetch_block` for the 4 MiB
  tail read.
- 2026-11-13, before a deployment relies on it, step 7: removal by hash
  (`POST /api/library/remove`), the already-present check of an add and the
  reference check before a torrent is dropped match the full 40-hex hash in each
  stub's own link, not the eight digits in its name. Legacy stubs tagged with
  the first or the last eight are found in either folder, and a stub of another
  torrent that shares the digits is left alone. The walk reads every stub under
  the folder (a few hundred bytes each); a stub with no readable hash is skipped
  and logged once per walk.
- 2026-11-13, before a deployment, step 8: `warm_catchup_scope` (`"all"` by
  default, `"retries"`) limits catch-up to the files warm on add attempted and
  did not finish, so a deployment with warm on add and no backlog walk retries
  its own failures, drops and restarts at a low pace. New: the queued time
  (`file_state.queued_at`, schema 16, additive), the state `out_of_scope` of
  `flodni_warm_catchup_files`, `flodni_warm_catchup_scope{scope}`, and
  `scope` on the `[WarmCatchup]` lines. Tested against fakes and the migration;
  the end-to-end variant `catch-up` runs scope `"all"`.
- 2026-11-13, before a deployment relies on it, step 2: a cache disk that
  vanishes at runtime means no cache, and one absent at start gets a cache on
  the filesystem underneath with at most a WARNING (the deployment keeps it
  off that, see [Cache disk](playback/warmup.md#cache-disk)). The cache
  directory is created at start only, a failed
  unlink is not an eviction, an unreadable directory keeps the old total, a
  read-only directory serves reads, and a start warns when the cache did not
  initialise or `warmup_dir` is not a separate mount. A missing
  `.dense-migrated` checks each head for holes (`SEEK_DATA`/`SEEK_HOLE`) and
  drops only those; the startup inode prune needs a whole walk.
- 2026-11-13, CI speed-up: the image job is split. `Image build` builds and
  saves both images and the end-to-end matrix starts from it; the required
  check `Image (build, smoke test, scan)` runs the smoke test and the scan
  beside the matrix and fails if the build failed. The late-confirm and
  budget-refusal variants shorten the session idle close and cleanup tick with
  test-only environment variables.
- 2026-11-13, before a deployment relies on it, step 6: `POST /api/warmup/evict`
  with `{"target_gb": N}` (or `target_bytes`) evicts the cache down to that size
  now, by the quota's own victim order and with its log lines (trigger
  `request`), counters and eviction marks. Behind `api_token` like every route
  but `/control` and `/api/health`. It deletes cache files and nothing else.
  Tested in the cache and the handler; not run in the end-to-end test.
- 2026-11-13, before a deployment relies on it, step 1: one wake path
  (`torr.LoadStored`) that refuses a hash the engine does not store, unlink
  through the mount following the library's reference check, and a load, a
  save and a removal serialised in the engine. The end-to-end variant
  `removal` removes three titles back to back while a fourth is read, and the
  removed ones stay removed.
- 2026-11-13, before a deployment relies on it, step 3: an open no longer
  serves another file's head for a stale stub index when the torrent is in
  the engine, and the warmer refuses a size mismatch. New:
  `flodni_stub_index_mismatch_total` and the warm outcome `index_mismatch`.
  Tested against fakes; a torrent with no saved file list and a stale stub that
  collides with a sibling's warm head is still open; the audit of Ideas round,
  step 8 lists such stubs.
- 2026-11-13, reliability step 8, phase b: the keep-alive. While a file has a
  webhook-confirmed playback its torrent is not closed for idleness. The
  engine's wrapper asks an injected predicate (`torr.HoldExpiry`) before it
  closes an idle torrent; the answer derives from the playback state, so a
  reopened torrent is held again. A stop webhook releases it at once; the
  ceiling is `playback_keepalive_minutes` (default 15, 0 turns the keep-alive
  off) after the last read or play or resume webhook, and a pause does not
  extend it. `playback_keepalive_max_torrents` (default 4, minimum 1) caps the
  held torrents. `flodni_keepalive_releases_total{reason}`,
  `flodni_keepalive_evicted_total` and `flodni_keepalive_held_torrents`; the
  `[Webhook]` startup line states the settings. The end-to-end `keep-alive`
  variant flips the leak assertion: no idle close over two idle windows after
  the webhook, then a stop webhook releases the torrent and it closes. The
  engine's `IsPriority` mark no longer holds the idle timeout; it still
  drives aggressive download mode. Step 8 is finished.
- 2026-11-14, Jellyfin support removed: Plex is the only media server; a config
  naming jellyfin logs a WARNING and runs as Plex.
- 2026-11-14, repository layout: the daemon moved from the root to
  internal/daemon, with cmd/flodni as the entry point; no behaviour change.
- 2026-11-14, before a deployment, step 9: `plex_path_map`, an opt-in map from
  media server library prefixes to container paths. A play or stop webhook
  whose file name matches no registered file is resolved through the library
  symlink (one `lstat` and `readlink`) and matched by the target's base name,
  and a play marks that file played. Off while the map is empty. New metric:
  `flodni_playback_webhook_match_rule_total{rule}`. Tested against symlinks in
  a temporary folder, not against a media server.
- 2026-11-14, ideas round, step 7 (#165): a threat model for the control API,
  the GoStorm port, the FUSE mount and the play webhook, and a CodeQL workflow
  with a manual cgo build step; stale comments and settings hints corrected.
- 2026-11-14, ideas round, step 5 (#166): `/metrics/prometheus` gains the
  engine short-read counters, open sessions and Go runtime and process
  gauges; the default end-to-end variant runs `promtool check metrics`.
- 2026-11-14, ideas round, step 2 (#167): the periodic inode prune has the
  start-up prune's "the walk was whole" guard, and a stub whose size is out of
  range is counted apart and no longer blocks the prunes.
- 2026-11-14, ideas round, step 9 (#168): once one file of a pack gave up,
  catch-up reports the pack's other files as `gave_up` until a swarm delivery.
- 2026-11-14, ideas round, step 1 (#169): a panel save keeps `config.json`'s
  mode, and a new file is created with 0600.
- 2026-11-14, ideas round, step 3 (#170): shutdown closes open sessions first,
  so a stop within two minutes of a session keeps its verdict and `[Session]`
  line.
- 2026-11-14, ideas round, step 6 (#171, #184): the warmup hook test waits for
  the write worker; the daemon test exposed a race in the warmup read path (a
  negative-cache entry hid a head created during the miss for up to 10 s),
  fixed there, and cache paths stay inside the cache directory.
- 2026-11-14, ideas round, step 8 (#172): `GET /api/library/audit` compares
  every stub's index and size with the engine's stored file list and reports
  the mismatches; it wakes nothing and writes nothing.
- 2026-11-14, ideas round, step 10 (#173): the end-to-end variant
  `warm-lifecycle` covers pause, wake of a closed private torrent and removal
  while queued, with a canary tracker that only a public torrent may reach.
- 2026-11-14, ideas round, step 4 (#174): the warmup cache's drift sources are
  closed (eviction total, `dropResidue`, corrupt-cache removal, a leaked
  descriptor), and the quota counts allocated blocks with a per-path ledger
  instead of apparent size.
- 2026-11-14, ideas round, step 17 (#175): an opt-in AppArmor profile and
  `docs/deploy/least-privilege.md` for a narrower FUSE container; designed, not
  verified on a host.
- 2026-11-14, ideas round, step 11 (#176): a metainfo that never arrives is
  recorded as `metainfo_timeout`, once per 10-minute occasion per torrent.
- 2026-11-14, ideas round, step 16 (#177): `/api/torrents/health` gains an
  experimental `swarm` object (peers, seeders, last piece, rate) for awake
  torrents, and `flodni_swarm_awake_torrents`.
- 2026-11-14, ideas round, step 13 (#178): a replaced or deleted stub's open
  session is closed before its row is cleared, and the start-up prune needs
  stubs in both `movies` and `tv`.
- 2026-11-14, ideas round, step 15 (#179): the check before a replacement reads
  a bounded sample of up to 3 files of the release, concurrently.
- 2026-11-14, ideas round, step 12 (#180): the first read after a session
  closed opens a new session linked by `resumed_from`, so a paused playback is
  no longer cut short.
- 2026-11-14, ideas round, step 19, design (#181): ADR 3 proposes the explicit
  file-lifecycle API.
- 2026-11-14, ideas round, step 18 (#182): catch-up warms an evicted file again
  when a play was confirmed inside the protection window, never evicting
  another file to make room.
- 2026-11-14, ideas round, step 14 (#183): specials are filed as season 0,
  lone samples are dropped, title years stay intact and accented letters fold
  in episode keys. Only new adds change.
- 2026-11-14, ideas round, step 20, part a (#185): a machine-readable startup
  report, logged as `[Startup] report` and served at `GET /api/startup`, with
  the startup log lines pinned by a test.
- 2026-11-14, ideas round, step 26 (#186): a periodic and on-demand tracker
  scrape of each stored torrent, reported per torrent in
  `/api/torrents/health`. Experimental.
- 2026-11-14, ideas round, steps 22 and 23 (#187): opt-in read-recency
  eviction (`warmup_eviction_order: "read"`) and next-episode warming
  (`warm_next_episode`), both off by default.
- 2026-11-14, CI (#188): the image build shares one build stage and caches Go
  modules, so the seeder build no longer recompiles the daemon.
- 2026-11-14, ideas round, step 19 (#189): ADR 3 is built. `add` takes
  `replace` and `dry_run`, `GET /api/library/file` projects a file's state and
  `POST /api/library/confirm` records a manual play (fail closed without an
  enforced token).
- 2026-11-14, ideas round, steps 24 and 25 (#190): opt-in reader-budget
  follow-ups (fill attribution, separate floors, a read-ahead clamp) and a
  private torrent's redial of its last tracker peer, both off by default, and a
  change-only wake of idle peers, which is always on. The wake cost on a large
  public swarm is not measured.
- 2026-11-15, durable records steps 1 to 17: a durable engine database whose
  failed commits reach the caller; `wipe` removed; an Origin check, an optional
  Host allowlist and `Sec-Fetch-Site` on an open port, with `/shutdown`, the
  play webhook and adds by `GET /stream` closed; no tracker passkeys in stubs or
  logs, and the media server token kept out of the API; a stored private
  torrent's own trackers win over an add's (hard rule 3), with an offline audit
  and remove for foreign trackers already stored; engine-not-ready kept apart
  from not stored; a fail-closed drop check; linked and orphan reporting; one
  fuzzy matcher; eviction to a low-water mark; and enforced `App` test isolation
  (#202 to #216).
- 2026-11-23, second reader steps 1 and 2 and upstream steps 1 and 5 (#287 to
  #290): stalls labelled by reader role, a promotion-reason log line, a
  confirmed watch-time counter, an inode map that survives a failed load, and
  no engine error text read as file data.
- 2026-11-23, durable records step 22 and the open-handle part of upstream
  step 3 (#293 to #295, released in v2026.11.5): a 32 MiB upload body cap, a
  400 for an upload with no usable torrent, quota eviction that skips open
  files, and a warm read racing a close served as a cache miss.
- 2026-12-12, [ADR 8](architecture/decisions/0008-catch-up-eviction.md):
  catch-up can opt in to evicting cached windows of files without a recorded
  play. Free-space-only catch-up remains the default.
- 2026-12-12, [ADR 9](architecture/decisions/0009-cold-releases.md):
  implemented a persistent per-release cold policy, deferred activation on
  the mount and optional absolute episode numbering. A simulated pack of
  5,228 episodes exercises filing, retry, restart and removal.
