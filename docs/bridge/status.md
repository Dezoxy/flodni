# Move Bridge status to Dashboard

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

<a name="read-only-status-page"></a>

**Breaking change in source.** Bridge no longer serves an HTML page or
accepts HTTP Basic credentials on its optional listener. Use
[Flodni Dashboard](../../dashboard/README.md) for browser access. Sonarr
and Radarr keep their existing download clients, ports and credentials.

**Check viewer access before connecting Bridge.** The former page showed
counts only. Every Dashboard viewer can see release titles through
`GET /api/bridge` and can load the entire screened backlog through
`GET /api/bridge/imports`. If those viewers should not see titles,
leave Bridge disconnected and use the local
[daily counts](history.md#daily-bridge-counts) for historical totals.

## Find the same information

- Open [Imports](../dashboard/imports.md) at `/#imports`. **All Bridge
  jobs** shows the UTC sample time, Usenet state and client history
  setting. Expand **Job breakdown** for groups by application, protocol,
  stage, hold reason and import outcome. The totals cover both journals.
  Search and filters start with up to 200 titles. Choose **Load all jobs**
  to search both journals. **Refresh view** restores the initial limit.
- **Staged** means Bridge prepared links. Use optional
  [client history checks](history.md#client-history-checks) to confirm
  import. Cached results expire after five minutes.
- Open [Import trends](../dashboard/trends.md) at `/#trends` and choose
  **30 days** for today and the previous 29 UTC dates. **Jobs** shows
  final client outcomes and **Rows** counts matching history entries.
  One season pack can contribute one job and several episode imports.

## Migrate

1. Choose compatible builds by capability. Dashboard must support the
   full job breakdown and Import trends. Bridge must supply
   [journal status](dashboard.md#current-journal-status) and
   [history](dashboard.md#dashboard-history). Older builds can display
   a title list without the full breakdown. Verify the release notes
   and image digests for both services. Keep the previous digests and
   configuration for rollback.
2. [Install Dashboard](../dashboard/install.md) behind its own private
   HTTPS origin with a unique viewer password. Remove any public routes
   and proxy rules to the old Bridge page. Keep both Bridge ports private.
   Never forward browser requests to the Bridge API listener.
3. Follow the [Bridge upgrade precautions](operations.md). Deploy the
   API-only Bridge build without the `KEY_DIR/bridge-ui-password` mount.
   Enable the [private API](dashboard.md) with `BRIDGE_DASHBOARD_API=1`,
   a separate `BRIDGE_UI_PORT`, a suitable `BRIDGE_UI_BIND` and a dedicated
   `KEY_DIR/bridge-dashboard-token`. Keep the old password separate for
   rollback. Never reuse it as a bearer token.
4. [Connect Dashboard](../dashboard/install.md#optional-bridge) to that
   private listener. Restart Dashboard and check Bridge in **Service
   health**. Verify the total and hold reasons in **Imports** and the
   30-day window in **Import trends**. A missing or degraded history
   snapshot can leave current jobs available.

## Disable or roll back

To disconnect Bridge, unset both `DASHBOARD_BRIDGE_URL` and
`DASHBOARD_BRIDGE_TOKEN_FILE` and restart Dashboard. Unset
`BRIDGE_DASHBOARD_API` or set it to `0` and restart Bridge. With this
build, `BRIDGE_UI_PORT` alone opens no listener.

For a binary rollback, follow [recovery precautions](operations.md).
Stop the new Bridge instance before restoring the previous image and
configuration. On older builds, setting `BRIDGE_UI_PORT` can start the
HTML listener even when the API is off. Restore its dedicated password
mount before startup or unset the port and disable the API. Keep public
routes closed. Verify the download clients and existing library links.
