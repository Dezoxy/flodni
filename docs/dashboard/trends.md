# Import trends

**Implemented in source.** Open `/#trends` in the
[Dashboard](interface.md). The
[Import trends module](../../dashboard/web/trends.mjs) and its
[stylesheet](../../dashboard/web/trends.css) use the optional Bridge
`history` and `submissions` fields in `GET /api/bridge`. The view reads once
on entry or refresh. Changing selections uses the same snapshot.

- Choose **Today**, **7 days** or **30 days**. Each window ends with the
  partial UTC date reported by Bridge. Today begins at midnight UTC.
  Daily counters cannot give a rolling 24-hour total.
- **Staging and confirmed imports** pairs staging events with final
  confirmed job outcomes for each UTC date on a common scale. Select
  a day or use the left and right arrow keys to inspect both numbers.
  Home and End select the first and last dates. On small screens the
  30-day chart scrolls horizontally. A dash means no recorded event.
- The source selector above the comparison and the **By source** buttons
  filter both charts and the submission counts. The period also applies
  to the breakdown. A bar selection only changes the comparison readout.
- Choose **Jobs**, **Stages** or **Rows** and select an event above the
  chart. Select a Sonarr or Radarr source to isolate its torrent or Usenet
  activity. **All sources** restores the combined chart. **By source**
  keeps the totals for all four sources visible for comparison.
- Each **Daily trend** bar represents one UTC day. The lighter final bar
  marks today.
  Expand **Daily values** for exact dates and counts. A dash means no
  observations recorded. Restarts and disabled checks can leave gaps.
- Expand **Breakdown** below the chart and source totals to compare every
  event in the selected group across sources. The table highlights the
  chart's event and source and follows changes to the UTC window.

## Jobs by submission date

Choose **All selected days** or a UTC claim date. A job claimed on Monday
and imported on Tuesday updates Monday's result. Each real retry adds one
accepted job. A repeated submission that creates no new job adds nothing.
A dash means no record. Zero means no jobs in that outcome among the
recorded claims. Today is still in progress.

Pending includes jobs on hold and staged jobs awaiting removal. Only
the final history check after removal can confirm import. Failures also
include saved filing failures and NZB rejections. Partial and mixed
results stay separate. Disabled, unavailable or ambiguous checks can leave
an outcome unknown. See the
[Bridge definitions and limits](../bridge/history.md#jobs-by-submission-date).

The percentage divides confirmed imports by accepted jobs in the same
selection. It appears only when all recorded jobs resolved to imported
or failed and each source and day's accepted count agrees with the
independent new-job counter. A coverage gap can reflect a save across
midnight, an interrupted write or an older Bridge. Both records can miss
recent claims after a crash. Even when the totals agree, a percentage
describes recorded jobs only. The event charts remain independent.

## Reading the counters

**Jobs** counts new claims, including retries. Bridge records final client
outcomes after job removal. These can land on a later day than admission.
A confirmed import requires matching client history for every target.
Each failed job requires explicit failures for every target. Partial
results cover only some targets. Mixed results include both imports and
failures. Unknown means the evidence was missing or ambiguous. Unavailable
checks include dropped checks from a full queue.

The separate [removal counts](imports.md#since-bridge-started) reset on
restart. Neither elapsed time nor the difference between staged and
confirmed jobs tells you how many jobs were removed before staging.

The two bars for one date can describe different jobs. A client check
on a later date can confirm work staged before the selected period.
These totals cannot give an import percentage or a backlog.

**Stages** covers submissions, deduplication, admission and saved job
transitions. One job can contribute to several counters. A staging event
alone cannot confirm import. Bridge records NZB rejection totals without
a historical breakdown of rejection reasons.

**Rows** counts matching client history entries. A season pack can produce
many episode rows from one job. Avoid computing an import rate by dividing
row counts or final check results by jobs admitted that day.

A disabled Bridge, an unreachable service, missing history, busy counters
and degraded storage have separate messages. None displays a zero total.
An empty readable snapshot reports no recorded observations.

Run `node --test dashboard/web-test/trends.test.mjs` for synthetic checks.
