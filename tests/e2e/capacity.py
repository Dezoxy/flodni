"""Run isolated synthetic capacity tests. No host media mounts."""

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
from contextlib import contextmanager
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
MIXED = ("mixed-baseline", "mixed-slow", "mixed-cut")
PIECE_BUDGET_MIB = 128


def workloads(counts):
    return {
        f"{n}-{rate}-{layout}": (n, rate, layout)
        for n in counts for rate in (8, 25, 80) for layout in ("separate", "shared")
        if n > 1 or layout == "separate"
    }


def viewer_ids(count):
    return tuple("ABCDEFGH"[:count]) if count <= 8 else tuple(f"V{i:02d}" for i in range(1, count + 1))


MATRIX = workloads((1, 2, 4, 8))
OVERLOAD = workloads((16, 32))
# PID 1 is tini. Take one snapshot of the daemon after the reader exits.
MEMORY = r"""
readers=0
for proc in /proc/[0-9]*; do
    case "$(readlink "$proc/exe")" in
        /tmp/capacity*) readers=$((readers+1)) ;;
        /usr/local/bin/flodni)
            awk '{print "start_ticks", $22}' "$proc/stat"
            grep -E '^Vm(HWM|RSS):' "$proc/status" ;;
    esac
done
echo "readers $readers"
exec 3<>/dev/tcp/127.0.0.1/9080
printf 'GET /metrics/prometheus HTTP/1.0\r\nHost: localhost\r\n\r\n' >&3
grep -E '^(process_open_fds|go_goroutines|go_memstats_heap_inuse_bytes|go_memory_limit_bytes|go_memory_used_bytes|flodni_(sessions_open|playing_pumps|piece_cache_budget_bytes|piece_cache_pressure|piece_cache_trimmed_bytes_total|cache_buffer_bytes|readahead_cache_bytes|readahead_evictions_total|readahead_discarded_fills_total|fetch_dedup_total|demand_fetch_attempts_total|demand_fetches_in_flight|engine_waiters|engine_waits_total|engine_wait_seconds_total|engine_peer_redials_total))(\{| )' <&3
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
        matrix = "CAPACITY_CASE=matrix" in args
        shared = matrix and any("CAPACITY_SHARED_SEEK=" + phase in args for phase in ("baseline", "scan"))
        if stage == "read" and shared and re.fullmatch(
            r"shared session unavailable|invalid shared coverage|shared coverage unavailable|"
            r"no complete poll during shared scan|insufficient shared progress|"
            r"shared (?:scan|polls) outside viewer window|viewer [AB]: close failed|"
            r"shared scan: (?:open failed|close failed|fixture changed at open|"
            r"read (?:[1-9]|[12][0-9]|3[0-2]): (?:read error|short read|wrong bytes|unexpected read status))", reason,
        ):
            raise Failure("read " + reason) from None
        if stage == "read" and matrix and "CAPACITY_POLL=1" in args and reason in (
            "invalid CAPACITY_POLL", "dashboard poll failed", "prometheus poll failed", "insufficient poll overlap",
        ):
            raise Failure("read " + reason) from None
        if stage == "read" and matrix and reason == "insufficient matrix overlap":
            raise Failure("read insufficient matrix overlap") from None
        if stage == "read" and any("CAPACITY_CASE=" + case in args for case in MIXED) and re.fullmatch(
            r"background scan outside viewer window|viewer D: receipt marker failed|"
            r"(?:(?:cold|reopen) read|background scan): (?:open failed|fixture changed at open)|"
            r"(?:(?:cold|reopen) read: read 1|background scan: read [1-8]): "
            r"(?:read error|short read|wrong bytes|unexpected read status)", reason,
        ):
            raise Failure("read " + reason) from None
        viewer = "[AB]" if shared else "[A-H]" if matrix else "[A-D]"
        for count in (16, 32):
            if matrix and f"CAPACITY_VIEWERS={count}" in args:
                viewer = "(?:" + "|".join(viewer_ids(count)) + ")"
                if stage == "read" and re.fullmatch(rf"viewer {viewer}: close failed", reason):
                    raise Failure("read " + reason) from None
        ordinal = "[1-9]|[1-8][0-9]|9[0-6]" if matrix and not shared else "[1-9][0-9]?|1[0-8][0-9]|19[0-2]"
        if stage == "read" and re.fullmatch(
            r"capacity reader timeout|source ready timeout|virtual mount unavailable|"
            r"source hold too short|source hold check failed|release marker failed|"
            rf"viewer {viewer}: (?:read (?:{ordinal}): "
            r"(?:read error|short read|wrong bytes|unexpected read status)|open failed|fixture changed at open|"
            r"fixture path unavailable|invalid fixture path|invalid fixture or size|duplicate fixture)|"
            r"viewer [A-C]: insufficient reads during outage|"
            r"viewer D: (?:seek completed before release|seek did not span source hold|"
            r"source hold timeout|source hold check failed|source resume timeout|unexpected resume before release|"
            r"seek marker failed|unexpected (?:source\.held|source\.resumed|viewer\.release|viewer\.seek) before seek)",
            reason,
        ):
            raise Failure(stage + " " + reason) from None
        raise Failure(f"{stage} exited {exc.returncode}") from None
    except (OSError, UnicodeError):
        raise Failure(stage + " unavailable") from None


def local_image_ids(refs, count):
    # Resolve each tag once. Every subsequent create gets the local content ID.
    require(len(refs) == count and all(ref and not ref.startswith("-") for ref in refs), "image references")
    ids = []
    architectures = set()
    for ref in refs:
        info = docker("image", "image", "inspect", "--format", "{{.Id}} {{.Os}} {{.Architecture}}", ref)
        match = re.fullmatch(r"(sha256:[0-9a-f]{64}) linux ([a-z0-9_]+)", info)
        require(match, "Linux image")
        ids.append(match[1])
        architectures.add(match[2])
    require(len(set(ids)) == count and len(architectures) == 1, "image comparison")
    return ids


def memory(text, *, holders=False):
    values = {}
    for key, value in re.findall(r"^Vm(HWM|RSS):\s+(\d+) kB$", text, re.MULTILINE):
        require(key not in values, "ambiguous Core process")
        values[key] = int(value) * 1024
    require(values.get("HWM", 0) >= values.get("RSS", 0) > 0, "Core RSS")
    samples = re.findall(r'^flodni_cache_buffer_bytes\{holder="(\w+)"\} (\d+)$', text, re.MULTILINE)
    require(len(samples) == len(HOLDERS) and set(dict(samples)) == HOLDERS, "buffer metrics")
    result = {"rss_bytes": values["RSS"], "peak_rss_bytes": values["HWM"],
              "buffer_bytes": sum(int(n) for _, n in samples)}
    if holders:
        result.update({name + "_bytes": int(n) for name, n in samples})
    return result


def unique_fields(pairs):
    data = dict(pairs)
    require(len(pairs) == len(data), "duplicate reader field")
    return data


def matrix_stats(text):
    samples = unique_fields([line.partition(" ")[::2] for line in text.splitlines()
                             if line.startswith("flodni_")])

    def counter(name):
        raw = samples.get("flodni_" + name, "")
        require(re.fullmatch(r"[0-9]{1,19}", raw), "Core counter")
        return int(raw)

    stats = {
        "readahead_bytes": counter("readahead_cache_bytes"),
        "deduplicated_fetches": counter("fetch_dedup_total"),
        "demand_initial": counter('demand_fetch_attempts_total{attempt="initial"}'),
        "demand_retries": counter('demand_fetch_attempts_total{attempt="retry"}'),
        "evictions": sum(counter(f'readahead_evictions_total{{reason="{r}"}}')
                         for r in ("idle", "ahead", "behind")),
        "discarded_fills": sum(counter(f'readahead_discarded_fills_total{{source="{s}"}}')
                               for s in ("pump", "prefetch", "demand")),
        "demand_in_flight": sum(counter(f'demand_fetches_in_flight{{kind="{k}"}}')
                                for k in ("direct", "ahead", "subtitle")),
    }
    for resource in ("data_slot", "wake_lifecycle"):
        stats[resource + "_waiters"] = counter(f'engine_waiters{{resource="{resource}"}}')
        waits, seconds = 0, 0.0
        for outcome in ("acquired", "cancelled", "timeout"):
            labels = f'{{resource="{resource}",result="{outcome}"}}'
            waits += counter("engine_waits_total" + labels)
            raw = samples.get("flodni_engine_wait_seconds_total" + labels, "")
            require(re.fullmatch(r"[0-9]+(?:\.[0-9]+)?(?:e[+-]?[0-9]+)?", raw), "Core wait time")
            seconds += float(raw)
        require(math.isfinite(seconds), "Core wait time")
        stats[resource + "_waits"] = waits
        stats[resource + "_wait_seconds"] = seconds
    return stats


def mixed_redials(text, case, enabled):
    # One unlabeled, nonnegative int64 from this case's fresh daemon.
    # A peer accepted back into a torrent is separate from proof of delivery.
    name = "flodni_engine_peer_redials_total"
    lines = [line for line in text.splitlines() if line.startswith(name)]
    require(len(lines) == 1, "Core peer redial counter")
    match = re.fullmatch(name + r" (0|[1-9][0-9]{0,18})", lines[0])
    require(match and int(match[1]) < 1 << 63, "Core peer redial counter")
    count = int(match[1])
    if not enabled:
        require(count == 0, "unexpected peer redial")
    elif case == "mixed-cut":
        require(count > 0, "missing peer redial")
    return count


def source_bytes(core):
    raw = docker("source bytes", "exec", core, "cat", "/e2e/source.bytes")
    require(re.fullmatch(r"[0-9]{1,19}", raw), "source byte counter")
    return int(raw)


def source_rate(before, after, duration):
    require(0 <= before <= after and after > 0 and math.isfinite(duration) and duration > 0,
            "source samples")
    return {"source_total_bytes": after, "sampled_source_bytes": after - before,
            "source_sample_seconds": duration, "sampled_source_mbps": (after - before) * 8 / duration / 1e6}


def poll_evidence(proof):
    # The first and last reads bracket the polls. Each endpoint must supply
    # two bodies satisfying the minimum aggregate checks in seeder/polling.go.
    dashboard = b'{"open_sessions":4,"sessions_visible":false,"sessions":[]}'
    metric = b"flodni_sessions_open 4\n"
    bounds = {"pairs": (2, 2), "open_sessions": (4, 4), "min_reads": (2, 94),
              "dashboard_bytes": (2 * len(dashboard), 524288),
              "prometheus_bytes": (2 * len(metric), 4194304)}
    require(isinstance(proof, dict) and proof.keys() == bounds.keys() | {"gap_ms"}, "poll fields")
    for field, (low, high) in bounds.items():
        require(type(proof[field]) is int and low <= proof[field] <= high, "poll " + field)
    gap = proof["gap_ms"]
    require(type(gap) in (int, float) and math.isfinite(gap) and gap >= 2000, "poll gap")
    return proof


def shared_summary(summary, phase):
    require(isinstance(summary, dict) and summary.keys() == {"phase", "opens", "known", "empty", "regions"},
            "shared session fields")
    require(summary["phase"] == phase and phase in ("baseline", "scan"), "shared phase")
    require(all(type(summary[k]) is int for k in ("opens", "known", "empty"))
            and summary["opens"] == (4 if phase == "scan" else 0), "shared session evidence")
    regions = summary["regions"]
    require(isinstance(regions, dict) and regions.keys() == {"A", "B", "scanner", "other"}, "shared regions")
    for counts in regions.values():
        require(isinstance(counts, dict) and counts.keys() == {"samples", "known", "empty"}
                and all(type(n) is int for n in counts.values())
                and 0 <= counts["empty"] <= counts["known"] <= counts["samples"] <= 48, "shared region counts")
    for key, total in (("samples", 48), ("known", summary["known"]), ("empty", summary["empty"])):
        require(sum(r[key] for r in regions.values()) == total, "shared region totals")
    require(phase == "scan" or regions["scanner"]["samples"] == 0, "unexpected scanner samples")
    require(regions["A"]["known"] > 0 and regions["B"]["known"] > 0, "shared coverage unavailable")
    return summary


def shared_viewer(proof, row, phase):
    limits = {
        "seek_mib": (160, 160) if row["id"] == "A" else (48, 48),
        "slow_reads": (row["stalls"], 192), "deadline_misses": (0, 190),
        "post_seek_overlap": (2, 143), "during_scan": (2, 143) if phase == "scan" else (0, 0),
    }
    require(isinstance(proof, dict) and proof.keys() == limits.keys() | {"observed_seconds", "longest_ms"},
            "shared viewer fields")
    for key, (low, high) in limits.items():
        require(type(proof[key]) is int and low <= proof[key] <= high, "shared " + key)
    require(proof["during_scan"] <= proof["post_seek_overlap"], "shared scan overlap")
    seconds, longest = proof["observed_seconds"], proof["longest_ms"]
    require(type(seconds) in (float, int) and 8 <= seconds <= 90 and
            math.isclose(row["mbps"], row["bytes"] * 8 / seconds / 1e6), "shared playback time")
    require(type(longest) in (float, int) and max(row["first_ms"], row["seek_ms"], row["p99_ms"]) <= longest <= seconds * 1000
            and (longest > 500) == bool(row["stalls"]) and (longest > 100) == bool(proof["slow_reads"]),
            "shared longest wait")
    require(row["seek_ms"] > 0 and row["during_hold"] == 0, "shared seek")
    return proof | {"stalls_per_observed_hour": row["stalls"] * 3600 / seconds}


def validate(data, case, matrix=None, *, poll=False, shared=None):
    require(isinstance(data, dict) and data.get("case") == case, "reader case")
    result = {"case": case}
    mixed = case in MIXED
    interrupted = case in ("outage", "mixed-slow", "mixed-cut")
    if poll:
        require(case == "matrix" and matrix == MATRIX["4-25-separate"], "poll workload")
        result["poll"] = poll_evidence(data.get("poll"))
    if shared is not None:
        require(case == "matrix" and matrix == MATRIX["2-25-shared"], "shared workload")
        result["shared"] = shared_summary(data.get("shared"), shared)
    if matrix:
        count, rate, layout = matrix
        fields = {"case", "layout", "mbps", "viewers"}
        if shared:
            fields.add("shared")
            if shared == "scan":
                fields.add("scan_bytes")
                require(type(data.get("scan_bytes")) is int and data["scan_bytes"] == 16 << 20,
                        "shared scan length")
                result["scan_bytes"] = data["scan_bytes"]
        if poll:
            fields.add("poll")
        require(data.keys() == fields, "matrix fields")
        require(type(data.get("mbps")) is int and data["mbps"] == rate
                and data.get("layout") == layout, "matrix workload")
        result.update(viewer_count=count, mbps=rate, layout=layout)
        reads = 192 if shared else 96
    else:
        count, reads = 4, 192
        hold = data.get("hold_ms")
        require(type(hold) in (float, int) and math.isfinite(hold)
                and hold >= (2000 if interrupted else 0), "hold evidence")
        result["hold_ms"] = hold
        if mixed:
            require(data.keys() == {"case", "viewers", "hold_ms", "cold_ms", "reopen_ms", "scan_bytes"},
                    "mixed fields")
            for field in ("cold_ms", "reopen_ms"):
                value = data[field]
                require(type(value) in (float, int) and math.isfinite(value) and value > 0, field)
                result[field] = value
            require(type(data["scan_bytes"]) is int and data["scan_bytes"] == 1 << 20,
                    "incomplete background scan")
            result["scan_bytes"] = data["scan_bytes"]
    rows = data.get("viewers")
    require(isinstance(rows, list) and len(rows) == count, "viewer count")
    letters = viewer_ids(count)
    viewers = {}
    for expected, row in zip(letters, rows):
        require(isinstance(row, dict), "viewer row")
        key = row.get("id")
        require(key in letters and key not in viewers and (not (matrix or mixed) or key == expected),
                "viewer identity")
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
        require(clean["bytes"] == reads * 131072 and clean["mbps"] > 0, "short or stalled reader")
        require(clean["p95_ms"] <= clean["p99_ms"] and clean["during_hold"] <= reads,
                "reader statistics")
        if shared:
            clean["shared"] = shared_viewer(row.get("shared"), clean, shared)
            region = result["shared"]["regions"][key]
            clean["shared"]["seek_empty_fraction"] = region["empty"] / region["known"]
        if matrix or mixed:
            require(row.keys() == clean.keys() and clean["stalls"] <= reads, "viewer fields")
        if mixed and key != "D":
            require(clean["seek_ms"] == 0, "unexpected seek")
        if matrix and not shared:
            require(clean["seek_ms"] == clean["during_hold"] == 0, "matrix statistics")
        elif key == "D":
            require(clean["seek_ms"] > 0 and clean["seek_ms"] >= hold and
                    clean["during_hold"] == 0, "missing or unblocked seek")
        elif interrupted:
            require(clean["during_hold"] >= 2, f"viewer {key} insufficient reads during outage")
        viewers[key] = clean
    result["viewers"] = [viewers[k] for k in letters]
    return result


def compare(base, other, *, poll=False):
    comparisons = []
    count = 4 if poll else 3  # D is healthy during polling, interrupted in outage cases.
    for left, right in zip(base["viewers"][:count], other["viewers"][:count]):
        b, o = left["p95_ms"], right["p95_ms"]
        ratio = o / b if b else None
        row = {"id": left["id"], "baseline_ms": b, "p95_ratio": ratio}
        if poll:
            row["poll_ms"] = o
        else:
            row.update(outage_ms=o, target_ratio=1.2, below_target=ratio < 1.2 if b else None)
        comparisons.append(row)
    return comparisons


class CleanupFailure(Failure):
    """The cleanup pass failed or was interrupted."""


def cleanup(label):
    try:
        _cleanup_once(label)
    except KeyboardInterrupt:
        # A removal may have completed before the CLI was interrupted.
        # Rediscover by the same private label and never report a successful run.
        _cleanup_once(label, retry=True)
        raise CleanupFailure("cleanup interrupted") from None


def _cleanup_once(label, *, retry=False):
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
        except KeyboardInterrupt:
            if not retry:
                raise
            # A second interruption must not skip the remaining resource types.
            failed.append(resource)
        except Failure:
            failed.append(resource)
    if failed:
        raise CleanupFailure("cleanup failed for " + ", ".join(failed))


def alive(core, source):
    state = docker("alive", "inspect", "--format", "{{.State.Running}}", core, source)
    require(state.split() == ["true", "true"], "container exited")


def overload_oom_roles(created):
    # A stopped service no longer exposes its cgroup. Only inspect immutable
    # IDs returned by this case's create calls, before cleanup removes them.
    killed = []
    for role, container in created.items():
        if not re.fullmatch(r"[a-f0-9]{64}", container):
            continue
        try:
            flag = docker("OOM check", "container", "inspect", "--format", "{{.State.OOMKilled}}",
                          container, timeout=5)
        except Failure:
            continue  # Inconclusive. Preserve the original failure.
        if flag == "true":
            killed.append(role)
    return killed


@contextmanager
def stack(core_image, source_image, case, matrix=None, *, redial=False, soak=False,
          pump_on_open=None, gomemlimit=None, piece_cache_budget_mib=None):
    core_env = ()
    if gomemlimit is not None:
        require(gomemlimit in ("off", "1500MiB"), "Core memory limit")
        core_env = ("-e", "GOMEMLIMIT=" + gomemlimit)
    env = ("-e", "CAPACITY_CASE=" + case)
    if matrix:
        count, rate, layout = matrix
        env += ("-e", f"CAPACITY_VIEWERS={count}", "-e", f"CAPACITY_MBPS={rate}",
                "-e", "CAPACITY_LAYOUT=" + layout)
    network = "flodni-capacity-" + uuid.uuid4().hex
    label = "flodni.capacity=" + network
    core, source = network + "-core", network + "-source"
    created = {}
    try:
        docker("network", "network", "create", "--internal", "--label", label, network)
        shared = docker("volume", "volume", "create", "--label", label)
        common = ("create", "--pull=never", "--label", label, "--network", network,
                  "-v", shared + ":/e2e")
        if soak:
            common += ("--log-driver=none",)
        # A concurrent health probe would appear as a second daemon in /proc.
        created["core"] = docker(
            "core create", *common, "--name", core, "--network-alias", "flodni", "--no-healthcheck",
            "--cpus=3", "--memory=3g", "--device", "/dev/fuse", "--cap-add", "SYS_ADMIN",
            "--security-opt", "apparmor:unconfined", "-v", "/state", *core_env, core_image)
        created["source"] = docker(
            "source create", *common, "--name", source, "--network-alias", "seeder",
            "--cpus=2", "--memory=2g", *(env if matrix or case in MIXED else ()),
            *(("-e", "CAPACITY_SOAK=1") if soak else ()), source_image,
            "-mode", "capacity-source", "-out", "/e2e")
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / "config.json"
            settings = CONFIG.copy()
            if pump_on_open is not None:
                settings["pump_on_open"] = pump_on_open
            if piece_cache_budget_mib is not None:
                require(piece_cache_budget_mib == PIECE_BUDGET_MIB, "piece budget")
                settings["piece_cache_budget_mib"] = piece_cache_budget_mib
            if case in MIXED and redial:
                settings["redial_dropped_peer"] = True
            config.write_text(json.dumps(settings), encoding="utf-8")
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
        # Only the daemon is under test. The exec reader inherits Core's
        # environment unless explicitly overridden. Leave the source alone.
        if gomemlimit is not None:
            env += ("-e", "GOMEMLIMIT=off")
        yield core, source, env
    except Failure as exc:
        if matrix in OVERLOAD.values():
            killed = overload_oom_roles(created)
            if killed:
                raise Failure(f"{exc}, OOM killed {' and '.join(killed)}") from None
        raise
    finally:
        cleanup(label)


def run_case(core_image, source_image, case, matrix=None, *, redial=False, poll=False):
    with stack(core_image, source_image, case, matrix, redial=redial) as resources:
        return read_batch(*resources, case, matrix, redial=redial, poll=poll)


def read_batch(core, source, env, case, matrix, *, redial=False, poll=False, shared=None):
    if shared:
        env += ("-e", "CAPACITY_SHARED_SEEK=" + shared)
    if poll:
        env += ("-e", "CAPACITY_POLL=1")
    if matrix:
        before = source_bytes(core)
        start = time.monotonic()
    try:
        raw = docker("read", "exec", *env, core, "timeout",
                     "-k", "5", "120", "/tmp/capacity", "-mode", "capacity-read",
                     "-out", "/e2e", timeout=135)
    except Failure as exc:
        if matrix not in OVERLOAD.values():
            raise
        # The CLI wrapper exposes only fixed diagnostics. Partial reader
        # output is never accepted as a completed batch.
        count, rate, layout = matrix
        result = {"case": case, "viewer_count": count, "mbps": rate, "layout": layout, "error": str(exc)}
        try:
            alive(core, source)
            return overload_sample(core, source, result)
        except Failure as snapshot_error:
            raise Failure(f"{exc}, {snapshot_error}") from None
    if matrix:
        time.sleep(0.25)  # Allow one final source counter update.
        after = source_bytes(core)
        rate_sample = source_rate(before, after, time.monotonic() - start)
    if case in MIXED:
        # The seeder may observe the final upload after the reader exits.
        docker("served", "exec", core, "sh", "-ec",
               'i=0; while [ ! -f /e2e/source.served ] && [ "$i" -lt 20 ]; do '
               'sleep 0.1; i=$((i + 1)); done; '
               'test "$(cat /e2e/source.served)" = 1 && test "$(wc -c </e2e/source.served)" -eq 1',
               timeout=6)
    alive(core, source)
    if not matrix:
        docker("proof", "exec", core, "sh", "-ec",
               'test "$(cat /e2e/source.held)" = 1 && test "$(cat /e2e/source.resumed)" = 1')
    try:
        result = validate(json.loads(raw, object_pairs_hook=unique_fields), case, matrix, poll=poll, shared=shared)
    except (ValueError, RecursionError, OverflowError):
        raise Failure("reader JSON") from None
    if matrix in OVERLOAD.values():
        result.update(rate_sample)
        return overload_sample(core, source, result)
    query = MEMORY.replace("engine_peer_redials_total", "engine_peer_redials_total|read_stalls_total") if shared else MEMORY
    snapshot = docker("memory", "exec", core, "bash", "-ec", query)
    result.update(memory(snapshot))
    if matrix:
        result.update(rate_sample)
        result["core"] = matrix_stats(snapshot)
        if shared:
            result["core"]["pump_behind_stalls"] = sum(
                gauge(snapshot, f'flodni_read_stalls_total{{confirmed="{confirmed}",cause="{cause}",origin="pump_behind",role="{role}"}}')
                for confirmed in ("true", "false") for cause in ("seek", "playback")
                for role in ("primary", "second")
            )
    elif case in MIXED:
        count = mixed_redials(snapshot, case, redial)
        result["core"] = dict(matrix_stats(snapshot), peer_redials=count)
    return result


def emit(event, **fields):
    print(json.dumps({"event": event, **fields}, allow_nan=False), flush=True)


def environment(core, source, **workload):
    require(not core.startswith("-") and not source.startswith("-"), "invalid image")
    info = docker("environment", "info", "--format", "{{.Architecture}} {{.NCPU}} {{.MemTotal}}")
    require(re.fullmatch(r"[a-zA-Z0-9_-]+ \d+ \d+", info), "Docker resources")
    arch, cpus, ram = info.split()
    emit("environment", architecture=arch, cpus=int(cpus), memory_bytes=int(ram),
         core_cpus=3, core_memory_gib=3, seeder_cpus=2, seeder_memory_gib=2,
         budget_mib=64, **workload)


def run_matrix(core, source, selection, repeats, *, overload=False):
    options = OVERLOAD if overload else MATRIX
    cases = options if selection == "all" else {selection: options[selection]}
    profile = {"profile": "overload"} if overload else {}
    environment(core, source, cases=len(cases), repeats=repeats, **profile)
    failed = 0
    for repeat in range(1, repeats + 1):
        for name, workload in cases.items():
            try:
                result = run_case(core, source, "matrix", workload)
            except Failure as exc:
                raise Failure(f"repeat {repeat} {name} {exc}") from None
            if overload:
                oom = any(c["oom"] or c["oom_kill"] for c in result["cgroups"].values())
                if oom or "error" in result:
                    reason = result.setdefault("error", "overload OOM")
                    emit("failed", repeat=repeat, **profile, **result)
                    if oom or not re.fullmatch(r"read viewer V[0-9]{2}: read [0-9]{1,2}: read error", reason):
                        raise Failure(f"repeat {repeat} {name} {reason}")
                    failed += 1
                    continue
            emit("case", repeat=repeat, **profile, **result)
    require(failed == 0, f"{failed} failed overload cases")
    emit("complete", cases=len(cases), repeats=repeats, **profile)


# Read the container's own cgroup v2. Reject a host view or absent limits.
CGROUP = """
cd /sys/fs/cgroup
echo "current $(cat memory.current)"
echo "limit $(cat memory.max)"
grep -E '^(oom|oom_kill) ' memory.events
"""


def gauge(text, key):
    values = [line.split(" ", 1)[1] for line in text.splitlines() if line.startswith(key + " ")]
    require(len(values) == 1 and re.fullmatch(r"[0-9]{1,19}", values[0]), "missing or invalid metric " + key)
    return int(values[0])


def cgroup_memory(text, gib):
    current = gauge(text, "current")
    require(gauge(text, "limit") == gib << 30 and current > 0, "cgroup memory")
    return {"current_bytes": current, "oom": gauge(text, "oom"), "oom_kill": gauge(text, "oom_kill")}


def overload_sample(core, source, result):
    snapshot = docker("memory", "exec", core, "bash", "-ec", MEMORY)
    result.update(memory(snapshot))
    result["core"] = matrix_stats(snapshot)
    result["cgroups"] = {}
    for name, container, gib in (("core", core, 3), ("source", source, 2)):
        script = CGROUP + """
echo "peak $(cat memory.peak)"
echo "swap $(cat memory.swap.current)"
"""
        text = docker(name + " cgroup", "exec", container, "bash", "-ec", script)
        usage = cgroup_memory(text, gib)
        usage.update(peak_bytes=gauge(text, "peak"), swap_bytes=gauge(text, "swap"))
        require(usage["peak_bytes"] >= usage["current_bytes"], "cgroup peak")
        result["cgroups"][name] = usage
    return result


def idle_sample(core, source):
    text = docker("idle", "exec", core, "bash", "-ec", CGROUP + MEMORY)
    seeder = docker("source memory", "exec", source, "bash", "-ec", CGROUP)
    services = docker("services", "inspect", "--format",
                      "{{.Id}} {{.State.Running}} {{.State.StartedAt}} {{.RestartCount}} {{.State.OOMKilled}}",
                      core, source).splitlines()
    require(len(set(services)) == len(services) == 2 and all(
        re.fullmatch(r"[a-f0-9]{64} true [0-9T:.Z-]+ 0 false", row) for row in services
    ), "soak services")
    start = gauge(text, "start_ticks")
    require(start > 0, "soak process")
    for key in ("readers", "flodni_sessions_open", "flodni_playing_pumps"):
        require(gauge(text, key) == 0, "soak busy " + key)
    stats = matrix_stats(text)
    for key in ("demand_in_flight", "data_slot_waiters", "wake_lifecycle_waiters"):
        require(stats[key] == 0, "soak busy " + key)
    sample = dict(memory(text, holders=True), heap_inuse_bytes=gauge(text, "go_memstats_heap_inuse_bytes"),
                  goroutines=gauge(text, "go_goroutines"), fds=gauge(text, "process_open_fds"))
    for holder in ("demand", "pump", "prefetch", "readahead_copy", "warmup_write"):
        require(sample[holder + "_bytes"] == 0, "soak outstanding buffer " + holder)
    for name, usage in (("core", cgroup_memory(text, 3)), ("source", cgroup_memory(seeder, 2))):
        require(usage["oom"] == usage["oom_kill"] == 0, "soak OOM")
        sample[name + "_memory_bytes"] = usage["current_bytes"]
        sample[name + "_oom"] = usage["oom"]
        sample[name + "_oom_kill"] = usage["oom_kill"]
    require(min(sample["heap_inuse_bytes"], sample["goroutines"], sample["fds"]) > 0, "soak process metrics")
    return (services, start), sample


def run_soak(core, source, mode):
    profile = "soak-" + mode
    workload = MATRIX["4-25-separate"]
    environment(core, source, profile=profile, target_mbps=25, idle_seconds=130)
    with stack(core, source, "matrix", workload, soak=True) as (daemon, seeder, env):
        identity, _ = idle_sample(daemon, seeder)
        started, wall = time.monotonic(), time.time()
        cycle = elapsed = total = 0
        baseline = None
        while cycle < 2 or (mode == "6h" and elapsed < 6 * 3600):
            cycle += 1
            result = read_batch(daemon, seeder, env, "matrix", workload)
            require(result["source_total_bytes"] - result["sampled_source_bytes"] >= total, "source reset")
            total = result["source_total_bytes"]
            # Default session idle close and cleanup tick are each 60s.
            closed = time.monotonic()
            time.sleep(130)
            idle_seconds = time.monotonic() - closed
            require(130 <= idle_seconds <= 145, "soak idle interval")
            current, idle = idle_sample(daemon, seeder)
            require(current == identity, "soak restart")
            now, timestamp = time.monotonic() - started, time.time()
            require(130 <= now - elapsed <= 300 and abs(timestamp - wall - now) <= 10, "soak timing")
            elapsed = now
            if baseline is None:
                baseline = idle
            change = {key: value - baseline[key] for key, value in idle.items() if "_oom" not in key}
            emit("cycle", profile=profile, cycle=cycle, timestamp=timestamp, elapsed_seconds=elapsed,
                 idle_seconds=idle_seconds, idle=idle, idle_change=change, **result)
    emit("complete", profile=profile, cycles=cycle, elapsed_seconds=elapsed)


def run_shared_seek(core, source, repeats):
    core, source = local_image_ids((core, source), 2)
    profile = "shared-seek"
    workload = MATRIX["2-25-shared"]
    environment(core, source, profile=profile, target_mbps=25, cases=2, repeats=repeats,
                core_image=core, seeder_image=source)
    for repeat in range(1, repeats + 1):
        outcomes = {}
        # Alternate order to distribute host warm-up effects between phases.
        phases = ("baseline", "scan") if repeat % 2 else ("scan", "baseline")
        for phase in phases:
            try:
                with stack(core, source, "matrix", workload) as resources:
                    result = read_batch(*resources, "matrix", workload, shared=phase)
            except Failure as exc:
                raise Failure(f"{profile} repeat {repeat} {phase} {exc}") from None
            emit("case", profile=profile, repeat=repeat, **result)
            outcomes[phase] = result["viewers"]
        rows = []
        for baseline, scan in zip(outcomes["baseline"], outcomes["scan"]):
            row = {"id": baseline["id"], "mbps_delta": scan["mbps"] - baseline["mbps"]}
            for key in ("longest_ms", "slow_reads", "deadline_misses", "stalls_per_observed_hour",
                        "seek_empty_fraction"):
                row[key + "_delta"] = scan["shared"][key] - baseline["shared"][key]
            rows.append(row)
        emit("comparison", profile=profile, repeat=repeat, viewers=rows)
    emit("complete", profile=profile, cases=2, repeats=repeats)


def run_poll(core, source, repeats):
    environment(core, source, profile="poll", target_mbps=25, cases=2, repeats=repeats)
    for repeat in range(1, repeats + 1):
        outcomes = []
        for phase in ("baseline", "polling"):
            try:
                result = run_case(core, source, "matrix", MATRIX["4-25-separate"], poll=phase == "polling")
            except Failure as exc:
                raise Failure(f"poll repeat {repeat} {phase} {exc}") from None
            emit("case", profile="poll", repeat=repeat, phase=phase, **result)
            outcomes.append(result)
        emit("comparison", profile="poll", repeat=repeat, viewers=compare(*outcomes, poll=True))
    emit("complete", profile="poll", cases=2, repeats=repeats)


def run_mixed(core, source, repeats, *, redial):
    profile = "mixed" if redial else "mixed-default"
    environment(core, source, profile=profile, redial_dropped_peer=redial,
                target_mbps=25, cases=len(MIXED), repeats=repeats)
    for repeat in range(1, repeats + 1):
        outcomes = {}
        for case in MIXED:
            try:
                outcomes[case] = run_case(core, source, case, redial=redial)
            except Failure as exc:
                raise Failure(f"{profile} repeat {repeat} {case} {exc}") from None
            emit("case", profile=profile, repeat=repeat, **outcomes[case])
        for case in MIXED[1:]:
            emit("comparison", profile=profile, repeat=repeat, case=case,
                 viewers=compare(outcomes["mixed-baseline"], outcomes[case]))
    emit("complete", profile=profile, cases=len(MIXED), repeats=repeats)


def run(core, source, pairs):
    environment(core, source, target_mbps=25, pairs=pairs)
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
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--pairs", type=int, choices=(1, 5), default=5)
    mode.add_argument("--matrix", action="store_true")
    mode.add_argument("--overload", action="store_true")
    mode.add_argument("--shared-seek", action="store_true", help="two viewers seeking apart with and without a scan")
    mode.add_argument("--poll", action="store_true", help="compare four viewers with and without Core polling")
    mode.add_argument("--soak", choices=("smoke", "6h"), nargs="?", const="6h")
    mode.add_argument("--mixed", action="store_true", help="mixed workload with dropped-peer redial enabled")
    mode.add_argument("--mixed-default", action="store_true", help="diagnose the same workload with redial off")
    parser.add_argument("--case", choices=("all", *MATRIX, *OVERLOAD))
    parser.add_argument("--repeats", type=int, choices=(1, 5))
    args = parser.parse_args(argv)
    if args.case and not (args.matrix or args.overload):
        parser.error("--case requires --matrix or --overload")
    if args.case and args.case != "all" and args.case not in (OVERLOAD if args.overload else MATRIX):
        parser.error("--case does not match the selected workload")
    if args.repeats and not (args.matrix or args.overload or args.poll or args.shared_seek or args.mixed or args.mixed_default):
        parser.error("--repeats requires --matrix, --overload, --poll, --shared-seek, --mixed or --mixed-default")
    try:
        if args.matrix or args.overload:
            run_matrix(args.core, args.seeder, args.case or "all", args.repeats or 5, overload=args.overload)
        elif args.shared_seek:
            run_shared_seek(args.core, args.seeder, args.repeats or 5)
        elif args.poll:
            run_poll(args.core, args.seeder, args.repeats or 5)
        elif args.soak:
            if hasattr(signal, "SIGHUP"):
                previous = signal.signal(signal.SIGHUP, signal.default_int_handler)
            try:
                run_soak(args.core, args.seeder, args.soak)
            finally:
                if hasattr(signal, "SIGHUP"):
                    signal.signal(signal.SIGHUP, previous)
        elif args.mixed or args.mixed_default:
            run_mixed(args.core, args.seeder, args.repeats or 5, redial=args.mixed)
        else:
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
