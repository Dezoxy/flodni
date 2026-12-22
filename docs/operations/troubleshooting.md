# Troubleshooting Flodni

[Documentation](../README.md) ·
[Quick start](../getting-started/quick-start.md)

Start with the symptom below. For an existing installation, use the
configured control port (default `9080`) and a token with the appropriate
[scopes](../deploy/authentication.md#the-scopes). Keep tokens, tracker
URLs, private titles and library paths out of public reports.

## Core will not start or reports unhealthy

For Docker, set `CORE` to the container name or ID. Inspect the startup
messages first. Run the second command while the container is running.

```sh
docker logs --tail 100 "$CORE"
docker exec "$CORE" flodni healthcheck
```

- A missing `/config.json` stops the Docker entrypoint. Check the bind
  source is a readable file. If Core rejects the configuration or tokens
  file, correct the reported error before restarting.
- For `verified index cache unavailable`, check the configured
  `warmup_dir`, its mount and permissions, and any volume guard.
  [Strict block checks](../playback/warmup.md#index-cache-block-checks)
  require an active index cache at startup.
- A [health check](health.md#health-and-liveness) with `status: down`
  points to the mount. Check `/dev/fuse` and the container's
  [mount permissions](../deploy/least-privilege.md#the-default-and-why).
  For `degraded`, look at the engine and state database checks.
- Once startup finishes, inspect the [startup report](health.md#startup-report)
  for path mismatches and persistence alarms. If you see
  `state_not_on_mounted_volume`, preserve [the database](backup-and-recovery.md)
  before replacing the container.

## Settings is missing or an API call fails

<a name="the-panel-loads-but-an-api-call-fails"></a>

Core no longer serves `/control`. Follow the
[browser migration guide](../deploy/authentication.md#move-browser-access-to-dashboard).
[Dashboard Settings](../dashboard/administration.md) requires an enabled
Dashboard administration route and a verified proxy identity on Core's
administrator list. The viewer login alone cannot open Settings.

For a 401 from a private service API, check the credential. For a 403,
check the [required scope](../deploy/authentication.md#the-scopes) and
[allowed hosts](../deploy/authentication.md#host-allowlist). For proxy
requests, check the forwarded host and port, HTTPS origin, fetch metadata
and JSON content type.

## The media server sees an empty directory

Check `fuse.mount_path` in the startup report against the path visible
inside the media server. The server needs the
[virtual mount](../deploy/docker.md).
For separate containers, check
[mount propagation](../deploy/least-privilege.md#the-narrower-option).
Compare the [stub list](../library/stubs.md#listing-stubs) with what the
player sees. For Sonarr or Radarr, also check
[Bridge staging](../bridge/staging.md#check-staging).

## A torrent file opens slowly or playback stalls

1. Match the file and time in [`GET /api/sessions`](logging.md#session-log).
   Compare `first_byte_ms`, `stalls`, `max_stall_ms` and `failed_reads`.
   [Dashboard Playback](../dashboard/playback.md) shows active reads.
2. Check [`GET /api/torrents/health`](../reference/readability.md) for the
   same hash. A cached read can succeed without fresh peer delivery.
   `not_stored` points to a
   [missing record](../library/stubs.md#a-stub-the-engine-does-not-store).
   A missing record alone says nothing about available peers.
3. For timeouts, check [read deadlines](../playback/playback.md) and
   [engine stalls](engine.md#engine-stall-gaps). If a read is refused,
   check the opt-in [reader budget](../playback/reader-budget.md) and
   [Plex webhook matching](../playback/plex.md) before changing limits.
4. With `verify_cache_blocks` enabled, a warm file count alone cannot
   establish offline availability. An older or damaged block can require
   verified pieces. Check source availability and free cache space before
   retrying the read. A timeout alone cannot diagnose disk damage.

## An import fails or a file is missing

- For torrents, review [filing rules](../library/filing.md) for size,
  sample and episode selection. If the file exists but points to the
  wrong index, start with the
  [audit](../library/stubs.md#auditing-stubs-against-the-engines-file-list).
- For Usenet, compare the
  [rejection reason](../deploy/usenet.md#rejection-reason-header)
  with the [supported formats](../deploy/usenet.md#what-will-play).
  If an imported video later stalls, check
  [availability](../deploy/usenet.md#availability-before-and-after-import).

## Dashboard shows a failed check

Follow [the health guide](../dashboard/interface.md#reading-a-failed-check)
to identify the failing source. A reachable Core summary only confirms
that Dashboard could read the summary. Check the file's session separately.
