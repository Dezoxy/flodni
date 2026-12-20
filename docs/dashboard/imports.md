# Dashboard imports

**Implemented as a standalone view.** The
[Imports module](../../dashboard/web/imports.mjs) and its
[stylesheet](../../dashboard/web/imports.css) are ready for integration
under **Library**. The browser checks use a local shell and synthetic jobs.
This change does not register a route or deploy a service.

## Reading the snapshot

Opening Imports or using **Refresh view** requests `GET /api/bridge` once.
The view lists all returned jobs in Bridge order. If Bridge returns 200
of 231 jobs, the heading reports exactly that. Search and filters apply
only to those 200 rows. Combine a literal title search with application,
protocol, Bridge stage and client outcome. **Reset** clears all filters.
Refreshing also clears them. Filtering sends no requests.

- **In progress** means Bridge is preparing the release. Import is pending.
- **Staged** means Bridge prepared links. **Imported** requires matching
  [client history](../../bridge/README.md#client-history-checks). A job can
  be staged with an unconfirmed, unavailable or failed client outcome.
  Partial results cover some targets. Mixed results include both imports
  and failures.
- **On hold** distinguishes temporary errors and restarts. A failed
  NZB can show a specific rejection reason. Only an explicit missing
  article result supports that diagnosis.
- **No current jobs** requires a successful empty snapshot. HTTP 404
  means Bridge is disabled. HTTP 502 means Bridge is unavailable. Neither
  reports a job count.

This view has no background polling, persistent search history or job
actions. It shows current jobs only. It cannot establish historical
import rates or count individual episode imports.

Run `node --test dashboard/web-test/imports.test.mjs` from the repository
root for the [snapshot and filter tests](../../dashboard/web-test/imports.test.mjs).
