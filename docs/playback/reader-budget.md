# Reader budget (counting always; refusal opt-in, off by default)

[Documentation](../README.md)

Counting is implemented and always on. Refusal is implemented, opt-in and off
by default (`refuse_unconfirmed_reads`). It is tested against a fake engine
and end to end: the `budget-refusal` variant of `make e2e` runs it against the
real mount and engine (below); the parked pump is covered by the fake engine
only. A file that no media server has confirmed as playing can still be read
end to end by a scanner, a hasher or a copy. Flodni counts what such a reader
takes past the head and tail windows and logs the session once. With the
switch off it never refuses or slows a read.

- **What counts.** A served read counts when RAM, rolling SSD or the engine
  answered it, the bytes lie outside the head and tail windows, and
  the file has no playback confirmed by a webhook. Reads the
  warmup files answer never count. The unit is the session (overlapping
  opens of one file, ended after 60 s idle).
- **The counter** `flodni_unconfirmed_read_bytes_total` is the bytes the
  reader took past the windows, whichever path served them. It is not bytes
  downloaded: with the pump on (the default), the engine fill happened
  earlier through the pump or a prefetch. What the pump and the prefetches
  fill is counted separately, per session, and can be made part of the
  margin (see "Fill attribution" below).
- **`unconfirmed_read_margin_mb`** in `config.json` (default 64, 0 logs at the
  first byte past the windows; a negative or absurd value is replaced by 64).
  When a session's counted bytes reach the margin, one `[ReaderBudget]` line
  is written with `"event":"over_margin"`: `hash`, `file_index`, `size`,
  `swarm_bytes`, `cache_bytes`, `margin`, `open_age_ms`, `comm`, `pid`, `uid`
  and `enforced` (false unless `refuse_unconfirmed_reads` is on and a
  webhook has matched; see below). It carries no path or file name. The
  line prefix and field names are meant to be stable. `swarm_bytes` and
  `cache_bytes`
  split the counted bytes by the read path that answered, for debugging:
  `swarm_bytes` waited for the engine (which can answer from pieces it
  already holds). `cache_bytes` came from RAM or rolling SSD. These
  counts measure reads. With the pump on, almost everything shows as
  `cache_bytes`.
- **Late confirmation.** If a webhook then confirms that file, a second line,
  `"event":"confirmed_late"`, carries `hash`, `file_index`, `size`,
  `swarm_bytes`, `cache_bytes` and `late_ms`: a playback that a budget would
  have cut. `flodni_unconfirmed_read_sessions_total` counts each crossed
  session once, when it closes. The end-to-end test covers this path: the
  `late-confirm` variant of `make e2e` posts a play webhook in the middle of
  a read that has crossed the margin and checks the sha256 of the read,
  `flodni_playback_webhooks_received_total{matched="true"}`, the
  `confirmed_late` session count and the line.
- **`comm`, `pid`, `uid`** come from the FUSE request of the latest open of
  the file. `comm` is read from `/proc/<pid>/comm` when the line is written,
  and is empty when the pid is 0 or not visible (another PID namespace, or
  the process already exited). The opener is not always the process that
  reads.
- **`flodni_playback_webhooks_received_total{matched}`** counts play and
  resume webhooks for a movie or an episode; `matched="true"` when the
  webhook resolved to one file. The refusal gate below arms only once
  `matched="true"` has been seen since start.
- **`refuse_unconfirmed_reads`** in `config.json` (default `false`, read at
  each read). Implemented, opt-in. When on, and once a play webhook has
  matched a file since start, a session that took the margin past the windows
  since the file was last confirmed (or since the start) gets no further
  fetches from the swarm for a file that is not confirmed as playing:
  - **What is refused.** A cache miss for bytes outside the two windows. The
    read waits up to 7 s on its handle for a webhook (a late webhook lifts
    the hold and the read goes ahead); after that, and for every later read
    on that handle, it fails at once with `EIO`. The 7 s is a constant, not
    a key. A short read is never returned (the kernel would cache the zeros),
    and `EAGAIN` makes scanners loop.
  - **What is always served.** A request covered in full by RAM and
    [rolling SSD](read-ahead.md#rolling-cache) together, the SSD head and
    tail windows, the tail-window fetch, reads wholly inside a window, the
    wake at open, and warm on add and catch-up. A request that is only
    partly cached, or that crosses a window edge, is
    refused whole. The kernel retries page by page, which serves the cached
    pages and fails at the first uncached one. Measured end to end: a reader
    that started 512 KiB before the 20 MiB cut, where the read-ahead cache
    held bytes up to 32 MiB, got exactly the cached 12.5 MiB (the cache hits
    grew by the same 13107200 bytes), half a 1 MiB request past the last
    whole one. When nothing was cached at that offset, the reader got none.
  - **The pump** (`pump_on_open`, or the one started for inferred playback)
    is parked while its next chunk would be refused: its engine reader stays
    open and unread, and it resumes on confirmation. It is never cancelled.
  - **A refusal is not a failed read.** It never reaches the failure count
    or the readability record, so it cannot produce a dead-swarm verdict.
    A short read that ends in a refused sub-read is not counted as a failed
    repair (it still counts as a short read). A caller that leaves while a
    sub-read is held gets `EINTR`, not a failed read; this is the one
    behaviour change with the switch off, for the older `EINTR` exits of a
    sub-read.
  - **After a confirmation or a stop** the tally starts afresh: a play that
    ends does not leave the file refused on the next read.
  - **Log and metrics.** One `"event":"refused"` line per session (`hash`,
    `file_index`, `size`, the counted bytes, `margin`, `offset` of the first
    refused read, `held_ms`, `comm`, `pid`, `uid`, `enforced`), no path.
    `over_margin` reports `"enforced":true` when the key is on and a webhook
    has matched since start. `confirmed_late` gains `refused_reads`.
  - **Overshoot.** The margin is "stops starting fetches", not a byte cap:
    read-ahead already in flight completes, and the parked pump's engine
    reader may fill its own read-ahead. With the pump on, "cached" includes
    what the pump had fetched ahead when the margin was crossed. A miss
    inside the head window fetches a full read-ahead that can run past the
    window edge, and the warm-landing prefetch fetches the whole chunk around
    a window read. Measured end to end (pump off, windows 4 MiB, margin
    16 MiB): a scan got 20 to 32 MiB before the refusal, the 20 MiB cut plus
    up to 12 MiB of read-ahead already in flight, and the engine pulled no
    more from the seeder afterwards (622 bytes in 16 s). With the pump on it
    is not measured. The cut is on counted bytes, not on the reader's offset:
    the kernel sends one scan's read-ahead as parallel requests, so a later
    request can be served and counted before an earlier one is gated. That
    earlier request is then refused, and a reader that reads in order stops
    a little short of the cut (once 128 KiB, 19.875 MiB here), by at most the
    read-ahead window. The end-to-end test checks the counted bytes against
    the margin and gives the reader's bytes that slack.
    The head-window part is counted and can be clamped, see
    the next two bullets.
  - **Read-ahead overshoot (counted always, clamp opt-in).** Implemented,
    tested against the fake engine. A miss inside the head window is never
    refused, and its read-ahead can run past the window edge into the middle.
    `flodni_reader_budget_readahead_overshoot_bytes_total` counts the bytes
    the engine was asked to fetch past the edge for such a read, on a file
    with no confirmed playback: what was asked for, not what was downloaded,
    and only for reads that started inside the head window (a miss in the
    middle is the budget's own business). It only counts. Whether the number
    is worth a clamp is for the owner to read off a few weeks of it.
    **`unconfirmed_readahead_clamp`** in `config.json` (default `false`, read
    at each read): when on, the read-ahead of a read that starts inside the
    head window of a file with no confirmed playback stops at the window edge,
    and never short of the bytes the read itself asked for. The next read,
    at the edge, is an ordinary miss for the budget to judge. The cost is
    a smaller read-ahead there: a play that is not yet confirmed fetches the
    bytes past the edge one request later. It changes no refusal and works
    with `refuse_unconfirmed_reads` on or off. With it on the counter stays
    at 0. A file with a confirmed playback is never clamped or counted. Not
    measured on a real swarm, and not part of `make e2e`.
  - **Fill attribution (counted always, margin opt-in).** Implemented,
    tested against the fake engine. The pump and the prefetches (the two
    warm-landing fetches and the two predictive ones) fill the read-ahead
    cache ahead of the reader, and until now only the bytes the reader
    later read counted toward its margin. Each such fill past the two windows,
    for a file that has a session and no confirmed playback, is now added to
    the session's fill tally and to
    `flodni_reader_budget_attributed_fill_bytes_total`; the `[ReaderBudget]`
    lines carry it as `fill_bytes` when it is not 0. That counting changes
    nothing and is always on. **`attribute_fills_to_reader`** in `config.json`
    (default `false`, read at each call) makes the margin compare the larger
    of the served tally and the fill tally, not their sum, since a filled
    byte the reader then reads is one byte of cost seen from both ends. It is
    off by default because it moves when the margin is crossed: sooner for a
    reader with a pump or a prefetch running, so refusal starts sooner, and
    `over_margin` is logged sooner. The fill is attributed to the session of
    the file, not to one handle: two readers of one file share it. The
    read-ahead of a miss (the overshoot above) is not part of it.
  - **Limits, check before turning it on.** A webhook later than 7 s, lost,
    or matched to the wrong file breaks that play shortly after the margin
    (a resume on a recently played file with a lost webhook is refused too:
    inferred playback is not exempt). Look at `late_ms` on `confirmed_late`
    lines and at `flodni_playback_webhooks_received_total{matched="false"}`
    first. A media server's full-file analysis (thumbnails, intro detection)
    of an unplayed file will fail past the margin. Reads on a handle after
    its session closed are not budgeted. Held reads occupy FUSE background
    slots for up to 7 s: with `fuse_max_inflight_mb` set, each held read
    keeps about 4 MB checked out (at the 16 MB floor, four held reads stop
    the whole mount for up to 7 s). A hold also keeps the kernel's pages of
    that file locked, so an open of a file with no other live handle waits for
    it (see
    ["Page cache on a second open"](playback.md#page-cache-on-a-second-open)).
    The hold shares the
    read deadline with slot waits and fetches. A short-read repair can
    exhaust its 4 s budget before the hold ends.
  - **More limits.** The tally is per file across opens: a player that opens
    a file a scanner just pushed past the margin has no margin left, only the
    7 s hold, and every new open of a refused file waits 7 s again. A stop
    webhook un-confirms the file for every reader, so a second client, or a
    stop that arrives after the next play, is cut after margin plus hold.
    Windows are exempt by byte, not by page: the tail window starts on a 4 KiB
    boundary, so the page that straddles the file's size minus the tail size is
    inside it, but kernel read-ahead across the head edge can stall a head read
    7 s once per open. A parked pump resumes when its session closes (no session, no
    refusal); for inferred playback it can then fetch up to the read-ahead
    budget once.
- **End-to-end test.** The `budget-refusal` variant (margin 16 MiB, windows
  4 MiB, `pump_on_open` off, auth off) reads 40 MiB from the middle of the
  fixture with no matched webhook (not armed: it passes), arms the gate with
  a play and a stop, and then: a `dd` of the file fails with `EIO` after at
  least the windows plus the margin and far below the file size, with one
  `refused` line (`"enforced":true`, `held_ms` near 7000, no file name) and
  no failed read in `/api/sessions`, in
  `flodni_fuse_short_read_results_total{result="failed"}` or the readability
  record; the seeder is asked for nothing more; page-aligned reads inside
  both windows still succeed; while a reader is held, `stat`, the reads of a
  descriptor opened before the hold, and fresh opens reading a head and a
  tail window (buffered and `O_DIRECT`) each answer in under 1 s (since the
  [page-cache fix](playback.md#page-cache-on-a-second-open)); a reader killed
  mid-hold is not a failed read;
  a play that arrives 5 s into a held full read lifts the hold (the sha256
  matches, `holds_total{result="lifted"}` and
  `confirmed_after_refusal_total` move); after a play and a stop a new
  reader gets the margin again before it is refused; and when the session
  closes there is no `[DeadSwarm]` line. It reads the whole file only once,
  held, because re-fetching pieces the engine's 128 MiB cache already
  evicted stalls the engine for tens of seconds (the stall the other
  variants report) and would show as a timeout, not a refusal. Not covered
  end to end: the pump park with `pump_on_open` on.
- **Refusal series (all start at 0 and move only with the switch on):**
  `flodni_unconfirmed_read_refused_reads_total`,
  `flodni_unconfirmed_read_holds_total{result="lifted|refused"}` and
  `flodni_unconfirmed_read_confirmed_after_refusal_total`.

Limits: sessions open at shutdown are not counted; reads the kernel page
cache answers never reach Flodni; a fuzzy webhook match or a state
restored at start can mark a file confirmed that is being scanned. A
confirmation also outlives the playback: it stays until a stop webhook, or
until 15 minutes after the last handle of the file closes, and a scan in
that window is not counted.
