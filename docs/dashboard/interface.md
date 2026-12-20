# Dashboard interface

**Implemented in source.** [Service health](../../dashboard/web/app.mjs)
checks Dashboard itself. The viewer can inspect the running version, measure
the response time and repeat the check. The result says nothing about the
health of Core, Bridge or any provider. There are no management actions.

## Using the page

- Open `/` or `/#service-health`. Each visit to this view makes one
  same-origin request to `GET /api/version`. **Refresh view** repeats it.
  The page does not poll.
- Read **Response time** as the elapsed time in this browser, including
  the proxy, network and response parsing. **Last checked** uses the
  browser's clock. **Recent checks** shows up to ten results in this tab,
  newest first. Reloading clears them.
- Use **Find a view** to filter by group or title. Press Enter to open
  the first match, use the arrow keys to select a result or press Escape
  to dismiss the list. Filtering happens in the browser.
- The menu button collapses the desktop sidebar. On narrow screens it
  opens a modal drawer. Escape closes the drawer.
- **Auto** follows the system appearance. **Light** and **Dark** override
  it. The only preference saved is `flodni-dashboard-theme` in local
  storage. If storage is disabled the selection lasts for this page.

## Reading a failed check

| Result | Meaning |
| --- | --- |
| Sign-in required | Dashboard returned HTTP 401. Reload and sign in as viewer. |
| Access denied | HTTP 403. Check the proxy and origin settings. |
| Timed out | The check exceeded eight seconds. Retry with Refresh view. |
| Invalid response | Check that the route returns Dashboard version JSON. |
| Unavailable | The request failed or returned another unsuccessful status. |

Failed checks show no current version. The page never prints the response
body of a failed request, redirects to another endpoint or displays raw
exception text.

## Extending the shell

**Designed for additional views.** Only registered views appear in the
sidebar and search results. The first entry in `views` handles an empty or
unknown fragment. Add a local module with a named `view` export, import it
in [app.mjs](../../dashboard/web/app.mjs) and register it in display order.
Serve the module through the authenticated asset routes.

| Field | Contract |
| --- | --- |
| `id` | Unique lowercase, hyphenated fragment without the leading `#`. |
| `title`, `group` | Human-readable navigation and breadcrumb labels. |
| `icon` | Key in the local `icons` map for a 24 by 24 SVG path. |
| `render(container, { signal })` | Fill the supplied element. May return a promise. |

Return a short, privacy-safe result string from `render` for the shared
screen reader status region. Include a reason and a next step for handled
failures. An empty return announces a generic refresh. The shell reports
unhandled failures and ignores results from cancelled renders.

The shell gives each render a new container. A refresh or route change
aborts the previous signal. Pass it to requests, clean up timers and check
for cancellation before updating shared state. Use DOM text nodes for
data and the [shared stylesheet](../../dashboard/web/style.css) for layout.
Keep assets local and avoid inline scripts, inline styles and remote fonts.

From the repository root, run `node --test dashboard/web-test/*.test.mjs`.
The [tests](../../dashboard/web-test/shell.test.mjs) use synthetic responses
and exercise routing, filtering, appearance and failure labels.
