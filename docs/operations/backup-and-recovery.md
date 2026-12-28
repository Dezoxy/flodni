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
