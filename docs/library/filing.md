# Filing releases

[Documentation](../README.md)

## Filing and naming

`POST /api/library/add` names what it writes from the request, not from the
release. These rules apply to new adds only: a stub already on disk is never
renamed and its registry row is never re-keyed, and stubs are found by the
`link=` hash in their content, not by name.

- **Short episodes.** A regular TV stub in the configured TV root can declare
  a size of at least 5 MiB when its filed show, season, episode, and release
  suffix match its path and stream identity. Movies and other video stubs
  still require 20 MiB. The same check applies when mounting, scanning at
  startup, and probing a library file.
- **Specials.** A pack file named `S00E01` is filed as season 0, under
  `Season.00` (the folder Plex reads as Specials), never as the requested
  season's episode 1. A single-episode add does not take a special's file for
  the requested episode either.
- **Season packs.** When a number like `101` or `show101` suggests season 1,
  episode 1, a conflicting season folder such as `Season.00` or `Season 2`
  rules out that guess, even with a disc folder in between. Explicit labels
  such as `S00E01` and `1x01` still take precedence. A new pack with no
  identifiable episode returns HTTP 422. Single episodes and absolute
  numbering keep their own rules.
- **Submitting an older pack again.** Flodni keeps a conflicting choice
  only when the existing stub and registry entry still identify the file
  that won under the old rule. The largest file for that episode won, with
  the first file winning a tie. The episode may still point to the wrong
  video until you explicitly repair it. If nothing else changes, the add
  returns HTTP 200 with `already_present` set to `true`. If another episode
  needs filing, the response includes both files and only the newly
  written episode triggers the add hook.
- **Samples.** A video file is skipped when "sample" is a word in its name or
  in the folder directly above it (not the release's root folder) and it is
  under 50 MiB, even when no larger file names the same episode. Each skip is
  logged (`ignored sample`). An explicit `file_index` can still select a file,
  except a named sample under 20 MiB for a TV episode. A single-episode add
  whose torrent does not name the episode takes
  the largest file that names no episode at all, never one named for another
  episode or a special.
- **Movie year.** The year in a movie's stub name is the request's
  `release_date` year. A number in the title (`Blade Runner 2049`,
  `Dune (2021)`) is part of the title and is not read as a second year. A title
  with no ASCII letter or digit is named with the first eight hash characters
  instead of an empty base with a leading underscore.
- **Dates.** `release_date` and `first_air_date` are empty or `YYYY` or
  `YYYY-MM-DD` in ASCII digits; anything else is a 400 that names the field. The
  year in a name (a movie stub, a show folder such as `Name (2013)`) is those four
  digits and nothing else, so a date can never put a separator or `..` into a path.
- **Episode key.** The registry key folds Latin letters with diacritics to
  their base letters (`Élite` gives `elite_s01e01`; before, the accented letter
  vanished and `Lite` shared the key). A show whose rows were registered under
  the old form keeps them: an add finds the row by the old key when the new one
  has none, and replaces it in place.

## Engine add semantics

Library add and inspect accept a literal `xt=urn:btih:` followed by 40 hex
digits or 32 unpadded Base32 characters. Either case works. Every BTIH and
the optional `hash` field must name the same torrent. An invalid or conflicting
identity returns HTTP 400 before any engine call. Equivalent forms share one
lowercase hex hash for engine requests, stored records and stubs. The library
leaves the supplied tracker parameters intact.

A hybrid magnet can include `xt=urn:btmh:1220` followed by 64 hex digits
after the v1 BTIH. Bridge and the library preserve this supplementary v2 hash
and reject conflicting repeats. GoStorm uses the v1 hash alone. It does not
verify the v2 hash against the content. V2-first and v2-only links are refused.

An add through the engine (`POST /torrents`, `/stream`, `/torrent/upload`, and
the library's add and inspect, which call `POST /torrents`) starts from the
link or file it was given, and for a hash the engine already stores it
restores the stored metainfo and peers. Trackers follow hard rule 3:

- **Stored, not known public** (a private torrent, or a record without
  metainfo): the request's trackers are ignored and the record's own are used.
  The log line carries a count only, since tracker URLs carry passkeys.
- **Stored and known public:** the request's trackers are merged with the
  record's, as before.
- **Already held in memory and not known public:** the add gives the live
  torrent no tracker.
- **Re-adding with new trackers** is remove, then add.
