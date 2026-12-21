# Import trends

**Implemented in source.** Open `/#trends` in the
[Dashboard](interface.md). The
[Import trends module](../../dashboard/web/trends.mjs) and its
[stylesheet](../../dashboard/web/trends.css) use the optional Bridge
`history` field in `GET /api/bridge`. The view reads once on entry or
refresh. Changing selections uses the same snapshot.

- Choose **Today**, **7 days** or **30 days**. Each window ends with the
  partial UTC date reported by Bridge. Today begins at midnight UTC.
  Daily counters cannot give a rolling 24-hour total.
- Choose **Jobs**, **Stages** or **Rows** and select an event above the
  chart. Select a Sonarr or Radarr source to isolate its torrent or Usenet
  activity. **All sources** restores the combined chart. **By source**
  keeps the totals for all four sources visible for comparison.
- Each bar represents one UTC day. The lighter final bar marks today.
  Expand **Daily values** for exact dates and counts. A dash means no
  observations recorded. Restarts and disabled checks can leave gaps.
- Expand **Breakdown** below the chart and source totals to compare every
  event in the selected group across sources. The table highlights the
  chart's event and source and follows changes to the UTC window.

## Reading the counters

**Jobs** counts new claims, including retries. Bridge records final client
outcomes after job removal. These can land on a later day than admission.
An unknown result means the evidence was missing or ambiguous. Unavailable
checks include dropped checks from a full queue.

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
