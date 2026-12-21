# Operate and recover

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

- `GET /health` checks the HTTP listener. Run `--check-usenet` inside
  the running bridge container to test authenticated SAB readiness.
  Add `--require-archive-key` for the encrypted archive gate.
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
