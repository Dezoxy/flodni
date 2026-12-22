"""Qualify strict indexed reads on local Linux images across upgrade and downgrade."""

import json
import re
import signal
import sys
import tempfile
import uuid
from pathlib import Path

if __package__:
    from . import capacity as cap
    from . import repair
else:
    import capacity as cap
    import repair


HEADER = 128 << 10
HEALTH = "until flodni healthcheck >/dev/null 2>&1; do sleep 0.5; done"
UNSEALED = (
    repair.FIXTURE_PATH
    + r"""
file=/cache/index/$hash-1.warmup
[[ -f "$file" && ! -L "$file" && ! -e "$file.checks" && ! -L "$file.checks" ]]
cmp -s "$file" /e2e/original
"""
)
# A FUSE deadline can reach dd as ETIMEDOUT. The outer watchdog, a short
# read, a failed open or a missing output must never count as a denial.
DENY = (
    repair.FIXTURE_PATH
    + r"""
export LC_ALL=C
if dd if="$path" of=/tmp/denied bs=131072 count=1 iflag=direct,fullblock status=none 2>/tmp/error; then
    exit 1
elif [[ $? != 1 ]]; then
    exit 1
fi
[[ -f /tmp/denied && ! -s /tmp/denied ]]
if printf "dd: error reading '%s': Input/output error\n" "$path" | cmp -s - /tmp/error; then
    echo eio
elif printf "dd: error reading '%s': Connection timed out\n" "$path" | cmp -s - /tmp/error; then
    echo etimedout
else
    exit 1
fi
"""
)
NEIGHBOR = (
    repair.FIXTURE_PATH
    + r"""
dd if="$path" of=/tmp/neighbor bs=131072 skip=8 count=1 iflag=direct,fullblock status=none
[[ $(stat -c %s /tmp/neighbor) == 131072 ]]
cmp -s -n 131072 /tmp/neighbor /e2e/original 0 1048576
"""
)
TARGET = (
    repair.FIXTURE_PATH
    + r"""
dd if="$path" of=/tmp/target bs=131072 count=1 iflag=direct,fullblock status=none
[[ $(stat -c %s /tmp/target) == 131072 ]]
cmp -s -n 131072 /tmp/target /e2e/original
"""
)
# The networkless helper runs only with Core stopped. PR6's v1 header
# occupies 96 bytes, followed by four SHA-256 slots for this head.
MUTATE = (
    repair.MUTATE
    + r"""
[[ -f "$file.checks" && ! -L "$file.checks" && $(stat -c %s "$file.checks") == 224 ]]
[[ ! -e /cache/before && ! -L /cache/before ]]
cp "$file.checks" /cache/before
"""
)
CHECK = (
    repair.FIXTURE_PATH
    + r"""
head=/cache/index/$hash-1.warmup
[[ -f "$head" && ! -L "$head" && -f "$head.checks" && ! -L "$head.checks" ]]
cmp -s "$head" /e2e/original
cmp -s "$head.checks" /cache/before
"""
)


def sources(body, total, minimum_fetch=0):
    """Check all four delivery counters on a fresh process."""
    fetched = repair.sample(body, 'flodni_read_bytes_total{source="fetch_block"}')
    cap.require(
        minimum_fetch <= fetched <= total and (minimum_fetch or fetched == 0),
        "fetch evidence",
    )
    cap.require(
        repair.sample(body, 'flodni_warm_fills_total{trigger="add",outcome="warmed"}')
        == 0,
        "unexpected warming",
    )
    cap.require(
        repair.sample(body, 'flodni_warmup_files{window="head"}') == 1, "indexed head"
    )
    series = [
        line
        for line in body.splitlines()
        if line.startswith("flodni_read_bytes_total{")
    ]
    cap.require(len(series) == 4, "read sources")
    for source in ("warmup_head", "warmup_tail", "racache_hit"):
        actual = repair.sample(body, f'flodni_read_bytes_total{{source="{source}"}}')
        cap.require(
            actual == (total - fetched if source == "warmup_head" else 0),
            "delivery counters",
        )
    return fetched


def execute(stage, container, script):
    return cap.docker(
        stage,
        "exec",
        container,
        "timeout",
        "-k",
        "5",
        "65",
        "bash",
        "-ec",
        script,
        timeout=75,
    )


class Fixture:
    def __init__(self):
        self.network = "flodni-verify-" + uuid.uuid4().hex
        self.label = "flodni.verify=" + self.network
        self.create = ("create", "--pull=never", "--label", self.label)
        self.stage = "images"

    def prepare(self, images):
        self.current, self.older, self.seeder = cap.local_image_ids(images, 3)
        self.stage = "setup"
        cap.docker(
            "network",
            "network",
            "create",
            "--internal",
            "--label",
            self.label,
            self.network,
        )
        volumes = [
            cap.docker("volume", "volume", "create", "--label", self.label)
            for _ in range(4)
        ]
        cap.require(
            len(set(volumes)) == 4
            and all(re.fullmatch("[a-f0-9]{64}", name) for name in volumes),
            "volumes",
        )
        self.shared, self.state, self.cache, self.stubs = volumes

    def core(self, name, *, older=False, online=False, initial=False):
        self.stage = name
        core = self.network + "-" + name
        network = (
            ("--network", self.network, "--network-alias", "flodni")
            if online
            else ("--network", "none")
        )
        cap.docker(
            "core create",
            *self.create,
            "--name",
            core,
            *network,
            "--no-healthcheck",
            "--device",
            "/dev/fuse",
            "--cap-add",
            "SYS_ADMIN",
            "--security-opt",
            "apparmor:unconfined",
            "-v",
            self.shared + ":/e2e:ro",
            "-v",
            self.state + ":/state",
            "-v",
            self.cache + ":/cache",
            "-v",
            self.stubs + ":/mnt/flodni-real",
            self.older if older else self.current,
        )
        settings = dict(repair.CONFIG, warm_on_add=initial)
        if not older:
            settings["verify_cache_blocks"] = True
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / "config.json"
            config.write_text(json.dumps(settings), encoding="utf-8")
            cap.docker("config", "cp", str(config), core + ":/config.json")
        cap.docker("start core", "start", core)
        if not initial:
            execute("health", core, HEALTH)
            sources(repair.metrics(core), 0)
        return core

    def source(self, name, mode):
        peer = self.network + "-" + name
        alias = ("--network-alias", "seeder") if mode != "repair-good" else ()
        mount = self.shared + (":/e2e:ro" if mode == "repair-reseed" else ":/e2e")
        cap.docker(
            "source create",
            *self.create,
            "--name",
            peer,
            "--network",
            self.network,
            *alias,
            "-v",
            mount,
            self.seeder,
            "-mode",
            mode,
        )
        return peer

    def fill(self):
        core = self.core("legacy", older=True, online=True, initial=True)
        bad = self.source("bad", "repair-bad")
        good = self.source("good", "repair-good")
        cap.docker("start bad", "start", bad)
        repair.wait_repair(core, bad, good, report=False)
        cap.docker("stop seeders", "stop", bad, good, timeout=35)
        execute("legacy head", core, UNSEALED)
        repair.stop_core(core)
        cap.emit("unsealed", window_bytes=repair.HEAD)

    def deny(self, damaged):
        name = "damaged" if damaged else "unsealed"
        core = self.core(name)
        if damaged:
            execute("neighbor", core, NEIGHBOR)
        else:
            execute("legacy head", core, UNSEALED)
        error = execute("deny", core, DENY)
        cap.require(error in ("eio", "etimedout"), "unexpected read status")
        sources(repair.metrics(core), HEADER if damaged else 0)
        repair.stop_core(core)
        cap.emit(
            "denied",
            case=name,
            error=error,
            bytes_returned=0,
            neighbor_bytes=HEADER if damaged else 0,
        )

    def recover(self, damaged):
        name = "repair" if damaged else "upgrade"
        self.stage = name
        peer = self.source(name + "-peer", "repair-reseed")
        cap.docker("start source", "start", peer)
        execute(
            "tracker",
            peer,
            "until (exec 3<>/dev/tcp/127.0.0.1/6969) 2>/dev/null; do sleep 0.1; done",
        )
        core = self.core(name, online=True)
        if damaged:
            execute("target", core, TARGET)
            total = HEADER
        else:
            cap.require(
                execute("whole", core, repair.READ) == "original", "legacy recovery"
            )
            total = repair.HEAD
        execute(
            "upload",
            peer,
            "until [[ $(cat /tmp/good.sent 2>/dev/null) == 1 ]]; do sleep 0.1; done",
        )
        cap.alive(core, peer)
        fetched = sources(
            repair.metrics(core), total, HEADER if damaged else 4 * HEADER
        )
        cap.docker("stop source", "stop", peer)
        repair.stop_core(core)
        cap.emit("recovered", case=name, verified_bytes=total, fetch_bytes=fetched)

    def offline(self, name, *, older=False):
        core = self.core(name, older=older)
        cap.require(execute("whole", core, repair.READ) == "original", "offline bytes")
        sources(repair.metrics(core), repair.HEAD)
        if name != "healthy":
            execute("check proof", core, CHECK)
        repair.stop_core(core)
        cap.emit("offline", case=name, head_bytes=repair.HEAD)

    def mutate(self):
        self.stage = "damage"
        helper = self.network + "-change"
        cap.docker(
            "helper",
            *self.create,
            "--network",
            "none",
            "--name",
            helper,
            "-v",
            self.shared + ":/e2e:ro",
            "-v",
            self.cache + ":/cache",
            "--entrypoint",
            "bash",
            self.seeder,
            "-ec",
            MUTATE,
        )
        cap.docker("mutate", "start", helper)
        cap.require(cap.docker("mutation result", "wait", helper) == "0", "mutation")


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if args == ["--help"]:
        print("usage: verify.py CURRENT OLDER SEEDER")
        return 0
    if len(args) != 3 or any(not ref or ref.startswith("-") for ref in args):
        cap.emit("failed", stage="arguments")
        return 2
    fixture = Fixture()
    try:
        try:
            fixture.prepare(args)
            fixture.fill()
            fixture.deny(False)
            fixture.recover(False)
            fixture.offline("healthy")
            fixture.mutate()
            fixture.deny(True)
            fixture.recover(True)
            fixture.offline("repaired")
            fixture.offline("downgrade", older=True)
        finally:
            if fixture.stage != "images":
                cap.cleanup(fixture.label)
    except cap.CleanupFailure:
        cap.emit("failed", stage="cleanup")
        return 1
    except (cap.Failure, OSError, ValueError, KeyboardInterrupt):
        cap.emit("failed", stage=fixture.stage)
        return 1
    cap.emit("complete")
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    if hasattr(signal, "SIGHUP"):
        signal.signal(signal.SIGHUP, signal.default_int_handler)
    sys.exit(main())
