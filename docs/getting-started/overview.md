# Flodni

[Documentation](../README.md)

Flodni lets Plex and other media servers play torrents and Usenet videos
through one Linux FUSE mount. A player can open a file, seek and start
playing without waiting for a full download. Flodni fetches the requested
ranges from the swarm or the Usenet provider and reuses cached bytes.

One Go binary runs the torrent engine, optional Usenet reader, filesystem
and control API. Your other tools handle search and release selection.

[Flodni Bridge](../../bridge/README.md) is an optional Python service for Sonarr
and Radarr. It accepts their download jobs and stages links into the
mount. Optional
[torrent readiness checks](../bridge/readiness.md#torrent-readiness-enforcement)
can delay completion until Core samples every selected video header.
Playback goes directly through Flodni. You can upgrade the bridge without
restarting the filesystem.

[Flodni Dashboard](../../dashboard/README.md) monitors Core and Bridge.
It runs separately behind a private HTTPS proxy.
[Overview](../dashboard/overview.md) compares torrent downloads, Usenet
downloads and successful file reads over the last five minutes or hour.
[Playback](../dashboard/playback.md) shows delivery rates, stalls and
optional Plex progress. Other [views](../dashboard/interface.md) cover
the network, cache, library, imports and service health. Administrators
can enable [Dashboard Settings](../dashboard/administration.md) with a
verified proxy identity. Core and Bridge work without Dashboard.
[Private service APIs](../deploy/authentication.md) remain available.

## Choose a source

| Source | What appears on the mount | Where to start |
|---|---|---|
| BitTorrent | Media files backed by torrent stubs. Episodes in a season pack share the same torrent. | [Run Flodni](../deploy/docker.md#running) and [file a release](../library/filing.md#filing-and-naming). |
| Usenet, opt-in | Read-only videos under `usenet/` from direct MKV or MP4 posts and supported split RAR4 or RAR5 archives. | [Configure the reader](../deploy/usenet.md#enable-on-an-isolated-instance) and [submit an NZB](../deploy/usenet.md#file-a-release). |

Usenet requires API authentication. Flodni checks that the articles are
available before publishing files. A supported archive contains one video
stored without compression.
[Encrypted archives](../deploy/usenet.md#enable-encrypted-archives)
require a password in the submitted NZB and a separate recovery key.
Keep that key when restoring the catalog. See the
[format limits](../deploy/usenet.md#what-will-play) before importing.

## Playback and caching

- **Torrents.** [Read-ahead](../playback/read-ahead.md#read-ahead-cache) buffers
  sequential reads.
  The [warmup cache](../playback/warmup.md#warmup-cache-eviction) can keep the
  start and end
  of a video on disk for later opens.
- **Usenet.** Playback has its own provider connections and a small
  RAM cache. During [sequential reads](../deploy/usenet.md#cost-and-buffering)
  Flodni can fetch the next article in advance. The optional
  [disk cache](../deploy/usenet.md#verified-video-ranges) keeps
  verified bytes from imports. A separate
  [warmup option](../deploy/usenet.md#warm-new-imports)
  can fill the first and last 4 MiB of each new video while idle.
  For encrypted videos the cache stores only the original ciphertext.

Uncached ranges still need an available source. Local Usenet configuration
or catalog failures leave torrent service available when the authentication
and path checks pass.
