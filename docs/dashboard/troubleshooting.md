# Troubleshoot Dashboard

[Dashboard](../../dashboard/README.md) · [Documentation](../README.md)

Open **Service health** at `/#service-health` and choose **Refresh view**.
Check Dashboard, Core and Bridge separately. **Online** means the service
returned a valid version. Playback and imports need separate checks.
Keep credentials, titles and raw responses out of logs and issue reports.

## Dashboard will not start

Check the [listener and password file](install.md#private-listener-and-login).
The process needs a free listen address and read access to the password
file. For each [optional source](install.md#optional-sources), supply both
the URL and token file or leave both unset. Check for reused credentials
and invalid token formats. Dashboard reads the files at startup.

Use the proxy's private `GET /healthz` check to confirm the process
responds. This check contacts neither source. Keep the listener private.

## Sign-in repeats or access is denied

- **401** — Sign in as `viewer` with the Dashboard password. The proxy
  must forward exactly one `Authorization` header. If you replaced the
  mounted password file, [recreate Dashboard](install.md#diagnose-and-roll-back)
  to read the new file and try a fresh private browser session.
- **403** — Open the dedicated HTTPS origin directly. Confirm the proxy
  preserves the original `Host`, including a nondefault port, and passes
  `Origin`, `Referer` and `Sec-Fetch-Site` unchanged.

## The page opens but a view fails to load

Check the proxy's list of [allowed paths](contracts.md#http-contract)
against the installed version. Each view loads its own modules and styles
on demand. Serve exact GET paths on the same origin without query strings.
The browser handles fragments such as `#playback` locally.

## Core or Bridge is missing

Compare the [failed check](interface.md#reading-a-failed-check) with the
other service's result. Each source works independently.

- **Not configured (404)** — Check the proxy route, then the source URL
  and token file settings. An omitted source is valid.
- **Unavailable (502)** — Retry after other requests finish. Check the
  private origin, reachability and support for `GET /api/dashboard/v1`.
  Core needs a dedicated `read` token. Bridge needs its
  [Dashboard API](../bridge/dashboard.md) enabled on a private listener
  and its own Dashboard token. Setting `BRIDGE_UI_PORT` alone leaves
  the listener off. See the [migration guide](../bridge/status.md).
- **Movies or TV fails while Core is online** — Retry one list at a time.
  Both share one request slot. Review the
  [library limits](library-api.md#limits-and-failures) for large lists.

## Playback counts files but shows no details

Select **All** and expand the unconfirmed group. Scans can open files.
Core hides individual sessions when authentication is off, and older
versions may return only the total. For missing player details, check
[Plex matching](playback-api.md#optional-plex-sessions) on Core.

The [pump marker](playback.md#reading-each-file) requires Dashboard
source `2026.12.5` or later and a torrent row with a valid pump position from
Core. It is absent from `dashboard-v2026.12.4`. A missing marker alone
cannot establish a stall.

## Cache shows a dash or a missing filesystem bar

Expand [Cache diagnostics](cache.md#disk-activity). A dash indicates
an unavailable measurement. A filesystem bar needs a verified sample
at most 90 seconds old. A managed cache quota alone cannot tell you
how much space is available on the volume.

## Imports shows staged jobs without an import outcome

Choose **Refresh view** in [Imports](imports.md). Bridge can stage links
before Sonarr or Radarr imports them. Check the
[Bridge troubleshooting guide](../bridge/troubleshooting.md) for missing
client history, held jobs and path mismatches.
