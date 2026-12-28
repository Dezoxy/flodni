# Dashboard imports

**Implemented in source.** Open `/#imports` in the
[Dashboard](interface.md). The
[Imports module](../../dashboard/web/imports.mjs) and its
[stylesheet](../../dashboard/web/imports.css) display the current Bridge
snapshot under **Library**.

## Reading the snapshot

Opening Imports requests `GET /api/bridge` once. **Refresh view** repeats
that single request until you load the whole backlog.
If Bridge returns 200 of 231 jobs, the heading reports exactly that.
Search, quick filter counts and filters initially cover those 200 jobs.

Choose **Load all jobs** to take a fresh snapshot of both journals. Watch
the progress or choose **Cancel** to keep the original list. When every
page checks out, search, filters and sorting apply to the entire snapshot.
Your current choices still apply. The title field searches only displayed
text, including the literal label **Hidden title**. Equal titles remain
separate jobs. Larger results show up to 50 jobs at a time. **Previous**
and **Next** move through matches without more requests. The range shows
how many matches remain after this page.

After a successful full load, **Refresh view** reads a fresh set of pages.
Choose **Use sample** to return to a single request. Canceling the initial
expansion leaves the sample in place. If a full refresh fails or you
cancel it, Dashboard drops the old list and partial results. The next
refresh starts with the sample. Another load can replace the snapshot,
even from a different browser. Check the
[proxy path](install.md#private-listener-and-login) and
[Bridge page support and limits](../bridge/dashboard.md#full-import-pages)
if failures persist. Older Bridge versions still provide the initial list.

When Bridge supplies [journal status](../bridge/dashboard.md#current-journal-status),
the aggregate counts include **all** current jobs. Check the UTC time,
Bridge Usenet availability and client history setting alongside the
stage counts. Expand **Job breakdown** for each combination of app,
protocol, stage, hold reason and import outcome. Filtering titles leaves
these totals unchanged. Without this extension, Dashboard cannot infer
full counts from a truncated list.
See [Import trends](trends.md) for historical outcomes.

**Age** runs from Bridge admission to snapshot time, rounded down to
seconds, minutes, hours or days. Refresh to update it. **Age 0s** means
the job arrived during the snapshot second. A new Usenet retry starts
its own clock. A duplicate submission keeps the existing age. Bridge
keeps Usenet admission times only in memory, so restored Usenet jobs
show **Age unknown** after restart. Missing, invalid or future times
and older snapshots can also leave age unknown.

Age does not measure time since staging. **Oldest first** sorts by
admission age, with unknown ages last. Ties keep their Bridge order.
The button appears when at least one loaded job has a known age.

Read the three [stage times](../bridge/dashboard.md#import-stage-times)
in **Details** to see where a job spent time.

- **Admission** includes receiving the upload and saving the new claim.
- **Staging** includes time in the worker queue and readiness checks.
  **So far** means preparation was still underway at refresh. A hold or
  failure has no completed staging time.
- **Confirmation** begins when Bridge saves the staged release. **Waiting**
  means a recent client history check matched the targets without a
  result. A measured duration ends when Bridge first saw every target
  imported or every target failed. Polling delay is included. The actual
  import could have happened earlier.

**0 ms** means less than one millisecond. **Unknown** can mean an older
Bridge, a restored job or insufficient evidence. Disabled, stale,
partial or mixed history leaves confirmation time unknown. Refresh to
update waits. An accepted retry starts new measurements.

When client history identifies the grabbed targets, each staged row
shows how many movies or episodes were imported, failed or remain
unconfirmed. For example, one matched import and one explicit failure
across three grabbed episodes gives **Mixed** with one unconfirmed.
One import and no failures gives **Partial**. Ignored events count
separately. Several can refer to the same episode, even one that was
later imported. Ignored events alone leave the job **Unconfirmed**.
A pack’s bar shows the share imported, failed and still unconfirmed.
Ignored events never add a segment. If history is missing, ambiguous
or stale, the row omits these counts.

With [live queue reasons](../bridge/history.md#live-queue-reasons)
enabled, choose **With queue reasons** to narrow the loaded list.
The button appears only when a job has a recent match. **Import blocked**
means Sonarr or Radarr reported a block. Check that application's queue
for its explanation. **Import pending** means the client still expects
import work and can appear after an attempt. Neither label establishes
success or failure. The row stays **Unconfirmed**.

Bridge expires queue evidence after 60 seconds. Use **Refresh view**
to read a new snapshot. A missing label can mean an incomplete match,
an expired check or a disabled setting. It does not show that the
client queue is empty.

Choose **With ignored events** to see jobs with at least one attributed
event. Its count covers loaded jobs with that evidence. If no loaded job
reports target counts, the button is absent. Combine it with **Unresolved**
to review unconfirmed imports or **Imported** to see jobs that succeeded
despite ignored events.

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
fixed as you narrow the list. **Reset** clears all filters and restores
the default order. Filtering and sorting send no requests.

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
actions. It cannot establish historical import rates or count individual
episode imports.

## Keep your place

Use **Refresh jobs** beside the result count while reading a long list.
Press Ctrl+Enter or Cmd+Enter with focus in the job list or its filters
to refresh without leaving the keyboard.

Like **Refresh view**, these controls keep the literal search, filters,
sort and current page when possible. Dashboard follows the focused row
or the first row below the refresh button when Bridge can still identify
it. If the row no longer matches, the list keeps the scroll position
where possible. Moving focus during a request takes priority over
restoring a control.

Select an underlined release with a click, Enter or Space. A check mark
and the selection summary identify the chosen job. Selecting another
release replaces it. Use **Clear selection** to stop following it.

After a successful refresh, the summary counts changed client outcomes
among uniquely matched jobs across the loaded pages. **Changes only**
narrows the list to those rows. It stays on even when no outcomes change.
Press it again or choose **Reset** to show unchanged jobs. Each highlighted
result includes its previous label. A change to **Unavailable** can mean
evidence expired. It does not establish that the import failed.

Matching requires the same visible title, application, protocol and
unique [attempt marker](../bridge/dashboard.md) in both lists. A title
or admission time alone cannot identify a job. A retry, missing job,
hidden title, ambiguous marker or Bridge restart can clear the selection.
Older sources still support search, filters and sorting.

Dashboard keeps this context only in page memory. Leaving Imports,
[entering screen sharing](interface.md#screen-sharing), reloading the
page or a failed refresh clears it. An access refusal or
expired batch also prevents any comparison with the next result. If
Dashboard restarts and the browser silently signs in to the same Bridge,
the page cannot distinguish this from a normal refresh.

## Since Bridge started

Optional process counts reset when Bridge restarts. A missing group or
protocol means the snapshot has no evidence for it.

**Removed before staging** counts explicit, saved removals of eligible
in-progress jobs by protocol. It excludes removals after staging. A hold,
failure, old age or disappearance alone cannot establish a removal.
This counter cannot tell you who requested removal or why.

**Mounted checks sampled** compares successful checks with completed
checks in each pass. A pack contributes at most one result per pass.
**No results** means there is no denominator. The slot meter shows how
many of eight observation slots are occupied at snapshot time, including
up to four waiting for a follow-up. Expand **Mounted checks and capacity**
for passes started, results, refusals and skipped follow-ups. These
aggregate counters cannot explain an individual job’s readiness.

When Bridge supplies [details](../bridge/dashboard.md#mounted-activity),
**Unavailable by reason** splits each pass's unavailable checks into
playback guards, missing verified headers, helper failures and the
unclassified remainder. An older Core can leave all reasons unclassified.
**Discarded** counts scheduled passes dropped when a job was removed
or replaced, even before a first read. These do not count as completed
checks. Older Bridge snapshots can omit the breakdown and discard counts.

In mounted observation mode only, a busy, timed out or unavailable check
can get one follow-up at least 60 seconds later. Removed or replaced jobs
can leave a pass without a result. The follow-up group covers a subset
of initial checks. It cannot establish readiness for all staged jobs,
confirm an import or show how many jobs were abandoned.

Run `node --test dashboard/web-test/imports.test.mjs` from the repository
root for the [filter tests](../../dashboard/web-test/imports.test.mjs).
