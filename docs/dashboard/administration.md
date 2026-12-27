# Dashboard administration

[Documentation](../README.md) · [Install Dashboard](install.md)

The normal Dashboard login grants read access. **Settings** also requires
an identity-aware proxy and a verified identity on Core's admin list.
The [access decision](../architecture/decisions/0026-dashboard-administration.md)
explains the split. Dashboard holds no Core administrator token.

## Enable Settings

1. Configure [scoped authentication](../deploy/authentication.md) on
   Core. Keep the existing Dashboard source token restricted to `read`.
   Configure [proxy identity](../deploy/authentication.md#proxy-signed-identity-idp-mode)
   with the Dashboard application's audience and a nonempty
   `auth_jwt.allowed_emails` list containing only administrators.
   Restart Core after changing the list or identity settings.
2. Keep the Core listener private. Configure the proxy to overwrite any
   client-supplied assertion with its signed identity header. Preserve
   Dashboard's Basic authorization and the browser's host, origin and
   fetch metadata. Protect both internal hops. Assertions and settings
   bodies can contain sensitive data. Disable request and response
   logging, including headers and bodies, and disable proxy caching.
3. Set both variables on Dashboard, using the public HTTPS origin with
   no trailing slash, lowercase host and no default port. Match the Core
   assertion header. Dashboard accepts `Cf-Access-Jwt-Assertion` or a
   custom `X-` header ending in `-Jwt` or `-Assertion`. Forwarding headers
   are excluded. Use a short name with letters, digits and hyphens.
   Restart Dashboard. Leave both unset for a viewer-only installation.

   ```sh
   DASHBOARD_ADMIN_ORIGIN=https://dashboard.example
   DASHBOARD_ADMIN_ASSERTION_HEADER=Cf-Access-Jwt-Assertion
   ```

4. In addition to the [viewer routes](contracts.md#http-contract),
   forward only the following exact paths and methods. Dashboard calls
   the corresponding fixed paths under `/api/dashboard/admin/` on Core.

   | Dashboard path | Methods | Purpose |
   |---|---|---|
   | `/api/admin/access` | GET | Check access without reading settings |
   | `/api/admin/config` | GET, POST | Load redacted Core settings or save changes |
   | `/api/admin/engine` | POST | Get or set torrent engine settings |
   | `/api/admin/restart` | POST | Request a Core restart |

5. Check with an ordinary viewer and an allowed administrator. Both
   should see monitoring views. Only the administrator should be able
   to load settings. An access check alone never authorizes a later
   operation. Core checks the signed assertion on every request.
   Keep the private service APIs outside this proxy.

Writes require a matching HTTPS Origin, same-origin fetch metadata
and JSON. Pass the original browser metadata through the proxy.
Dashboard limits the signed assertion to 16 KiB, settings requests and
responses to 1 MiB and the Core request to five seconds. Core login
failures become a denial at Dashboard. The proxy must never replay a
failed write automatically.

## Operate safely

Open **System → Settings**. Desktop layouts place Core and GoStorm side
by side. On small screens, scroll past Core for the engine settings.
Choose **Advanced** to see additional network options. **Find a setting**
matches labels, sections and keys. Use the arrow keys to browse results,
Enter to focus a field and Escape to clear the search.

The two forms cover all 37 previously visible controls. The engine
exposes only the 20 editable fields. It keeps private settings such as
the blocklist URL and certificate paths on the server. Each
form must load successfully before it can save. Core owns the SSD warmup
quota. Leave the Plex token blank to retain the stored credential.
Changing the Plex server address can require a replacement token.

### Review changes before saving

Each form compares its own submission with the last loaded values. Choose
**Review changes** to jump to the preview above the save button. Select
a field there to return to its control, including advanced options. The
preview includes automatic changes such as switching off Adaptive Shield
when Smart Responsive Mode is off. Reverting an edit removes it. Invalid
input clears the preview until corrected. Editing and reviewing send no
requests. Paths, URLs and credentials stay out of the preview.

The comparison cannot detect another administrator's edits or pending
file changes. A successful save confirms storage. Check activation separately.

- **Save Config** reloads Core configuration. Logging and read thresholds
  can change on reload. Restart Core separately for startup settings
  such as mount paths, the listener port and SSD quota. Environment
  overrides can still take precedence after a save.
- **Apply Settings** can affect new readers or new caches while existing
  ones retain their previous settings. Changes that rebuild GoStorm
  require confirmation and can interrupt playback. Private torrents
  still exclude DHT, PEX and public tracker fallback.

**Verify the Plex destination before saving.** With Dashboard Plex polling
enabled and readers open, Core can send the effective token to a changed
destination on the next active poll, before any restart. Environment
settings can override the saved URL or token. Re-entering a token does
not replace an environment token. The library client keeps the address,
token and section IDs from startup until Core restarts.

**GoStorm URL** must use a loopback host in scoped mode. Leave it blank
to keep the running value. For edits, use HTTP or HTTPS with `localhost`,
a full IPv4 address in `127.0.0.0/8` or IPv6 loopback. Core uses the
effective address on its next health check. An unreachable destination
can make that check fail before any restart. The library client keeps its
startup address until Core restarts.

**Master Concurrency** can affect aggressive cache priority the next time
Core enables it. The number of data request slots and the FUSE background
request limit change only after a Core restart.

### Warmup and restart impact

The engine preview uses Core's reported `warmup_dir` to explain precedence.
If Core settings are unavailable, check the file before restarting.

Core reads **Use Warmup Cache** and **Warmup files path** at startup.
When Core sets `warmup_dir`, that directory takes precedence and Core
ignores both engine controls. Otherwise, restart Core after changing
either control. Saving alone leaves the running Core cache unchanged.

Use a dedicated directory for **Warmup files path**. GoStorm can still
delete files there at startup and when removing torrents, even when
Core uses a separate `warmup_dir`. Keep media and backups elsewhere.

A restart can interrupt playback. Review the confirmation before
restarting Core or forcing a torrent engine change during a stream.
If Dashboard cannot confirm a save, reload and inspect the stored
settings before trying again. A failed settings write leaves the old
engine configuration active. If the engine cannot reconnect after saving,
the new settings remain on disk. Check the peer port and other network
settings before restarting Core. Keep a private recovery path with scoped
service tokens.

To disable administration, remove both Dashboard admin variables,
restart Dashboard and remove the extra proxy routes. Removing a person
from the admin list requires restarting Core. A missing assertion,
an empty list or a failed verification must leave administration closed.
