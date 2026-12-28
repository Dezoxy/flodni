# FUSE mount options

[Documentation](../README.md)

Core reads these settings when it creates the mount at startup.
Restart after a configuration change. Core refuses to start or save
a timeout outside its range. See the reasoning and host responsibilities in
[ADR 0005](../architecture/decisions/0005-fuse-timeouts-splice-readahead.md).

| Key | Values | Default |
| --- | --- | --- |
| `attr_timeout_seconds` | seconds, 0 to 60 | `1` |
| `entry_timeout_seconds` | seconds, 0 to 60 | `1` |
| `negative_timeout_seconds` | seconds, 0 to 60 | `0` |
| `fuse_disable_splice` | `true`, `false` | `false` |

**Implemented.** When a TV add changes episode stubs, Core asks the kernel
to forget the affected names before returning. This includes an old
name removed by a replacement, a reused name and any intermediate publication
that a rollback may have exposed. Core targets the first directory or file
missing from the mounted go-fuse tree. It leaves sibling entries alone.

This is best effort. A failed notification logs an aggregate warning and
does not undo a committed add. Other changes, including standalone removals
and external edits, can remain visible under the old name until cache expiry.
Core warns at startup if either attribute or entry timeout exceeds one second.
A nonzero negative timeout can also delay discovery of a new file. If an
external edit removed a directory that go-fuse still remembers, Core can
refresh the filename while the kernel still considers the directory absent.
The kernel's readahead remains host policy.

An optional test uses synthetic loopback files to check a cached miss,
an immediate reopen and a held descriptor independently of playback.
Run it in a disposable Linux container with `/dev/fuse` and direct mount
permission.

```sh
FLODNI_TEST_EPISODE_FUSE=1 go test -run '^TestMountedEpisodeEntries$' ./internal/daemon
```
