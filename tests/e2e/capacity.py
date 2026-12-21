"""Run fresh, isolated four-viewer baseline/outage pairs. No host media mounts."""

import argparse
import json
import math
import re
import signal
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

CONFIG = {
    "telemetry": False, "telemetry_url": "", "scheduler": {"enabled": False},
    "physical_source_path": "/mnt/flodni-real", "fuse_mount_path": "/mnt/flodni-virtual",
    "pump_on_open": True, "read_ahead_budget_mb": 64, "warm_on_add": False,
}
HOLDERS = {
    "piece_complete", "piece_partial", "piece_free", "readahead", "readahead_pool",
    "readahead_copy", "demand", "pump", "prefetch", "warmup_write",
}
# PID 1 is tini. Take one snapshot of the daemon after the reader exits.
MEMORY = r"""
for proc in /proc/[0-9]*; do
    if [[ $(readlink "$proc/exe") == /usr/local/bin/flodni ]]; then
        grep -E '^Vm(HWM|RSS):' "$proc/status"
    fi
done
exec 3<>/dev/tcp/127.0.0.1/9080
printf 'GET /metrics/prometheus HTTP/1.0\r\nHost: localhost\r\n\r\n' >&3
grep '^flodni_cache_buffer_bytes{' <&3
"""


class Failure(Exception):
    """Only fixed diagnostics may reach the console."""


def require(ok, stage):
    if not ok:
        raise Failure(stage)


def docker(stage, *args, timeout=20):
    try:
        return subprocess.run(
            ["docker", *args], check=True, capture_output=True, text=True, timeout=timeout
        ).stdout.strip()
    except subprocess.TimeoutExpired:
        raise Failure(stage + " timed out") from None
    except subprocess.CalledProcessError as exc:
        # Match the entire fixed message after Go's logger prefix. Never
        # replay the log, an arbitrary viewer ID or an unbounded read number.
        reason = (exc.stderr or "").strip().rpartition("FAIL: ")[2]
        if stage == "read" and re.fullmatch(
            r"capacity reader timeout|source ready timeout|virtual mount unavailable|"
            r"source hold too short|source hold check failed|release marker failed|"
            r"viewer [A-D]: (?:read (?:[1-9][0-9]?|1[0-8][0-9]|19[0-2]): "
            r"(?:read error|short read|wrong bytes)|open failed|fixture changed at open|"
            r"fixture path unavailable|invalid fixture path|invalid fixture or size|duplicate fixture)|"
            r"viewer [A-C]: insufficient reads during outage|"
            r"viewer D: (?:seek completed before release|seek did not span source hold|"
            r"source hold timeout|source resume timeout|unexpected resume before release|"
            r"seek marker failed|unexpected (?:source\.held|source\.resumed|viewer\.release|viewer\.seek) before seek)",
            reason,
        ):
            raise Failure(stage + " " + reason) from None
        raise Failure(f"{stage} exited {exc.returncode}") from None
    except (OSError, UnicodeError):
        raise Failure(stage + " unavailable") from None


def memory(text):
    values = {}
    for key, value in re.findall(r"^Vm(HWM|RSS):\s+(\d+) kB$", text, re.MULTILINE):
        require(key not in values, "ambiguous Core process")
        values[key] = int(value) * 1024
    require(values.get("HWM", 0) >= values.get("RSS", 0) > 0, "Core RSS")
    samples = re.findall(r'^flodni_cache_buffer_bytes\{holder="(\w+)"\} (\d+)$', text, re.MULTILINE)
    require(len(samples) == len(HOLDERS) and set(dict(samples)) == HOLDERS, "buffer metrics")
    return {"rss_bytes": values["RSS"], "peak_rss_bytes": values["HWM"],
            "buffer_bytes": sum(int(n) for _, n in samples)}


def unique_fields(pairs):
    data = dict(pairs)
    require(len(pairs) == len(data), "duplicate reader field")
    return data


def validate(data, case):
    require(isinstance(data, dict) and data.get("case") == case, "reader case")
    hold = data.get("hold_ms")
    require(type(hold) in (float, int) and math.isfinite(hold)
            and hold >= (2000 if case == "outage" else 0), "hold evidence")
    rows = data.get("viewers")
    require(isinstance(rows, list) and len(rows) == 4, "viewer count")
    viewers = {}
    for row in rows:
        require(isinstance(row, dict), "viewer row")
        key = row.get("id")
        require(key in ("A", "B", "C", "D") and key not in viewers, "viewer identity")
        # Whitelist the output fields. Never replay a raw helper result.
        clean = {"id": key}
        for field in ("bytes", "stalls", "during_hold"):
            n = row.get(field)
            require(type(n) is int and n >= 0, "viewer " + field)
            clean[field] = n
        for field in ("first_ms", "seek_ms", "p95_ms", "p99_ms", "mbps", "max_gap_ms"):
            n = row.get(field)
            require(type(n) in (int, float) and math.isfinite(n) and n >= 0, "viewer " + field)
            clean[field] = n
        require(clean["bytes"] == 192 * 131072 and clean["mbps"] > 0, "short or stalled reader")
        require(clean["p95_ms"] <= clean["p99_ms"] and clean["during_hold"] <= 192,
                "reader statistics")
        if key == "D":
            require(clean["seek_ms"] > 0 and clean["seek_ms"] >= hold and
                    clean["during_hold"] == 0, "missing or unblocked seek")
        elif case == "outage":
            require(clean["during_hold"] >= 2, f"viewer {key} insufficient reads during outage")
        viewers[key] = clean
    return {"case": case, "hold_ms": hold, "viewers": [viewers[k] for k in "ABCD"]}


def compare(base, outage):
    comparisons = []
    for left, right in zip(base["viewers"][:3], outage["viewers"][:3]):
        b, o = left["p95_ms"], right["p95_ms"]
        ratio = o / b if b else None
        comparisons.append({
            "id": left["id"], "baseline_ms": b, "outage_ms": o, "p95_ratio": ratio,
            "target_ratio": 1.2, "below_target": ratio < 1.2 if b else None,
        })
    return comparisons


def cleanup(label):
    # A CLI timeout can leave a created resource without returning its ID.
    # Discover only this case's private label, including stopped containers.
    failed = []
    for resource in ("container", "volume", "network"):
        try:
            flags = ["-a"] if resource == "container" else []
            if resource != "volume":
                flags.append("--no-trunc")
            ids = docker("list " + resource, resource, "ls", "-q", *flags,
                         "--filter", "label=" + label).split()
            if ids:
                options = ["-f", "-v"] if resource == "container" else []
                docker("cleanup " + resource, resource, "rm", *options, *ids)
        except Failure:
            failed.append(resource)
    if failed:
        raise Failure("cleanup failed for " + ", ".join(failed))


def alive(core, source):
    state = docker("alive", "inspect", "--format", "{{.State.Running}}", core, source)
    require(state.split() == ["true", "true"], "container exited")


def run_case(core_image, source_image, case):
    network = "flodni-capacity-" + uuid.uuid4().hex
    label = "flodni.capacity=" + network
    core, source = network + "-core", network + "-source"
    try:
        docker("network", "network", "create", "--internal", "--label", label, network)
        shared = docker("volume", "volume", "create", "--label", label)
        common = ("create", "--pull=never", "--label", label, "--network", network,
                  "-v", shared + ":/e2e")
        # A concurrent health probe would appear as a second daemon in /proc.
        docker("core create", *common, "--name", core, "--network-alias", "flodni", "--no-healthcheck",
               "--cpus=3", "--memory=3g", "--device", "/dev/fuse", "--cap-add", "SYS_ADMIN",
               "--security-opt", "apparmor:unconfined", "-v", "/state", core_image)
        docker("source create", *common, "--name", source, "--network-alias", "seeder",
               "--cpus=2", "--memory=2g", source_image, "-mode", "capacity-source", "-out", "/e2e")
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / "config.json"
            config.write_text(json.dumps(CONFIG), encoding="utf-8")
            helper = str(Path(tmp) / "capacity")
            docker("config", "cp", str(config), core + ":/config.json")
            docker("copy source", "cp", source + ":/out/seeder", helper)
            docker("copy reader", "cp", helper, core + ":/tmp/capacity")
        docker("start core", "start", core)
        docker("start source", "start", source)
        deadline = time.monotonic() + 180
        while True:
            alive(core, source)
            if docker("ready", "exec", core, "sh", "-c",
                      'if [ "$(cat /e2e/source.ready 2>/dev/null)" = 1 ]; then echo ready; fi') == "ready":
                break
            require(time.monotonic() < deadline, "source readiness timed out")
            time.sleep(1)
        raw = docker("read", "exec", "-e", "CAPACITY_CASE=" + case, core, "timeout",
                     "-k", "5", "120", "/tmp/capacity", "-mode", "capacity-read",
                     "-out", "/e2e", timeout=135)
        alive(core, source)
        docker("proof", "exec", core, "sh", "-ec",
               'test "$(cat /e2e/source.held)" = 1 && test "$(cat /e2e/source.resumed)" = 1')
        try:
            result = validate(json.loads(raw, object_pairs_hook=unique_fields), case)
        except (ValueError, RecursionError, OverflowError):
            raise Failure("reader JSON") from None
        result.update(memory(docker("memory", "exec", core, "bash", "-ec", MEMORY)))
        return result
    finally:
        cleanup(label)


def emit(event, **fields):
    print(json.dumps({"event": event, **fields}, allow_nan=False), flush=True)


def run(core, source, pairs):
    require(not core.startswith("-") and not source.startswith("-"), "invalid image")
    info = docker("environment", "info", "--format", "{{.Architecture}} {{.NCPU}} {{.MemTotal}}")
    require(re.fullmatch(r"[a-zA-Z0-9_-]+ \d+ \d+", info), "Docker resources")
    arch, cpus, ram = info.split()
    emit("environment", architecture=arch, cpus=int(cpus), memory_bytes=int(ram),
         core_cpus=3, core_memory_gib=3, seeder_cpus=2, seeder_memory_gib=2,
         budget_mib=64, target_mbps=25, pairs=pairs)
    for pair in range(1, pairs + 1):
        outcomes = []
        for case in ("baseline", "outage"):
            try:
                result = run_case(core, source, case)
            except Failure as exc:
                raise Failure(f"pair {pair} {case} {exc}") from None
            emit("case", pair=pair, **result)
            outcomes.append(result)
        emit("comparison", pair=pair, viewers=compare(*outcomes))
    emit("complete", pairs=pairs)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("core")
    parser.add_argument("seeder")
    parser.add_argument("--pairs", type=int, choices=(1, 5), default=5)
    args = parser.parse_args(argv)
    try:
        run(args.core, args.seeder, args.pairs)
    except Failure as exc:
        print(f"capacity failed: {exc}", file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyboardInterrupt):
        print("capacity failed: interrupted or invalid local data", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    sys.exit(main())
