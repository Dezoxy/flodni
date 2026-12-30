# Metrics

[Documentation](../README.md)

`GET /metrics/prometheus` on the control port serves the Prometheus text
format 0.0.4 alongside the JSON endpoint at `/metrics`.
It follows the token rule of the other control routes: open when no token is
set, the bearer header only when one is (no `?token=`). It answers `GET`
only, with 405 and `Allow: GET` otherwise. A scrape reads in-memory counters
and never calls the torrent engine.

```yaml
scrape_configs:
  - job_name: flodni
    metrics_path: /metrics/prometheus
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/flodni-token
    static_configs:
      - targets: ["flodni:9080"]
```

Drop `authorization` when no token is set. The port has no TLS, so keep the
scraper on the same host or Docker network.

| Series | Type | Labels | Meaning |
|---|---|---|---|
| `flodni_build_info` | gauge | `version` | Always 1. |
| `process_start_time_seconds` | gauge | none | Start of the process. |
| `flodni_session_first_byte_seconds` | histogram | none | Open to the first raw byte read, per real playback. |
| `flodni_session_first_deep_read_seconds` | histogram | `confirmed` | Open to the first read at 8 MiB or later or in the tail, per real playback. `confirmed` is read when that read happens, as above. |
| `flodni_session_first_deep_read_blocked_seconds` | histogram | `confirmed` | The sum of the durations of a session's served reads from open up to and including its first deep read: how long the reads kept the player waiting, where the series above is wall time. Overlapping reads each add their own time. |
| `flodni_seek_read_duration_seconds` | histogram | none | Duration of the read that followed a seek. |
| `flodni_read_duration_seconds` | histogram | `source` | Duration of each completed raw read. Its `_count` is the number of raw reads each path answered. |
| `flodni_read_bytes_total` | counter | `source` | Bytes read before subtitle projection. |
| `flodni_virtual_mkv_first_read_seconds` | histogram | `outcome` | First non-empty in-bounds request on each subtitle-view handle, through the final FUSE response. Outcomes: `served`, `canceled`, `raw_timeout`, `raw_error`, `subtitle_timeout`, `subtitle_error`. |
| `flodni_subtitle_prepare_seconds` | histogram | `outcome` | One active parsing attempt, excluding disk plan lookup, waiting on another attempt and time parked between attempts. Outcomes: `ready`, `timeout`, `canceled`, `format_error`, `budget_refused`, `source_error`. |
| `flodni_subtitle_plan_cache_lookups_total` | counter | `layer`, `outcome` | `hit` or `miss` for `memory` or `disk`. Excludes settled handles and disabled disk persistence. |
| `flodni_subtitle_prepare_retries_total` | counter | none | Parsing attempts that resume parked work. |
| `flodni_subtitle_verified_fetch_bytes_total` | counter | none | Bytes returned by the verified metadata reader, including bytes already present in the torrent engine. |
| `flodni_subtitle_plan_cache_write_failures_total` | counter | `reason` | Disk plans not saved due to `queue_full`, `unsupported_plan`, `quota_full` or `io_error`. |
| `flodni_subtitle_plan_cache_bytes` | gauge | none | Accounted plan record allocation across both layouts, including staging. |
| `flodni_subtitle_plan_cache_quota_bytes` | gauge | none | Plan record allocation limit, 256 MiB when enabled. |
| `flodni_subtitle_plan_cache_inventory_ready` | gauge | none | 1 after the disk worker completes its inventory. 0 while pending or after an inventory failure. |
| `flodni_subtitle_plan_cache_records` | gauge | `layout` | Managed files in the `legacy` and `sharded` layouts. These counts describe storage occupancy. A lookup checks record validity. |
| `flodni_subtitle_warm_add_total` | counter | `outcome` | Local plan preparation after warm on add. `ready` counts saved plans and `cached` counts valid records already on disk. A `local_miss` can still succeed on demand. |
| `flodni_subtitle_pass_state` | gauge | `state` | State of the explicit job, including disabled, unavailable, idle and paused. |
| `flodni_subtitle_pass_phase` | gauge | `phase` | Current or last requested phase. |
| `flodni_subtitle_pass_reason` | gauge | `reason` | Reason for a pause or interruption. |
| `flodni_subtitle_pass_cursor` | gauge | none | Contiguous progress through snapshot entries in the current sweep. |
| `flodni_subtitle_pass_sweep` | gauge | none | 0 for the first pass, 1 for the reverse retry. |
| `flodni_subtitle_pass_waiting` | gauge | `reason` | Highest-priority active scheduling wait, with playback first. |
| `flodni_subtitle_pass_waits_total` | counter | `reason` | Scheduling waits started since mounting. Each worker contributes separately. |
| `flodni_subtitle_pass_wait_seconds_total` | counter | `reason` | Sum of completed wait durations in worker-seconds. Overlapping waits each contribute their full duration. |
| `flodni_subtitle_pass_activations_total` | counter | none | Torrent generations activated by the worker. |
| `flodni_subtitle_pass_existing_total` | counter | none | Attempts issuing demand on an existing torrent. |
| `flodni_subtitle_pass_timeouts_total` | counter | none | Attempts that reached their time limit. |
| `flodni_subtitle_pass_source_deferrals_total` | counter | none | Deferrals after empty responses on one source, including retry deferrals. |
| `flodni_subtitle_pass_audit_losses_total` | counter | none | Previously ready identities that failed a later explicit audit, including replacements. |
| `flodni_subtitle_pass_files` | gauge | `kind` | Distinct identities in the selected movie or TV snapshot. A pilot covers only its sample. |
| `flodni_subtitle_pass_checked` | gauge | `kind` | Identities checked during this process for the current snapshot. |
| `flodni_subtitle_pass_ready` | gauge | `kind` | Identities with a validated plan at their latest check in this process. |
| `flodni_subtitle_pass_results` | gauge | `kind`, `outcome` | Recorded preparation outcomes. Survive a restart until the snapshot is replaced. |
| `flodni_subtitle_pass_network_bytes` | gauge | `account` | Per-snapshot payload `limit`, whole pieces `reserved`, shared payload `observed` and conservative amount `spent`. |
| `flodni_subtitle_pass_unknown_measurements` | gauge | none | Granted attempts with an incomplete payload measurement. |
| `flodni_sessions_closed_total` | counter | `outcome` | Closed sessions: `served`, `probe`, `unserved`, `dead_swarm`. |
| `flodni_plays_total` | counter | `stalled` | Confirmed plays that ended, one per `[Play]` line (see [Logging](logging.md#logging)). `stalled` is `true` when the play had at least one stall. Both from 0. |
| `flodni_play_start_seconds` | histogram | none | Open to the first raw byte of the first session of each confirmed play that ended, in seconds. Recorded before subtitle projection. |
| `flodni_play_outcomes_total` | counter | `outcome` | All [confirmed play outcomes](#confirmed-play-outcomes), including zero-byte starts. |
| `flodni_play_failed_reads_total` | counter | none | Failed demand requests in ended confirmed plays, including recovered failures. |
| `flodni_play_first_deep_read_failures_total` | counter | none | Confirmed plays whose first observed deep or tail request failed. |
| `flodni_play_cache_only_failures_total` | counter | none | Failed starts that delivered only RAM or SSD bytes. |
| `flodni_play_time_to_first_swarm_byte_seconds` | histogram | none | First session open to the first positive unchecked engine fetch with active peers. A proxy for swarm delivery. |
| `flodni_dead_swarm_verdicts_total` | counter | `reason`, `source` | Dead-swarm verdicts by failure reason and source (`mount`, `wake` or `probe`). |
| `flodni_swarm_probes_total` | counter | `outcome`, `reason` | Library probes by verdict and reason. No hash or path labels. |
| `flodni_swarm_probe_duration_seconds` | histogram | `outcome` | Time spent checking swarm readability, including the wake. |
| `flodni_warmup_cache_bytes` | gauge | none | Approximate size of the warmup cache; only with the cache enabled. |
| `flodni_warmup_cache_quota_bytes` | gauge | none | Its size limit; only with the cache enabled. |
| `flodni_cache_volume_guard_enabled` | gauge | none | Whether the volume guard is configured. |
| `flodni_cache_volume_available` | gauge | none | 1 when the guard can verify the mount and measure usage. |
| `flodni_cache_volume_limit_bytes` | gauge | none | Combined cache allowance. |
| `flodni_cache_volume_used_bytes` | gauge | none | Allocated space reported by the filesystem. |
| `flodni_cache_volume_reserved_bytes` | gauge | none | General headroom plus active and unsettled reservations. Media also leaves space for plans. |
| `flodni_cache_volume_refusals_total` | counter | none | Allocation requests declined by the guard. |
| `flodni_warmup_evictions_total` | counter | `window` | Files removed by quota eviction, `head` or `tail`. |
| `flodni_warmup_evicted_bytes_total` | counter | `window` | Their allocated size in bytes. |
| `flodni_warm_catchup_evictions_total` | counter | none | Media files that lost cached data to catch-up eviction, counted once per victim even when both windows were removed. |
| `flodni_warm_catchup_evicted_bytes_total` | counter | none | Allocated bytes freed by catch-up eviction. These also count in the per-window totals above. |
| `flodni_warm_fills_total` | counter | `trigger`, `outcome` | Warm fills. `trigger="mount"`: per-file records the mount path wrote, `outcome` `warmed` (the engine holds a swarm delivery stamp) or `cached` (it does not); needs the state database and index mode. `trigger="add"`, `trigger="catchup"`, `trigger="next"` and `trigger="manual"`: warm on add, catch-up, next-episode and single-file retry attempts, `outcome` as in "Warm on add", every value present from 0. |
| `flodni_warm_next_episode_total` | counter | `outcome` | Confirmed episode play outcomes with next-episode warming enabled include `queued`, `no_next`, `same_torrent`, `no_room`, `already_warm`, `in_flight`, `stopped` (before admission) and `error`. All start at zero. See [Warm the next episode](../playback/warmup.md#warm-the-next-episode-built-off-by-default). |
| `flodni_warm_next_episode_withdrawn_total` | counter | none | Accepted next-episode requests withdrawn before first dispatch when the last known source stopped. |
| `flodni_warm_fill_bytes_total` | counter | `trigger`, `window` | Bytes the warmer wrote, `window` `head` or `tail`, also by fills that did not finish. |
| `flodni_warm_cache_failures_total` | counter | `reason` | Warm on add and catch-up attempts that lost a window or could not write it: `lost` or `write_failed`. |
| `flodni_warm_retries_total` | counter | `stage` | Automatic cache-side retries. `scheduled` counts backoff timers, `started` counts worker attempts and `exhausted` counts eligible failures with no remaining delay. |
| `flodni_warm_policy_cold_files` | gauge | none | Distinct filed files with the cold release policy, including those cached by reads. |
| `flodni_warm_policy_skipped_total` | counter | `trigger` | Automatic warming skipped for cold content, by `add`, `catchup`, `next` or `tail`. A file can be skipped on more than one pass. |
| `flodni_warm_queue_files` | gauge | none | Files waiting for warm on add or catch-up. |
| `flodni_warm_paused` | gauge | none | 1 while warm on add and catch-up are paused for a playback. |
| `flodni_warm_catchup_files` | gauge | `state` | Library files catch-up has not warmed, as of the last pass: `pending`, `retry_wait`, `gave_up`, `evicted`, `not_stored`, `out_of_scope`, `left_no_room`; every state present from 0. See ["Warm on add"](../playback/warmup.md#warm-on-add). |
| `flodni_warm_catchup_scope` | gauge | `scope` | The `warm_catchup_scope` the last catch-up pass ran with: 1 for `all` or `retries`, 0 for the other; both 0 before the first pass. |
| `flodni_warmup_files` | gauge | `window` | Media files with a warm window on disk now: `head` counts heads at or above the 1 MiB ready floor, `tail` counts tails fully covered. Only with the cache enabled. |
| `flodni_playback_starts_total` | counter | none | Playbacks the media server webhook confirmed (not playing to playing). |
| `flodni_played_marks_total` | counter | `source` | Plays recorded on a file, the mark that protects it from eviction: `webhook` (a play resolved to one file) or `manual` (`POST /api/library/confirm`). Both present from 0. |
| `flodni_torrent_idle_closes_total` | counter | `confirmed` | Torrents the engine closed because no reader had them for the idle timeout. `confirmed` is `true` when a file of the torrent had a webhook-confirmed playback; the label is refreshed once a second. Both values present from 0. With the keep-alive on, a torrent it holds is not counted; see [Keep-alive](../playback/plex.md#keep-alive). |
| `flodni_torrent_reopens_total` | counter | `confirmed` | Closed torrents a read on an open handle woke again; the wake at open is not counted. `confirmed` as above. |
| `flodni_wake_refused_total` | counter | none | Wakes the engine refused because it keeps no record of the torrent: one per handle at a read, one per open. Not a failed read and not a dead swarm. 0 from start. See ["A stub the engine does not store"](../library/stubs.md#a-stub-the-engine-does-not-store). |
| `flodni_read_stalls_total` | counter | `confirmed`, `cause`, `origin`, `role` | Served reads that took over one second; failed reads are not counted. `confirmed` as above. `cause` is `seek` or `playback`; `origin` is `evicted`, `pump_behind`, `no_pump` or `swarm`; `role` is `primary` (the handle that served the read was its file's primary when the read finished) or `second` (any other handle, a probe read included). All thirty-two combinations present from 0; see ["Stall cause"](#stall-cause) and ["Stall origin"](#stall-origin) below. Independent of sessions. |
| `flodni_read_stall_peers_total` | counter | `confirmed`, `origin`, `verdict`, `slots` | The same stalls as `flodni_read_stalls_total`, labelled by what the engine's connected peers looked like for the first piece of the read; see ["Stall peers"](#stall-peers) below. All eighty combinations present from 0. Observation only. |
| `flodni_read_stall_peer_sum_total` | counter | `confirmed`, `origin`, `kind` | The engine's peer counts for the stalled piece summed over the stalls it could answer for (verdict not `unknown`): `kind` is `connected`, `have`, `willing`, `choking_long` (have it, choking us for 30 s or more) or `delivered` (have it and sent a useful chunk during the window). Divide by `flodni_read_stall_peers_total` with `verdict!="unknown"` for the mean per stall. All forty combinations present from 0. Observation only. |
| `flodni_read_stall_willing_idle_total` | counter | `confirmed`, `origin` | Stalls where at least one willing peer had the piece and none of the peers with it sent a useful chunk during the stall. All eight combinations present from 0. Observation only. |
| `flodni_confirmed_playback_seconds_total` | counter | none | Watch time of torrents with a confirmed playback, in seconds, the denominator for stalls per watch-hour. On a served read of a session at least 1 s after the last one counted it adds the time since that one, at most 30 s per gap (closer reads wait and join the next gap), when the read counts as confirmed by the test that sets `confirmed="true"` on `flodni_read_stalls_total`. The first read of a session adds 0; an unconfirmed read adds nothing but moves the previous-read time. Fractional seconds. 0 from start. |
| `flodni_reannounce_total` | counter | `reason`, `private` | Tracker re-announces actually sent for a torrent with a confirmed playback whose swarm starved; `reason` is `starved`, `private` is `true` for a private torrent (counted only when its tracker's min interval allowed the announce) and `false` for a public one. Both series present from 0. See ["Starved-torrent re-announce"](trackers.md#starved-torrent-re-announce). |
| `flodni_private_torrents_early_announce` | gauge | `state` | Loaded private torrents by whether any of their trackers allows an early (starved) re-announce: `eligible` when a tracker's last successful announce sent a min interval below its interval, `ineligible` when none did, `unknown` before a successful announce. Passive: read from regular announces, no extra tracker request. All three present from 0. See ["Starved-torrent re-announce"](trackers.md#starved-torrent-re-announce). |
| `flodni_keepalive_releases_total` | counter | `reason` | Holds that ended: `stop` (a stop webhook, or the playback state dropped) or `ceiling` (`playback_keepalive_minutes` after the last activity). The torrent then closes at its next idle check. Both values present from 0. See [Keep-alive](../playback/plex.md#keep-alive). |
| `flodni_keepalive_evicted_total` | counter | none | Confirmed torrents that lost their hold to `playback_keepalive_max_torrents`, once per episode. Present from 0. |
| `flodni_keepalive_held_torrents` | gauge | none | Idle torrents the keep-alive is keeping open now (a torrent with a reader is not counted). |
| `flodni_playback_webhooks_received_total` | counter | `matched` | Play and resume webhooks for a movie or an episode; `matched` is `true` when the webhook resolved to one file, else `false`. |
| `flodni_playback_webhook_match_rule_total` | counter | `rule` | The same webhooks by the rule that resolved them: `basename`, `path_map`, `imdb`, `fuzzy`, `linked` or `none`; every value present from 0. See [Play webhook](../playback/plex.md#play-webhook). |
| `flodni_playback_webhook_last_timestamp_seconds` | gauge | `matched` | Unix time of the last play or resume webhook for a movie or an episode, `matched` as above; 0 = none seen. Persisted hourly with the state database. See [Play webhook](../playback/plex.md#play-webhook). |
| `flodni_unconfirmed_read_last_session_timestamp_seconds` | gauge | none | Unix time of the last session that crossed `unconfirmed_read_margin_mb` and closed unconfirmed; 0 = none seen. |
| `flodni_warning` | gauge | `name` | 1 while an advisory warning holds, else 0. `no_play_webhook`: see [Play webhook](../playback/plex.md#play-webhook). Never affects `/api/health` status. |
| `flodni_unconfirmed_read_bytes_total` | counter | none | Bytes past the head and tail windows that readers took from files with no confirmed playback, whichever path served them. Not bytes downloaded. See [Reader budget](../playback/reader-budget.md#reader-budget-counting-always-refusal-opt-in-off-by-default). |
| `flodni_unconfirmed_read_sessions_total` | counter | `outcome` | Sessions that crossed `unconfirmed_read_margin_mb`, each counted once when it closes: `confirmed_late` if a webhook confirmed the file afterwards, else `unconfirmed`. |
| `flodni_unconfirmed_read_refused_reads_total` | counter | none | Reads the reader budget refused with EIO. Moves only with `refuse_unconfirmed_reads` on. See [Reader budget](../playback/reader-budget.md#reader-budget-counting-always-refusal-opt-in-off-by-default). |
| `flodni_unconfirmed_read_holds_total` | counter | `result` | Holds of a refused handle, when they end: `lifted` by a confirmation (or the switch going off), `refused` when the time ran out. Moves only with `refuse_unconfirmed_reads` on. |
| `flodni_unconfirmed_read_confirmed_after_refusal_total` | counter | none | Sessions with a refused read that a webhook then confirmed, once each (plays the budget would have broken). Moves only with `refuse_unconfirmed_reads` on. |
| `flodni_reader_budget_readahead_overshoot_bytes_total` | counter | none | Bytes the engine was asked to fetch as read-ahead past the head window edge, for a read that started inside the window of a file with no confirmed playback. Asked for, not downloaded. Stays 0 with `unconfirmed_readahead_clamp` on. See [Reader budget](../playback/reader-budget.md#reader-budget-counting-always-refusal-opt-in-off-by-default). |
| `flodni_reader_budget_attributed_fill_bytes_total` | counter | none | Bytes the pump and the prefetches filled past the head and tail windows of a file with a session and no confirmed playback. Count toward the margin only with `attribute_fills_to_reader` on. |
| `flodni_warmup_cold_reopen_total` | counter | `previously_played` | Confirmed plays that opened cold on a file quota eviction had removed, `true` or `false` by whether it had been played before. |
| `flodni_warmup_unverified_drops_total` | counter | none | Warmup blocks, head or tail, never written because their pieces did not verify in time. |
| `flodni_warmup_write_queue_drops_total` | counter | none | Head chunks dropped because the warmup write queue was full. |
| `flodni_warmup_repair_unpersisted_total` | counter | `reason` | Occupied blocks left unsaved after verified recovery, once per block by final [reason](#checked-cache-repairs). |
| `flodni_warmup_repair_retry_attempts_total` | counter | none | Second media writes started after a transient zero-byte failure. |
| `flodni_warmup_repair_retries_total` | counter | `outcome` | Checked repair retries saved with proof (`saved`), attempted but still unsaved (`failed`) or declined before the second write (`skipped`). |
| `flodni_readability_torrents` | gauge | `state` | Library torrents by readability: `failed` has a failure streak, `ok` has none and a read served by the swarm, `never_read` is the rest (no record, or a streak reset by a metainfo without a read). Not exported when the state database is off. |
| `flodni_library_torrents_unstored` | gauge | none | Library torrents with no stored engine record, counted once at startup after the library walk. Omitted if the count is inconclusive. See ["A stub the engine does not store"](../library/stubs.md#a-stub-the-engine-does-not-store). |
| `flodni_library_unlinked_stubs` | gauge | none | Stubs no library symlink points at (`linked` is `false` in `GET /api/library/list`), as of the last list of movies and of tv (a client list, the audit and a catch-up pass refresh it). Not exported, rather than 0, while there is no linked set or a kind has not been listed yet. See ["Listing stubs"](../library/stubs.md#listing-stubs). |
| `flodni_stub_index_mismatch_total` | counter | none | Library paths whose stub file index differs from the file an open resolved by size and name, once per path per process. Non-zero means a stale stub. See ["A stub whose file index is stale"](../library/stubs.md#a-stub-whose-file-index-is-stale). |
| `flodni_playing_sessions_without_pump` | gauge | none | Confirmed playbacks with an open primary handle and no read-ahead pump at scrape time. Excludes tails cached through EOF in RAM. Within the last lead only active readers eligible for a [first fill](../playback/read-ahead.md#read-ahead-cache) count. The watchdog tries after 10 s. A sustained positive value can indicate slot pressure. |
| `flodni_pump_watchdog_restarts_total` | counter | none | Pumps the watchdog started for a confirmed playback that had none for 10 s. Includes first fills even if they finish immediately. Excludes attachments and pumps started by a competing read. 0 from start. |
| `flodni_tracker_scrapes_total` | counter | `result` | Experimental. Tracker scrapes per torrent and tracker: `ok` (answered), `error` (the request failed or the answer left the torrent out), `skipped` (no BEP 48 scrape URL or an unsupported scheme). All values present from 0 once the scraper runs. See [Tracker scrape](../reference/readability.md#tracker-scrape-experimental). |
| `flodni_torrents_by_seeders` | gauge | `bucket` | Experimental. Torrents by the seeders of their latest scrape answer: `0`, `1-2`, `3+`. A torrent with an error entry is in none. |
| `flodni_tracker_scrape_evidence_total` | counter | `result` | Experimental. Failure-evidence events by what the opt-in `scrape_on_failure` did: `started` (a one-torrent scrape pass), `rate_limited` (one pass per torrent per hour), `busy` (a pass was running), `disabled` (switch off, scrape not running, or the pass could not start). All values present from 0. See [Tracker scrape](../reference/readability.md#tracker-scrape-experimental). |
| `flodni_tracker_scrape_pass_running` | gauge | none | Experimental. 1 while a scrape pass runs. |
| `flodni_tracker_scrape_last_pass_finished_timestamp_seconds` | gauge | none | Experimental. Unix time the last finished full pass ended; absent before the first. |
| `flodni_piece_failures_total` | counter | none | Storage marked a piece with a resident buffer incomplete. Includes repeats. See [Piece failures](#piece-failures). |
| `flodni_piece_repeat_failures_total` | counter | none | Failures of a piece that already failed in the same open torrent cache. |
| `flodni_piece_failures_after_completion_total` | counter | none | Subset of repeats where the piece passed a check since its previous failure. |
| `flodni_piece_completions_after_failure_total` | counter | none | First successful piece check after one or more failures in the same open cache, with the buffer still present. |
| `flodni_piece_failure_spans_total` | counter | none | File spans mapped from failed pieces, counted once before cleanup. |
| `flodni_piece_failures_unmapped_total` | counter | none | Failure callbacks that found no file spans, for example after the torrent closed. |
| `flodni_piece_fuse_read_overlaps_total` | counter | none | In-flight torrent FUSE requests overlapping a failed file span at first cleanup. |
| `flodni_piece_incomplete_scans_total` | counter | none | First cleanup passes that exceeded the 128-request scan limit. These contribute no overlap count. |
| `flodni_piece_pump_invalidations_total` | counter | none | Invalidation signals sent to active pump reads on the first cleanup pass, including repeats. |
| `flodni_piece_ram_chunks_dropped_total` | counter | none | Read-ahead chunks removed on both cleanup passes, including late fills. |
| `flodni_piece_cache_budget_bytes` | gauge | none | Soft budget for piece buffers across open torrents. Zero by default disables sampling. |
| `flodni_piece_cache_pressure` | gauge | none | 1 when the last sample still met or exceeded the shared budget after trimming, 0 otherwise. |
| `flodni_piece_cache_trimmed_bytes_total` | counter | none | Cumulative spare piece buffer capacity released by the sampler since startup. |
| `flodni_cache_buffer_bytes` | gauge | `holder` | Backing capacity in bytes for complete and incomplete pieces (`piece_complete`, `piece_partial`), their freelist (`piece_free`), resident read-ahead entries (`readahead`), their recycle pool and copies awaiting publication (`readahead_pool`, `readahead_copy`), active read buffers (`demand`, `pump`, `prefetch`) and borrowed warmup write buffers (`warmup_write`). |
| `flodni_engine_cache_accounted_bytes` | gauge | `state` | Bytes written into resident `complete` or `partial` pieces. Overlapping writes may count twice up to the piece extent. |
| `flodni_demand_fetches_in_flight` | gauge | `kind` | Native demand fetches still active. An `ahead` fetch can hold its buffer after the requesting read returns. Cold reads, SSD tail misses and strict block recovery share `direct`. Recovery uses a private block buffer. Other direct and `subtitle` fetches use the caller's destination. |
| `flodni_demand_fetch_attempts_total` | counter | `attempt` | Actual demand calls, including probes. The first call is `initial`. Further calls for the same range are counted as `retry`, including an `ahead` fallback after a failed direct tail fetch. An SSD hit or a cancelled backoff adds none. |
| `flodni_readahead_discarded_fills_total` | counter | `source` | Nonempty `demand`, `pump` or `prefetch` fills rejected for RAM publication. Counts a progressive fill once even if several updates are rejected. Includes short speculative results and excludes later evictions. |
| `flodni_engine_waiters` | gauge | `resource` | Callers queued for a temporary read slot (`data_slot`) or the lifecycle gate (`wake_lifecycle`) for a stored wake or an authorized stream’s final record check. |
| `flodni_engine_waits_total` | counter | `resource`, `result` | Completed contended waits by admission outcome (`acquired`, `cancelled`, `timeout`). Immediate admissions and nonblocking skips add none. |
| `flodni_engine_wait_seconds_total` | counter | `resource`, `result` | Cumulative seconds in completed waits. Timing stops at admission or cancellation, before any subsequent read or wake failure. |
| `flodni_readahead_cache_bytes` | gauge | none | Payload bytes in the read-ahead cache. A scrape can briefly exceed the budget during writes because the cache counts new bytes before eviction. |
| `flodni_readahead_cache_active_bytes` | gauge | none | The part that is not stale. |
| `flodni_readahead_cache_entries` | gauge | none | Entries in the cache. |
| `flodni_readahead_cache_budget_bytes` | gauge | none | The cache's size budget. |
| `flodni_readahead_protected_bytes` | gauge | none | Contiguous unread RAM payload protected across active playback positions. Overlapping ranges count once. |
| `flodni_readahead_additional_bytes` | gauge | none | Remaining RAM payload outside those ranges, including scans and consumed data. |
| `flodni_readahead_playback_positions` | gauge | none | Distinct active playback offsets on cached paths. Several can belong to one file. |
| `flodni_readahead_protected_evictions_total` | counter | none | Budget drops of whole chunks that overlap a protected range. Included in `reason="ahead"`. |
| `flodni_readahead_secondary_fills_total` | counter | none | Complete speculative fills published for secondary playback positions. |
| `flodni_readahead_stops_preserved_total` | counter | none | Stop events that left playback active, including stale stops and stops where another viewer remained. |
| `flodni_rolling_cache_enabled` | gauge | none | 1 when a rolling directory was configured at startup. |
| `flodni_rolling_cache_ready` | gauge | none | 1 when the rolling store is open. Free space and write limits can still prevent writes. |
| `flodni_rolling_cache_writes_blocked` | gauge | none | 1 after a write history failure blocks new saves on an open store. Existing ranges remain readable. |
| `flodni_rolling_cache_limit_bytes` | gauge | none | Shared rolling payload limit, 4 GiB. |
| `flodni_rolling_cache_file_limit_bytes` | gauge | none | Rolling payload limit per active file, 1 GiB. |
| `flodni_rolling_cache_write_limit_bytes_24h` | gauge | none | Payload write allowance over 24 hours, 16 GiB. |
| `flodni_rolling_cache_used_bytes` | gauge | none | Published rolling payload. |
| `flodni_rolling_cache_pending_bytes` | gauge | none | Payload queued for verification or being copied and written. |
| `flodni_rolling_cache_written_bytes_24h` | gauge | none | Recent payload write charges retained across restarts. See [rolling cache accounting](#rolling-cache-accounting). |
| `flodni_rolling_cache_hit_bytes_total` | counter | none | Payload bytes successfully read and checked by the rolling store, including rereads. |
| `flodni_rolling_cache_misses_total` | counter | none | Store read attempts without a complete checked hit. A request may try more than once. |
| `flodni_rolling_cache_saved_bytes_total` | counter | none | Verified unread bytes published after displacement from RAM. |
| `flodni_rolling_cache_skipped_bytes_total` | counter | none | Offered bytes skipped or discarded before publication. |
| `flodni_rolling_cache_errors_total` | counter | none | Store I/O, write history and integrity check failures. |
| `flodni_playing_pumps` | gauge | none | Registered pumps of confirmed or inferred playbacks. Files without a pump never raise this count or engage fill pacing. |
| `flodni_readahead_reserved_bytes` | gauge | none | Cached payload in chunks still needed by playing files without a pump. Includes disjoint chunks and the whole partly consumed chunk, counted once per path. |
| `flodni_pump_lead_limit_bytes` | gauge | none | Lead limit for a chunk of `read_ahead_base`. Divide remaining RAM after reservations among playing pumps and their additional playback positions, using at least one share. Apply the minimum share and subtract up to three chunks of slack. Pacing still counts pumps. |
| `flodni_pump_fill_bytes_total` | counter | `class` | Bytes the pumps filled: `must_serve` (within the margin M of the player, never paced) or `bulk` (beyond it, what fill pacing meters). Both present from 0. See [Fill pacing](../playback/read-ahead.md#fill-pacing). |
| `flodni_pump_fill_rate_bytes` | gauge | none | Bulk fill rate in bytes per second, a 5 s moving average. |
| `flodni_pump_pacing_engaged` | gauge | none | 1 while fill pacing is limiting bulk fills (two or more playing pumps and one still filling), else 0. |
| `flodni_pump_paced_wait_seconds_total` | counter | none | Seconds pumps spent parked by fill pacing, summed over pumps. 0 from start. |
| `flodni_pump_time_to_full_lead_seconds` | histogram | none | Time from a pump's start to its lead reaching the soft limit (70% of its lead limit), once per pump, scan pumps included. Buckets 1, 2, 5, 10, 20, 30, 60, 120 and 300 s. |
| `flodni_pump_paced_stalls_total` | counter | none | Reads that missed the read-ahead cache and went to FetchBlock while fill pacing had their path's pump parked. Expected to stay near 0; if it moves, the rate is too low or the margin too small. |
| `flodni_pump_repair_attempts_total` | counter | none | Admitted pump gap repairs, including those still in flight. |
| `flodni_pump_repair_publications_total` | counter | none | Complete repair chunks accepted into RAM. See [Pump gap repairs](#pump-gap-repairs) for the separate coverage measurement. |
| `flodni_pump_repair_unpublished_total` | counter | none | Admitted attempts that finished without publishing, including cancellations, failed or short reads and rejected fills. |
| `flodni_pump_repair_coverage_total` | counter | `result` | Observations after publication. `advanced` means a longer contiguous run, `no_gain` means unchanged or shorter, and `unknown` means the comparison could not be made. |
| `flodni_pump_repair_prefix_bytes_total` | counter | none | Sum of observed positive changes in contiguous bytes within the repair window. Includes previously cached data reconnected by a fill. |
| `flodni_pump_repair_deferrals_total` | counter | `reason` | Startup repairs without an SSD cache and distant streaming repairs deferred for piece `pressure`, active `demand` fetches or waiting readers (`slots`). A failed attempt to reserve a spare data slot also counts under `slots` at any distance. |
| `flodni_readahead_evictions_total` | counter | `reason` | Budget drops during a `Put` by class. `idle` paths have no player and no access for 120 s. `behind` chunks precede all playback positions. `ahead` takes scans first, then unprotected chunks, then protected chunks. Within each playback group, the farthest ahead of its nearest preceding reader goes first. Excludes idle sweeps. Use `sum()` across reasons. |
| `flodni_readahead_evictions_near_player_total` | counter | none | Budget drops starting at or ahead of a known player and less than one fair share away. Divide the budget by the number of distinct playback positions on cached paths, with a 32 MiB floor capped at the budget. A zero increase cannot rule out lost coverage farther ahead. |
| `flodni_warmup_head_fill_duration_seconds` | histogram | none | Time from the first chunk to the last of a head fill, per file whose head completed. Buckets 2, 5, 10, 15, 30, 60 and 120 s. |
| `flodni_fuse_oldest_in_flight_read_seconds` | gauge | none | Age of the oldest pending FUSE read, zero while idle. |
| `flodni_usenet_scheduled_rechecks_ready` | gauge | none | 1 when [scheduled rechecks](../deploy/usenet.md#scheduled-rechecks-for-linked-releases) are enabled with usable cooldown storage. A fresh caller list is still required. |
| `flodni_usenet_scheduled_rechecks_total` | counter | `outcome` | Scheduled attempts by `available`, `missing`, `failed` (inconclusive) or `interrupted`. Excludes manual checks and admissions. |
| `flodni_usenet_fuse_read_failures_total` | counter | `reason` | Failed Usenet demand reads by FUSE result, `eio` or `timeout` (ETIMEDOUT). Caller interruptions are excluded. |
| `flodni_usenet_fuse_read_stalls_total` | counter | `cause` | Successful Usenet demand reads exceeding one second, split into `seek` and `other`. |
| `flodni_usenet_playback_failures_total` | counter | `reason` | The same failed demand reads classified once by cause. `article_missing` requires a definitive NNTP miss. `provider_timeout` covers a timeout during the provider fetch, including the caller's deadline during that fetch. `provider_other` covers invalid or unconfirmed provider replies. `local` includes queue deadlines, short reads and unclassified failures. Excludes admission, prefetch and warmup. |
| `flodni_fuse_read_timeouts_total` | counter | none | Torrent and Usenet FUSE deadline expiries that returned `ETIMEDOUT`. Excludes immediate retry rejections. |
| `flodni_torrent_fuse_read_timeouts_total` | counter | `outcome` | Torrent FUSE deadline expiries and immediate retry rejections. The budget chosen at read start determines `short_expired` (8 seconds) or `long_expired` (20 seconds). The 10-second guard counts each immediate rejection as `retry_guard`. All three series start at zero. See [Foreground read deadlines](../playback/playback.md#foreground-read-deadlines). |
| `flodni_fuse_short_reads_total` | counter | none | Reads served with fewer bytes than requested away from EOF. |
| `flodni_fuse_short_read_results_total` | counter | `result` | Outcome of the refill: `repaired` or `failed`. |
| `flodni_fuse_read_ahead_bytes` | gauge | none | Kernel read-ahead of the FUSE mount in bytes (`read_ahead_kb` times 1024), read from sysfs at each scrape. Flodni never writes it; the host may tune it (the start line `[FUSE] mounted, bdi <major:minor>, read_ahead_kb <n>` names the device). Absent where sysfs cannot be read. |
| `flodni_fetch_dedup_total` | counter | none | Concurrent fetches of one chunk that shared a single fetch. |
| `flodni_engine_short_reads_total` | counter | `path` | Engine reads that ended short and were reported as success: `stream` (the sequential reader) or `fetch` (the stateless block fetch behind the FUSE fallback). 0 from start. |
| `flodni_engine_short_read_repairs_total` | counter | `result` | Outcome of the stream reader's refill loop, per read that needed it: `repaired` after a reconnect, `unfilled` when a gap stayed. |
| `flodni_readahead_refetched_bytes_total` | counter | none | Bytes the engine fetched again for a piece that had completed and been evicted from the in-memory piece cache (kept per torrent while it is open). Counted, not acted on: the baseline for judging eviction. 0 from start. |
| `flodni_engine_refetched_bytes_total` | counter | `reader` | The refetched bytes above, split by the readers the torrent's cache had open when they were written: `open_ended` if any open-ended reader (the pump's stream) was open, else `bounded` if any bounded-range reader was, else `none`. The writing peer is not a reader, so this is the cache's state, not who asked. Sums over `reader` to the total above. |
| `flodni_engine_cache_evictions_total` | counter | `zone`, `readers` | Completed pieces the in-memory cache evicted. `zone`: `behind` (wholly before every open reader's current offset), `ahead_unread` (at or after some open-ended reader's current offset; "unread" means at or after that offset, not never read) or `no_reader` (no reader open, or outside every reader otherwise). `readers` is how many were open on that cache: `0`, `1`, `2+`. All nine combinations present from 0. |
| `flodni_engine_stream_ends_total` | counter | `reason` | Open-ended engine streams (the pump's) that ended: `eof`, `timeout` (the stream timeout ran out), `read_error` or `cancel` (client gone). Bounded-range fetches are not counted. |
| `flodni_readahead_stranded_partial_bytes` | gauge | none | Bytes held by partially written pieces outside every reader's protected window, over open torrents. Eviction only takes complete pieces, so after a seek these bytes stay until the cache frees them, on its clean pass or its own 5 s timer (at most every 5 s), for a piece untouched for 20 s that the engine no longer wants and has nothing in flight for (it forgets the chunks first, so a later read downloads them again). Sampled at scrape under each cache's reader read lock; no engine lock. Alert on a value that stays high with no one playing. |
| `flodni_engine_peer_redials_total` | counter | none | Tracker peer addresses accepted back into private torrents by `redial_dropped_peer` since startup. Each accepted retry counts separately. An increase does not prove a peer connected or supplied data. See [Engine stall gaps](engine.md#engine-stall-gaps). |
| `flodni_tracker_tls_verify_failures_total` | counter | `reason` | Announces and scrapes to an `https` tracker that failed certificate verification, by `reason`: `unknown_authority`, `hostname`, `expired` (also not yet valid) or `other`. No host label. All four present from 0. See [Tracker TLS](trackers.md#tracker-tls). |
| `flodni_engine_db_write_errors_total` | counter | `op` | Engine database (`config.db`) commits that failed, by `op`: `set` (a record save), `rem` (a removal) or `clear`. Each is a record not saved or not removed; alert on any increase. All three present from 0. See [Engine state and backup](backup-and-recovery.md#engine-state-and-backup). |
| `flodni_engine_hedge_triggers_total` | counter | none | Tail-hedge duplicate requests the engine fired. A process counter: unlike `hedge_trigger_count` in `/metrics`, it does not fall when a torrent expires. |
| `flodni_engine_hedge_outcomes_total` | counter | `winner` | Hedged requests whose first useful chunk came from the hedge peer (`hedge`) or from the peer that held the request (`original`); both present from 0. `flodni_engine_hedge_triggers_total` minus both is the hedges where neither copy was first (dropped, rejected, or the request moved); a late copy from a peer whose request was cancelled counts in neither. Observation only. |
| `flodni_engine_peer_ejects_total` | counter | `transport` | Outlier peers the engine dropped for a rate far under the swarm median, `tcp` or `utp`. Process counter. |
| `flodni_engine_peer_churn_drops_total` | counter | `transport` | Peers dropped by the warmup-probe churn, `tcp` or `utp`. Process counter. |
| `flodni_engine_gradient2_backoff_samples_total` | counter | none | Gradient2 limiter samples whose latency gradient was below 1, the loop reacting to rising latency. Stays 0 while the limiter is off, which is the default. Process counter. |
| `flodni_sessions_open` | gauge | none | Sessions open now, the length of the `open` list of `/api/sessions`. |
| `flodni_sessions_min_ahead_bytes` | gauge | none | Smallest measured `ahead_bytes` for active torrent readers at least 60 seconds after session open. Absent when none qualify. A known empty buffer reports zero. Suggested alert threshold is under 16 MiB for 60 s. |
| `flodni_sessions_with_pump_gap` | gauge | none | Active torrent readers where the first byte missing from RAM, rolling SSD and verified engine pieces falls before `pump_offset`, before EOF and less than 1 GiB from `last_read_end`. Counts from the first completed read. Zero when no gap is known. A gap alone does not establish a stall. |
| `flodni_sessions_min_pump_gap_distance_bytes` | gauge | none | Shortest distance from the successful read end to a known gap among the readers counted by `flodni_sessions_with_pump_gap`. Zero means the very next byte is missing. Absent without a known gap. Neither gap gauge applies the 60 s grace period. |
| `flodni_session_ahead_bytes` | histogram | none | `ahead_bytes` of every open session that has one, sampled at scrape. Buckets 1, 4, 16, 32, 64, 128, 256, 512, 768 and 1024 MiB. Capped at 1 GiB, so the top bucket and `+Inf` hold sessions with 1 GiB or more ahead. |
| `go_goroutines` | gauge | none | Goroutines that currently exist. |
| `go_memstats_heap_inuse_bytes` | gauge | none | Bytes in in-use heap spans. |
| `go_memstats_sys_bytes` | gauge | none | Bytes the Go runtime obtained from the system. |
| `go_memory_limit_bytes` | gauge | none | Effective Go soft memory target in bytes. Zero for the unlimited runtime default. Absent if the runtime cannot report the target. |
| `go_memory_used_bytes` | gauge | none | Bytes the Go runtime counts against its target (`Sys - HeapReleased`). |
| `go_gc_cycles_total` | counter | none | Completed garbage collection cycles. |
| `process_open_fds` | gauge | none | Open file descriptors, counted from `/proc/self/fd`. Not exported where there is no `/proc`. |

For read duration and bytes, `source` is `warmup_head`, `warmup_tail`,
`racache_hit`, `rolling_hit` or `fetch_block`. A read spanning RAM and
rolling SSD counts once under `rolling_hit` for duration, including in
`/metrics/ttff`. Its bytes split across both sources.
Every label value is exported at 0 from the start. Durations are in seconds
and the buckets are fixed (1 ms to 120 s). Series names and labels are meant
to be stable; buckets and help text are not.

All three buffer gauges measure from the end of the last successful nonempty
FUSE reply for the session, including any repaired bytes. A cancelled
tail probe cannot move that position to EOF. The handle that delivered
the reply must still be open, with another read pending or that delivery
within `warm_start_idle_seconds` (default 6 s). A player reading in bursts
can drop out between bursts. Reopening the file alone does not count.
A stop or a delivered read ending at EOF excludes the reader. Missing
coverage cannot establish an empty buffer.

The histogram still counts every open session with an `ahead_bytes` value.
Like `/api/sessions`, it measures from the last inner read, including
bytes discarded before the final FUSE reply.

By default, the session and its current playback record must both show
confirmation. When you enable
[Plex polling](../dashboard/playback-api.md#optional-plex-sessions), the
gauges instead require a unique match for the current open handle in a
sample under ten seconds old, with Plex reporting playing
or buffering. Paused, ambiguous and missing matches are excluded. Scrapes
make no Plex requests. These checks leave historical confirmation, reader
budgets and playback controls unchanged.

- Compare `flodni_cache_buffer_bytes` with the payload gauges. A short
  final piece can retain a full piece buffer. By default a queued head
  write holds its buffer until the worker returns it. Strict head and tail
  writes queue only the range and borrow a buffer in the worker.
  The capacity sum excludes checked
  block copies, temporary repair buffers, idle Go `sync.Pool` entries,
  allocator overhead and other process memory. Use
  `go_memstats_heap_inuse_bytes` for the wider Go heap. Neither measures
  process RSS. A scrape can span a transfer between holders.
- The three `flodni_piece_cache_*` series are local only. Compare the
  budget with the `piece_complete`, `piece_partial` and `piece_free`
  holders of `flodni_cache_buffer_bytes`. These buffers already count
  toward Go memory. Samples and scrapes can differ. The soft target
  allows active pieces to exceed it. Trimming releases only spare
  buffers and does not guarantee a drop in RSS.
- The Go runtime reads `GOMEMLIMIT` at startup. Core reports the effective
  target without changing it. Usage can exceed the target. Compare
  `go_memory_used_bytes` with `go_memory_limit_bytes` only when the target
  is positive. An explicit `GOMEMLIMIT=0` also reports zero and can cause
  nearly continuous garbage collection. Unset the variable for the default.
- Go memory usage, process RSS and cgroup memory overlap. Do not add them.
  Go usage excludes native allocations. RSS includes resident native pages,
  and the cgroup can also include file cache and other processes. Compare
  cgroup usage directly with its hard limit when checking container headroom.
- Slot and lifecycle waits track contention independently of failures.
  Divide the increase in wait seconds by the increase in completed waits
  for the same resource and outcome to get the mean completed wait.
- Counters reset when Flodni restarts; use `rate()` or `increase()`.
- `flodni_session_first_byte_seconds` and
  `flodni_session_first_deep_read_seconds` cover only sessions that reach
  the `served` thresholds above, not scanner probes, and a session counts
  when it closes. `flodni_seek_read_duration_seconds` is recorded at the
  read itself in any open session, scanner probes included.
- Use `flodni_virtual_mkv_first_read_seconds` to investigate startup through
  the subtitle view. Raw read timers stop when the underlying cache or torrent
  engine supplies bytes. The view may still be preparing a subtitle plan, so
  an SSD hit can be followed by a subtitle timeout. The `raw_timeout` outcome
  means the read returned `ETIMEDOUT` to FUSE before the subtitle phase.
  Earlier raw-source timeouts converted to `EIO` count as `raw_error`.
  The complete timer includes scanner opens and playback requests and measures
  file responses to FUSE. Plex can still spend time processing and buffering.
- `source` names the path that answered a read, not where the bytes came
  from: a `racache_hit` may hold bytes the swarm delivered a moment ago.
- The dead-swarm series stay 0 when the state database is off; nothing is
  recorded then.
- Read histogram durations use microseconds and export seconds. A read under
  1 ms lands in `le="0.001"` and adds its fraction to `_sum`, and a read of
  1.5 ms is in `le="0.005"`. The JSON `/metrics/ttff` keeps whole
  milliseconds (`max` truncated, `avg` and the percentiles in ms).
- The engine counters (hedge, eject, churn, Gradient2) are atomics the
  engine bumps where each event happens, one set per process, so a scrape
  takes no engine lock. The JSON `/metrics` fields of the same name are
  still sums over active torrents and fall when one expires.
- `flodni_warmup_head_fill_duration_seconds` has the same buckets as the
  `warmup_duration_buckets_...` field of `/metrics`; the JSON buckets are
  open on the right (`<2s`), a histogram's `le` is closed, so they differ only
  for a fill of exactly a bound.
- `flodni_read_bytes_total` counts completed raw reads, including reads
  after a session closed and reads without a session, so it differs from the
  `[Session]` lines. With
  [strict block checks](../playback/warmup.md#index-cache-block-checks),
  checked window bytes count under `warmup_head` or `warmup_tail`,
  including reuse of a checked copy. Verified recovery bytes count under
  `fetch_block` even when the pieces were already in RAM. A mixed read
  splits the delivered bytes across sources. Extra bytes read to check
  or repair a whole block do not count as delivered.
- `flodni_warmup_cache_bytes` is a running total, resynced from the disk on
  each eviction walk. Writes and removals through the cache keep it in step
  (counted in allocated blocks, see the
  [eviction section](../playback/warmup.md#warmup-cache-eviction)); it can still
  differ from the disk by files changed behind the cache's back, until the
  next walk.
- `flodni_warmup_files` reads the cache's in-memory index. A head removed
  behind the cache's back shows until the next lookup of it, a tail until
  the next restart. Warm bytes are `flodni_warmup_cache_bytes`. The series is a count of files, not of
  complete media files: a head counts once it holds 1 MiB, whatever the
  head window size.
- `flodni_readability_torrents` is recomputed every 60 s, so a scrape stays
  in memory. The library size is the number of distinct torrents
  looked up through the mount, so a new torrent counts once it appears
  there. Records of torrents that left the library are not subtracted (a
  startup prune removes them), and `never_read` stops at 0 rather than
  going negative.

## Rolling cache accounting

[Implemented](../playback/read-ahead.md#rolling-cache). The write ledger
keeps the oldest hourly bucket until its last charge is at least 24 hours
old. An interrupted write can count in full after restart. The limit
covers application payload. Filesystem metadata and SSD write amplification
can increase physical device writes.

When `enabled` is 1 and `ready` is 0, check the mount, ownership,
permissions and accounting records. After first use Core requires
`.flodni-rolling`, `.rolling-initialized` and `.rolling-budget/writes`.
A leftover `.rolling-budget/writes.tmp` or a second `.rolling-new`
also prevents startup of the store. A zero charge on an unavailable
store gives no evidence of remaining allowance.

When `writes_blocked` is 1, an open store has stopped saving new ranges.
Check storage errors and stop Core before repairs. Follow the
[recovery steps](../playback/read-ahead.md#rolling-cache) to preserve
the rolling limit through recovery or rollback.

Saved bytes measure publication. A range can expire unread or serve
several reads. Store hits can include bytes later discarded on a failed
request. Use [disk delivery](../dashboard/traffic.md#totals-and-gauges)
for bytes returned successfully through FUSE, including warmup windows.

## Confirmed play outcomes

[IMPLEMENTED] Count each chain of confirmed sessions on a path once. It
ends at the final stop, shutdown, successful library removal, or when both
the session has closed and the last handle has been released. Removal also
ends a paused play whose handles have been retired. A webhook already
matched to the removed file cannot close its replacement's play. A new
webhook naming only a reused path cannot distinguish the two files.

Pauses can span sessions. A stop that preserves another viewer leaves
the interval open. The final stop takes a snapshot of the open session.
It includes evidence from before initial confirmation and excludes results
reported after the snapshot.
A fresh playback confirmation after a stop on the same open session starts
a new interval at reconfirmation. Requests started earlier cannot add
bytes, failures or a swarm sample to this interval, even if they finish
later. A worker that finishes after its session closes cannot add a
failure to a new session on the same path. Repeated notifications during
a play keep the current interval. An unconfirmed scan contributes nothing.
A webhook with no matching session has no read evidence to count.

Progress requires successful FUSE replies from RAM, rolling SSD or the
engine, totaling at least 1 MiB or more than 64 KiB from requests starting
at 8 MiB or later. Requests starting in a separate tail window and bytes
from either SSD warmup window add no progress. This excludes even a large
cached warmup header. RAM can contain pump data or repeated header reads.
The thresholds estimate progress from bytes served and cannot establish
what was watched.

| `outcome` | Observation |
| --- | --- |
| `failed_start` | A failed read and insufficient progress by the end. |
| `interrupted` | Progress, then a failure with no later qualifying RAM, rolling SSD or engine delivery. |
| `served` | Progress and either no failures or a later qualifying delivery after the last failure. |
| `short` | Insufficient progress and no failed read, including a stop before any data. |

A failed read is an exhausted demand fetch, an unfillable short read or a
live range deadline with zero bytes. A refill and its parent count once
here. A timeout counts in FUSE completion order. If a checked worker
reports it after a successful retry, that retry still counts as recovery.
Only evidence available at the snapshot counts. The session's
`failed_reads` retains its raw observations and can include both a refill
and its parent. A short or failed engine fetch during a checked repair also
counts here, without adding a session failure or changing the swarm
verdict. A missing local proof alone does not count. Caller cancellations,
budget and wake refusals, and time spent waiting for a slot do not count.
A slow success can still count as a stall. Recovery leaves the failed-read
count intact. For the first deep failure, compare
the start times of completed or failed requests beginning at 8 MiB or
later or in the tail. A discarded prefix cannot turn a failure into a
successful reply. Cache-only failures require some delivered cache bytes
and no delivered engine bytes.

The swarm histogram uses the earliest positive raw fetch while the engine
reports active peers. It includes pauses since the first session opened.
An engine fetch can return resident bytes or a prefix later discarded by
FUSE. The observation cannot prove a peer supplied those bytes. RAM, SSD
and checked repairs never produce this sample. Plays without such evidence
add no observation. The [play log](logging.md#logging) and the existing
stall and start metrics keep their original playback filter.

## Stall cause

`flodni_read_stalls_total{confirmed, cause}` splits each stall
by what the reader had just done. `cause="seek"`: the stall began after a
non-sequential jump of the file's read position (the jump the session's
`[TTFF]` seek count uses: a read more than the read-ahead budget away from the
previous one, or from the header) and before the first RAM or rolling SSD
hit after that jump, and no more than 15 s after the jump began (the
cap keeps a slow swarm after a seek from being hidden for good). The read that
jumps counts, so a seek's cold start is a seek stall. `cause="playback"`:
every other stall. The position is tracked per session, which is per file, so
a second handle on the same file shares it. `role` splits each stall by the
handle that served it: `primary` when it was the file's primary (the handle
the pump follows) as the read finished, `second` for every other handle, a
handle on a file with no primary and a probe read included; summed over `role`,
a combination is what it was before the label. It is accounting only: reads and
the pump behave as before. For a stall alert, use
`flodni_read_stalls_total{cause="playback"}`; the seek series show how often
viewers seek.

## Stall origin

`origin` says what the engine was doing, checked in this
order. `evicted`: a piece of the read's span completed again while the read
ran, so the in-memory cache had evicted it and the swarm delivered it twice
(a first completion is not counted; a session whose stub carries no file
index is never `evicted`). `pump_behind`: a pump exists for the session and
its fill offset is at or below the read offset. `no_pump`: the session has no
pump. `swarm`: everything else. Summed over `origin`, a pair is what it was
before the label. Accounting only.

**Simulated in tests.** The
[demand read replay](../../internal/daemon/stall_demand_replay_test.go)
compares the registered pump and cursor before and after a two-second
wait. For this label, Core checks the cursor while accounting for the
completed inner read, before the final FUSE reply. A stationary pump
and one that advanced but stayed behind can both yield
`pump_behind`. Moving one byte past the read offset can yield `swarm`, as
can replacing the pump with one already ahead. A refetch still takes
priority. The label alone cannot establish what caused the wait.

**Breaking:** the series gained a label, so each old series became two. A
query, recording rule or alert that selects `{confirmed="true"}` now also sums
both causes (so a seek-heavy viewer still trips it), and one that matches on
the exact label set `{confirmed}` finds nothing. `sum by (confirmed)` is
unaffected. Add `cause="playback"` to an alert that should ignore seeks.
The `origin` label split each pair again, four ways, and
`flodni_session_first_deep_read_seconds` gained `confirmed`: a query that
aggregates (`sum`, `sum by (le)`) is unaffected, one that matches an exact
label set is not.

## Stall peers

Observation only; implemented. `flodni_read_stall_peers_total`
counts the same stalls as `flodni_read_stalls_total`, by `origin` and by what
the engine's connected peers looked like for the first piece of the read, taken
when the slow read returns and over the window of the read. A willing peer has
the piece, is not choking us and has been in that state since the window began.
`verdict`, in this order: `unknown` (the engine could not be asked: no hash or
file index, no bytes returned, the torrent gone), `none` (no connected peer had
the piece), `choking` (peers had it, none was willing), `one` or `several`
willing peers. `slots` is `full` when the connected peers were at or over the
torrent's connection cap, else `free`. Late bytes with willing peers point at
scheduling, none or choking at capacity. `flodni_engine_hedge_outcomes_total`
adds which copy of a hedged request arrived first. The `[Play]` line carries
the verdicts as `stalls_peers_*` and the full-slot count as `stalls_slots_full`.
`flodni_read_stall_peer_sum_total` keeps the counts behind the verdicts (divide
by the stalls with a known verdict for a mean), and
`flodni_read_stall_willing_idle_total` counts stalls where willing peers had
the piece and none of the peers with it delivered: scheduling, not capacity.

## Piece failures

One piece can cover both a video tail and a subtitle file. If that piece
fails once, Core counts one failure and two spans. Each span gets a
`[HashFail]` log line on the immediate pass and another on the delayed
pass that removes late fills. Those four lines describe one event.
Mapping runs asynchronously, so the span and unmapped counters can lag
the storage counters. A failure alone cannot identify the affected file
as the source of the bad bytes or establish peer fault.

Core tracks repeats for the lifetime of each piece in its open torrent
cache. Eviction alone adds no failure. Reopening the torrent starts fresh
for that piece. Two consecutive failures followed by a successful check
count as two failures, one repeat and one completion after failure. Further
successful checks add no completion until the piece fails again. If it
does fail again, both repeat counters increase.

A completion records a passing torrent piece check in RAM. Writing fresh
bytes or running either cleanup pass gives no such evidence. Even a passing
check cannot establish that an entire file is sound, that SSD copies were
repaired or that bytes already sent to a reader were correct.

Core compares each mapped span with in-flight FUSE request ranges once,
on the first cleanup pass. Only a resolved handle holding the same torrent
and file can match. A request can overlap several failing pieces. Kernel
read-ahead and probes can contribute. A scan that visits more than 128
in-flight requests across both sources discards its overlap sample. All
cleanup still runs. Requests can finish before the asynchronous hook or
start after the failure, so this observation cannot establish delivery,
playback damage or the absence of either.

On the first cleanup pass, Core signals active pump reads whose ranges
intersect the failed span. The pump range includes 1 MiB beyond the
requested bytes to cover stream read-ahead. Several failures can signal
one read before it returns. Marking an idle stream stale adds no signal.
The RAM chunk counter includes drops on both cleanup passes.

## Pump gap repairs

[IMPLEMENTED] The [pump](../playback/read-ahead.md#read-ahead-cache) checks
a bounded window separate from the 1 GiB session scan. A known gap may
lie outside its reach.
Consecutive scrapes can count different readers or a moving gap. The
minimum gap distance can rise when a reader drops out. These gauges
cannot establish the age of an individual gap or a playback stall.

Compare increases in the repair counters over the same interval.
Deferrals consume no attempt. A single target can be deferred repeatedly.
Demand includes direct and subtitle fetches and the remaining work of a
foreground `FetchAhead` after the requested bytes return. An attempt can
finish in a later interval. The
[Dashboard history](../dashboard/cache.md#read-ahead-and-pump-gaps)
records attempts and publications, including fills that leave a gap.

After publication Core measures again from the same request end to the
same limit, even if the reader moved. A missing or truncated piece
snapshot that leaves the result uncertain, or retirement of the source
during measurement, yields `unknown`. Changes in RAM, rolling SSD or verified
pieces can affect the result. A gain can exceed the chunk size, and a
published chunk can disappear before use. The prefix counter measures
neither peer traffic nor bytes consumed. For estimated time at a bursty
FUSE delivery rate, see
[Dashboard coverage](../dashboard/activity.md#reading-estimated-coverage).
The estimate cannot establish the player's own buffer.

## Checked cache repairs

[IMPLEMENTED] These counters track [verified torrent block
repairs](../playback/warmup.md#index-cache-block-checks) during reads.
They start at zero and reset on restart. A verified block can reach the
reader without reaching disk. Conversely, a later cancellation or a
different block can still cause the full read to fail.

Each unsuccessful persistence operation on an occupied block contributes
one final reason, even if it made two writes.

- `write` covers short or failed media writes.
- `proof` covers changed proof files and sealing failures, including sync.
- `identity` covers stale files, changed coverage or a removal generation.
- `capacity` covers quota, allocation guard refusal and out-of-space errors.
- `unavailable` covers inaccessible or read-only media and unproven extents.
- `cancelled` covers cancellation observed during a write attempt.

A saved retry contributes no unsaved block. A retry skipped for pressure
or a near deadline keeps the initial write failure reason. A failed
safety recheck supplies its own reason. Only `saved` and `failed` count
toward attempts once in-flight retries have finished. Uncovered gaps,
failed source requests and cancellations before persistence are excluded.

## Automatic warmup retries

After a lost window without a quota eviction mark or a write failure,
warm on add and catch-up can schedule a retry after 10 minutes, then one
hour, then six hours. A timer may be cancelled, refused by a full queue
or merged into existing work. Only a retry that reaches the worker counts
as started. Resuming that attempt after a pause adds no second start.
Another eligible failure after the last delay counts as exhausted.
Next-episode fills and manual requests do not use this backoff. The
counters reset on restart and cannot establish current file readiness.
