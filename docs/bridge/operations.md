# Operate and recover

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

- `GET /health` checks the HTTP listener. Run `--check-usenet` inside
  the running bridge container to test authenticated SAB readiness.
  Add `--require-archive-key` for the encrypted archive gate.
  The authenticated [Usenet activity snapshot](dashboard.md#usenet-activity)
  separates local saturation, Core and provider failures since startup.
- Run one bridge instance per private state directory. Bridge refuses
  to start if `STATE_DIR` is a symlink or the filesystem cannot lock
  the directory with `flock`. Bridge holds the lock until exit. A second
  writer exits before touching staging or either journal, even on a
  different port. Older versions do not honor this lock.
  `--check-usenet` can still run while the lock is held.
  Protect `torrents.json`, `usenet.json` and staging as private metadata.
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
  Diagnose the cause before explicitly removing and resubmitting it.
  Retrying the identical upload while held returns its existing job ID.
- Before upgrading, drain active jobs and back up state and staging
  together, preserving symlinks. Keep the previous image digest and
  configuration. Stop the old instance before starting its replacement.
  Verify client connections, history and existing library links. If a
  rollback needs a snapshot, reconcile jobs added since that snapshot
  before restoring. Never run two writers against the same journals.
- An interrupted legacy `metaDL` job reports an error on restart.
  Check the library before retrying a submission. A previous
  admission may have completed even if the bridge lost its response.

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
