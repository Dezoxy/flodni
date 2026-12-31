# Dashboard browser qualification

Implemented with synthetic data. The AMD64 Dashboard test job copies the
executable from the image it just smoke-tested and runs it against two
loopback HTTP sources. A temporary HTTPS proxy preserves browser headers.
The harness generates a certificate, viewer password and separate bearer
tokens for each run. The service receives only the test configuration.
No live sources, operator files or deployment permissions are needed.

## Coverage

Each view starts in a fresh browser context. The suite checks the exact
assets, API calls and upstream requests for each view. Filters, paging,
layout changes, theme changes and date selections must use the loaded data.

The suite collapses and expands the desktop sidebar. It checks the switch
to mobile navigation at 760 pixels, taps a shortcut and a search result,
and opens and dismisses the More drawer. It also checks the active view,
Ctrl+K and Cmd+K, and keyboard selection in search. At 320 × 680 it opens
search from the drawer, types a query without refocusing the input and
closes the results with Escape. Switching between Playback and Overview
with the shortcuts returns to the top of each page.

Screen sharing runs with viewer and administrator fixtures. The browser
starts on a shared Settings link, checks that no administrator discovery
runs, and checks the rendered text, attributes, form values, accessible
names, URL and history state. It exercises every summary, explicit copy
and clipboard denial, the 320-pixel layout, both themes, keyboard focus,
storage denial, back, forward, reload and simulated page restoration.
It also checks artwork release during pause, ambiguous readers, the full
import backlog, unsaved Settings, delayed replies and failed requests.
Entering sharing during a full Imports refresh discards a selection and
search. The last page arrives late and leaving sharing starts fresh
with the initial list.

For views that poll Core, the browser clock pauses before navigation.
After checking interactions, the suite advances the clock two seconds
and expects one new Core request and no Bridge request. It also checks
that Cache and Usenet keep diagnostics open and keyboard focus in place.
Usenet keeps the selected chart period. On Overview, Playback and Cache,
the suite scrolls down at 390 × 700 and checks that the position stays
the same after the refreshed content appears.

At 320 pixels the suite pauses each polling view by keyboard and advances
the clock by one minute. It checks the fixed sample and timestamp, one
manual check per source, another paused minute and immediate Core polling
on resume. It checks failed updates, Cache scroll and focus, Usenet chart
choices, artwork, chart ranges, reader motion and opening Playback details
after the usual expiry time. It also delays the first check on each view,
pauses before it completes and verifies the empty state. On Usenet it
delays each source separately and checks that the other result survives.
Manual views have no pause or baseline control.

The traffic checks pin a baseline by keyboard, compare a live poll and a
paused manual update, and verify measured zeroes and both sample times.
They exercise both themes and the 320-pixel layout. A counter reset, a
same-version Core restart with larger counters and a failed poll must
suppress differences. The suite checks replacement, clearing, keyboard
focus, unchanged browser storage and clearing on a view change.

- `/` opens Overview with the **Screening Room** heading. A five-session
  sample shows two featured sessions without Plex artwork and keeps all
  five file rows. The suite checks playing and paused states, Plex progress,
  per-file delivery expiry, hidden sessions and keyboard focus across
  polls. It checks wide labels and visible rates at 1440, 768, 390 and
  320 pixels. Traffic and service status precede the full list. Resource
  usage follows it. A keyboard selection opens the correct timeline
  after the rows reorder. Duplicate rows clear that selection. Checking
  service health explicitly supplies the previous results on return.
  A swarm-only sample shows one torrent measurement and two unavailable
  readings. Optional artwork replaces the built-in illustration.
  Inspecting an older chart interval leaves the current rates unchanged.
- A separate Overview sample uses a white JPEG. At 1440 and 320 pixels
  the suite checks image placement and measures the state label and
  arrow against their own backgrounds over white. Two rows sharing a
  handle reuse one request and one object URL. The suite also checks
  replacement when the handle changes and hiding and restoring artwork.
  Handles stay out of the page markup and browser storage.
- `#live-network` shows Core peer counts and rates above the diagram.
  Selecting the Readers total opens details that stay open after refresh.
  Selecting a reader by keyboard focuses the details heading. The suite
  checks the device, delivery, average, disk total and failed read flag.
  It verifies that stale rates and totals disappear and that a lost
  viewer match returns the selection to Readers.
  At 1440 and 320 pixels the suite counts circles and branches for 1, 2,
  5, 10, 20 and 64 confirmed file sessions and checks for overlap and
  horizontal overflow. A single Core poll supplies each group. The test
  taps a reader, reverses the order and checks that selection and focus
  follow the same file. Two indistinguishable rows reset both to Readers.
  These synthetic groups exercise the display limit. Streaming capacity
  requires separate tests.
  The suite checks route widths, delivery shares, desktop and mobile
  labels and the change from measured zero to expired rates.
  With one reader served entirely from RAM and up to 63 idle readers,
  it checks that the active line keeps its width through FUSE and
  paints above the idle paths. At 320 pixels the active line continues
  past two idle readers to the last reader.
  A second sample adds cache writes, verified demand and Usenet sources.
  Selecting an older interval checks a gap in attribution and keeps that
  selection during live updates.
  A two-reader sample separates warmup and rolling SSD delivery. The
  suite checks the RAM-to-SSD save path, delivery shares, keyboard
  selection and line endpoints at 1440, 390 and 320 pixels. It verifies
  combined disk history and fallback when the live split is inconsistent.
- `#playback` filters confirmed and unconfirmed sessions. It opens the
  measurement guide and checks first byte, bytes served, read and failure
  counts, stall duration, seeks, pump position, frontier and available
  bytes ahead. Missing offsets have no position marker. A measured zero
  remains visible. A 128 KiB read in a 1.5 GiB torrent checks the marker
  and cached lower bound with shared history and no pump or piece map.
  An eight-stream sample checks alternating desktop rows, gaps between cards
  and summary counts. The collapsed unconfirmed group flags a read failure.
  Attention shows the affected session directly. The suite checks that
  focus, expansion and scroll position survive a rate change, and that
  two matching hidden titles keep keyboard focus on the selected button.
  Between bursts of reads, the average and estimated coverage remain
  visible while the latest delivery rate in Details falls to zero.
  Both views mark coverage at the scan limit and dismiss a slow-read
  warning just after 30 seconds, without waiting for another response.
  Playback checks the collapsed group count, Attention filter, focused
  button and expanded details as warnings expire.
  Separate Plex sessions show copied video with converted audio and
  subtitle burn-in. The suite checks speeds including zero, both throttle
  states, missing or malformed decisions and a refresh that drops the
  previous stream details. The timeline orders a buffering report,
  pending read, read jump, terminal failure and available bytes. A
  separate slow read leaves the player state alone. Tests cover ambiguous
  opens, shared history, expired evidence, Usenet and a pending read
  lasting at least one minute. Shared or ambiguous timelines omit file
  coverage. Terminal failure timing survives a zero swarm failure count.
  Expanded rows fit down to 320 pixels.
- Playback and Live network check two named sessions sharing the same
  torrent rate with different file delivery rates. A Usenet viewer has
  no torrent rate. Both views drop missing matches and hidden sessions.
  Tests include narrow screens and independent sample expiry.
- `#reliability` checks observed days, release comparisons, zero and
  ineligible stall measurements, repeated anonymous incidents and local
  filtering down to 320 pixels. It checks that browsing UTC dates leaves
  the incident list unchanged, that **Investigate this day** combines
  with the release filter and that either filter can be cleared first.
  Failure phases and recovery times stay with their incident, including
  measured zero and unavailable recovery. Refresh exercises hidden,
  missing, unsupported, empty and limited history.
- `#cache` shows separate gauges for RAM in use, active RAM and tracked
  disk space. The diagnostics show head and tail counts. Without a
  filesystem sample they report volume use as unobserved. The engine
  fixture checks separate chart scales, gaps, one or no observations,
  large counters and mean wait time at desktop width and 320 pixels.
  Polling preserves disclosure focus and manual refresh keeps the sample
  log and diagnostics open. Invalid or stale engine data leaves filesystem
  measurements visible.
- `#usenet` combines Core catalog counts and connection limits with Bridge
  rejection totals for today and seven UTC days. It checks slot use,
  probe timings and provider errors at desktop and mobile widths, plus
  the absence of means before any completed probe without daily history.
  Core refreshes exercise missing, empty, recent, old and malformed BODY
  transfer windows. Keyboard focus stays on the expanded explanation.
- `#trends` opens the breakdown and compares one, seven and thirty UTC days.
  It selects a source and a row counter and checks that missing
  observations show a dash. It also checks submission days on mobile,
  keyboard focus, a resolved import percentage and withheld percentages
  for incomplete or inconsistent evidence.
- `#movies-tv` switches between List and Grid while paging through 25
  movies. It searches by title, switches to TV, filters episodes by warm
  policy and switches back. The suite also filters file evidence, checks
  keyboard focus after closing Details and exercises missing, old, failed
  and size-mismatched records down to 320 pixels. Each switch between
  movies and TV loads only the selected Core list. The TV-only Seasons
  layout shows per-episode links and window evidence in both themes. The
  suite checks keyboard navigation, focus return, local filtering and
  widths down to 320 pixels. Details makes no request.
  Repeated scans compare known links and indexed warm windows across
  all layouts. The suite checks duplicate labels on different pages,
  changed sizes, unknown evidence, the Changes only filter and a partial
  list of 50,001 source rows. It verifies that leaving the view clears
  both scan records and that browser storage stays unchanged.
  Private paths and hash fragments stay out of viewer responses.
- `#imports` orders Bridge jobs by priority and hides an unsafe title.
  The suite combines quick filters with local search and resets both.
  It checks a measured zero, ongoing staging, a wait for client history,
  the first observed result and a held job on a later page. Missing times
  stay unknown on older sources.
  It checks complete journal totals alongside a capped title list and
  identifies a torrent waiting for readiness confirmation. It filters
  blocked and pending queue observations by keyboard, verifies that both
  imports stay unconfirmed and resets the filter by touch. It checks
  pre-staging removals and initial and delayed observations down to
  320 pixels. It cancels a held load, retries by keyboard and checks a
  last-page-only match, repeated titles and complete counts. Paging and
  sorting stay local in the narrow dark view. A refresh checks the
  chosen scope, page, filters, keyboard focus and scroll position.
  At 320 and 1440 pixels the suite refreshes from the search field and
  deep in the list with keyboard shortcuts and the local refresh button.
  It checks focus clearance, a pressed **Changes only** filter with zero
  changes and the message when the entire backlog becomes empty.
  Duplicate titles, reordered jobs and a new attempt exercise selection
  and change highlights. Canceled and expired refreshes drop the list.
  Moving focus while a request is pending takes precedence over restoring
  it. The expanded breakdown spans both columns. An unsupported Bridge
  version returns HTTP 502 without retaining previous figures.
- `#service-health` checks all three versions and opens the recent checks.
  The shared Bridge timing row explains page latency and HTTP 409 at
  320 pixels. A pending check becomes a Core failure while Bridge stays
  online.
  A manual refresh recovers after the fault clears.

The Settings scenario uses a simulated proxy and Core. It exercises
administrator navigation, search, separate saves, the SSD quota, a
restart conflict, recovery and loss of permission. It checks inline
environment overrides and full-form save warnings, then saves a new SSD
quota and verifies that the startup value changes only after a simulated
restart. The comparison stays out of saves. Core verifies signed
assertions separately in its Go tests.

Another synthetic Core fixture exercises the optional measurements.
It keeps file delivery active while both downloads are idle, then starts
both downloads. The browser checks the three rates, chart ranges, gaps,
keyboard navigation, stale data and recovery. It also checks Plex time
separately from file offsets, seek stalls, recent average delivery,
session RAM, disk and fetch totals, Usenet delivery, cache source shares,
filesystem space, article activity and lookup ratios. These
checks exercise Dashboard's filtering and rendering with known inputs.
The [mounted Linux test](performance.md#mounted-linux-check) separately
checks delivery measurements produced by Core.

The suite checks the initial Dark theme, saved Light and Auto preferences
and changes to the system appearance while Auto is selected. It checks
anonymous and cross-site denial, no-store and CSP headers, private
markers, browser errors, theme switching and page width at 1440,
390 and 320 pixels. It blocks unexpected page requests and WebSockets.
Browser certificate verification is disabled only in these disposable
contexts. The separate HTTP checks trust the generated certificate.

## Run locally

Use Go matching `dashboard/go.mod`, Node.js 20 or newer, npm, OpenSSL with
`req -addext` support and an installed Google Chrome. From the repository
root, build the native service and run the test.

```sh
out=$(mktemp -d)
cd dashboard
go build -buildvcs=false -o "$out/flodni-dashboard" .
cd browser-test
npm ci --include=dev --ignore-scripts --no-audit --no-fund
node qualify.cjs "$out/flodni-dashboard"
```

Append the path to a compatible Playwright WebKit executable as the second
argument to test both engines. The harness cleans up its own credentials
and servers. The local binary remains in `$out`.

The test-only npm manifest pins `playwright-core` with a lockfile integrity
hash. Renovate can update the pair under the repository's existing npm
policy. The image excludes the test directory. CI uses the runner's Chrome
and downloads no browsers. This covers browser integration with simulated
sources and leaves live proxy configuration and real data untested.
