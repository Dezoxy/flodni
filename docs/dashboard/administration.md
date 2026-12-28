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

### Compare saved and running Core settings

**Last loaded by Core** compares the file at the last successful load with
the settings used by this process. It covers the Core form's numbers,
switches and log level. **Saved** means the file supplied the value.
**Default** means it was omitted or null. Core does not reread the file
when you open Settings. External edits appear only after a successful
reload or restart. Draft edits stay in the separate change preview.

- **Running** follows a reload. Core can adjust a value, for example by
  raising a small read-ahead budget to fit one chunk or using INFO for
  ERROR logging.
- **Startup** shows the setting at process start. **Pending restart**
  means the loaded value differs. The count includes Advanced fields.
  These are configuration values. They do not prove that a feature's
  prerequisites are met or that a cache has that much space available.
- **Prepare subtitle plans during warm on add** needs both the startup
  and loaded switches on. Turning it off takes effect on reload. Turning
  it back on works on reload if it was on at startup. Otherwise restart
  Core. **Switch** shows the combined setting. Preparation still requires
  warm on add and a working persistent subtitle cache on the mount.
- **Slots** and **Priority** separate the startup concurrency limit from
  the reloaded limit for new aggressive cache priority decisions.
- **Environment override** means the environment supplied the setting,
  even if it matches the file. The comparison flags address overrides
  without copying the addresses. It excludes paths and credentials.
  The token field separately indicates where a Plex token came from.

**Check overrides before every save.** The controls start with Core's
loaded configuration, which can include environment overrides. Saving the
whole form can write those values into the file even when you change only
another field. Environment overrides still win on reload. Blank token
fields keep the file credentials. To preserve a different fallback, check
the file and edit it directly instead.

If the comparison is unavailable, the original forms still work. Check
the file and startup settings before saving. GoStorm only reports its
editable snapshot. Its form cannot confirm what each reader has applied.

#### Optional admin response

Dashboard requests the comparison with the single header
`X-Flodni-Settings: compare` on `GET /api/admin/config`. It forwards this
fixed choice to Core's existing `GET /api/dashboard/admin/config` through
the same admin gate. Older clients and the service API receive the
unchanged response. A Core without this option returns the usual form.

The optional `effective_settings` object has two address override flags,
`gostorm_url_env` and `plex_url_env`, and a `fields` object keyed by Core
setting name. The two library IDs use `plex.library_id` and
`plex.tv_library_id`. Each entry contains `saved`, `saved_source`,
`running` and `source`. Both source fields accept `default` or `file`.
Only `source` can also be `env`. For master concurrency, `running` reports
the startup slots and the ordinary form field supplies the priority
limit. Dashboard checks exact keys, safe integers, booleans and fixed log
choices. It drops malformed comparison data or a comparison above 8 KiB.
Core omits the comparison if it would push the response over the original
1 MiB limit. The browser excludes the comparison from writes.

### Review changes before saving

Each form compares its own submission with the last loaded values. Choose
**Review changes** to jump to the preview above the save button. Select
a field there to return to its control, including advanced options. The
preview includes automatic changes such as switching off Adaptive Shield
when Smart Responsive Mode is off. Reverting an edit removes it. Invalid
input clears the preview until corrected. Editing and reviewing send no
requests. Paths, URLs and credentials stay out of the preview.

The preview cannot detect another administrator's edits or pending file
changes. A successful save confirms storage. Check activation separately.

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
