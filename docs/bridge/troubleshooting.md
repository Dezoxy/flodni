# Troubleshooting Bridge

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

Check the job in Sonarr or Radarr and compare it with the optional
[Dashboard Imports view](../dashboard/imports.md). Keep job titles, paths,
credentials, journal contents and tracker URLs out of public reports.

## Bridge exits at startup

Check that the configured user can write to a private, persistent
`STATE_DIR`. Bridge needs a real directory with a working `flock` lock.
If another instance owns the lock, check which instance should be active.
Never start two writers against the same journals.

Check the [secret files and environment](configuration.md). Even an
NZB-only setup needs `cloud-bridge-password`. If you enabled the
[Dashboard API](dashboard.md), verify the dedicated bearer token and
check that the listener can bind to a port distinct from the download
API. See [recovery precautions](operations.md) before making changes.

## The old status address no longer works

Bridge no longer serves a page at `GET /`. The private listener opens
only with `BRIDGE_DASHBOARD_API=1`. Follow the [migration guide](status.md)
to check viewer access and connect Dashboard. A working title list
without grouped totals can indicate a version mismatch.

## The client connection test fails

Check the service address, port and protocol in [setup](setup.md).
The download API uses port `8080` by default. The private API listener
cannot accept downloads. A successful `GET /health` confirms only that
the HTTP listener responds.

For SABnzbd, check the separate API key and run this command inside the
running Bridge container to test authenticated Usenet readiness.

```sh
python3 -B /app/flodni_bridge.py --check-usenet
```

Add `--require-archive-key` if encrypted archives are required. Compare
the connection count and catalog quota with the
[Core reader](../deploy/usenet.md).

## A torrent submission returns busy or fails

For HTTP 503 with `Retry-After: 5`, wait at least five seconds and check
capacity before retrying. Eight jobs can fill the filing queue or, with
enforcement enabled, the separate readiness queue. For HTTP 200 with
`Fails.` and `X-Flodni-Torrent-Hint`, split the submission into batches
of at most eight new torrents. Check [admission rules](admission.md)
before resubmitting. The client might not retry automatically.

## A torrent stays at zero progress or goes on hold

With [readiness enforcement](readiness.md#torrent-readiness-enforcement),
`checkingDL` means Bridge is waiting to publish staging links. Check
Core's configuration, the token's `library` scope and the virtual mount.
A cold file can remain unavailable because the check uses local data only.
Bridge can start up to nine passes over 30 minutes once it has the mapping.

A `stoppedDL` hold requires manual review. Check the existing library and
Core before retrying. Filing may already have replaced a stub. Resubmitting
the same hash leaves the hold in place. Follow the recovery steps in the
[enforcement guide](readiness.md#torrent-readiness-enforcement).

## An NZB is paused or rejected

For a paused upload, investigate the interruption or temporary failure
first. An identical upload returns the held job ID. For a rejection,
check the reason before restarting Bridge because the detailed message
lives in memory. Only `article_missing` confirms a provider miss. See
[NZB uploads](admission.md#nzb-uploads) and [recovery](operations.md).

## A staged job never appears in the library

1. Check `content_path` for a torrent or `storage` in SABnzbd history
   for a completed NZB. Verify that the application
   can traverse staging and resolve the absolute link through its own
   virtual mount. Check its executable copy of
   [cloud-import](../../bridge/cloud-import) and the [shared paths](setup.md).
2. Run the [staging check](staging.md) with the same mounts and settings.
   It checks the journals and staging entries without opening media.
   Repeat when idle if jobs were changing during the scan.
3. Check import history in the application. Bridge reports **Unknown**
   when [client history checks](history.md#client-history-checks) are
   disabled or their result has expired. If a pack appears incomplete or
   a movie title looks wrong, review [episode and title matching](matching.md).

If an imported file fails during playback, continue with
[Core troubleshooting](../operations/troubleshooting.md).
