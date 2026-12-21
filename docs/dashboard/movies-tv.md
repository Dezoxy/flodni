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

Search by title or episode code and narrow the results by link state and
warm policy. Search ignores case and accents. Page through 24 entries at a
time or enter a page number. Layout changes, search, filters and paging
use the loaded snapshot. **Partial list** means the server omitted entries,
so a missing match may still exist in Core. The view accepts up to 50,000
entries.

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

A disabled source, failed request or invalid response has its own message.
An empty snapshot and an empty filter result have separate messages too.

Run `node --test dashboard/web-test/movies-tv.test.mjs` for synthetic checks.
