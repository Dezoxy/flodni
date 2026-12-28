# Check staging

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

In the container, run `python3 -B /app/flodni_bridge.py --check-staging`
with the same mounts, paths and Usenet setting as the bridge. It prints
counts only, skips startup and recovery, reads no credentials and never
follows links or opens media. It compares completed jobs with folders in
the four Bridge categories and checks torrent link names once per folder,
including shared legacy folders.
A missing torrent folder also counts all its missing links. The Usenet
journal lacks filenames, so the check counts observed links in completed
folders and flags empty folders. It cannot detect individual missing Usenet
links or tell whether media targets exist. Both offline commands ignore
the separate manifest companion. An interrupted job can leave intentional
links listed as unreferenced.
[Review the interruption](operations.md#interrupted-submissions) before
changing those links.

Exit `0` means no discrepancies observed. Exit `1` means missing or
unreferenced entries or empty completed Usenet folders. Exit `2` means
incomplete results. Unsafe entries and malformed journals count as
`unsafe`. Access failures, missing required journals and scan limits count
as `unreadable`. A missing Usenet journal is optional only when Usenet is
disabled and both Usenet categories are absent. An invalid journal skips
its categories. The limits are 16 MiB per journal, 64 components per root
and 100,000 staging entries overall. A live job can change between the
journal read and directory scan. Repeat when idle before investigating
residue. The command never repairs or deletes entries.

## Staging report

**Implemented in Bridge.** Use this one-off command with offline copies
of the journals and staging tree. It groups evidence for investigation.
It cannot establish that an entry is safe to remove. The Bridge server
needs no library mount and never runs this scan.

```sh
python3 -B /app/flodni_bridge.py --staging-report
python3 -B /app/flodni_bridge.py --staging-report --library-root /audit/library
```

Preserve staging paths, symlink text and modification times when preparing
the copies. Keep `LINK_ROOT` at the absolute path recorded in the torrent
journal. Set `CLOUD_ROOT` to the absolute virtual prefix used by the links.
The report only compares this prefix as text. Leave the virtual filesystem
unmounted. For library evidence, supply a separate offline library tree.
Prefer read-only mounts for every input. The command uses read-only calls
even on writable filesystems. It never follows links, opens media files,
contacts clients or asks for credentials. Filesystem access times can
still change when reading metadata or journals.

Use separate absolute roots without parent traversal. The library argument
must be canonical, without dot components, repeated or trailing slashes.
Bridge rejects overlapping paths, filesystem roots, paths under `/dev`,
`/proc` or `/sys` and symlink components. It checks directory identities
against state and staging while descending the library and refuses to
cross devices below the library root. Do not mount aliases or nested
filesystems inside the copies. Some bind mounts can share a device and
escape detection.

### Reading the report

The version 1 JSON object includes the original aggregate `counts`,
a `library` scan status and grouped `rows`. The exit codes above still
apply. Before reading either journal, the report requires a regular
file with exactly one hard link. It also checks torrent rows against
the server's schema. An invalid journal skips that protocol. Never
treat missing groups in an incomplete report as evidence of absence.

- Each row counts one combination of `category`, `kind` (`folder` or
  `link`), `age`, `journal` and `library`. Shared legacy folders and link
  names count once per category and folder. No names or paths are printed.
- `age` uses each directory's or symlink's own modification time at the
  start of the scan, in elapsed 24-hour days. The buckets are `under_1d`,
  `1_to_6d`, `7_to_29d` and `30d_or_more`. Missing entries and future or
  nonpositive timestamps give `unknown`. Changes to a directory's contents
  can reset its time. This does not measure job age or last playback.
- `journal` is `matched` for a completed folder or a recorded torrent link
  name and `unmatched` for an observed entry without that match.
  `folder_only` means the Usenet journal identifies the completed folder
  but lacks link names. `missing` means an expected entry was absent.
- The top-level `library` is `not_requested`, `scanned` or `incomplete`.
  Only a successful scan can produce a row with `library` set to
  `matched`. This means a library symlink has exactly the same absolute
  virtual media target as the staging link. A renamed library link can
  match. Multiple library links to one target count the staged link once.
  A dangling target can match because the check never opens the target.
  This cannot prove a successful import or a working file.
- Every other row has `library` set to `unknown`, including folders,
  missing links and links with no exact evidence. The report recognizes
  direct media targets under `movies`, `tv` or `usenet` with safe path
  components. Usenet requires a 64-digit lowercase hexadecimal release
  identifier. Relative links, chains and noncanonical spellings supply no
  positive evidence. An incomplete library scan discards all its matches.

The library scan has its own limits of 100,000 entries, 32 directory
levels below the root and 16 MiB of distinct candidate target text.
Exceeding a limit makes the report incomplete.

After scanning each library, staging or state directory, the report
rechecks its identity through its parent and compares modification and
metadata change times. It also checks each ancestor's device and inode
through its parent. The report compares journal identity, link count,
size and timestamps before and after the scan to detect in-place edits.
Unrelated changes in ancestor directories and
access time changes do not affect the result. A detected replacement
or change returns exit 2. A library change discards every library match.
A state or staging change discards all rows and keeps only error counts.
These checks cannot provide an atomic snapshot. A change after a
directory was checked or within a coarse timestamp interval can escape
detection. Use stable offline copies.

[Synthetic checks](../../bridge/tests/test_staging_audit.py) repeat the
scan, verify unchanged fixtures and exercise missing journals,
replaced links, shared folders and incomplete scans.
