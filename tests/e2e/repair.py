"""Trace a synthetic bad piece through warmup and two offline FUSE restarts."""

import argparse
import ipaddress
import json
import re
import signal
import sys
import tempfile
import time
import uuid
from pathlib import Path

if __package__:
    from . import capacity as cap
else:
    import capacity as cap


HEAD = 4 << 20
CONFIG = dict(cap.CONFIG, pump_on_open=False, warm_on_add=True, warmup_dir="/cache/index",
              warmup_head_size_mb=4, warmup_tail_size_mb=4, disk_warmup_quota_gb=1,
              log_format="json")
METRICS = r"""
exec 3<>/dev/tcp/127.0.0.1/9080
printf 'GET /metrics/prometheus HTTP/1.0\r\nHost: localhost\r\n\r\n' >&3
grep -E '^flodni_(read_bytes_total|warmup_files|warm_fills_total)\{' <&3
"""
FIXTURE_PATH = r"""
[[ -f /e2e/r.path && ! -L /e2e/r.path && -f /e2e/hash && ! -L /e2e/hash ]]
path=$(cat /e2e/r.path)
hash=$(cat /e2e/hash)
[[ "$hash" =~ ^[a-f0-9]{40}$ ]]
[[ "$path" == "/mnt/flodni-virtual/movies/Flodni_E2E_Capacity_R_2026_1080p_${hash: -8}.mkv" ]]
[[ -f "$path" && ! -L "$path" ]]
"""
# Direct reads keep the kernel from reading ahead past the end of the window.
READ = FIXTURE_PATH + r"""
if ! dd if="$path" of=/tmp/readback bs=131072 count=32 iflag=direct,fullblock status=none; then
    echo read_error
elif [[ $(stat -c %s /tmp/readback) != 4194304 ]]; then
    echo short
elif cmp -s /tmp/readback /e2e/original; then
    echo original
elif cmp -s /tmp/readback /e2e/modified; then
    echo modified
else
    echo different
fi
"""
# A networkless container sees only the synthetic cache and references.
# Core is stopped. Require the exact clean window and never create or truncate it.
MUTATE = r"""
hash=$(cat /e2e/hash)
[[ "$hash" =~ ^[a-f0-9]{40}$ ]]
file=/cache/index/$hash-1.warmup
[[ ! -L /cache/index && -f "$file" && ! -L "$file" && $(stat -c %s "$file") == 4194304 ]]
cmp -s "$file" /e2e/original
dd if=/e2e/modified of="$file" bs=1 count=1 skip=4096 seek=4096 conv=nocreat,notrunc,fsync status=none
cmp -s "$file" /e2e/modified
"""


def failed_piece(log, fixture):
    for line in log.splitlines():
        if not line.startswith("{"):
            continue
        try:
            event = json.loads(line, object_pairs_hook=cap.unique_fields)
        except json.JSONDecodeError:
            continue
        if (isinstance(event.get("msg"), str)
                and event["msg"].startswith("[HashFail] piece failed its hash:")
                and event.get("hash") == fixture[:8] and event.get("file_id") == 1
                and event.get("lo") == 0 and event.get("hi") == 1048576
                and event.get("first_pass") is True):
            return True
    return False


def sample(body, key):
    values = re.findall("^" + re.escape(key) + r" ([0-9]+)$", body, re.MULTILINE)
    cap.require(len(values) == 1, "missing or ambiguous metric")
    return int(values[0])


def metrics(core):
    return cap.docker("metrics", "exec", core, "bash", "-ec", METRICS)


def check_reads(body, head):
    sources = ("warmup_head", "warmup_tail", "racache_hit", "fetch_block")
    # sample requires each expected label exactly once. Reject extra series too.
    count = sum(
        line.startswith("flodni_read_bytes_total{") for line in body.splitlines()
    )
    cap.require(count == len(sources), "unexpected read source")
    for source in sources:
        value = sample(body, f'flodni_read_bytes_total{{source="{source}"}}')
        cap.require(value == (head if source == "warmup_head" else 0), "unexpected read source")


def wait_repair(core, bad, good, *, report=True):
    fixture = cap.docker("fixture", "exec", core, "timeout", "100", "bash", "-ec",
                         "until [[ -s /e2e/r.path ]]; do sleep 0.2; done; cat /e2e/hash", timeout=110)
    cap.require(re.fullmatch("[0-9a-f]{40}", fixture), "fixture identity")
    deadline = time.monotonic() + 60
    while not failed_piece(cap.docker("failure log", "logs", "--tail", "2000", core), fixture):
        cap.alive(core, bad)
        cap.require(time.monotonic() < deadline, "first-pass failure timed out")
        time.sleep(0.25)
    if report:
        cap.emit("hash_failed", piece=0, first_pass=True)
    cap.docker("start good", "start", good)
    addresses = cap.docker("source addresses", "inspect", "--format",
                           "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                           bad, good).splitlines()
    private = tuple(map(ipaddress.IPv4Network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))
    cap.require(len(addresses) == 2 and addresses[0] != addresses[1]
                and all(any(ipaddress.IPv4Address(ip) in net for net in private) for ip in addresses),
                "distinct private source addresses")
    cap.docker("good upload", "exec", core, "timeout", "65", "bash", "-ec",
               'until [[ $(cat /e2e/good.sent 2>/dev/null) == 1 ]]; do sleep 0.2; done', timeout=75)
    deadline = time.monotonic() + 65
    while True:
        cap.alive(core, good)
        body = metrics(core)
        check_reads(body, 0)
        if sample(body, 'flodni_warm_fills_total{trigger="add",outcome="warmed"}') == 1:
            return
        cap.require(time.monotonic() < deadline, "verified fill timed out")
        time.sleep(0.5)


def stop_core(core):
    cap.docker("stop core", "stop", "-t", "45", core, timeout=55)
    state = cap.docker("stopped", "inspect", "--format", "{{.State.Running}} {{.State.ExitCode}}", core)
    # The entrypoint shell can report SIGTERM after waiting for the daemon.
    cap.require(state in ("false 0", "false 143"), "unclean Core stop")


def restart_offline(core, bad, good):
    state = cap.docker("offline", "inspect", "--format", "{{.State.Running}}", bad, good)
    cap.require(state.splitlines() == ["false", "false"], "seeders still running")
    cap.docker("restart", "start", core)
    cap.docker("health", "exec", core, "timeout", "60", "bash", "-ec",
               "until flodni healthcheck >/dev/null 2>&1; do sleep 0.5; done", timeout=70)
    before = metrics(core)
    check_reads(before, 0)
    heads = sample(before, 'flodni_warmup_files{window="head"}')
    cap.require(heads in (0, 1), "unexpected head count")
    return heads


def offline_read(core, bad, good, changed):
    heads = restart_offline(core, bad, good)
    result = cap.docker("offline read", "exec", core, "timeout", "-k", "5", "60", "bash", "-ec",
                        READ, timeout=75)
    cap.require(result in ("original", "modified", "different", "short", "read_error"),
                "unknown read result")
    if changed:
        cap.emit("same_size_change", indexed=bool(heads),
                 outcome="served_" + result if result in ("original", "modified", "different") else result)
    cap.require(result in ("original", "modified"), "offline window " + result)
    check_reads(metrics(core), HEAD)
    cap.require(result == "original", "served modified SSD bytes")
    if not changed:
        cap.require(heads == 1, "missing repaired head")
        cap.emit("repair_verified", window_bytes=HEAD, source="warmup_head")


def run(core_image, source_image, *, repair_only=False, measure_clean=None, verify_clean=False):
    # A startup measurement owns its output and cannot enter the mutation phase.
    cap.require(measure_clean is None or repair_only, "measurement requires clean restart")
    cap.require(not verify_clean or measure_clean is not None, "verification requires measurement")
    cap.require(not core_image.startswith("-") and not source_image.startswith("-"), "invalid image")
    network = "flodni-repair-" + uuid.uuid4().hex
    label = "flodni.repair=" + network
    core, bad, good, change = (network + "-" + s for s in ("core", "bad", "good", "change"))
    try:
        cap.docker("network", "network", "create", "--internal", "--label", label, network)
        shared = cap.docker("volume", "volume", "create", "--label", label)
        cache = cap.docker("volume", "volume", "create", "--label", label)
        cap.require(shared != cache and all(re.fullmatch("[0-9a-f]{64}", name)
                                             for name in (shared, cache)), "test volumes")
        create = ("create", "--pull=never", "--label", label)
        common = (*create, "--network", network, "-v", shared + ":/e2e")
        cap.docker("core create", *common, "--name", core, "--network-alias", "flodni",
                   "--no-healthcheck", "--device", "/dev/fuse", "--cap-add", "SYS_ADMIN",
                   "--security-opt", "apparmor:unconfined", "-v", "/state", "-v", cache + ":/cache",
                   core_image)
        cap.docker("bad create", *common, "--name", bad, "--network-alias", "seeder",
                   source_image, "-mode", "repair-bad")
        cap.docker("good create", *common, "--name", good, source_image, "-mode", "repair-good")
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / "config.json"
            settings = dict(CONFIG, verify_cache_blocks=True) if verify_clean else CONFIG
            config.write_text(json.dumps(settings), encoding="utf-8")
            cap.docker("config", "cp", str(config), core + ":/config.json")
        cap.docker("start core", "start", core)
        cap.docker("start bad", "start", bad)
        wait_repair(core, bad, good, report=measure_clean is None)
        cap.docker("stop seeders", "stop", bad, good, timeout=35)
        stop_core(core)
        if measure_clean is None:
            offline_read(core, bad, good, False)
        else:
            cap.require(restart_offline(core, bad, good) == 1, "missing repaired head")
            result = measure_clean(core)
        stop_core(core)
        if not repair_only:
            cap.docker(
                "change create",
                *create,
                "--network",
                "none",
                "--name",
                change,
                "-v",
                shared + ":/e2e:ro",
                "-v",
                cache + ":/cache",
                "--entrypoint",
                "bash",
                source_image,
                "-ec",
                MUTATE,
            )
            cap.docker("mutate", "start", change)
            cap.require(
                cap.docker("mutation result", "wait", change) == "0",
                "cache change failed",
            )
            offline_read(core, bad, good, True)
    finally:
        cap.cleanup(label)
    if measure_clean is not None:
        return result
    cap.emit("repair_only_complete" if repair_only else "complete")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument(
        "--repair-only",
        action="store_true",
        help="verify repair after one offline restart and skip the cache change",
    )
    parser.add_argument("core")
    parser.add_argument("seeder")
    args = parser.parse_args(argv)
    try:
        run(args.core, args.seeder, repair_only=args.repair_only)
    except cap.Failure as exc:
        cap.emit("failed", reason=str(exc))
        return 1
    except (OSError, ValueError, KeyboardInterrupt):
        cap.emit("failed", reason="interrupted or invalid local data")
        return 1
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    sys.exit(main())
