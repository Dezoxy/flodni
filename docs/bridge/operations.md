# Operate and recover

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

- `GET /health` checks the HTTP listener. Run `--check-usenet` inside
  the running bridge container to test authenticated SAB readiness.
  Add `--require-archive-key` for the encrypted archive gate.
  The authenticated [Usenet activity snapshot](dashboard.md#usenet-activity)
  separates local saturation, Core and provider failures since startup.
- Run one bridge instance per private state directory. Only the Bridge
  account should be able to write there. Keep the directory and its
  parents stable. Never swap files or directories under a running writer.
  Bridge refuses to start if `STATE_DIR` is a symlink or the filesystem
  cannot lock it with `flock`. Bridge holds the lock until exit. A second
  writer exits before touching staging or either journal, even on a
  different port. Older versions do not honor this lock.
  `--check-usenet` can still run while the lock is held.
  Protect `torrents.json`, `usenet.json`, `usenet-manifests.json` and
  staging as private metadata.
  The Usenet journal stores job metadata and a digest. It does not
  retain NZB bodies.
- Each new torrent job gets its own directory, even when two release
  titles are identical. Use the completed job's `content_path` instead
  of constructing a path from the title. Existing journal paths remain
  valid. Removing one job leaves a shared legacy folder in place while
  another job references it.
- Detailed NZB refusal messages live in memory until removal or restart.
  The journal retains the generic failure so an older reader can reopen
  it. The rejection log includes the status, reason and any fixed detail.
- A temporary failure or interrupted NZB admission leaves a paused job.
  If `core_malformed` increased, check the Core response and any proxy
  limits or framing. Bridge holds the job without staging links when it
  cannot validate the complete 201 reply.
  [Review interrupted jobs](#interrupted-submissions) before removal.
  Retrying the identical upload while held returns its existing job ID.
- Before upgrading, drain active jobs and back up state and staging
  together, preserving symlinks. Keep the previous image digest and
  configuration. Stop the old instance before starting its replacement.
  Verify client connections, history and existing library links. If a
  rollback needs a snapshot, reconcile jobs added since that snapshot
  before restoring. Never run two writers against the same journals.
- An interrupted legacy `metaDL` job reports an error on restart.
  A previous admission may have completed even if Bridge lost its response.

## Interrupted submissions

After recovery, Bridge compares interrupted records with Core and staging
once in the background. It logs grouped counts under `Interrupted submissions`.
It never resumes these jobs or retries admission. A new client submission
can still replace a torrent error. The separate [enforced readiness
schedule](readiness.md) is unchanged.

Run the following inside Bridge to refresh the evidence once Core or a
mount is available. The second form reads one full torrent hash or SAB
job ID from standard input. Supply it privately, for example through a
protected pipe. The result omits identifiers, filenames and paths.

```sh
python3 -B /app/flodni_bridge.py --interrupted-report
python3 -B /app/flodni_bridge.py --interrupted-report --job-stdin
```

Groups include `category`, `action`, `core`, `staging` and `count`. Check
client history and the actual library before deciding what to keep.
Neither a match nor an absence proves that a client imported the job.

| Value | Meaning |
|---|---|
| `review` | Interrupted torrent filing, still reported as an error. |
| `hold` | Interrupted Usenet job, still paused even when both checks match. |
| `matched` | Exact local catalog evidence or a complete matching set of link names and targets. |
| `absent` | A successful lookup or inspection found no matching entry. |
| `conflict` | Evidence disagrees or ownership is ambiguous. Preserve the files. |
| `unknown` | Insufficient evidence, permission, time or capacity. |

An empty `groups` array with `status: ok` means no selected interrupted
job was found. If `status` is `incomplete`, repeat with stable journals.
The commands use the configured Core token. Missing scopes, older Core
versions and unreachable services can leave evidence unknown. No lookup
contacts a swarm, provider or download client, or reads mounted media.

- Torrent comparison uses the full hash from the appropriate
  `GET /api/library/list` response with the `read` scope. The interrupted
  row has no saved folder. Only a unique unclaimed folder matching the
  full set of Core paths can give a staging match. This cannot prove
  which attempt created the links. For torrents, `absent` means the list
  contained no matching row. An unavailable or symlinked library root
  can also produce an empty list. Verify the root before retrying.
- Usenet comparison uses the
  [local catalog lookup](../deploy/usenet.md#local-manifest-lookup)
  with the `library` scope. Staging is checked independently against the
  saved selection. Without trustworthy saved evidence, both are unknown.
- A pass checks up to 32 jobs with a shared ten-second request budget,
  two-second socket timeouts and at most one list request per torrent
  category. Limits are 4 MiB and 16,384 rows per list, 128 KiB per
  Usenet reply and 10,000 staging entries or 4 MiB of link text across
  the pass. Use the single-job filter to focus on a skipped job.

Bridge tries to save `usenet-manifests.json` before staging each new
Usenet selection. The private file uses mode `0600` and holds at most
8,192 records or 16 MiB. It binds the job ID and attempt fingerprint to
the Core release ID and selected basenames and sizes. It contains no NZB
body or provider reply. Include it in private backups. A missing file
cannot supply evidence for earlier attempts. Use the offline
[Usenet link preview](staging.md#usenet-link-preview) to check completed
jobs for missing links. Start with counts only and keep any single-job
output private.

Evidence failures leave ordinary admission and job journals working.
Check `journal_failure` and the manifest warning in the log. After a
manifest directory sync failure, Bridge pauses only evidence writes until
restart. A report compares the current snapshot and cannot prove that a
write survived power loss. Back up suspect state before offline repair.

Interrupted Usenet links survive repeated restarts. Explicitly removing
the held job retires only verified names with their exact saved targets.
A failed or ambiguous cleanup can leave links behind. Review those with
[the offline staging check](staging.md) before taking action. Older Bridge
versions can clear paused links on restart and ignore the companion.
Preserve state and staging together before rollback.

## Job journal durability

Implemented in source for both job journals. Bridge flushes and syncs
the private temporary file before its final readiness check, replaces
the journal atomically in the same directory and syncs that directory
before confirming the save. Use storage that supports file and directory
`fsync`. A failure before replacement leaves the old journal in place.
A failed new claim cannot start filing.

If the final directory sync fails, the new journal is visible but may
not survive a power loss. Bridge keeps its visible rows and pauses writes
to that journal until restart. The other journal can continue. Check the
log for `Torrent journal` or `Usenet journal` followed by
`sync failed after replacement. Writes paused until restart.` An optional
[authenticated status header](dashboard.md#current-journal-status)
identifies paused journals. The listener health check stays unchanged.

During a pause, queue and history reads remain available. Adds, duplicate
submissions and removals cannot change the affected journal. A background
request already sent to Core may still finish. Bridge discards late results
and skips staging cleanup for an unconfirmed removal. Stop Bridge, back
up state and staging together, and check storage space, permissions and
I/O errors. Compare jobs against Core and client history before retrying.
Run [the staging check](staging.md) and restart one instance after fixing
the storage problem. Review interrupted jobs before releasing any holds.

These syncs cover job records only. Staging links, statistics and changes
in Core or a client are independent. An abrupt stop can leave a private
temporary file that recovery ignores, missing links or unreferenced links.

## Torrent journal recovery

Implemented in source. Bridge checks all of `torrents.json` before
starting recovery, updating counters or creating staging directories.
The file must be a regular UTF-8 JSON file with unique keys. Reads and
replacement writes are limited to 16 MiB. Bridge reserves space for
restart messages and uses compact JSON near the limit. If the recovered
records still exceed the limit, the original stays intact and startup
stops. Legacy jobs keep blank display names. Completed jobs may still
share a folder or lack timestamps. A bad saved [readiness selection](readiness.md)
on an otherwise valid job still places that job on hold.

If Bridge exits with `Bridge torrent state unavailable`, keep it stopped.
Back up the original private state and staging together, preserving
symlinks. Check permissions, file type and size. Repair a copy offline
or restore a matching backup. Compare the jobs against application
history and staging before removing any obsolete entries. Keep the
original intact and never truncate the file to fit the limit.
Run [the staging check](staging.md) before restarting one instance.

## Usenet journal recovery

Implemented in source. A missing `usenet.json` starts an empty queue.
Otherwise Bridge requires a regular UTF-8 JSON file of at most 16 MiB,
with unique job IDs and no repeated fields. It validates every job before
recovery. Queued jobs return on hold, as do older failed jobs marked
temporary or interrupted. Recovery must fit the same limit before Bridge
replaces the journal, counts interruptions or cleans up temporary holds.

Within each category, the release name and first 12 ID characters
identify the staging folder. Bridge rejects a journal if two jobs share
that folder, including aliases under Unicode normalization and case
folding. Otherwise cleanup of a held job could remove another job's
links. New uploads try up to eight IDs to avoid existing job IDs,
reserved folders and entries left on disk. Removing a queued job keeps
its ID reserved until the worker finishes, so a late probe cannot update
another job. If no ID is free, SAB returns HTTP 500 without accepting
the job.

Bridge uses compact UTF-8 JSON near the limit and reserves room for each
queued job to finish, fail or go on hold. If a new job cannot fit, SAB
returns HTTP 500 without submitting it to Core. Check `journal_failure`
under [Usenet activity](dashboard.md#usenet-activity), available disk
space and the journal size. This limit is separate from the NZB upload
limit. An identical upload can still return an existing active job ID.

If the journal is invalid or recovery cannot save it, enabled SAB requests
return HTTP 503. Before replacement, the old journal remains intact.
After replacement, follow [the sync guidance](#job-journal-durability).
Neither failure triggers held link cleanup. Torrent service can continue.
Stop Bridge before repairs and back up state and staging together.
Check permissions, file type and size. Repair a copy offline or restore
a matching backup. Keep the original file intact even
when it exceeds the limit. Compare jobs against client history and staging,
run [the staging check](staging.md) and restart one instance.
