# Usenet

**Implemented in source.** Open `/#usenet` in the
[Dashboard](interface.md). The
[Usenet module](../../dashboard/web/usenet.mjs) requests `GET /api/core`
and `GET /api/bridge` on entry and manual refresh. Core alone repeats
every two seconds while visible. The requests run independently and
time out after eight seconds. Hiding the tab cancels pending requests.
Returning checks Core and retries an interrupted Bridge request. A
completed Bridge response stays until manual refresh or leaving the view.
Core updates preserve the selected chart and expanded warmup counters.

## Reading Core

- **Local readiness** means the library opened. Startup or catalog issues
  can leave it degraded while ready. The connection limit is configured.
  Zero means unknown. This view makes no provider requests and cannot
  confirm article availability or successful playback.
- **Catalog** compares known manifest and temporary file bytes with the
  configured quota. **Window cache** compares allocations with its own
  limit. Unknown usage has no bar. Counters stay hidden for components
  that are disabled or unavailable.
- **Warmup** shows the current queue, in-flight work and pause state.
  Estimated bytes cover attempted fetches. Fetched bytes count returned
  decoded payloads. The cache and warmup event counters accumulate since
  Core started. Expand **More warmup counters** for additional outcomes.

## Reading Bridge

Choose today, seven days or thirty days. All windows include the current
partial day according to Bridge's UTC date. Seven days is the default.
Choose a category to see daily counts for Sonarr and Radarr combined.
Expand **Daily counts** for exact figures under a chart.

The five categories have different units. NZB rejections and holds count
saved transitions. Admission failures count failed submissions. Failed
client jobs count final failed outcomes separately from mixed and partial
results. A single job can generate several failed history rows. Do not
add these categories together.

A zero means no observations recorded for that event. Client checks can
be disabled and counters can have gaps. Missing, busy or degraded history
has no totals. Daily records contain no rejection reasons. A rejection
alone cannot establish that an article is missing.

From the repository root, run
`node --test dashboard/web-test/usenet.test.mjs` to exercise the
[synthetic tests](../../dashboard/web-test/usenet.test.mjs).
