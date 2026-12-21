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

Flodni does not invalidate the kernel's cached names when a stub is removed or
replaced, so an `attr_timeout_seconds` or `entry_timeout_seconds` above 1 can
keep a removed stub visible for that long. Start logs a `[Config] WARNING` line
when either is above the default. The kernel's readahead is host policy: Flodni
never writes it.
