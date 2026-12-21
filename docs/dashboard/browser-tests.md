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
theme changes and date selections must use the loaded data.

For views that poll Core, the browser clock pauses before navigation.
After checking interactions, the suite advances the clock two seconds
and expects one new Core request and no Bridge request. It also checks
that Usenet keeps the warmup counters open, keyboard focus in place and
the selected chart period unchanged. On Overview, Playback and Cache,
the suite scrolls down at 390 × 700 and checks that the position stays
the same after the refreshed content appears.

- `/` opens Overview by default. It counts open and confirmed sessions
  from the initial Core response.
- `#live-network` shows Core peer counts.
- `#playback` filters confirmed and unconfirmed sessions. It checks stall
  and seek counts, pump position and frontier. Missing offsets have no
  position marker. A measured zero remains visible. A separate sample with
  concurrent streams checks the desktop comparison table, mobile cards,
  summary counts and Attention filter. It opens diagnostics by keyboard
  and checks that focus, expansion and scroll position survive a rate
  change on the next poll.
- `#cache` shows separate head and tail counts and tracked bytes. Without
  a filesystem sample it reports volume use as unobserved.
- `#usenet` combines Core catalog counts and connection limits with Bridge
  rejection totals for today and seven UTC days.
- `#trends` compares one, seven and thirty UTC days. It selects a source
  and a row counter and checks that missing observations show a dash.
- `#movies-tv` pages through 25 movies, searches by title, switches to TV,
  filters episodes by warm policy and switches back. Each switch loads
  only the selected Core list. Private paths and hash fragments stay out
  of viewer responses.
- `#imports` shows Bridge jobs and hides an unsafe title. Local search and
  reset leave both sources idle. Keyboard search and the mobile drawer
  navigate between views.
- `#service-health` checks all three versions. A Core failure leaves Bridge
  online, and a manual refresh recovers after the fault clears.

A second synthetic Core fixture exercises the optional measurements.
It keeps file delivery active while both downloads are idle, then starts
both downloads. The browser checks the three rates, chart ranges, gaps,
keyboard navigation, stale data and recovery. It also checks Plex time
separately from file offsets, seek stalls, Usenet delivery, cache source
shares, filesystem space, article activity and lookup ratios. These
checks exercise Dashboard's filtering and rendering with known inputs.
The [mounted Linux test](performance.md#mounted-linux-check) separately
checks delivery measurements produced by Core.

The suite checks anonymous and cross-site denial, no-store and CSP headers,
private markers, browser errors, theme switching and page width at 1440,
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
