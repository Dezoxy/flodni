# Read-only status page

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

The optional page groups current jobs by application, protocol, stage
and import outcome. Paused Usenet jobs show a fixed hold reason when
available. **Staged** means Bridge prepared links. **Library import**
shows the latest cached [client history check](history.md#client-history-checks)
for that exact staged job. Without a result, when it expires after five
minutes or while checks are off, import stays **Unknown**. **Unavailable**
means the worker could not obtain usable history.

The **Client history totals** section covers today and the previous 29 UTC
days across both applications. Each final check adds one job outcome.
Matching history rows count separately, so a season pack can contribute
one imported job and several episode imports. Disabling checks preserves
previous totals. A busy or degraded counter store makes the totals
unavailable while the current job table remains usable.

**Refresh** reads in-memory snapshots only. It samples each journal
separately, makes no requests to Sonarr, Radarr or Flodni and adds no
counts. The page shows neither job names nor identifiers. Removed jobs
leave the current table before their final checks finish.

1. Mount a dedicated password at `KEY_DIR/bridge-ui-password`. Use a
   unique random value. Bridge refuses an empty password, the download
   password or the active SAB key. Leave `BRIDGE_UI_PORT` unset to keep
   the page disabled when the dashboard API is off. No template or
   additional secret is then required.
2. Set `BRIDGE_UI_PORT` to a separate port, for example `8081`. The
   default loopback bind suits a proxy in the same network namespace.
   For a separate proxy container, bind explicitly to Bridge's private
   address on the proxy network. Use `BRIDGE_UI_BIND=0.0.0.0` only if all
   container interfaces are isolated from untrusted clients. Do not
   publish the port. Restrict access to the trusted proxy.
3. Serve a dedicated HTTPS origin through that proxy. Forward only
   `GET /` without a query and pass the `Authorization` header unchanged
   to the status port. Keep the download API on its private listener.
   Disable proxy caching and credential logging. Configure request time
   limits and login rate limits there. HTTP Basic credentials travel in
   cleartext between proxy and Bridge, so keep that hop private.
4. Sign in as `viewer` with the dedicated password. The page sets no
   cookie and offers no management actions. Browsers can remember Basic
   credentials. Close the private browser session after use.

An invalid enabled configuration or a failed status bind stops startup.
The page handles one request at a time with a five-second socket timeout.
If either journal lock is busy, the page can return HTTP 503. Refresh
later. The download API continues serving on its own listener.
