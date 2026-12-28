# Bridge counts and client history

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

## Daily Bridge counts

Run `python3 -B /app/flodni_bridge.py --stats` inside the container to
read the last saved `stats.json` in `STATE_DIR`. The command needs no
keys, network or running listener. It skips recovery, takes no writer
lock and changes no files. The JSON report groups counts by UTC date
and configured category. `-cloud` means torrent and `-usenet` means SAB.
An unscoped poll goes under `unknown-cloud` or `unknown-usenet` unless a
requested torrent identifies its category. Missing counters mean zero
observations. The file contains no job identifiers, names or error text.

- `posts` counts valid submissions reaching admission, including refused
  batches. `items` counts the submitted torrents, magnets or NZBs.
  `deduplicated_posts` counts successful posts with no new job.
  `deduplicated_items` includes repeated items in accepted mixed batches.
- `jobs` counts committed claims. A `retries` event is a new claim with
  a matching failed row still in that application's journal. Removed
  rows and failures still waiting for a successful journal save provide
  no evidence for a retry. These counts cannot establish how many distinct
  releases were ever submitted.
- `saturated` counts capacity refusals, `oversized` counts torrent
  batches too large to admit and `admission_failed` counts worker start
  or journal errors. SAB can refuse an upload before validating its
  contents. `busy_uploads` and `oversized_uploads` count those separately
  from valid posts.
- `staged`, `failed`, `rejected`, Usenet `held` and `interrupted` count saved
  transitions, including interruptions recovered at restart. If a failure
  or hold first reaches disk in a later save, it counts once on the day
  of that save. Rows removed or replaced before that save do not count.
  A season pack can stage several files in one job. `info_polls`, `files_polls`,
  `properties_polls`, `queue_polls` and `history_polls` count requests
  separately. Neither staging nor polling confirms a library import.

Bridge keeps today and the previous 29 UTC dates, pruning on startup
and writes and filtering on reads. Polls share a 30-second timer.
Other events save immediately and include pending polls. A restart can
lose unflushed polls. Journal and statistics writes are independent, so
a crash can also leave gaps. If the file is invalid, changes unexpectedly
or cannot be written, Bridge logs `Bridge statistics degraded` once and
stops recording until restart. Filing continues. Check the private state
directory and preserve the original file before investigating.

Exit `0` and `status=ok` describe a readable snapshot. It can be stale
after a writer failure. A missing, unsafe or invalid snapshot produces
`status=degraded` and exit `2`.

## Repeated NZB work

**Implemented in Bridge.** To see how often different NZB uploads led
to the same Core manifest, run the offline report as the Bridge user
against a stable, private copy of `STATE_DIR`.

```sh
python3 -B /app/flodni_bridge.py --nzb-repeats
```

The version 1 JSON report contains a `status` and aggregate `categories`
for `radarr-usenet` and `sonarr-usenet`. No names, identifiers, digests
or individual job details appear. It reads only `usenet.json` and the
[private companion](operations.md#interrupted-submissions). It needs no
credentials, staging tree or network. It saves nothing, starts no recovery
and leaves admission, duplicate handling and interrupted holds unchanged.

- `jobs` counts all retained job rows in the category. `verified_jobs`
  counts rows with consistent evidence bound to that attempt. These can
  include queued or paused jobs because Bridge can save the selection
  before staging. `unknown_jobs` counts the rest, including failed jobs
  and older jobs without saved evidence.
- `manifest_groups` counts distinct verified Core release IDs. All bound
  records for an ID must agree on every basename and size, in any order.
  A conflict makes that ID unknown in both categories. Different IDs
  remain separate even when every filename and size matches.
- `repeated_groups` counts groups with more than one distinct raw upload
  digest in this category. `extra_distinct_uploads` sums each group's
  distinct digest count minus one. For example, four verified jobs with
  three distinct digests for one manifest give one repeated group and
  two extra distinct uploads.
- `shared_groups` counts verified manifests also seen in the other
  category. A single upload in each category for the same manifest gives
  one shared group per category and zero extra uploads.
- `same_digest_jobs` compares all retained rows in the category, including
  unknown jobs. It counts rows beyond the first per raw upload digest.
  A retry after a failed job can add a row with the same digest. A replay
  returning an existing job adds no row. See
  [daily counts](#daily-bridge-counts) for recorded `retries` and
  `deduplicated_posts` events.

Exit `0` with `ok` means every retained job has verified evidence, including
the empty journal case. Exit `2` with `partial` means some jobs are unknown.
A missing or invalid companion leaves all jobs unverified. A valid companion
can cover only some jobs. Exit `2` with `incomplete` and empty `categories`
means the journal was unavailable or invalid, the state path was unsafe or
a change was detected while reading. Repeat with stable copies.

Use a separate absolute state directory without symlink components.
Keep both files single-link regular files, each at most 16 MiB. Preserve
the companion's owner and mode `0600`. It holds at most 8,192 records
with at most 64 files each. Removing a job removes it from the next
report even if companion cleanup was interrupted. These snapshot counts
cannot measure lifetime retries, provider requests, successful imports
or possible savings.

[Synthetic checks](../../bridge/tests/test_nzb_repeats.py) cover replay,
restart, removal, partial evidence and changes during the scan.

## Jobs by submission date

**Implemented in source.** [Import trends](../dashboard/trends.md) follows
each durably accepted job on its original UTC claim day. Bridge takes the
date once per batch before saving the journal. A sync across midnight can
place the separate `jobs` event on the following day. A real retry counts
again. A duplicate item, busy response or unsuccessful save adds no claim.
A season pack counts as one job regardless of episode count.

Each job has one current outcome.

- **Pending** includes filing, readiness checks, holds and staged jobs
  waiting for removal. A live history poll cannot settle this count.
- **Imported** requires a final client check confirming every target.
  **Failed** includes saved torrent filing failures, saved NZB rejections
  and final checks confirming every target failed.
- **Mixed** means both imports and failures. **Partial** means results
  for only some targets without a mixture of successes and failures.
- **Unknown** includes removal before staging, missing or ambiguous
  evidence, disabled or timed out checks and dropped final checks. On
  removal a pending job first becomes unknown. Only its own queued final
  check can update that result, using the original removal cutoff.

The private mode-0600 `submissions.json` in `STATE_DIR` holds 30 UTC
dates, including today. It keeps totals for closed outcomes. For up to
2,048 pending jobs per journal it keeps the claim day and category with
opaque tags tied to that journal generation. Further claims count as
unknown. The 512 KiB file contains no raw job IDs, titles, paths, client
history rows or provider data. Treat the tags as private. Older versions
ignore this file. The job journals, `stats.json` and `--stats` retain their
existing formats.

Like the other counters, this history is best effort. A separate writer
checks for changes every 30 seconds. Shutdown allows one second for its
final save. A crash or slow disk can lose recent observations. Restoring
or replacing a journal, rolling back or missing a save can leave pending
tags without a matching generation. Those jobs become unknown. Bridge
does not reconstruct claim days for older jobs. It omits unavailable
submission counts and leaves an unsafe, malformed or unexpectedly changed
file alone. Filing continues. Preserve the private state before inspecting
it and restart after correcting the cause.

## Usenet admission counts

When Usenet is available, Bridge keeps a separate version 1
`admission.json` in the locked state directory. It holds a `days` object
with up to 30 UTC dates, each mapping fixed events to positive counts.
The [Dashboard snapshot](dashboard.md#usenet-admission-window) reports
totals across both applications for today and the previous 29 dates.
No IDs, titles, hashes, responses or individual timings enter this file.

A background writer checks for changes every 30 seconds. It writes a
private replacement file outside the job and activity locks and tries a
final flush when the server loop returns or unwinds.

During normal service, a container stop sends `SIGTERM`. Bridge marks a
stop request and leaves the loop at the next server poll, normally within
half a second. Cleanup waits up to one second for the admission writer.
Repeated `SIGTERM` requests during that wait do not cut it short. These
intervals do not bound the full shutdown time. An embedding process that
already handles or ignores `SIGTERM` keeps that behavior.

The final write covers the batch available when the writer takes its
snapshot. Filing workers can still report events after that point. A
crash, forced kill or stalled write can lose pending counts, normally up
to 30 seconds of activity and potentially more if storage is slow.

The snapshot can include counts still awaiting a write. These observations
are independent of journal commits and cannot reconstruct missing history.
Timing samples reset at restart.

If the file is unsafe, invalid, unexpectedly replaced or unwritable,
Bridge logs `Bridge admission statistics degraded` and stops saving these
counts until restart. Preserve the file privately before investigating.
Filing, process timings, `stats.json` and `--stats` remain independent.
Older versions ignore `admission.json` during rollback. Time spent running
them leaves gaps in this history.

## Removed before staging

The authenticated [Dashboard snapshot](dashboard.md#removal-counters)
counts client requests that successfully remove an in-progress job before
Bridge starts staging it. A committed torrent claim in `metaDL` or
`checkingDL` can qualify, including one awaiting a readiness check.
A committed Usenet claim can qualify while `Queued`, including during a
probe. A pack counts once. Bridge checks the original claim and the
current job state under the journal lock. It increments the counter
only after saving the deletion. A failed deletion can be retried.
Repeating a successful deletion adds nothing. Removing a new claim for
the same release can count again.

These counts describe client actions. They cannot establish who requested
removal, why, or whether the release was abandoned. Jobs recovered from
disk, held or failed jobs and jobs that reached staging are excluded.
Staging can create links before saving the completed row, so even a failed
publication leaves too little evidence. Age and missing history never
count as removals.

Counters cover only this Bridge process. They work with client history
checks off and leave `stats.json` and both job journals unchanged. Daily
staging counts, final client outcomes and these removals cover different
events and time windows. Subtracting them cannot reveal missing imports.

## Client history checks

Set `BRIDGE_CLIENT_HISTORY=1` to let one background worker check Sonarr
and Radarr history. Configure the corresponding
[application URLs](configuration.md#environment) and API
[key files](configuration.md#secret-files). Each history request sends a
download ID only to the client mapped to that job's category. The worker
reads one page of at most 250 history rows and 1 MiB per request. It
follows no redirects and never saves history responses. A five-second
socket timeout and a deadline checked between body reads limit slow
responses. A stalled header or a read already in progress can delay the
worker past the deadline.

The worker scans up to eight journal slots every 30 seconds, checking only
staged jobs. It retains up to 256 recent outcomes in memory for five
minutes. Polls do not increment the counters below. After Bridge saves
a removal, it queues a final check for that staged, failed or held job.
Removal never waits for the client. A restart can lose pending final
checks and counts between the journal and statistics writes. Bridge
does not reconstruct removed jobs or retry a failed statistics write.

If a final history request times out, the worker can repeat that GET
once after 100 ms. Both requests and the delay share a seven-second
budget starting with the first request. The retry gets at most two
seconds. Shutdown cancels the delay. Both attempts use the original
removal cutoff and contribute a single final outcome. Live polls, denied
requests, invalid responses and unknown outcomes get no retry.

For a current staged job, the same lookup can supply
[Imports](../dashboard/imports.md#reading-the-snapshot) with the number
of grabbed targets, matched imports, explicit failures and ignored events.
One target is a movie or episode in client history. A file can cover
several episodes. The counts cannot establish how many episodes a season
should contain. Duplicate copies of a history row count once. Competing
grabs, conflicting results or ambiguous timing leave the breakdown
unknown, even when some rows look like imports.

A `downloadIgnored` row counts only for a matching download and grabbed
target, no earlier than the last grab and with a later history row ID.
Its timestamp must fit before the lookup cutoff. Bridge skips ignored
events with missing targets, invalid timestamps or no verified grab.
For a reusable torrent hash it also skips ignored events through the
admission second. Several events can match one episode. Ignoring a
download never establishes a failure or cancels an observed import.
With no imports or failures, the outcome stays unknown.

These extra counts expire with the current observation. They add no
requests or journal fields and never enter the daily statistics.
[Live queue reasons](#live-queue-reasons) are a separate opt-in.

Each final observation adds one job outcome to the configured category
on the UTC day the worker records it. Use `--stats` to inspect the totals.

- `client_imported_jobs` and `client_failed_jobs` require one matching
  grab and the corresponding import or explicit failure for every episode
  or movie. An unstaged job cannot confirm import.
- `client_partial_jobs` means only some targets have results.
  `client_mixed_jobs` means different targets have imports and failures.
- `client_unknown_jobs` covers missing or ambiguous evidence.
  `client_unavailable_jobs` includes inaccessible clients, invalid or
  incomplete pages and checks dropped when the 256-entry final queue
  fills. `client_overflow_jobs` counts those drops within that total.
- `client_grabbed_rows`, `client_imported_rows` and `client_failed_rows`
  count matching history rows separately. A season pack can contribute
  one imported job and several episode imports.

Bridge checks the exact download ID, target IDs and UTC timestamps.
Live polls use the exact start of the lookup as their cutoff. For a final
check, Bridge records when removal starts. The worker waits up to one
second for that UTC second to end, skipping the wait if it has passed.
The final check can include whole-second imports and failures during
the removal second. Only a unique Usenet ID can also count a whole-second
grab in that second. Torrent jobs still need a grab before the exact
cutoff. History row IDs must place the grabs before the results.

The next whole second is excluded, even if the worker runs late.
Fractional timestamps still have to fall fully before the original
removal instant. Later imports, failures or competing grabs make the
outcome unknown. An unknown outcome excludes rows admitted only by
the removal-second rule from all three row counters.

Torrent hashes can recur. Bridge excludes earlier history and requires
a known staging time for imports. A grab in the admission second can
confirm only a complete import with no competing attempt and every import
strictly after the staging second. The unique Usenet ID needs no admission
timestamp.

Before rolling back, preserve `stats.json` privately. Older versions with
a smaller counter allowlist report degraded statistics when they see the
new fields. Disabling checks stops new observations but keeps prior totals.
Filing continues independently of statistics.

## Live queue reasons

Implemented in source. Set `BRIDGE_CLIENT_QUEUE=1` alongside
`BRIDGE_CLIENT_HISTORY=1` and restart Bridge. Leave the queue setting
unset or set it to `0` to skip this extra request. The existing worker
uses the same application URL and key. For a staged job with clear
grabs and no confirmed import or failure, it can read one additional
`GET /api/v3/queue?page=1&pageSize=250` from that client per live poll.
Final checks never read the queue.

The queue page can include unrelated downloads. Bridge requires a
complete page of at most 250 rows and 1 MiB. It follows no redirects,
retries no queue requests and uses a two-second socket timeout and
body deadline. A header or read already in progress can run longer.
Extra requests can delay later checks on the same worker.

Pending releases still count toward page limits and duplicate row ID
checks. Bridge skips a `delay`, `downloadClientUnavailable` or `fallback`
row only when its download ID, tracked state and tracked status are
all absent or null. A contradictory row leaves the reason unknown.

Bridge matches the download ID and exactly one row per grabbed movie
or episode. Every matching row must report `status=completed`, agree
on `trackedDownloadState` and share an `added` timestamp matching a
current grab at the same precision. Sonarr can repeat one grab time
across a whole pack. Torrent checks require a known staging time and
exclude earlier or competing grabs. A torrent grab in the admission
second is also ambiguous for queue reasons. Usenet requires a live
admission time, which is lost on restart.

Only `importBlocked` and `importPending` supply a
[queue reason](dashboard.md). A timeout, missing target, truncated page
or inconsistent result leaves the reason unknown. No outcome changes.
The reason expires 60 seconds after the live check began and disappears
on removal. Bridge keeps no queue response, queue ID, message or path.
No queue fields enter the journal or daily statistics.
