# Cold releases

[Documentation](../README.md)

**Implemented, opt-in.** Choose `cold` when filing a release that should
stay available without background downloads. The choice covers every file
of one full info hash, even across seasons or multiple calls. A new hash
defaults to `normal`. Specify the policy again on each replacement hash.
Omitting the field leaves an existing choice alone.
An add returns `warm_policy` when you supply either new field or the release
is cold. List and file responses always include it.

## File a large TV pack

Send JSON to `POST /api/library/add` with the usual library credentials.
This example assumes the engine already has the release's metadata.
Substitute its full hash and the season that matches your catalogue.

```json
{
  "type": "tv",
  "title": "Example Series",
  "season": 1,
  "hash": "0123456789abcdef0123456789abcdef01234567",
  "warm_policy": "cold",
  "episode_numbering": "absolute",
  "replace": "never"
}
```

- `replace: "never"` keeps episodes already held from another release.
  Normal replacement rules still apply if you choose to replace them,
  including the [sample read](replacement.md#replacing-a-release).
- `episode_numbering: "absolute"` is independent of warming. Use it only
  for a TV pack whose filenames carry explicit episode tokens such as
  `Example Series EP5228.mkv`. That file becomes `S01E5228` here. Use one
  standalone `EP` token with a positive number of up to six digits. Files
  without a single usable token are ignored. The engine's `file_index`
  still selects the bytes. Omit the option for
  conventional season packs. Check the returned episode numbers, file
  count and skipped entries before linking the files into a media library.
  An absolute number alone cannot tell Flodni the aired season and episode.
  Check the show's [Plex episode order](https://support.plex.tv/articles/naming-and-organizing-your-tv-show-files/)
  and the media manager's order before exposing thousands of files.
- The JSON body limit is 1 MiB. Base64 leaves less than 768 KiB for
  `torrent_file`. For larger metadata, upload the original file to the
  engine's `POST /torrent/upload` first (multipart fields `file` and
  `save=true`, 32 MiB total body limit, `upload` scope). Check the returned
  hash against the expected hash before adding it. Stop on failure. Keep
  private metadata and tracker credentials out of logs and stubs.
- The call is synchronous. Budget for metadata acquisition, local writes
  and a JSON response with paths for each episode. Flodni's control server
  has a 600 s write timeout. A client or proxy can give up earlier.
  A timeout leaves the outcome unknown. Check `GET /api/library/list?type=tv`
  and retry the same pack request to complete missing work. Each stub is
  written atomically. The filesystem and SQLite share no transaction.
  After a crash during replacement, check for old paths before removing
  anything. Keep existing working files until the new ones are verified.

Cold packs and packs that specify either new option skip intact stubs and
registry rows on retry. Only newly written stubs trigger the add hook.
Repeated requests still ask the engine for metadata. Import, the response,
startup inventory and directory walks all scale with file count. A change
of policy takes one database write and leaves the stubs alone.

Use ordinary directories for shows and seasons under the configured TV
root. Episode lookup, backup, writes and rollback stay within that root.
An absolute symlink inside it or a link that leads outside it can prevent
filing. Media library symlinks into the FUSE mount still work.
The library reads at most 64 KiB of stub content and rejects larger files,
symlinks and special files as stubs. An unreadable stub can prevent cleanup
of a release because it might still refer to that hash.

**Simulated.** `TestColdAbsolutePackSQLiteRoundTrip` uses a fake engine,
real SQLite and 5,228 temporary stubs. In one Linux container run without
the race detector the first request took 5.29 s, the unchanged retry 0.24 s.
Go allocated about 68 MB cumulatively during the first request, including
the test client decoding the response. Peak memory was unmeasured. Add
and list responses were about 1.25 and 1.69 MB respectively. Paths,
storage speed and metadata acquisition affect these figures. The test
fetches no media.

## Change policy without filing again

Send `POST /api/library/policy` with the `library` scope in scoped mode.

```json
{"hash":"0123456789abcdef0123456789abcdef01234567","warm_policy":"cold"}
```

The response echoes the canonical hash and policy. Repeat with `normal`
to restore eligibility under the configured catch-up scope and pace.
Changing policy does not replay the add, flush windows, change playback
marks or request another media scan. It stops new automatic requests.
Piece requests already issued to the engine under the previous policy
can still transfer data later. Clearing shared piece priorities could
interrupt a player reading the same release.
Existing open handles keep their read mode until reopened.
Invalid inputs return 400, an unknown hash returns 404 and unavailable
policy storage returns 503. Use this route for an existing release. An add
that conflicts with its existing policy returns 409. A crash after saving
the policy but before filing the first stub can leave a cold override.
Retry the original add to keep it or send `normal` to clear that override.

Cold files skip warm on add, retries, catch-up, re-warming after eviction
and automatic tail completion. Playing a cold episode cannot trigger a
next-episode fill. A normal episode cannot warm a cold successor either.
Use `warm_policy` on library list and file responses to filter external
work. Cache occupancy and actual read failures still count. A cached file
can be cold by policy and a normal file can have an empty cache.
`flodni_warm_policy_cold_files` counts distinct hash and file index pairs.
`flodni_warm_policy_skipped_total` counts skipped work by trigger. Use
`flodni_warm_catchup_files` for the backlog. `flodni_readability_torrents`
still describes actual swarm evidence, so a never-read cold release is
expected there. Explicit tracker scrapes and metadata acquisition remain
independent of window warming.

## What a scan can still read

Listing, stat and opening a cold file do not need a swarm read. The first
data read can wake the torrent. Even with `pump_on_open` enabled, a cold
handle defers read-ahead until a play event or sustained sequential reads
indicate playback. An ordinary media probe can use existing SSD windows.
On a miss Flodni requests the needed range without starting a background
verification or SSD fill for that probe. Repeating the same probe after
the in-memory cache has gone can therefore cost another swarm read.

A reader can still request arbitrary offsets, and the
kernel and piece verification can require more bytes than a probe asked
for. A long analysis can look like playback. The configured subtitle
filter may need additional container metadata on first read. With subtitle
plan persistence active, even a warm file can need peers to verify that
metadata for a reusable plan. Later reads can resume an interrupted
preparation that is still in memory. Playback can populate the SSD cache
and cause normal quota eviction. First play can take longer while the
engine finds peers.

- **Plex.** Flodni keeps the coalesced library refresh so new episodes can
  appear. [Analysis](https://support.plex.tv/articles/200289336-analyze-media/)
  can read the content. For a large collection, first expose a few
  representative links, verify identification and playback, then publish
  links in batches. A separate library lets you turn off
  [preview thumbnails and intro detection](https://support.plex.tv/articles/advanced-setting-plex-tv-series-agent/)
  for just that collection. [Credits detection](https://support.plex.tv/articles/credits-detection/)
  can also be disabled for an individual show. Avoid bulk Analyze jobs.
- **Sonarr and import bridges.** Prefer linking the returned `fuse_path`
  over copying the mounted bytes. A symlink still forwards real reads.
  Sonarr can check [samples on import](https://github.com/Sonarr/Sonarr/blob/develop/src/NzbDrone.Core/MediaFiles/EpisodeImport/ImportDecisionMaker.cs)
  and [media information on rescan](https://github.com/Sonarr/Sonarr/blob/develop/src/NzbDrone.Core/MediaFiles/MediaInfo/UpdateMediaInfoService.cs).
  Check that the importer sends both options when needed. A bridge that
  omits them uses the existing defaults on the first add.
- **Probes and repairs.** Exclude cold hashes from scheduled validation,
  hashing, subtitle extraction and explicit library probes. Where a probe
  is necessary, prefer one file and only the fields needed.
  [ffprobe](https://ffmpeg.org/ffprobe.html) can seek or read to EOF when
  counting frames or packets. A smaller probe size can miss streams and
  does not cap total I/O. Inspect `/api/sessions` and unconfirmed read
  metrics before expanding a batch. A process name or a missing webhook
  cannot reliably distinguish a scan from a player.

## Migration and rollback

State database schema 17 adds a cold-release table and an index for finding
episode rows by path. Existing releases need no backfill or config changes.
SQLite uses a full sync for the policy write before the first stub becomes
visible. Other writes keep their configured sync mode.
Keep the database with the stubs across restarts. Explicitly disabling it
restores the original defaults and prevents policy writes. If the enabled
store fails to load, Flodni logs a warning and suspends automatic warming
because it cannot identify cold releases. Restore the store before relying
on the policy shown by the API or the cold read mode.

Removing one episode preserves the choice for its siblings.
Removing the last stub clears the override when Flodni can establish that
no other stub uses it. Check removal `warnings` for policy write failures.
After restoring database writes, retry the policy change to `normal` to
clear a leftover override. To undo a policy on a filed release, set it to
`normal`. Older binaries ignore cold overrides and can start warming the
pack. Before a binary downgrade, plan for that traffic or pause background
warming until a policy-aware version is running again. No schema downgrade
or cache purge is needed.
