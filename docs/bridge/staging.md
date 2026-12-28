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
links or tell whether media targets exist. This check and the staging
report ignore the separate manifest companion. Use the
[Usenet link preview](#usenet-link-preview) to check individual names.
An interrupted job can leave intentional links listed as unreferenced.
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

## Usenet link preview

**Implemented in Bridge.** Compare completed Usenet jobs with the expected
links saved for each attempt. Use stable offline copies of `STATE_DIR` and
`LINK_ROOT` with the [staging report precautions](#staging-report).
Keep the original `CLOUD_ROOT` prefix as text and leave it unmounted.
Preserve link text and the owner and mode of the
[private companion](operations.md#interrupted-submissions).
Run as the Bridge user. The preview needs no torrent journal, credentials,
client, Core connection or library. It never follows staging links,
opens media, repairs files, changes job state or releases a hold.

Start with aggregate counts. Only the second command can print filenames.

```sh
python3 -B /app/flodni_bridge.py --usenet-link-preview
python3 -B /app/flodni_bridge.py --usenet-link-preview --job-stdin < private-job-id
```

For one job, redirect a private file as shown or use a private pipe.
Supply exactly one 32-digit hexadecimal SAB job ID with an optional
final newline. The command waits for end of input before accepting the
ID. Extra input, including a blank line, returns exit `2` without names.
Keep the ID out of arguments and shell history. **Protect stdout.**
Even an escaped basename can disclose private media information. Avoid
shared terminals, logs and tickets. Never execute filenames as commands.

The version 1 JSON object always includes `counts`. Without a selection it
covers both Usenet categories. With a selection only the requested job
contributes to the counts. Bridge still validates the entire journal and
companion and checks for conflicting folder ownership.

- `completed` counts completed jobs. `held` counts paused jobs and skips
  their folders. `unknown_jobs` includes queued jobs and completed jobs
  without trustworthy evidence. Failed jobs are skipped in aggregate.
  A selected failed or absent job is unknown.
- The companion must be a private, single-link regular file owned by the
  Bridge user with mode `0600`. A missing, malformed or mismatched snapshot
  cannot establish any expected names. A legacy job without a bound
  record remains unknown even if its folder looks complete.
- `matched_links` counts exact basename and virtual target text matches.
  `missing_links` counts absent expected names. A missing job folder
  increments `missing_folders` and counts all its links as missing.
  A missing required category makes the scan incomplete.
- `wrong_targets` counts links to a different canonical Usenet target.
  `unverified_targets` covers unsupported targets such as relative paths.
  `unexpected` counts extra entries inside a job folder. `aliases`
  flags alternate spellings including case or Unicode equivalents.
  `conflicts` covers unsafe entries such as a file in place of a folder
  or a hard-linked symlink. Affected jobs contribute no matched or
  missing links. The preview ignores unrelated folders and never descends
  into unexpected directories.
- `incomplete` is 1 if selection, journal validation, directory checks or
  scan limits fail. Detected changes to either input file or the scanned
  directories and links invalidate the scan. These failures discard all
  other counts. Each input file and the combined link text have separate
  16 MiB limits. The preview scans at most 100,000 directory entries.

Exit `0` means no discrepancy observed. Exit `1` means verified missing
links. Exit `2` means uncertainty or a conflict, even if other jobs have
verified counts. Only a single-job preview with exit `0` or `1` includes
`missing_basenames` from the saved evidence. The `withheld` count reports
how many missing names contain at least 32 consecutive hexadecimal digits
and were hidden to avoid exposing identifiers. They still count as missing.

Use this evidence to review potential restaging. A matching link can
dangle. Neither a match nor an absence proves media availability or
successful import. Check client history and
[review interruptions](operations.md#interrupted-submissions) first.

[Synthetic preview tests](../../bridge/tests/test_usenet_preview.py)
check output privacy, evidence binding, read-only access and changes
during the scan.
