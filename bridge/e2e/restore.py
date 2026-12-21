"""Rehearse cold restore and Bridge journal ENOSPC on disposable local stacks."""

import argparse
import inspect
import json
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path

if __package__:
    from . import run
else:
    import run

STORES = ("core_state", "core_source", "bridge_state", "stage", "library")


# These two self-contained helpers run only inside the disposable containers.
# Send their source directly so the copier needs no host mounts or network.
def copy_stores(cold, restored):
    import contextlib
    import hashlib
    import json
    import sqlite3
    import stat
    import subprocess
    from pathlib import Path

    def snapshot(root):
        entries = {}
        for path in root.rglob("*"):
            info = path.lstat()
            if stat.S_ISLNK(info.st_mode):
                value = path.readlink()
            elif stat.S_ISREG(info.st_mode):
                with path.open("rb") as stream:
                    digest = hashlib.sha256()
                    while block := stream.read(1024 * 1024):
                        digest.update(block)
                    value = digest.digest()
            elif stat.S_ISDIR(info.st_mode):
                value = None
            else:
                raise RuntimeError("unexpected file type")
            entries[path.relative_to(root)] = (
                info.st_uid,
                info.st_gid,
                info.st_mode,
                value,
            )
        return entries

    cold, restored = Path(cold), Path(restored)
    for source in cold.iterdir():
        dest = restored / source.name
        if any(dest.iterdir()):
            raise RuntimeError("destination not empty")
        subprocess.run(["cp", "-a", f"{source}/.", dest], check=True)
    if snapshot(cold) != snapshot(restored):
        raise RuntimeError("copy mismatch")
    state = restored / "core_state"
    if not (state / "config.db").stat().st_size:
        raise RuntimeError("missing engine state")
    state = state / "STATE"
    if len(list((state / "usenet").glob("*.json"))) != 1:
        raise RuntimeError("missing catalog")
    (key,) = json.loads((restored / "bridge_state/torrents.json").read_bytes())
    uri = (state / "tiramisu.db").as_uri() + "?mode=ro"
    with contextlib.closing(sqlite3.connect(uri, uri=True)) as db:
        if db.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
            raise RuntimeError("application integrity")
        if not db.execute(
            "SELECT 1 FROM metadata_failures WHERE hash=? AND last_swarm_read>0", (key,)
        ).fetchone():
            raise RuntimeError("missing application read record")


def fill_tmpfs():
    import errno
    import os

    root, limit = "/pressure", 1024 * 1024
    with open("/proc/self/mountinfo") as mounts:
        types = [
            line.split(" - ")[1].split()[0]
            for line in mounts
            if line.split()[4] == root
        ]
    fs = os.statvfs(root)
    if (
        types != ["tmpfs"]
        or fs.f_frsize * fs.f_blocks != limit
        or os.geteuid() != 65534
        or os.environ.get("STATE_DIR") != root
    ):
        raise RuntimeError("unexpected state mount")
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
    fd = os.open(root + "/filler", flags, 0o600)
    try:
        # Even if the mount check regresses, never attempt more than 1 MiB + 1.
        left = limit + 1
        while left > 0:
            try:
                written = os.write(fd, bytes(left))
            except OSError as err:
                if (
                    err.errno == errno.ENOSPC
                    and left <= limit
                    and not os.statvfs(root).f_bavail
                ):
                    return
                raise
            if not written:
                break
            left -= written
        raise RuntimeError("missing ENOSPC")
    finally:
        os.close(fd)


class Rehearsal(run.Stack):
    def __init__(self, args, work):
        super().__init__(args, work)
        self.labels = ("--label", "flodni.restore=" + secrets.token_hex(16))
        self.container_flags = (*self.labels, "--log-driver=none")
        self.stage_name = "preparation"

    def volume(self, name):
        # Docker assigns a new name. Never adopt an existing named volume.
        volume = run.docker("volume", "create", *self.labels).decode().strip()
        run.require(re.fullmatch("[0-9a-f]{64}", volume), "volume")
        self.volumes.append(volume)
        return volume

    def start(self, role, image, flags, *args):
        if role == "bridge" and self.args.case == "disk-full":
            flags = [
                *flags,
                "--tmpfs",
                "/pressure:rw,nodev,noexec,nosuid,size=1048576,mode=0700,uid=65534,gid=65534",
                "-e",
                "STATE_DIR=/pressure",
            ]
        if role == "flodni":
            flags = [*flags, "-e", "FLODNI_LOG_FILE=/dev/null"]
        super().start(role, image, flags, *args)

    def cleanup(self):
        # Find owned resources even if the CLI timed out before returning an ID.
        failed = False
        for kind, flags in (
            ("container", ("-a", "--no-trunc")),
            ("volume", ()),
            ("network", ("--no-trunc",)),
        ):
            try:
                ids = (
                    run.docker(
                        kind, "ls", "-q", *flags, "--filter", "label=" + self.labels[1]
                    )
                    .decode()
                    .split()
                )
                if ids:
                    run.require(
                        all(re.fullmatch("[0-9a-f]{64}", item) for item in ids),
                        "ownership",
                    )
                    force = ("-f", "-v") if kind == "container" else ()
                    run.docker(kind, "rm", *force, *ids)
            except (OSError, ValueError, RuntimeError, subprocess.SubprocessError):
                failed = True
        run.require(not failed, "cleanup")

    def remove(self, role):
        name = self.name(role)
        # Python handles SIGINT at PID 1. Core forwards SIGTERM to the daemon.
        sig = "SIGINT" if role == "bridge" else "SIGTERM"
        run.docker("stop", "--signal", sig, "--time", "20", name)
        status = run.docker(
            "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", name
        ).strip()
        run.require(
            status
            in (b"exited 0", b"exited 130" if role == "bridge" else b"exited 143"),
            "stop",
        )
        run.docker("rm", name)
        self.containers.remove(name)

    def replace_stores(self):
        self.remove("bridge")
        self.remove("flodni")
        self.stage_name = "cold copy"
        fresh = {name: self.volume(name) for name in STORES}
        mounts = []
        for name, volume in fresh.items():
            mounts.extend(
                (
                    "-v",
                    f"{getattr(self, name)}:/cold/{name}:ro",
                    "-v",
                    f"{volume}:/restored/{name}",
                )
            )
        run.docker(
            "run",
            "--pull=never",
            "--rm",
            *self.container_flags,
            "--network",
            "none",
            "--read-only",
            "--user",
            "0",
            "--entrypoint",
            "python3",
            *mounts,
            self.args.bridge,
            "-B",
            "-c",
            inspect.getsource(copy_stores) + "\ncopy_stores('/cold', '/restored')",
        )
        for name, volume in fresh.items():
            setattr(self, name, volume)

    def check_mounts(self):
        mounts = run.docker(
            "inspect",
            "--format",
            "{{json .Mounts}}",
            self.name("flodni"),
            self.name("bridge"),
        ).splitlines()
        core, bridge = [
            {entry["Name"] for entry in json.loads(row) if entry["Type"] == "volume"}
            for row in mounts
        ]
        run.require(
            core == {self.core_state, self.core_source, self.stage, self.library}
            and bridge == {self.bridge_state, self.stage},
            "unexpected service volumes",
        )

    def check_news(self, *rows):
        run.require(self.sab("history")["history"]["slots"] == list(rows), "history")
        run.require(self.sab("queue")["queue"]["slots"] == [], "queue")

    def audit(self):
        self.execute(
            "bridge", "python3", "-B", "/app/flodni_bridge.py", "--check-staging"
        )

    def restore(self):
        self.stage_name = "initial filing"
        self.execute("fixtures", "python3", "-B", "/fixtures.py", "check-canary")
        key = self.seed_torrent()
        job = self.submit_torrent(key)
        staged = self.torrent_source(job, key)
        reference, size = self.torrent_reference()
        run.require(job["size"] == size, "length")
        expected = self.read_blocks("seeder", reference, 0, 1)
        self.compare_torrent(staged)
        news = self.submit_nzb("original", "Completed")
        news_link = self.nzb_source(news)
        self.install_importer()
        imported = "/library/Usenet.mkv"
        target = self.import_media(news_link, imported)
        self.compare_nzb(imported, "original")
        self.audit()
        self.assert_canary_silent()

        self.stage_name = "cold stop"
        started = time.monotonic()
        self.replace_stores()
        self.stage_name = "restart"
        self.start_core()
        self.start_bridge(self.args.bridge)
        self.check_mounts()
        self.stage_name = "job reconciliation"
        run.require(json.loads(self.qb("info")) == [job], "torrent")
        self.check_news(news)
        self.audit()
        run.require(self.torrent_source(job, key) == staged, "staging")
        self.stage_name = "first mounted read"
        run.require(self.read_blocks("flodni", staged, 0, 1) == expected, "header")
        elapsed = time.monotonic() - started
        self.stage_name = "restored bytes"
        self.compare_torrent(staged)
        run.require(self.nzb_source(news) == news_link, "news staging")
        for path in (news_link, imported):
            run.require(self.execute("flodni", "readlink", path) == target, "link")
        self.compare_nzb(imported, "original")
        self.assert_canary_silent()
        return round(elapsed * 1000)

    def disk_full(self):
        self.stage_name = "first journal commit"
        first = self.submit_nzb("original", "Completed")
        path = "/pressure/usenet.json"
        before = self.execute("bridge", "cat", path)
        run.require(list(json.loads(before)) == [first["nzo_id"]], "journal")
        self.stage_name = "bounded tmpfs pressure"
        self.execute(
            "bridge",
            "python3",
            "-B",
            "-c",
            inspect.getsource(fill_tmpfs) + "\nfill_tmpfs()",
        )
        self.stage_name = "failed journal commit"
        request = {
            "method": "POST",
            "path": "/api",
            "upload": "upgrade",
            "query": {"mode": "addfile", "cat": run.NZB_CATEGORY},
        }
        reply = json.loads(
            self.execute(
                "fixtures",
                "python3",
                "-B",
                "/fixtures.py",
                "call",
                data=json.dumps(request).encode(),
            )
        )
        run.require(
            reply["status"] == 500
            and json.loads(reply["body"])
            == {"status": False, "error": "bridge failure"},
            "refusal",
        )
        run.require(self.execute("bridge", "cat", path) == before, "previous commit")
        self.check_news(first)
        self.stage_name = "space recovery"
        self.execute("bridge", "rm", "--", "/pressure/filler")
        second = self.submit_nzb("upgrade", "Completed")
        self.check_news(second, first)
        after = json.loads(self.execute("bridge", "cat", path))
        original, added = first["nzo_id"], second["nzo_id"]
        run.require(
            list(after) == [original, added]
            and after[original] == json.loads(before)[original],
            "retry",
        )
        self.audit()
        for row, case in ((first, "original"), (second, "upgrade")):
            self.compare_nzb(self.nzb_source(row), case)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--core", default="flodni:ci")
    parser.add_argument("--bridge", default="flodni-bridge:ci")
    parser.add_argument("--seeder", default="flodni-e2e-seeder:ci")
    parser.add_argument(
        "--case", choices=("all", "restore", "disk-full"), default="all"
    )
    args = parser.parse_args(argv)
    args.enforce = False
    if any(
        not image or image.startswith("-")
        for image in (args.core, args.bridge, args.seeder)
    ):
        parser.error("invalid image")
    cases = ("restore", "disk-full") if args.case == "all" else (args.case,)
    for case in cases:
        args.case = case
        stage = "temporary directory"
        try:
            with tempfile.TemporaryDirectory() as work:
                stack = Rehearsal(args, Path(work))
                try:
                    stack.prepare()
                    stack.stage_name = "startup"
                    stack.start_core()
                    stack.start_bridge(args.bridge)
                    if case == "restore":
                        elapsed = stack.restore()
                        result = f"first_correct_read_ms={elapsed}"
                    else:
                        stack.disk_full()
                        result = "journal_retry=ok"
                    stack.stage_name = "temporary cleanup"
                finally:
                    stage = "cleanup"
                    stack.cleanup()
                    stage = stack.stage_name
        except (Exception, KeyboardInterrupt):  # noqa: BLE001 - never echo service or Docker errors
            print(f"FAIL {case} {stage}", file=sys.stderr)
            return 1
        print(f"PASS {case} {result}", flush=True)
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    sys.exit(main())
