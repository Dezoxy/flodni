# Playback reliability

[Dashboard](interface.md) · [Documentation](../README.md)

**Implemented in Dashboard source.** Open **Monitor → Reliability** at
`/#reliability`. It reads the [Core summary](core.md) once on entry or
**Refresh view**. This view needs a Core version that supplies optional
`playback_history` and allows session visibility. The authenticated
`GET /api/core` request is the same one used by [Playback](playback.md).
Changing the release filter sends no requests.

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

Each retained incident records a failed read or a stall. Up to 32 appear,
newest first. Choose a release to filter this list. Two anonymous plays
can have identical values in the same UTC minute. Both remain visible.
An ineligible play has no stall count or duration. An eligible play with
failed reads can show zero stalls.

A release can have daily totals without any retained incidents. The list
has its own limit. Do not use it to reconstruct totals. The history
contains no titles, paths, viewers or download identifiers.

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
