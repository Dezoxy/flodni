# Playback reliability

[Dashboard](interface.md) · [Documentation](../README.md)

**Implemented in Dashboard source.** Open **Monitor → Reliability** at
`/#reliability`. It reads the [Core summary](core.md) once on entry or
**Refresh view**. This view needs a Core version that supplies optional
`playback_history` and allows session visibility. The authenticated
`GET /api/core` request is the same one used by [Playback](playback.md).
The date and release filters use the loaded snapshot. Refreshing or
leaving the view clears both filters.

## Read the daily heatmap

The summary and heatmap use daily counts across releases. Each cell shows
the highest observed level for its UTC date. A failed start or interrupted
play takes priority over stalls and recoveries. A day without either
warning shows served plays or short attempts only. A striped gap has
no observations. It has no success rate or failure count.

Choose a date to inspect attempts, outcomes, recoveries and the number
of stalled plays among eligible plays. The selected date starts at the
latest observation. Use the arrow keys to move one day at a time or
Home and End for the first and last dates. Browsing dates leaves the
incident list unchanged.

On an observed date, choose **Investigate this day** to move to **Recent
incidents** and show examples from that UTC day. The current release
filter still applies. Daily counts include all retained releases for
that date. The 30-day summary and release comparison stay unchanged.
A gap has no investigation button.

## Compare Core releases

The window covers Core's current UTC date and the previous 29 dates.
Today is partial. A filled day means at least one confirmed torrent play
ended that day. A gap means coverage is unknown. Several releases can
report on the same day. The header counts that day once and each release
counts its own observed days.

Each row combines the retained observations for one Core release, with
the most recently observed releases first. `dev` can combine different
development builds. Compare **Attempts** and **Days** before comparing
outcomes. Releases can have very different sample sizes and workloads.

- **Failed starts** had a failed read without enough progress.
- **Interrupted** attempts made progress but had a failed read without
  subsequent qualifying delivery.
- **Served** attempts made progress. **Recovered** shows how many of
  those attempts had a failed read followed by qualifying delivery.
- **Short** attempts ended without enough progress or a failed read.

These four outcomes add up to attempts. Recoveries are part of served
attempts. **Stalled** shows plays with at least one stall among the
plays eligible for Core's stall measurements. Eligibility is independent
of outcome. A dash means no denominator. Expand **Read counts and stall
time** to inspect the number of eligible plays, failed reads, individual
stalls and total stall duration. Core's read evidence cannot establish
what the player displayed. It excludes Usenet and unconfirmed scans.

## Inspect recent incidents

The active UTC date appears beside the release selector. To change it,
choose another date on the heatmap and select **Investigate this day**
again. **Clear day** keeps the release filter. **All releases** keeps
the date filter. Today's UTC date is marked as a partial day.

Each retained incident records a failed read or a stall. Up to 32 appear,
newest first, across all dates and releases before filtering. Two plays
can have identical values in the same UTC minute. Both remain visible.
Failed starts and interruptions are highlighted separately from stalls
and recoveries. A recovered play is served. An ineligible play has no
stall count or duration. An eligible play with
failed reads can show zero stalls.

**Failure timing** shows the first and last terminal failure relative to
the first contributing open or the start of a replay. Pauses count. The
phase describes the first failure. **After seek** means a recent read
jump. **Early** covers the first 15 seconds. **During playback** requires
earlier read progress. **Phase unknown** means Core could not classify
the failure further.

**Recovery** measures time from the last failure to fresh read progress.
A measured **0 ms** is shorter than one millisecond. **Recovery unknown**
can appear even on a served play. Older or incomplete observations can
lack timing altogether. A dash indicates a stall without a failed read.
These are [Core read measurements](core.md#anonymous-playback-history).
They cannot tell whether the player buffered.

A day or release can have recorded failures without a matching retained
example. An empty list cannot establish that playback was trouble-free.
Use the daily counts for totals. The history contains no titles, paths,
viewers or download identifiers.

## Understand missing evidence

- **Restricted** means Core withheld session visibility. Missing,
  malformed or unsupported history is unavailable. Neither state gives
  an outcome count.
- An empty snapshot reports no recorded attempts. It cannot establish
  that nobody played a file.
- **Degraded** means persistence or clock validation failed. In-memory
  results may be lost on restart. A crash can also leave gaps without
  a warning.
- **Truncated** means a retention or counter limit excluded some evidence
  in this window. Interpret the remaining figures as partial observations.

See the [projection rules](projection.md#core) and
[synthetic tests](../../dashboard/web-test/reliability.test.mjs).
