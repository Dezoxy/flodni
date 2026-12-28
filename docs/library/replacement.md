# Removal and replacement

[Documentation](../README.md)

## Removing a title

`POST /api/library/remove` takes a `path` or a `hash`. A hash removes every
stub whose own link carries that full 40-hex hash, whatever its file name: the
eight digits older tools put in the name (first eight for episodes, last eight
for movies) are not used, so a stub of another torrent that shares them is
left alone. The call reads each stub under both folders. A stub with no
readable hash is skipped and logged once per call. The torrent is dropped once
no stub links to it. A stub that cannot be read at all (an I/O error, or JSON that
does not parse) is not "no hash": it may be a sibling episode of a season pack,
so the torrent is kept and one line names the first such path. A stub that reads
fine and links to no hash is still skipped, as before.

Before dropping an unused torrent, Core checks for remaining stubs even
when the configured media directory is a symlink. It skips nested
directory links. A broken root link, a change of root during the scan
or a scan error keeps the torrent and its warm policy. This reference
check does not expand which files a removal by hash can delete.

A `path` is absolute, relative to a media directory, or the `fuse_path` an add
returned. Its parent folder, with symlinks resolved, must lie in a configured
media directory. A link to an outside or missing parent gives 400. A missing
stub in an ordinary directory gives 404. Flodni checks, reads and removes
the entry relative to the same open media directory.

If the final `.mkv` entry itself is a symlink, explicit removal by path
unlinks it without following it. This also applies to a dangling link or a
link to a directory. The target stays intact. A symlink in the physical
stub directory cannot supply a release hash. These rules are unit-tested.

## Replacing a release

**Implemented.** When an add of a TV release would replace episode stubs that
another release filed, the old stubs stay until the new release has shown it
delivers. The check reads the first 64 KiB of a bounded sample of the new
release's files: the file that replaces an existing stub, plus the first and
the last episode by season and episode number, three files at most. A sample
clip, an extra or a season-0 special is never chosen as first or last, and a
special is not read as the replaced file unless the release holds nothing else:
only the files the add would file are candidates. The reads run at the same time under one
60 s timeout, so a dead release costs one wait, not three. The replacement
goes ahead only if every sampled file reads. Otherwise the call answers 422,
the old stubs and registry rows stay, the new torrent is dropped, and the log
names the release. A release with one file is checked on that file; an add that
replaces nothing is not checked. A private torrent is read through its own
peer sources only.

Episode filenames use the first eight characters of a torrent hash.
If two releases have the same episode path, Flodni compares their full
hashes before applying the
[replace policy](../reference/file-lifecycle.md#replace-policy).
A successful replacement can reuse the path. An existing link to
that mount path can serve the new release after a fresh lookup.
Core asks the kernel to refresh that name before the add returns.
If the notification fails, wait for the configured
[FUSE timeout](../reference/fuse.md) before reopening. The default
entry timeout is one second. A replacement can still interrupt an old
reader. Reopen the file to read the new release. No file rename or
library migration is needed.

**Implemented.** Core records a TV replacement before changing the first
visible stub. One operation covers the entire request, including new
episodes in a pack that also replaces existing ones. After an interruption,
Core checks the whole operation before rolling back unpublished changes or
finishing cleanup of a committed replacement. A request timeout alone tells
you nothing about which release won. Check the listing after startup.
Recovery never drops a torrent.

Use ordinary directories and single-link regular files. Core refuses
ambiguous ownership, aliased paths and credentials in a stub it would
need to copy for rollback. The stream endpoint can use the configured
GoStorm base URL with a clean path prefix or the legacy `/stream` path.
Use only unescaped letters, digits, dots, underscores, hyphens and tildes
within prefix components. Replacement requests are limited to 10,000
episodes, 32 MiB of combined prior and proposed destination bytes and a
32 MiB journal. Metadata waits and the sample reads can run concurrently.
Publishing a replacement serializes library writes and costs extra
filesystem syncs.

If the log says `TV replacement needs review`, playback and browsing
remain available. Library writes return HTTP 503 and unlink through FUSE
returns a read-only filesystem error. Follow the
[recovery procedure](../operations/backup-and-recovery.md#interrupted-tv-replacements)
before retrying or removing either release.

Keep regular files in the physical stub directory. With `replace: "never"`,
a registered entry still occupies its path even if it is a dangling symlink.
Check the entry before removing a broken link by path. If the TV root has
moved, a registry row pointing outside the new root can be superseded.
Flodni leaves the file at the old location alone. In a mixed replacement,
an empty previous path or a clean absolute path outside the current TV
root changes only the previous registry mapping. The old filename must
match the episode and release. Core preserves that release even when
another episode in the pack shared it.

The trade-off: the check samples, it does not prove. A pack whose middle
episodes are dead but whose sampled files read still replaces the old stubs,
and those episodes then fail on first play. Reading every file would delay
every replacement by the slowest episode of the pack.
