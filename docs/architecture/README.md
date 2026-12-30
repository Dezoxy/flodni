# Architecture

## System

Flodni

## Purpose

Presents torrents and optional direct or stored RAR Usenet videos as
ordinary files and streams their bytes on demand to a media server.

## Architecture model

- [workspace.dsl](workspace.dsl) — entry point (fragments in [model/](model/))
- `make check` validates the model with the pinned Structurizr image;
  `make view` serves it at <http://localhost:8080/workspace/1>.

## Important views

| View | Question it answers |
|---|---|
| SystemContext | What does Flodni depend on, and who depends on it? |
| Containers | What runs, and which stores does it own? |
| Daemon | What are the parts of the single process? |
| LibraryPreparation | How does an explicit run verify files and save progress? |
| Authentication | Who may call the control API and the engine, and where is that checked? |

## Key decisions

- [0001 Hard-fork Tiramisu as Flodni](decisions/0001-hard-fork-tiramisu.md)
- [0002 Record readability in Flodni, choose releases outside it](decisions/0002-readability-evidence-in-engine.md)
- [0003 Make the file lifecycle explicit in the library API](decisions/0003-file-lifecycle-api.md) (accepted)
- [0004 Scope the API tokens and the panel sign-in](decisions/0004-scoped-authentication.md) (accepted)
- [0005 FUSE timeouts, splice, readahead](decisions/0005-fuse-timeouts-splice-readahead.md) (accepted)
- [0006 Calendar versioning](decisions/0006-calendar-versioning.md) (accepted)
- [0007 Stay on Flodni's engine, not Tentacle](decisions/0007-stay-off-tentacle.md) (accepted)
- [0008 Allow catch-up to evict never-played files](decisions/0008-catch-up-eviction.md) (accepted)
- [0009 Let the library keep a release cold until read](decisions/0009-cold-releases.md) (accepted)
- [0010 Resume subtitle preparation and optionally keep completed plans](decisions/0010-reuse-subtitle-preparation.md) (accepted)
- [0011 Retain subtitle plans independently of cached media](decisions/0011-retain-subtitle-plans.md) (accepted)
- [0012 Verify local metadata before preparing subtitle plans](decisions/0012-verify-local-subtitle-metadata.md) (accepted)
- [0013 Checkpoint one explicit library preparation run](decisions/0013-checkpoint-subtitle-preparation.md) (accepted)
- [0014 Bound cache growth on a dedicated volume](decisions/0014-bound-cache-growth.md) (accepted)
- [0015 Prepare subtitles during steady playback](decisions/0015-prepare-subtitles-during-steady-playback.md) (accepted)
- [0016 Prepare subtitles in parallel when idle](decisions/0016-prepare-subtitles-in-parallel.md) (accepted)
- [0017 Embed an optional Usenet reader](decisions/0017-embed-usenet.md) (accepted)
- [0018 Isolate Usenet startup failures](decisions/0018-isolate-usenet-startup-failures.md) (accepted)
- [0019 Seal Usenet archive keys](decisions/0019-seal-usenet-archive-keys.md) (accepted)
- [0020 Cache verified Usenet ranges](decisions/0020-cache-verified-usenet-ranges.md) (accepted)
- [0021 Run Flodni Bridge separately](decisions/0021-separate-bridge.md) (accepted)
- [0022 Run Flodni Dashboard separately](decisions/0022-separate-dashboard.md) (accepted)
- [0023 Core release names](decisions/0023-core-release-names.md) (accepted)
- [0024 Share unused cache capacity](decisions/0024-share-unused-cache-capacity.md) (accepted)
- [0025 Torrent import readiness](decisions/0025-torrent-import-readiness.md) (accepted)
- [0026 Consolidate browser access in Dashboard](decisions/0026-dashboard-administration.md) (accepted)
- [0027 Quarantine unlinked Usenet manifests offline](decisions/0027-quarantine-unlinked-manifests.md) (accepted)

New ADR: copy [templates/adr.md](templates/adr.md) to
`decisions/NNNN-short-title.md`. Keep this index up to date; there is
deliberately no README inside `decisions/`, because the ADR importer parses
every `.md` file in that folder.

## Written documentation

| Area | Documents |
|---|---|
| Narrative (opens the tab and the PDF) | [01 overview](overview/01-flodni.md) |
| Security | [Threat model: control API and token](security/threat-model.md) |

Only `overview/` is imported into the model by `!docs`; the threat model
reaches it as a symlink, `overview/02-threat-model.md`.

## Not documented here

The plan ([roadmap](../roadmap.md)), unplanned ideas ([ideas](../ideas.md))
and the inherited user guide
([README.upstream.md](../../README.upstream.md)).
