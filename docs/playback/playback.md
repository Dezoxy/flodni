# Playback deadlines and the page cache

[Documentation](../README.md)

## Foreground read deadlines

A media server may hold its library database lock while reading one file.
Each torrent FUSE read gets 8 seconds for a likely scan or 20 seconds for
confirmed or inferred playback. A cold handle needs proof before inference
counts. The classification is fixed at the start of the request, so a slow
first read can time out before a play webhook arrives.

Queue waits, fetch retries and short-read repair share the deadline. Repair
also has a 4 second limit. Expiry of the overall deadline returns
`ETIMEDOUT`. Kernel cancellation keeps `EINTR`. A successful first block
can leave a bounded read-ahead fill running independently.

After a scan expires, further scan reads on that handle fail immediately
for 10 seconds. This keeps a kernel retry from spending another 8 seconds.
A new open or a confirmed play can read immediately. During the guard,
inference alone cannot override it because the failed requests themselves
can look like playback. Fast rejections do not count as new expiries.

When the foreground deadline interrupts a live engine read before any bytes
arrive, the session records a failed read with reason `timeout`. It does
not wait for a peer lookup. A deadline reached while waiting for setup or a
slot, a policy hold and a caller cancellation provide no such evidence.

These limits cover waits that observe cancellation. They cannot interrupt
a kernel disk operation or a Go mutex wait, bound a separate open, or stop
a client from retrying. Watch `flodni_fuse_oldest_in_flight_read_seconds`
for outstanding requests and `flodni_fuse_read_timeouts_total` for torrent
and Usenet expiries.

For torrents, `flodni_torrent_fuse_read_timeouts_total` separates
`short_expired` and `long_expired` by the original deadline, even when
playback changes mid-read. The `retry_guard` outcome counts immediate
rejections separately. Only the two expiry outcomes contribute to the
shared total. A canceled read returning `EINTR` contributes to neither
counter.

## Page cache on a second open

The kernel drops a file's cached pages at every open unless the filesystem
says to keep them, and that drop waits for every page a read in flight still
holds, so one slow read (a fetch, a slot wait, the opt-in
[budget hold](reader-budget.md#reader-budget-counting-always-refusal-opt-in-off-by-default))
would freeze every new open of the file. Flodni keeps the cache
(`FOPEN_KEEP_CACHE`) when another handle of the same path is already open, so
a second reader is not held up by the first one's slow read. The first open of
a path, with no handle live, still drops the cache, which is what clears the
pages of a release that was replaced. Reads on an already open descriptor were
never affected. The pages stay valid because a file's inode number comes
from its torrent file (hash and index), so a replacement release has another
inode and its own cache.
