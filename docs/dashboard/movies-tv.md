# Movies and TV

**Implemented in source.** Open `/#movies-tv` in the
[Dashboard](interface.md). The
[library module](../../dashboard/web/movies-tv.mjs) and its
[stylesheet](../../dashboard/web/movies-tv.css) use the
[read-only library API](library-api.md).

Movies opens first. Select **TV** to load episodes instead. Opening the
view, switching sections and using **Refresh view** request only the
selected section through `GET /api/movies` or `GET /api/tv`. Switching
sections cancels the previous request and clears its filters. There is
no polling. The tab remembers the selected section until reload.

Each section opens in **List** mode, with alternating rows on wide screens
and bordered cards on narrow screens. Choose **Grid** for larger local
illustrations. Switching layouts keeps the current page and filters.

Search by title or episode code and narrow the results by link state,
warm policy and file evidence. Search ignores case and accents. Page through
24 entries at a time or enter a page number. Layout changes, filters and paging
use the loaded snapshot. **Partial list** means the server omitted entries,
so a missing match may still exist in Core. The view accepts up to 50,000
entries.

## Comparing scans

Choose **Refresh view** or switch back to a section to compare it with
its last successful scan. Movies and TV keep separate records in this
tab's memory. Leaving Movies and TV or reloading the page clears both.
A failed or cancelled request leaves the previous scan in place.

**Changes only** shows entries where the recorded link state changed
or the indexed warm windows went from complete to partial or back.
Arrows run from the earlier value to the current one. The labels also
appear in Grid, Seasons and Details. Combine this filter with search
or other filters. **Reset** clears all filters without another request.

The summary counts each changed entry once, even when both fields
changed. It shows how many current entries had comparable links and
how many had comparable cache records, before filtering or paging.
Unknown values and window size conflicts do not count as transitions.
A known link can still be compared without usable cache evidence.

A match needs a unique, exact display label in both lists and the same
positive file size in bytes. TV also needs matching season and episode
numbers and the corresponding episode code. Hidden, ambiguous and
fallback labels are skipped. These checks cannot prove file identity.
Two releases can have the same screened label and size.

A **Partial list** can omit a duplicate. If either scan was partial,
comparison waits for two consecutive complete lists. An unmatched entry
does not establish an addition or removal.

## Browsing by season

Select **TV** and then **Seasons**. The layout groups exact display labels,
including any year, then sorts seasons and episodes numerically. A final
code such as `S02E03` must agree with the two positive numbers in the
snapshot. **Ungrouped entries** keeps hidden or ambiguous labels, season
zero and incomplete numbers individually accessible. Core uses `untitled`
when no show name survives screening. That label stays ungrouped in any
letter case.

Select an episode number or an ungrouped entry for its file details. Each
button shows link state and indexed warm windows for that stub. **Stub 1
of 2** means two loaded stubs share the label and number. Each keeps its
own evidence and position even if a filter hides the other. Different
shows can share a screened label.

Changing layouts keeps the page number, but sorting can move entries
between pages. A season can span pages. Only loaded, matching entries
appear. A gap does not establish that an episode is missing.

## Reading a card

Each entry represents one library stub. Multiple entries can share a
title. The illustrations are original local SVG placeholders. The view
does not fetch artwork, look up metadata or open media.

- A title outside the display rules appears as **Hidden title**. Season
  and episode codes use only supplied positive numbers. Sizes use binary
  units.
- **Linked** means a library symlink points to the stub. **Unlinked**
  means no match was found. **Link unknown** means Core lacked the link
  information. Link state cannot establish playback readiness.
- **Normal** uses the regular warming rules. **Cold** disables automatic
  warming for the release. **Unknown** means the policy is unavailable.
  The policy alone says nothing about current cache contents.

## Checking one file

Open **Details** from List or Grid, or select a button in Seasons. Press
Enter to open the dialog and Escape to return to the same entry. This uses
the loaded list.
**Refresh view** requests a new snapshot.

- **Both windows indexed** means Core counted the configured start and end
  windows as complete at this file size. **Partial coverage** means at least
  one window is incomplete. Neither measures the middle of the file or
  verifies the bytes. A write or eviction can change the index at any time.
- **Coverage unknown** includes a head index without a matching file size
  and older Core versions. **Size mismatch** means the cache and stub sizes
  conflict. The dialog withholds history for that entry.
- **Read history** describes a prior swarm delivery, windows found complete
  without a delivery time, or a failed warmup attempt. A later check can
  update the last attempt time without changing the prior outcome. Missing
  or future times have unknown age. **Age 24 h or older** filters on the
  last delivery or last attempt at list load.
- **No evidence** finds entries with neither a known coverage state nor a
  usable read record. Missing observations do not mean a file failed.

The dialog runs no playback test. Historical delivery can survive eviction,
and indexed windows cannot establish current swarm availability. See the
[API fields](library-api.md#response) for the exact values.

A disabled source, failed request or invalid response has its own message.
An empty snapshot and an empty filter result have separate messages too.

Run `node --test dashboard/web-test/movies-tv.test.mjs` for synthetic checks.
