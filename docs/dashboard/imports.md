# Dashboard imports

**Implemented in source.** Open `/#imports` in the
[Dashboard](interface.md). The
[Imports module](../../dashboard/web/imports.mjs) and its
[stylesheet](../../dashboard/web/imports.css) display the current Bridge
snapshot under **Library**.

## Reading the snapshot

Opening Imports or using **Refresh view** requests `GET /api/bridge` once.
If Bridge returns 200 of 231 jobs, the heading reports exactly that.
Search, quick filter counts and filters cover only the 200 loaded jobs.

When Bridge supplies [journal status](../bridge/dashboard.md#current-journal-status),
the aggregate counts include **all** current jobs. Check the UTC time,
Bridge Usenet availability and client history setting alongside the
groups. Filtering titles leaves these totals unchanged. Without this
extension, Dashboard cannot infer full counts from a truncated list.
See [Import trends](trends.md) for historical outcomes.

**All** lists jobs in the following order. Within each group, jobs keep
their Bridge order. Choose a quick filter to isolate one group.

1. **Failed or mixed** includes Bridge failures and staged jobs where the
   client reports a failed or mixed result.
2. **On hold** lists jobs paused by Bridge.
3. **In progress** lists jobs Bridge is preparing.
4. **Unresolved** includes unknown stages and staged jobs with a partial,
   unconfirmed or unavailable client result.
5. **Imported** requires confirmation from client history.

Combine any quick filter with a literal title search, application,
protocol, Bridge stage and client outcome. Quick filter counts stay
fixed as you narrow the list. **Reset** or **Refresh view** clears all
filters. Filtering sends no requests.

- **In progress** means Bridge is preparing the release. Import is pending.
- **Staged** means Bridge prepared links. **Imported** requires matching
  [client history](../bridge/history.md#client-history-checks). A job can
  be staged with an unconfirmed, unavailable or failed client outcome.
  Partial results cover some targets. Mixed results include both imports
  and failures.
- **On hold** distinguishes torrents waiting for readiness confirmation
  from Usenet jobs paused by temporary errors or restarts. A failed
  NZB can show a specific rejection reason. Only an explicit missing
  article result supports that diagnosis.
- **No current jobs** requires a successful empty snapshot. HTTP 404
  means Bridge is disabled. HTTP 502 means Bridge is unavailable. Neither
  reports a job count.

This view has no background polling, persistent search history or job
actions. It shows current jobs only. It cannot establish historical
import rates or count individual episode imports.

Run `node --test dashboard/web-test/imports.test.mjs` from the repository
root for the [filter tests](../../dashboard/web-test/imports.test.mjs).
