# Plex and playback signals

[Documentation](../README.md)

## Play webhook

Some features act on a play that the media server reports by webhook, and do
nothing without one. A webhook that never arrives, is refused by the token
check or matches no file looks exactly like a library nobody plays: nothing
fails, the features are just inactive.

| Feature | Needs the webhook to | State |
| --- | --- | --- |
| Played-file protection (see ["Warmup cache eviction"](warmup.md#warmup-cache-eviction)) | mark a file played, so eviction ranks it last | Built |
| Reader budget refusal (see ["Reader budget"](reader-budget.md#reader-budget-counting-always-refusal-opt-in-off-by-default)) | arm: refusal starts at the first matched play webhook after start, and a webhook confirms a play | Built, opt-in, off by default (`refuse_unconfirmed_reads`) |
| Keep-alive of a confirmed play (see ["Keep-alive"](#keep-alive)) | confirm the play, so its torrent is not closed for idleness | Built, on by default (`playback_keepalive_minutes`) |
| Re-announce of a starved confirmed torrent (see ["Starved-torrent re-announce"](../operations/trackers.md#starved-torrent-re-announce)) | ask the torrent's own trackers for peers when playback starves | Built, on by default; not measured on a real swarm |

- **Set it up.** Point the media server's webhook at
  `http://<host>:<metrics_port>/plex/webhook` (`/webhook` answers the same
  way). With `api_token` set, the URL needs `?token=<token>`, because
  Plex cannot send headers; without it every webhook is answered
  401 and nothing is counted. A webhook counts when it is a play or resume
  of a movie or an episode. It is matched when it resolves to one file of
  the library.
- **Verified TV episode links (implemented).** When a show webhook names
  one media version with one `.mkv` part, Core checks whether `plex_path_map`
  resolves it through a library symlink to a torrent under `tv/` with
  `warm_policy` set to `normal`. Core verifies the physical stub. A play,
  resume or stop normally requires a registered file with the same path,
  torrent hash, file index and size. A conflicting file name, a shared
  IMDb id, the IMDb bootstrap and a fuzzy title match cannot redirect
  the event to another episode.

  **Stop after restart.** SQLite restores a playback confirmation with
  the path and torrent hash but no file index. Before the first reopen,
  a stop with that exact mapped path and hash can clear the confirmation
  only if the path has no active or paused session, conflicting target, open
  handle or pump. This exception cannot confirm a play or resume, mark
  a file played or override a conflicting file identity.

  Once Core registers the full matching file identity, the usual rules
  apply. This includes a reader that resolved the file under `cold`
  policy before the policy changed to `normal`. A cold handle still
  cannot claim a pending start at Open.

  A matched play or resume counts as `basename` if the reported file name
  equals the stub's name and `path_map` otherwise. Only that episode can
  be marked played. If the registration is missing or stale, the start
  counts as unmatched and can wait up to five seconds for the same file
  to open. Stops still cancel pending starts under the player identity
  rules below.
- **Other webhooks.** Movies, shows with multiple versions or parts and
  events without a verified TV link use the usual matching order. Steps
  1 and 2 require a sender that includes `Metadata.Media[].Part[].file`.
  Plex Media Server's own webhook carried no file path in a live check,
  so it used steps 3 to 5.

  Core tries (1) the reported file's base name, byte for byte, (2) the
  mapped symlink target's base name, (3) the IMDb id, (4) for a play or
  resume with an IMDb id, the only registered file of that library type
  with no id yet (bootstrap), then (5) a fuzzy title match. The first
  match wins. A fuzzy match can pick the wrong file. When several files
  tie on the title and the webhook carries a year, only those whose name
  holds that year stay ("Alien" is a substring of "Aliens").
- **`plex_path_map`** in `config.json` (default empty = off, read live) is for
  a library of Sonarr or Radarr named symlinks into the mount, where the
  media server's file name never equals the stub's (`Show Name - S01E02 -
  Title WEBDL-720p.mkv` against `Show_Name_S01E02_1a2b3c4d.mkv`). It maps a
  media server path prefix to the path of the same files inside this
  container, for example `{"/movies/": "/media/movies/", "/series/":
  "/media/series/"}`; both sides must be absolute, and an entry that is not
  is logged as a `WARNING` and ignored. For step 2, Core uses the longest
  matching prefix and checks each mapped path with `lstat`. For a symlink
  it compares the target's base name with the registered file names.
  It resolves relative targets from the link's folder. It does not walk
  directories or follow a chain. A missing path or regular file gives
  no match at this step. Use the map when
  `flodni_playback_webhooks_received_total{matched="false"}` moves for a
  library of symlinks; the library must be mounted read-only in this container
  at the mapped path. The lookup is meant for a local (not network) library
  bind and runs inline in the webhook handler, at most 8 paths per webhook: a
  hung mount delays that webhook. Prefixes and targets are cleaned at load;
  a prefix given twice keeps the first in sorted order, with a warning.
  Unit-tested against symlinks in a temporary folder.
- **Play before Open.** An unmatched play or resume can arrive just before
  the torrent file opens. Core can hold 32 pending paths in memory.
  Each path can track up to 16 player fingerprints. The first receipt
  sets a five-second deadline for all players on the same target.
  Later events and opens clear expired records. Duplicates cannot
  extend the deadline. Only starts received by the time the file
  opens can confirm that Open. A later receipt cannot cancel an
  eligible start just because matching is still in progress.
  This needs one media version with one
  part and an explicit `plex_path_map` to a library symlink. For example,
  `{"/series":"/library"}` lets a sender report `/series/episode.mkv` when
  `/library/episode.mkv` points into the shared mount. When the mount prefix
  differs, Core also translates the link target through the path map.
  Core reads only the physical stub. It rechecks the mapping, section,
  canonical relative path, stub identity, torrent hash, file index and size
  against the opened file. A successful Open can use the start once. Cold
  policy, Usenet and readiness probes are excluded. An identified stop
  on the same verified link and stub can leave another known player's
  start in place. A stop without a usable identity cancels earlier
  starts for the target. An ambiguous stop can clear all older starts.
  A stop or file teardown can also discard another notification still
  being resolved.

  Recovery confirms playback in memory, enables normal pump startup and
  refreshes the matched timestamp. The original receipt still counts once
  as `matched="false"` and `rule="none"`. Recovery alone never arms reader
  refusal, marks a file played for eviction protection or warms the next
  episode. Playback state follows the usual periodic save and stop handling.
  A pump started by recovery uses the in-memory resume position and skips
  the database lookup. With no saved position in memory it can start near
  the beginning until the first playback read corrects its position.
- **Which rule matched.**
  `flodni_playback_webhook_match_rule_total{rule}` counts the same webhooks
  by rule: `basename`, `path_map`, `imdb` (the id, or the bootstrap), `fuzzy`
  or `none`, and `linked` (below). `fuzzy` is a guess. With Plex as the
  sender, `basename` and `path_map` stay at 0 and plays land on `imdb`,
  `linked` or `fuzzy`; `imdb` is exact only while one registered file holds
  that id.
- **Several files fit: the linked one.** Where a library holds Sonarr or Radarr
  symlinks into the mount, a release an upgrade replaced stays as its own stub
  and no symlink points at it any more, so several stubs can share one IMDb
  id. A background task, never the webhook handler, walks the targets of
  `plex_path_map` (the container-side roots) every 5 minutes, and once more,
  at most every 30 seconds, after a webhook found several candidates. It uses
  the directory listing and `readlink` only: it never follows a link, opens a
  file or touches a target, and a dangling link still counts. It publishes the
  set of stub base names some library symlink points at (a relative target is
  read against the link's folder). When the IMDb pass or the fuzzy pass (the
  best level, with ties) yields more than one candidate for a play, resume or
  stop, and exactly one of them is in that set, that one is the match. For a
  show, the fuzzy tie counts only files whose own season and episode equal the
  webhook's, and none is picked when the webhook carries no season or episode;
  for a movie, only files whose name carries the webhook's year, and none is
  picked when it carries no year (a title can be a substring of another).
  A play matched this way is counted as `rule="linked"` (a stop is not counted
  by rule), and it marks that file played when the played mark's own tiers
  reach the same file. A stop matched this way is honoured with a handle open,
  like a unique IMDb match, only when the file's season and episode (a
  movie's year) agree with the webhook's. The library-type bootstrap (step 4)
  is not narrowed. With none or several of them linked, with no
  `plex_path_map`, or before the first walk has finished, matching is as
  before; one candidate is never narrowed.
  Limits: a set older than 15 minutes (three walks) is not used, so a walk
  that keeps failing falls back to the matching above; the webhook that asks
  for an early walk is matched with the old set; a walk that exceeds its
  bounds (2 million entries or 2 minutes) or cannot read a root keeps the
  previous set; an unreadable folder inside a root is logged once and skipped,
  and a stub reached only through a folder symlink (never followed) or such a
  folder counts as unlinked; a root that is itself a symlink is resolved once
  per walk; the roots must be mounted in this container. Unit-tested against
  symlinks in a temporary folder; not run against a media server.
- **Other senders.** Any client may post the same JSON (`Content-Type:
  application/json`, or a form field `payload`), with the same token rule.
  The handler reads:
  - `event`: `media.play`, `media.resume` or `media.stop`; anything else is
    ignored.
  - `Metadata.librarySectionType`: `movie` or `show` (not `episode`);
    anything else is ignored.
  - `Metadata.Media[].Part[].file`: the file's path in the sender's library,
    for verified TV links and steps 1 and 2.
  - For the fallbacks: `Metadata.title`, `grandparentTitle`, `year`,
    `parentIndex` and `index`. Numbers may be quoted.
  - An IMDb id anywhere in the body as `"imdb://tt…"`, for example
    `"Guid":[{"id":"imdb://tt…"}]`.

  A body that does not parse is logged and dropped.
- **Several viewers of one file (implemented).** The usual match finds
  the file first. A distinct `Player.uuid` on an unambiguous play or
  resume helps Core tell two players apart. A repeated event from the
  same player adds no viewer. Core holds only a process-local fingerprint
  for this check, independent of the optional Dashboard player labels.
  It keeps at most 16 receipts per file, valid for four hours. While
  the playback state exists, a stop receipt can outlive the session.
  This prevents an older play or resume from the same player from
  reopening it after slow matching. A later play can still start it.

  A stop from one of two known players leaves the other player's
  confirmation and shared read-ahead pump in place. A repeated stop
  from the first player cannot end the second play. Without usable
  identifiers, two distinct sustained reads can also keep playback
  alive through the first stop. A repeated play or resume cannot use
  the same reads to override the final stop. A newly opened handle can
  protect a later departure once it establishes a distinct sustained
  read. Separate opens alone give no such evidence. Two viewers behind
  one identifier or one merged read can be indistinguishable from a
  single viewer.
- **Check it.** The startup line, `[Webhook]`, says when the last matched
  play webhook arrived (`never` if none), whether played-file protection has
  a recorded play (`active`) or not (`inactive`), whether the reader budget
  refusal is `off` or `on` (it arms at the first matched play webhook after
  that start, never from a stored time), the warning window, and the
  keep-alive settings (`keep-alive: on (15 min ..., max 4 torrents)`, with
  `inactive until a play webhook matches` while none has matched, or
  `keep-alive: off`). At run time
  `flodni_playback_webhooks_received_total{matched}` counts the webhooks and
  `flodni_playback_webhook_last_timestamp_seconds{matched}` is the time of the
  last of each kind (0 = none seen). If only the `matched="false"` count
  increases, webhooks arrive but resolve to no file at receipt. A start
  recovered at Open updates the matched timestamp.
  A webhook refused for a missing or wrong token logs
  `[Control] 401 POST /plex/webhook from <address>` (or `/webhook`).
- **The warning.** It is raised when a reader session crossed
  `unconfirmed_read_margin_mb` and closed with no play confirmed within
  `playback_webhook_warn_days`, and no matched play webhook arrived in that
  time (a webhook never received counts). It appears as `no_play_webhook` in
  the `warnings` array of `/api/health`, as
  `flodni_warning{name="no_play_webhook"}` set to 1, and as one
  `WARNING: [Webhook]` log line when it turns on (one more line when it
  clears, none while it holds). It is re-evaluated hourly and when such a
  session closes. A session that crossed the margin is one the budget
  counted; see
  ["Reader budget"](reader-budget.md#reader-budget-counting-always-refusal-opt-in-off-by-default)
  for what counts.
- **A false warning.** A hasher, a copy or a media server's analysis pass
  also closes as an unconfirmed session, so the warning can fire in a
  library where nobody played anything and none was expected. When every
  such session since start (or since the last matched webhook) came from a
  process named like a known hasher or analysis tool (`md5sum`, `sha1sum`,
  `sha224sum`, `sha256sum`, `sha384sum`, `sha512sum`, `b2sum`, `cksum`,
  `xxhsum`, `ffprobe`, `mediainfo`), the log line says it is possibly a false
  warning. The warning still fires; nothing is excluded. The name is empty
  for a reader in another PID namespace (a media server in its own
  container), which then counts as unknown, so the note appears only for
  tools run where Flodni can see the process. The process name is
  not known for times restored from a restart, so a restart removes that
  note. A file smaller than the head and tail windows plus the margin never
  crosses the margin, so a library of only small files stays silent.
- **`playback_webhook_warn_days`** in `config.json` (default 7, read live; 0
  turns the warning off, the startup line and the series stay; a negative or
  absurd value is logged and replaced by 7).
- **State.** The three times (last matched webhook, last unmatched webhook,
  last unconfirmed session) are in the state database table `daemon_marks`
  (schema 15), written at most once an hour each. With the state database
  off they live since start and are gone at restart.

## Keep-alive

Built (Reliability step 8), on by default. The engine closes a torrent that
has had no reader for its idle timeout (15 s unless the engine's settings say
otherwise), which keeps idle titles cheap. A media server reads in bursts, and
a direct play or a throttled transcoder can wait longer than that between
reads; the torrent then closes and the next read reopens it with a new
announce and a new search for peers. The keep-alive stops the close while a
play is confirmed.

- **What it holds.** A torrent is not closed for idleness while a file of it
  has a webhook-confirmed playback that is not stopped. It needs the play
  webhook: with none configured, reachable and matching, nothing is confirmed
  and the keep-alive silently does nothing. See ["Play webhook"](#play-webhook).
  A reader with
  no confirmed playback, a library scan, warm on add and catch-up keep the
  plain idle close. The hold is decided from the playback state each time the
  engine would close the torrent, so a torrent that was closed and reopened
  is held again and nothing is left to clear. It only suppresses a close: it
  adds no tracker, DHT, PEX or wake, so a private torrent gets nothing it
  would not have had.
- **How it ends.** The final stop webhook releases the playback hold.
  The engine can then close after the stop's 30 s grace. Otherwise it ends
  `playback_keepalive_minutes` after the last activity, which is the later of
  the last read of the file and the last play or resume webhook. A pause
  webhook does not extend it, so a pause longer than the ceiling costs one
  reconnect on resume. A missed stop webhook is covered by the same ceiling.
  A read of a confirmed file whose stop never arrived (a scanner touching it)
  starts the ceiling again.
- **The cap.** At most `playback_keepalive_max_torrents` torrents are held at
  once. The most recently active win; a torrent over the cap falls back to the
  plain idle close and is counted once in `flodni_keepalive_evicted_total`.
  The ranking counts every confirmed playback, including torrents that still
  have a reader and so need no hold, so the held gauge can sit below the cap.
  Each held torrent keeps its engine cache, up to `CacheSize` (default
  128 MB), and its peer connections. Size the cap so that cap x `CacheSize`
  stays well under the container's memory limit: four held torrents at 512 MB
  is about 2 GB. The read-ahead cache is one global budget and does not grow
  with the number of plays. The pumps of playing files divide the budget
  left after accounting for unread RAM held by players without a pump.
  A pump gets at least 32 MiB or two chunks, whichever is larger, up to the
  configured budget. Its lead limit leaves up to three chunks of slack
  within that share. The minimum keeps pumps moving under pressure, so the
  shares can still add up to more than the budget and force evictions.
  See `flodni_pump_lead_limit_bytes` and `flodni_readahead_reserved_bytes`.
  A held torrent keeps uploading what its cache
  holds, under the configured limits, for the play plus the ceiling.
- **The off switch.** Set `playback_keepalive_minutes` (default 15, read live)
  to 0 to let the engine idle-close eligible torrents during confirmed
  playback. A negative value or one over 1440 is logged and replaced by 15.
  A ceiling above 15 minutes is cut short when no handle is open, because
  the playback state is dropped 15 minutes after the last activity.
  `playback_keepalive_max_torrents` (default 4, read live) is the cap, never a
  switch: its minimum is 1, and 0 or a negative value is logged and replaced
  by 4.
- **Metrics.** `flodni_keepalive_held_torrents` (gauge),
  `flodni_keepalive_releases_total{reason="stop|ceiling"}` and
  `flodni_keepalive_evicted_total`, all present from 0; and
  `flodni_torrent_idle_closes_total{confirmed}` and
  `flodni_torrent_reopens_total{confirmed}` to see whether confirmed plays
  still close. The `[Webhook]` startup line states the effective settings.
- **Limits.** The engine applies its 15 s default idle timeout once a torrent
  is eligible for idle expiry. A charged read during
  [subtitle preparation](subtitles.md#prepare-an-existing-library-once) can
  defer expiry
  for the duration of that read. The read-ahead pump has its own 2 hour idle
  limit for a confirmed session, and an open stream still restarts its engine
  reader every idle timeout. The keep-alive state is
  rebuilt at most once a second, so a read shows in the hold within a second;
  a stop or a confirming webhook takes effect at once. Tested by unit tests
  and by the end-to-end `keep-alive` variant (a confirmed torrent is held
  through two idle windows and released by a stop webhook); the ceiling is
  unit-tested only.
