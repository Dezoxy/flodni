# Live network

**Implemented as a standalone view.** The
[module](../../dashboard/web/live-network.mjs) and
[stylesheet](../../dashboard/web/live-network.css) display aggregate Core
measurements. The graph is read-only. Source tests use synthetic samples.

## Reading the graph

- **Peers** counts connections summed across open torrents. The fan shows
  up to 64 dots. The count above the graph remains exact. Positions convey
  no identity, location or individual speed. A dash means unknown, including
  when any seeder count is missing.
- **Torrent engine** shows useful download bytes per second converted to
  decimal bits per second. Only the aggregate intake line moves. Five speed
  bands indicate increasing rates. The number gives the measured rate.
- **RAM cache** shows read-ahead memory in binary units. Select it for the
  active bytes, budget and entry count.
- **FUSE** and **Readers** show the logical file path and open session
  count. Sessions can include probes and idle readers. Dashed links show
  possible routes and convey no traffic measurement.
- **Usenet** appears only when the optional data says it is enabled. Its
  branch shows readiness and the configured connection limit. No Usenet
  rate or active connection count is available here.

Select a stage with a pointer or focus it with Tab and press Enter or
Space to read its details. **Pause motion** stops animation while checks
continue. The view respects the system preference for reduced motion.

## Sampling and failure handling

On entry and every 15 seconds while visible the view requests
`GET /api/core` on the same origin. It refuses redirects and sets an
eight-second timeout. Hiding the page cancels pending work. Returning
starts a fresh check. Leaving the view aborts requests and clears timers.

A null swarm or a sample older than 45 whole seconds stops motion and
clears the swarm figures. Memory and sessions remain available from the
same Core response. A failed request clears all measurements. The next
successful check restores them. Raw responses and exception messages
never appear in the graph.

## Shell integration

Register the named `view` export under **Monitor** with the `live-network`
icon and fragment. Serve both assets behind Dashboard authentication,
load `/live-network.css` after the shell stylesheet and show a 15-second
refresh interval in the toolbar. Pass the shell's cancellation signal
to `render`. The first check returns a short screen reader announcement.

From the repository root, run
`node --test dashboard/web-test/live-network.test.mjs`.
The [tests](../../dashboard/web-test/live-network.test.mjs) exercise rate
conversion, freshness, cancellation, recovery and the optional branch.
