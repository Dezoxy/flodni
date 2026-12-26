# Sonarr and Radarr matching

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

## Sonarr episode matching

For Sonarr, a combined video in an uploaded v1 torrent can have a
staging name such as `S01E01E02` even when Flodni's mounted filename
contains only `S01E01`. The bridge adds consecutive episode markers
only when the source matches the returned season, first episode and
byte size unambiguously, and the mounted name matches the torrent.
The link still points to the exact file Flodni returned. Bare magnets,
ambiguous matches and unsupported naming patterns keep the mounted
name. Check Sonarr's episode associations before assuming a complete
season upgrade in those cases.

Sonarr [finishes the download client call][download] before it
[timestamps each episode][history]. Its history can report whole UTC
seconds. For a new Sonarr torrent job, Bridge waits up to one second
before acknowledging the add so the grab falls after the admission
second. Keep the two clocks synchronized. If Sonarr is behind, a new grab
can look stale. If it is ahead, Bridge can reject a future timestamp.
If Sonarr records a delayed grab from an earlier attempt after a new job
starts, the same hash and identical release details may leave Bridge
unable to tell the two attempts apart.

Bridge ignores rows through the admission second and keeps polling if
only old grabs exist. It requires a complete page of at most 250 matching
grab records, with dates consistent with the history IDs. The current
rows must agree on the series, release title, release type and release
identifier when present. Episodes recorded at different times need an
explicit season pack or multi-episode release to form a group. Bridge
checks the series and episode IDs against Sonarr's metadata and requires
one season. Conflicting evidence fails the job before filing in Core.

Bridge limits each Sonarr history, series and episode response to 1 MiB.
It rejects invalid JSON, duplicate keys, conflicting release fields and
inconsistent response lengths, including on a second history read.

Repeated episode IDs count once. When one distinct ID appears, Bridge
waits three seconds and reads history again if the two-minute polling
deadline allows. For an ordinary single episode or a grab with no release
type, an empty page or temporary connection failure on that second read
leaves the first result in use. Bridge sends an explicit episode number
when these rows resolve to one episode.

For a declared `SeasonPack` or `MultiEpisode`, Bridge keeps polling for
a second distinct target within the same deadline. A `SeasonPack` can
still file as one episode when Sonarr's matching season reports exactly
one total episode. Otherwise an unresolved pack fails before filing.
The grab history does not prove that every episode of a pack is present.

[download]: https://github.com/Sonarr/Sonarr/blob/v4.0.20.3014/src/NzbDrone.Core/Download/DownloadService.cs#L87-L129
[history]: https://github.com/Sonarr/Sonarr/blob/v4.0.20.3014/src/NzbDrone.Core/History/HistoryService.cs#L125-L171

## Radarr movie title warnings

For a torrent with a single Radarr grab record, Bridge checks the movie
title against the release name, the grab history title and, when available,
the video filename. It can log one of these fixed messages before sending
the release to Flodni for naming and staging.

```text
Radarr movie warning: torrent video filename conflicts with requested title
Radarr movie warning: release title conflicts with requested title
```

The filename takes precedence. It is checked only for an uploaded v1
torrent with one unambiguous video. Magnets, hybrid torrents and multiple
videos still allow the release check. Bridge uses the metadata it already
has. The warning adds no fields to logs, requests or saved jobs and leaves
acceptance, naming and staging unchanged.

The check requires a single year marker and at least two distinct,
unrelated words on each side. It considers the original title and
alternate titles from Radarr. A year difference alone never triggers a
warning. For the same or adjacent years, Bridge also requires both the
original title and an alternate title list. It skips uncertain evidence
such as numeric titles, common sequel markers and unrecognized scripts.
Missing aliases can still cause false warnings. Check the grab in Radarr
to confirm a mismatch.
