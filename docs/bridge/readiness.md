# Torrent readiness

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

## Enabling torrent readiness

Both services leave these checks off by default. Follow
[ADR 0025](../architecture/decisions/0025-torrent-import-readiness.md)
and verify the [pairing](compatibility.md#versions-and-compatibility) by
digest. Drain active filings before changing modes and restart Bridge each time.

1. Back up state and staging together. Start with
   `BRIDGE_TORRENT_READINESS=observe` and check for `mapped_unread`
   on representative movies, episodes and packs.
2. Review who has the `library` scope. Enable Core's
   [mounted header check](../reference/file-lifecycle.md#mounted-torrent-header-check)
   with `"torrent_import_readiness": true` in `config.json` and restart
   Core. Set `BRIDGE_TORRENT_READINESS=mounted` and check how often
   Core can sample every file under your existing warming policy.
3. Keep observing if cold files regularly return `inconclusive_unavailable`.
   The check uses verified local data only. It never starts a download or
   warms the cache. Only enforcement can keep a cold job paused.
4. Verify importer paths, recovery and rollback on an isolated setup.
   Only then consider `BRIDGE_TORRENT_READINESS=enforce`. Monitor the
   client queues and [Dashboard Imports](../dashboard/imports.md) for holds.

## Torrent mapping observations

With `BRIDGE_TORRENT_READINESS=observe`, Bridge logs one result after
successfully staging a torrent job. A pack is one job. Bridge checks
the original Core add response against the requested hash, media type,
season and any requested single episode. It checks that file indices
are unique and positive, sizes are positive and virtual names follow
Core conventions. A combined episode counts once even when the staging
link has an alias.

- `mapped_unread` means the returned mapping passed these checks.
  Bridge has no evidence that the files open or contain readable bytes.
- `inconclusive_*` means Bridge could not validate the mapping. This
  includes unsupported layouts, responses over 128 files and packs
  containing specials outside the requested season. Enforcement holds
  jobs whose mapping fails the same checks.

For packs, Bridge checks only the files Core returned. It cannot detect
an omitted episode from a season request alone or independently verify
the reported indices and sizes against the mount.

The `observe` setting adds no requests. Bridge opens no media in any
mode. Both observation modes run after publication. A staged job still
reports `stoppedUP` with progress 1 even when a file is unreadable.
Neither mode protects a previous stub, confirms an import or predicts
playback. Both observation modes leave the journal format unchanged.
Neither repeats the add or staging operation. To disable observations,
unset the variable and restart after draining filings. An interrupted
`metaDL` job still becomes an error on restart.

## Mounted torrent observations

Set `BRIDGE_TORRENT_READINESS=mounted` to have Core check headers after
the mapping passes. This requires Core's `torrent_import_readiness`
setting and an existing scoped token with `library` permission. Bridge
uses the same token file as the add request. It needs no mount access
or additional scope. A missing token, disabled endpoint or older Core
leaves the observation inconclusive. Duplicate JSON fields in the
original add reply disqualify the entire mapping for mounted checks.
Normal staging keeps the same decoded values as before.

Two background workers share eight job slots, separate from filing.
Each turn sends one `POST /api/library/readiness` with the full hash,
Core file index, size and original relative virtual path. Each job has
one file in flight at a time. After a successful sample, a pack goes
to the back of the queue. Bridge uses a seven-second socket timeout
and checks the elapsed time while reading the reply, capped at 1 KiB.
It follows no redirects. A slow connection can occupy a worker.

Bridge logs `sampled` only if Core sampled every selected file.
Core uses verified local data through its own mount. The first
inconclusive file stops the pass with `inconclusive_busy`,
`inconclusive_timeout`, `inconclusive_mismatch` or
`inconclusive_unavailable`. A full Bridge queue also gives
`inconclusive_busy`. These results cannot establish swarm failure.

For `unavailable`, Bridge counts an optional
[Core reason](../reference/file-lifecycle.md#mounted-torrent-header-check)
when a single `X-Flodni-Readiness-Reason` header identifies a playback
guard, missing verified header bytes or a helper failure. Missing,
duplicate and unknown values leave the result unclassified. Reasons
never change the log message, retry schedule, journal or enforcement.

After a first `busy`, `timeout` or `unavailable` result from a mounted
check, Bridge can make **one** follow-up pass. It waits at least 60
seconds from that result to allow normal warming to progress. A worker
can process other jobs during the delay. The follow-up starts from the
first physical file, even when only the last file failed. A previously
sampled file can have changed in the meantime. Bridge logs the result as
`Torrent mounted follow-up`. A later success does not prove that warming
caused the change.

Waiting jobs occupy at most four of the eight slots. When all four are
waiting, Bridge skips another follow-up. If all eight slots are occupied,
Bridge refuses the initial observation. It never schedules a follow-up
for queue refusal, an ambiguous mapping, a mismatch or a successful pass.
See [mounted activity](dashboard.md#mounted-activity) for the counters.

Removing or replacing a job discards remaining checks and late results,
including after a new grab of the same hash. In-flight requests can still
finish on Core. Shutdown drops queued work and delayed observations.
Bridge does not reconstruct observations from the journal on restart.

## Torrent readiness enforcement

Set `BRIDGE_TORRENT_READINESS=enforce` only with the same Core setting
and scoped token required for mounted observations. Verify that importers
see the same virtual tree as Core. Enforcement requires `LINK_ROOT` and
`CLOUD_ROOT` to be absolute paths below the filesystem root with no
`.` or `..` components. Bridge checks the configured strings at startup
without opening media. Bridge checks new torrent grabs before
creating staging links or reporting completion. Existing staged rows and
Usenet jobs keep their previous behavior.

- A job starts in `checkingDL` (queued) at zero progress. The size is zero
  until the selected files are known. Bridge then reports their total size.
  Until publication, the file list and both paths are empty and the job has
  no completion time. Eight queued or checking jobs fill the readiness
  limit. A new job then gets HTTP 503 even if a filing worker is free.
- Bridge saves the validated selection, aliases and retry schedule in
  `torrents.json`. The two mounted workers sample one physical file per
  turn. A combined episode keeps its staging alias and needs one sample.
  A successful pass must cover every selected file within two minutes
  and finish before the job expires. Only then can Bridge publish links
  and report `stoppedUP` at full progress.
- A busy or unavailable reader, timeout or mismatch ends that pass.
  Bridge records each attempt before making requests. Up to nine passes
  can start over 30 minutes from receipt of the mapping. Delays start at
  15 seconds and grow to eight minutes, with a shorter final delay. Each
  retry starts from the first file. Restarting resumes the saved schedule
  without reusing samples or repeating the add.
- On expiry, Bridge reports `stoppedDL` (paused) for manual review.
  An uncertain add, duplicate JSON field in the add response, missing or
  invalid mapping or restart before the mapping was saved goes directly
  on hold. Holds retain the known size and free readiness capacity.
  Dashboard shows **In progress** while checking and **On hold** when
  readiness remains unconfirmed. Older builds can show **Unknown** for
  [torrent holds](dashboard.md#current-journal-status).

Bridge checks the job identity and deadlines again immediately before
replacing the journal, then logs `Torrent readiness verified` only after
the [journal and directory syncs](operations.md#job-journal-durability)
succeed. A directory sync failure pauses further checks and preserves
the staging links referenced by the visible row. Killing Bridge between
link creation and commit can leave unreferenced staging links without
reporting completion. Use [`--check-staging`](staging.md) to detect them.

Inspect Core, the virtual mount and the library before retrying. Core can
already have replaced a TV stub during filing. A sampled header cannot
guarantee later playback or confirm import. Bridge takes no automatic
removal, blocklist, search or replacement action for readiness failures.
The existing configured public seeder rejection still reports an error.
A repeat submission of a held hash keeps its hold. After resolving the
cause, manually remove the queue item in the app without blocklisting,
deleting media or requesting a replacement search, then explicitly grab
the release again if needed.

**Rollback.** Drain pending checks where possible. Unset
`BRIDGE_TORRENT_READINESS` or set it to `0` **before**
switching to any earlier Bridge binary. Older versions can reject even
`mounted` at startup. Restarting this version without enforcement converts
pending checks to manual holds. Earlier versions leave `checkingDL` and
`stoppedDL` rows incomplete and cannot resume checks. They may synthesize
paths from titles, but there are no staged links for those pending rows.
After disabling Bridge checks, set `torrent_import_readiness` to `false`
and restart Core to close the endpoint.
