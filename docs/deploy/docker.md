# Running

[Documentation](../README.md)

The image mounts the FUSE view at `/mnt/flodni-virtual`, reads library
files from `/mnt/flodni-real` and keeps its state under `/state`. Set the
paths with `FLODNI_ROOT_PATH`, `FLODNI_SOURCE_PATH`, `FLODNI_MOUNT_PATH`,
`FLODNI_STATE_DIR`, `FLODNI_LOG_DIR`, `FLODNI_LOG_FILE` and
`FLODNI_HOST_MOUNT_HINT`; the Plex settings use `FLODNI_PLEX_URL` and
`FLODNI_PLEX_TOKEN`. The older `TIRAMISU_*` names still work and lose to the
`FLODNI_*` ones. Existing state carries over: the database is still
`tiramisu.db` and the log file `tiramisu.log`.

Shutdown first closes every open session, so each gets its verdict and
`[Session]` line, then saves state and unmounts; a mount that will not
unmount is detached lazily after 5 s, and the process exits by 8 s at the latest. That
fits inside Docker's default 10 s `stop_grace_period`. A longer grace period
is fine; do not set it below 10 s, or Docker kills the process before the
deadline.

Deleting a torrent title with `rm` through the mount removes its stub.
Flodni keeps the torrent and its cache files while another stub uses
them. Deleting one episode of a season pack leaves the others available.
Removing the stub does not blacklist the release. Flodni returns `EPERM`
if asked to delete an `.mkv` outside the `movies/` and `tv/` directories.
A media server may rescan after removal.

The optional `usenet/` tree is read-only. Follow the
[Usenet recovery guide](usenet.md#state-checks-and-rollback)
when restoring that catalog.

The command-line paths (the entrypoint's `FLODNI_SOURCE_PATH` and
`FLODNI_MOUNT_PATH`) win over `physical_source_path` and `fuse_mount_path` in
`config.json`; a different value there is logged and overridden.
