# Engine state and backup

[Documentation](../README.md)

`config.db`, in the engine's state directory, holds the only copy of each
torrent's metainfo since the strict wake (see
["A stub the engine does not store"](../library/stubs.md#a-stub-the-engine-does-not-store)).
Every commit to it is fsynced, so a crash or a power loss keeps the
records already saved. The file is created with mode 0600; a wider existing
file is tightened to 0600 at start, with one log line. On shutdown the daemon
unmounts, then stops the engine and closes the database. A commit costs two
fdatasyncs (plus a sync when the file grows). The wake save is debounced to
once per torrent per 30 s and skipped when the record is unchanged; the
idle-close save and a record update are not debounced. Watch the first-byte
and wake metrics after upgrading.

A commit that fails (a full disk, an I/O error) is not saved: the wake save
then reports "not saved" and does not start its 30 s debounce, so the next
save retries the record at once, and a removal that failed leaves the record in
place. Every failure is logged and counted in
`flodni_engine_db_write_errors_total{op}` (`set`, `rem` or `clear`, all present
from 0). Alert on any increase. Unsaved changes can be lost at restart.
`POST /torrents` with `action=add` and `save_to_db=true` waits for the
record to commit. A metadata timeout returns 504 and a failed save returns
500. Without that flag, success gives no persistence guarantee.
For `POST /torrent/upload`, send both multipart fields `save=true` and
`wait_for_save=true` to wait for the same confirmation. A failure does
not guarantee removal from the engine. With `save` alone the save runs
in the background, so check the counter for commit failures. Older
versions ignore the new field. For
[upload confirmation](../deploy/authentication.md#confirming-an-upload),
require both HTTP 200 and `X-Flodni-Save: committed` in the response.

To back it up, stop flodni and copy `config.db`: a cold copy is the safe one.
To restore, stop flodni, copy `config.db` back and start it.

## Interrupted TV replacements

**Implemented.** Back up the engine database, the physical stub tree and
the Core state directory together with Core stopped. Include hidden files,
the SQLite state database (`tiramisu.db` by default, or `state_db_path`)
and any SQLite sidecars. Keep the backup private. The preferred rollback
point is a complete cold backup from before the replacement.

Core writes private staging files named `.tv-replacement-*` beside the
destination. For a path shared by two full hashes it keeps a rollback
copy with the exact original bytes. Before publishing a stub, Core syncs
`STATE/tv-replacement.json` (mode 0600) and its directory and records
a matching fingerprint in the SQLite `tv_replacement` table. Schema 18
adds this single marker. The private file contains paths, full hashes,
previous and intended episode rows, file identities and byte fingerprints.
Treat it as private library data.

On startup Core checks the marker, every affected row and the directories
and files in the current TV root before cleanup runs. A previous-directory
row gives no authority to open or remove anything in the old root.
A prepared marker means the original registry still owns the episodes.
Core restores previous stubs and removes only proven new outputs.
The committed marker and all episode updates share one SQLite transaction.
Core keeps those new stubs and finishes retiring proven old stubs.
Recovery never removes either torrent. There can be an unused stored
release or a cold override afterward.

If the log says `TV replacement needs review`, Core has paused library
changes, registry cleanup and library prunes. Playback and browsing
continue. A missing or unreadable database with an intent, a missing
marker or file, changed ownership, or a failed sync can cause the hold.
Check other registered TV paths for dangling symlinks. A link can claim a
new stub as soon as Core publishes it, even under a different filename.
A crash between publishing the private file and recording the marker,
or between clearing the marker and removing the file, also needs review.

1. Pause external automation. Check the library listing and audit. Preserve
   both releases. Stop Core and take a separate cold copy before repairs.
2. Verify the configured TV root, state directory, SQLite path, ownership
   and mount availability. Restore the original mounts if they moved.
   Check for a legacy `tv_episode_registry.json` that could overwrite the
   SQLite registry on import. Do not edit the journal, clear the marker,
   rename stages or remove either release to force a retry.
3. If the original files and database are intact, correct the access or
   mount problem and restart Core. A copied file can have different inode
   or device numbers. A mismatched copy cannot prove ownership. If the
   hold persists, keep the evidence and restore a verified, consistent
   pre-operation backup before restarting. Avoid downgrading with a
   pending replacement. Older builds ignore the marker.
4. Confirm the hold cleared. Check the full hash and file index of each
   affected episode and read the files before resuming automation.
   Inspect any unused stored releases individually. An interruption
   before publication can leave hidden staging files. Core never sweeps
   unmatched files by name.

**Simulated.** Tests use synthetic stubs, SQLite and an engine double.
They include process exit, interrupted rollback and injected sync errors.
They do not simulate device firmware or a physical power cut.
