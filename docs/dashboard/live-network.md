# Live network

**Implemented in source.** Open `/#live-network` in the
[Dashboard](interface.md). The
[module](../../dashboard/web/live-network.mjs) and
[stylesheet](../../dashboard/web/live-network.css) show aggregate traffic
and individual file sessions. The graph is read-only. Source tests use
synthetic samples.

## Reading the graph

Start with **File delivery**, **Torrent download** and **Usenet download**
above the diagram. A file can come from cache while both downloads are
idle. The Usenet rate appears only when the diagram includes that branch.

- **Peers** counts connections summed across open torrents. The fan shows
  up to 64 dots. The count above the graph remains exact. Positions convey
  no identity, location or individual speed. A dash means unknown, including
  when any seeder count is missing.
- **Torrent engine** and **Usenet** show incoming payload in decimal
  bits per second. Core counts useful torrent bytes before verification
  and verified Usenet article payloads. Download and delivery can differ.
- **RAM cache** shows torrent delivery from read-ahead. Select RAM for
  occupancy, budget and entry count. **Engine fetch** can include data
  cached by the engine.
- **Warmup disk** and **Rolling SSD** show torrent delivery from saved
  head and tail windows and from the rolling cache, respectively. If Core
  omits the [live split](traffic.md#rates-and-history) or Dashboard
  rejects it, **Disk cache** shows their combined delivery.
- **FUSE** shows the combined rate of successful replies. Even a RAM
  hit goes through FUSE when a reader uses the mount. The breakdown
  includes Usenet delivery. The torrent total appears below the stage
  details. Scans and rereads count.
  No rate is inferred from memory use, open sessions or download speed.
- **NNTP** shows connected sockets, including idle connections. **Active
  transfers** counts outstanding article requests, including connection
  setup. **Connection limit** is the configured maximum. The branch is
  hidden when Core reports Usenet disabled.
- **Readers** counts open sessions, including probes and idle readers.
  The graph draws one circle per visible confirmed file session. Two
  sessions with the same name stay separate. Several torrent handles
  can share a session, so the count can differ from the number of people
  watching.

On narrow screens the circles appear below FUSE. **Other readers** groups
any remaining open sessions, including unconfirmed and hidden ones.
Without visible confirmed sessions, only the **Readers** total appears.
Select the total for distinct torrent webhook labels when enabled.

With [Plex viewers](playback-api.md#optional-plex-viewers) enabled,
only a unique match supplies a viewer name. When two people watch the
same file, Dashboard leaves the viewer name off. Numbered readers can
still show a [player label](playback-api.md#optional-player-labels)
or a recognized Plex client.

**Multiple opens** means one Plex session matches several open handles
for one torrent file. Its circle can show the viewer, device and state.
The branch has no rate or motion. The Plex viewers table shows the name
when available and omits numeric rates for that row. Select the circle
for Plex progress and **Combined file reads**. Delivery and the recent
average cover all opens. They cannot establish a viewer's rate. The
details omit estimated coverage and individual slow-read timing.

**Torrent download** covers the entire torrent. A shared rate may appear
on several rows. Usenet has no equivalent per-session download sample.
Each confirmed session's [FUSE delivery](activity.md) rate measures bytes
returned by successful reads of that file. Plex can play from its buffer
while delivery is zero. Neither rate measures traffic to the device.
Download samples expire after 45 seconds and delivery after six seconds.
A dash indicates missing or expired data. Zero means measured inactivity.

Highlighted lines represent positive measurements. The two download routes
share one scale. Lines feeding FUSE show each source's share of total
delivery. Branches from FUSE use that same scale when every open session
has a fresh rate and their sum is within 1% of the positive FUSE total.
This allows for small differences between sample windows. Each branch
shows its share of the reader sum. On narrow screens the line between
readers shows the share still going to readers below it.
Outside that tolerance or with missing rates, reader widths use a bounded
logarithmic scale in Mbps. The five animation speeds indicate rate bands.

The delivery breakdown shows each source's rate and share of the total.
Percentages can differ from 100% because of rounding or unattributed
bytes. With zero total delivery there is no percentage. A solid muted
line means zero. A dashed line indicates a logical connection. A dotted
line or a dash in a value means the rate is unavailable.

## Inspect a reader

Select a confirmed reader to highlight its source, FUSE and its own
branch. Details open directly below the diagram. Only the final branch
can show a file rate. The upstream stages show totals across readers and
background work. The diagram does not assign shared download or cache
rates to a viewer. Direct HTTP streams bypass the FUSE measurement.
**Other readers** opens the same details as the Readers total.
When Plex reports a pause, the branch stops moving but keeps any
displayed rate. **Slow read** flags a slow read within the last 30 seconds
and expires between refreshes, including time spent waiting for Core.
**Failed read** takes priority if a read failed during the session.
Outside **Multiple opens**, the detail view shows both observations when
they overlap, including the latest slow read's duration and whether it
followed a seek. Neither warning proves the player stopped to buffer.

A quiet interval, a missing sample and a lack of contiguous local bytes
ahead are distinct. A positive amount of data covering less than a
second still counts as available. An expired sample clears the coverage
assessment independently of failed reads recorded since open.

The recent average covers up to 30 seconds.
[Estimated coverage](activity.md#reading-estimated-coverage) divides
contiguous local bytes ahead by that average, even between bursts of
torrent reads. `≥` marks the 1 GiB scan limit when more file remains.
The player has its own buffer. A reported pause hides the estimate.
For torrents, optional RAM, disk and fetch totals cover
the session. They cannot identify which source supplied the latest read.
Delivery, average, coverage and source totals expire together when
the [activity sample](activity.md) is older than six seconds.

Dashboard has no persistent reader ID. A selection survives a refresh
only when the viewer name and device still match and the source, title
and size identify a unique file in both complete samples. This includes
unconfirmed readers that may become confirmed on the next poll.
Core uptime and session age must
also advance consistently with each other and the elapsed request
windows. A hidden title, missing clocks, long gap or detectable restart
returns the panel and any focused reader button to **Readers**. An
indistinguishable reopen within the clocks' rounding window can still
look continuous. These comparisons use only the existing Core response
and stay in memory while the view is open.

## Cache and engine activity

RAM fills and warmup writes come from [route history](traffic.md#route-history).
They share a scale with rolling SSD saves when available. The line from
RAM to **Rolling SSD** shows saves triggered by RAM evictions. Core
checks the displaced ranges against verified torrent pieces before saving
them. Select **Rolling SSD** to compare saves with reads delivered to FUSE.
Saves can reuse downloaded bytes and do not increase file delivery.
RAM evictions cover budget pressure only.

Demand measures returned engine reads. Read-ahead measures additional
work done for future reads. **Verified at start** shows how much demand
was already in verified pieces when each read began. The percentage uses
all demand, including bytes for which no snapshot was available. Review
the unobserved rate before interpreting a low percentage. A dash means
there was no demand or all demand was unobserved. None of these figures
measures the bandwidth of a particular player.

Usenet delivery separates successful replies by RAM, disk, network and
unknown sources. A shared download or encrypted read can have an unknown
source. Unattributed torrent bytes also remain separate.

Open **Route history** to inspect a snapshot of earlier intervals. The
live graph keeps updating while you inspect a sample. Close and reopen
the history to capture the latest intervals. History keeps disk delivery
combined, including for the newest interval. A gap in attribution leaves
the original download and delivery measurements available.

Select a stage or reader with a pointer or focus it with Tab and press
Enter or Space. Details expand below the diagram. Use the details heading
to collapse or reopen them. Refreshing the measurements leaves that
choice in place. **Pause motion** stops animation while checks continue.
[Pause updates](interface.md#pause-updates) freezes both the measurements
and motion. **Resume** respects the previous motion choice. The view also
respects the system preference for reduced motion.

## Sampling and failure handling

The view requests same-origin `GET /api/core` on entry and every two
seconds while visible and updating. It refuses redirects and sets an
eight-second timeout. Hiding the page cancels pending work. Returning
starts a fresh check. Leaving the view aborts requests and clears timers.

Core normally samples the swarm every 15 seconds. The age at refresh
includes time spent waiting for the response. A null swarm or a sample
older than 45 whole seconds stops motion and clears the swarm figures.
Memory and sessions remain available from the same Core response. A
failed request clears all measurements. The next successful check
restores them. Raw responses and exception messages never appear in
the graph.

The swarm expiry rule applies only to motion based on the swarm rate.
The [Core](core.md) traffic sample expires after six seconds, including
request time. When it expires, the view marks traffic stale, stops the
affected routes and clears the socket and transfer counts. A gap can
leave fresh connection counts without rates. An older Core supplying
only the swarm rate can still animate torrent intake. Its RAM figure
shows occupancy and its Usenet figure shows local readiness. Once the
view has received traffic telemetry, it keeps gaps visible.

From the repository root, run
`node --test dashboard/web-test/live-network*.test.mjs`.
The [tests](../../dashboard/web-test/live-network.test.mjs) exercise rate
conversion, freshness, cancellation, recovery and the optional branch.
[Traffic tests](../../dashboard/web-test/live-network-traffic.test.mjs)
cover independent routes, gaps, legacy data and delayed responses.
