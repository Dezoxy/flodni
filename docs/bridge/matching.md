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

Sonarr can record a season grab one episode at a time. If the bridge
initially sees a single episode, it waits three seconds and reads the
history once more when the polling deadline allows. This also delays
single-episode torrent grabs. An empty result or temporary connection
failure on that second read leaves the first result in use. A partial
history can still look like a single episode if Sonarr takes longer
to finish recording the grab.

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
