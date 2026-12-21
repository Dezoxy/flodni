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
links or tell whether media targets exist.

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
