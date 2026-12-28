# Dashboard interface

**Implemented in source.** The [viewer](../../dashboard/web/app.mjs)
opens at `/` behind Dashboard authentication. The binary serves the shell
and [embedded assets](../../dashboard/assets.go) on exact paths. Only the
selected view loads its own assets and requests data. A configured
Dashboard also checks administrator access on load outside
[screen sharing mode](#screen-sharing). The Settings link appears only
after successful verification.

## Using the page

Open `/` for Overview. Its heading reads **Screening Room**. Use
**Overview** in navigation and search. Each fragment selects a view
in the browser.

| Group | View | Fragment | Data on entry |
| --- | --- | --- | --- |
| Monitor | [Overview](overview.md) | `/#overview` | Core summary |
| Monitor | [Live network](live-network.md) | `/#live-network` | Core summary |
| Monitor | [Playback](playback.md) | `/#playback` | Core summary |
| Monitor | [Reliability](reliability.md) | `/#reliability` | Core playback history |
| Monitor | [Cache](cache.md) | `/#cache` | Core summary |
| Monitor | [Usenet](usenet.md) | `/#usenet` | Core and Bridge summaries |
| Monitor | [Import trends](trends.md) | `/#trends` | Bridge history |
| Library | [Movies and TV](movies-tv.md) | `/#movies-tv` | Selected Core list only |
| Library | [Imports](imports.md) | `/#imports` | Current Bridge jobs and process counters |
| System | Service health | `/#service-health` | Dashboard version and both summaries |
| System | [Settings](administration.md) | `/#settings` | Core and engine settings for authorized administrators |

- Overview, Live network, Playback, Cache and Usenet request Core every
  two seconds while visible and [updates are running](#pause-updates).
  A pending check skips the next tick. Hiding the tab cancels outstanding
  checks. Returning starts a new check unless updates are paused.
  Core normally samples the swarm every 15 seconds. The age shown at
  refresh describes that sample.
- [Cache](cache.md) uses the same Core request for engine memory, wait
  counts and the last hour of read-ahead and pump samples. Expand the
  sample log for a text alternative to the chart.
- Usenet loads Bridge data separately on entry and manual refresh.
  The other views refresh manually. **Refresh view** repeats the current
  requests. Leaving a view cancels pending requests and stops polling.
- Service health checks `GET /api/version`, `GET /api/core` and
  `GET /api/bridge` concurrently. The overall status and any failures
  appear first. The summary counts unconfigured sources separately from
  failures. Each service shows its status and version as soon as its
  request finishes. Online means the API returned a valid version.
  Provider availability and playback remain untested.
- Read **Browser time** as the elapsed time in this browser, including
  the proxy, network and response parsing. **Last checked** uses the
  browser's clock. Expand **Recent checks** for up to ten individual
  results in this tab, newest first. Reloading clears them.
- **Server timing** shows the
  [route history](contracts.md#service-health) shared by Dashboard
  viewers. P95 measures the 95th percentile in milliseconds across the
  latest 64 attempts per row, including failures. **Last success** uses
  local time and can predate those samples. A row with no samples has no
  measured latency. Restarting Dashboard clears the history.
- **Bridge summary and import pages** shares one history. Each page of
  [Load all jobs](imports.md) contributes a separate timing. An expired
  or replaced snapshot returns HTTP 409 and counts as an **Upstream
  response** even when Bridge is online.
- Read each strip left to right. Empty blocks have no samples. A number
  counts failures in up to eight attempts, with the newest block on the
  right. Select a row or press Enter or Space on its heading for the
  breakdown by cause. The snapshot can precede this browser check.
  Missing diagnostics leave browser checks available.
- Use the button beside the Flodni logo to collapse the desktop sidebar
  to icons. Select it again to restore the labels. At 760 pixels or less,
  the bottom bar links to Overview, Playback, Live network and Imports.
  **More** opens the full navigation and appearance controls, including
  Settings for verified administrators. Press Escape or use the close
  button to dismiss the drawer.
- Use **Find a view** to filter by group or title. On mobile, tap the
  search icon. On either layout, press Ctrl+K or Command+K to focus the
  search field. Press Enter to open the first match, use the arrow keys to
  select a result or press Escape to dismiss the list. Filtering happens
  in the browser.
- At 1100 pixels and wider with a mouse or trackpad, the sidebar, controls,
  charts and rows use a compact layout. Body text scales with the browser
  font setting and defaults to 14 pixels. The toolbar and content share a
  centered column up to 110 rem wide. Touch-first devices keep the roomier
  layout and the 100 rem limit.
- Service health switches from three cards across to stacked cards when
  space is tight. Recent checks keeps all four columns visible, including
  the check time.
- Dashboard starts in **Dark** unless the browser has a saved preference.
  **Auto** follows the system appearance. **Light** and **Dark** override
  it. Local storage keeps `flodni-dashboard-theme` and an administrator's
  Simple or Advanced preference in `flodni-dashboard-settings-mode`.
  If storage is disabled the selection lasts for this page.

## Screen sharing

Open `/#share` before presenting to start with totals only. To switch an
open Dashboard tab, choose **Screen sharing** in the sidebar or under
**More** on mobile. Check for **Screen sharing on** before sharing the
tab. This does not start a broadcast or protect other tabs, browser
history, developer tools or notifications. The browser still receives
the usual authenticated API responses. Share only the Dashboard tab.

Entering this mode stops polling, cancels pending reads, releases artwork
and replaces the current view with a fresh summary. It drops the paused
sample, pinned comparison, detailed results and searches. It also removes
Settings and its forms. Save changes first. The button warns before
leaving Settings, but following a sharing link switches immediately.
Previously sent requests can still complete on the server.

- Use the regular navigation links to switch summaries. For example,
  `/#share/playback` opens Playback directly. It counts sessions and
  local reads, without identifying people or attributing buffering.
- **Refresh view** requests a new snapshot. The receipt time uses the
  browser clock. Source measurements can be older. Usenet shows Core
  window cache counts. Imports uses the Bridge summary without fetching
  backlog pages. Movies and TV starts with movies. Choose **Show TV
  totals** for a separate scan. Refresh and retry keep the selected type
  until you leave the view or exit screen sharing.
- **Copy summary** writes just the fixed heading, metric labels and
  integer totals to the clipboard. If the browser denies access, select
  and copy the displayed text. Review the counts before sending them.
  An unavailable summary has no copy button.

The mode stays on across navigation and reloads. The URL fragment keeps
the shared view and a tab flag in session storage also protects earlier
links. With storage blocked, keep the shared URL for a fresh load.
Choose **Exit** and confirm only after you stop presenting. This reveals
the regular view and checks administrator access again when configured.

## Pause updates

Choose **Pause updates** to inspect a sample. The toolbar shows **Paused**
and the local time the browser received the displayed Core summary. With
no valid summary it shows **No Core sample**. Individual measurements can
be older. Usenet shows its separate Bridge receipt time above the Bridge
panels when those measurements are available.

Pausing cancels in-flight checks and freezes rates, warning deadlines
and motion. Filters, details and chart controls keep working. Hiding and
showing the tab leaves the sample paused. This affects only the current
view in this tab. The services continue running.

- **Update once** replaces **Refresh view** while paused. It checks each
  source once and stays paused. Wait for the check to finish before
  requesting another. Failed checks show the source error.
- **Resume** immediately checks Core and restarts the two-second schedule.
  Usenet retries an interrupted initial Bridge check if needed. The
  display stays frozen until the Core check returns.

Use Tab to reach the buttons and Enter or Space to activate them.
Switching views or reloading clears the pause. The browser saves no
snapshot or pause preference.

## Compare two samples

Choose **Pin baseline** on Overview, Playback, Live network, Cache or
Usenet. On narrow screens look for the pin next to search. The panel
compares [Core traffic totals](traffic.md#totals-and-gauges) for torrent
and Usenet downloads and for delivery through FUSE. These totals cover
the entire Core process, including scans and rereads. Selecting a file
or changing a chart range leaves them unchanged.

The panel estimates each sample's local time by subtracting its reported
age from the time the browser received it. A later sample shows how many
bytes each counter gained. A measured **0 B** means the total stayed the
same. While paused, use **Update once** to compare without resuming polls.

Pinning needs all four counters, Core version and uptime, and a timed
traffic sample. The reported age plus the request time must be at most
six seconds. A failed or missing sample, a counter reset, a version
change or timing that cannot rule out a restart stops the comparison.
Hiding the tab while polling also interrupts it. Choose **Replace
baseline** on a valid sample to start again.

**Clear** dismisses the comparison. Switching views or reloading also
clears it. The browser keeps the baseline in memory for this view only.
Pinning, replacing and clearing it send no requests.

## Reading a failed check

| Result | Meaning |
| --- | --- |
| Sign-in required | Dashboard returned HTTP 401. Reload and sign in as viewer. |
| Access denied | HTTP 403. Check the proxy and origin settings. |
| Timed out | The check exceeded eight seconds. Retry with Refresh view. |
| Not configured | The optional Core or Bridge route returned HTTP 404. |
| Invalid response | Check that the route returns JSON with a supported version. |
| Unavailable | The request failed or returned another unsuccessful status. |

Failed checks show no current version. The page never prints the response
body of a failed request, redirects to another endpoint or displays raw
exception text.

## Extending the shell

**Designed for additional views.** Only registered views appear in the
sidebar and search results. The first entry in `views` handles an empty or
unknown fragment. For each new view, add a module with a named `view`
export. Register `moduleView(id, title, group, refresh)` in display order
in [app.mjs](../../dashboard/web/app.mjs) and add a matching icon. Embed
and register both `/<id>.mjs` and `/<id>.css` on authenticated asset
routes. The loader uses registry constants for both names.

| Field | Contract |
| --- | --- |
| `id` | Unique lowercase, hyphenated fragment without the leading `#`. |
| `title`, `group` | Human-readable navigation and breadcrumb labels. |
| `icon` | Key in the local `icons` map for a 24 by 24 SVG path. |
| `refresh` | Toolbar label. Defaults to manual refresh. Use `coreRefresh` for the shared polling controls. |
| `render(container, { signal })` | Fill the supplied element. May return a promise. |

Return a short, privacy-safe result string from `render` for the shared
screen reader status region. Include a reason and a next step for handled
failures. An empty return announces a generic refresh. The shell reports
unhandled failures and ignores results from cancelled renders.

For manual refreshes, [Imports](imports.md#keep-your-place) registers a
capture function with `onRefresh`. The next render receives its result as
`previous`. Navigation discards the function without capturing the view.

The shell gives each render a new container. A refresh or route change
aborts the previous signal. Pass it to requests, clean up timers and check
for cancellation before updating shared state. Use DOM text nodes for
data and the [shared stylesheet](../../dashboard/web/style.css) for layout.
For polling views, pass the render context's `updates` to `watchVisible`.
Use `updates.now()` for local inspection and `updates.after()` for display
deadlines so pausing also freezes those values. Use real time to validate
incoming samples. Keep assets local and avoid inline scripts, inline
styles and remote fonts.

From the repository root, run `node --test dashboard/web-test/*.test.mjs`.
The [tests](../../dashboard/web-test/shell.test.mjs) use synthetic responses
and exercise routing, filtering, appearance and failure labels.
