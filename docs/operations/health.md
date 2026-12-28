# Health and startup

[Documentation](../README.md)

## Health and liveness

`GET /api/health` on the control port reports the mount, the engine and the
state database, each as `{"ok": ..., "reason": "..."}`, with an overall
`status` of `ok` (HTTP 200), `degraded` (engine or state database down) or
`down` (mount down), the last two with HTTP 503. It is open even when a token
is set and returns status words only. The image's health check runs
`flodni healthcheck`, which requests it on `127.0.0.1:<metrics_port>` and
exits 0 on HTTP 200 and 1 otherwise; run it with
`docker exec <container> flodni healthcheck`. If `config.json` cannot be read or
parsed at that moment (an edit in progress), it asks the port the file
names if that key still decoded, else the default 9080, rather than report
the daemon unhealthy.

The three checks run independently. Each request waits up to two seconds
per component and reports `timeout` for any check still running at its
deadline. Requests that overlap on a component share its running check.
A stuck mount operation can outlast the request. Further requests wait
on that same operation, each with its own deadline. Once it returns, the
next request starts a fresh check. Warnings are read for each report.

`GET /api/live` on the control port answers `200` and `ok` and checks nothing, so
a container or load balancer that only needs to know the process serves can poll
it cheaply. Unlike `/api/health` it runs no mount, engine or database check and
returns no `warnings`. It is open even when a token is set, for `GET` only
(other methods are refused like any other route).

**An unreadable `config.json` refuses to start.** A `config.json` that exists but
cannot be read, or does not parse (comments are stripped first; a value of the
wrong type counts), stops flodni at start with a line on stderr naming the file
and the cause, in every mode, token or not. Starting on defaults would open both
servers whatever the file said about auth. A missing file is still valid: defaults.
Fix the file (or remove it on purpose) and start again. Before upgrading from
v0.2.6, check `GET /api/startup` for the `config_parse_failed` alarm and clear it:
v0.2.6 started on the defaults and raised the alarm, and this version refuses.

The body also carries `warnings`, an array that is always present and is `[]`
when nothing is wrong. Its one value today is `no_play_webhook`, an advisory:
it never changes `status` or the HTTP code, so a deployment without a play
webhook stays healthy. The array is computed from memory, without a check.
See ["Play webhook"](../playback/plex.md#play-webhook) for what raises it.

## Startup report

Once the FUSE mount is up and the startup walk with its prunes has finished, the
daemon logs one line, `[Startup] report {json}`, and serves the same object at
`GET /api/startup` on the control port; in the `json` log format the line's
`msg` carries that object byte for byte, as in the text format. The endpoint
requires `read` in scoped mode and answers 503 until the report exists.
The health and liveness probes remain open.
It is built once and does not change afterwards. A pre-upgrade rehearsal can
read it instead of grepping the startup lines; those lines keep their text for
now (a test pins them), and the report is the interface that will stay stable
when logging changes.

`schema` is 1. A new field keeps it; a rename, a removal or a changed meaning
raises it.

| Field | Meaning |
| --- | --- |
| `version`, `config_path` | The build and the config file it read. |
| `warmup` | `active`, `dir`, `initial_size_bytes`, `dropped_stale`, `residues_dropped`: the `[DiskWarmup]` start lines. Not active: zeros and an empty `dir`. |
| `state_db` | `active`, `path`, `migration`: `already_completed`, `migrated`, `failed` (the open or the migration failed; the daemon runs on JSON) or `disabled`. |
| `inode_map.files_loaded` | Files in the inode map before the startup walk. |
| `fuse` | `mount_path`, `mounted`. |
| `library_unstored` | `n` of `of`: library torrents with no stored engine record. `null` when there are no stubs or the count is inconclusive. |
| `prunes` | `readability`, `file_state`, `inodes`, each `status` (`ran`, `skipped` or `failed`), a `reason` when not `ran`, and `rows_pruned`. A guarded skip carries the walk's `complete`, `errors` and `stubs`. |
| `invalid_stubs` | Stubs that parse but declare a size out of range. |
| `alarms` | Ids of the alarm conditions that fired, `[]` when none. |
| `auth` | `mode` (`open`, `legacy_token` or `scoped`), `tokens` (count), `scopes` (the sorted union in use) and `jwt`; no name, hash or path. |
| `opt_in` | The opt-in switches (`unconfirmed_readahead_clamp`, `attribute_fills_to_reader`, `redial_dropped_peer`, `engine_refill_v2`, `engine_cold_boost`, `tracker_tls_insecure`, `scrape_on_failure`, `hide_embedded_subtitles`, `persist_subtitle_plans`, `prepare_subtitle_plans_on_add`, `subtitle_plan_maintenance`, `pause_plex_subtitle_migration`, `warm_catchup_evict_never_played`, `dynamic_cache_quota`, `usenet_warm_on_add`, `torrent_import_readiness`), each `true` or `false`. |

Alarm ids: `config_parse_failed`, `config_paths_differ`, `settings_migrated`,
`settings_corrupt`, `torrents_migrated` (a legacy `torrserver.db` was carried
over), `head_density_check` (the one-shot head check ran; see
[Cache disk](../playback/warmup.md#cache-disk)),
`corrupt_cache`, `statedb_migrated`, `statedb_open_failed`,
`statedb_migration_failed`, `prune_skipped`, `ghost_inodes_pruned` and
and `state_not_on_mounted_volume` (the container entrypoint's warning). The report
is taken once, so a `corrupt_cache` removal after it is not in it.
