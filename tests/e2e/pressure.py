"""Compare memory pressure across five isolated synthetic capacity profiles."""

import re
import signal
import sys
import threading
import time

if __package__:
    from . import capacity as cap
else:
    import capacity as cap


BUDGET = "flodni_piece_cache_budget_bytes"
PRESSURE = "flodni_piece_cache_pressure"
TRIMMED = "flodni_piece_cache_trimmed_bytes_total"

# Layout, pump on open, Go soft limit in MiB (0 = unlimited).
PROFILES = (
    ("shared", False, 0),
    ("separate", False, 0),
    ("separate", True, 0),
    ("separate", False, 1500),
    ("separate", True, 1500),
)
# One root.Open per viewer, including repeated opens of the shared file.
# Inspect procfs links in one batch per boundary. Never open the media or
# return descriptor targets to the host. The root directory itself is not a file.
READER_FDS = r"""
reader_fds() {
    local proc target pid=0 ticks=0 fds=0
    local -a fields
    for proc in /proc/[0-9]*; do
        [[ "$proc/exe" -ef /tmp/capacity ]] || continue
        read -r -a fields < "$proc/stat" || continue
        [[ $pid == 0 ]] || exit 1
        pid=${fields[0]}
        ticks=${fields[21]}
        while IFS= read -r -d '' target; do
            if [[ $target =~ ^/mnt/flodni-virtual/movies/Flodni_E2E_Capacity_V(0[1-9]|1[0-6])_2026_1080p_[0-9a-f]{8}\.mkv$ ]]; then
                fds=$((fds+1))
            fi
        done < <(readlink -z "$proc"/fd/* 2>/dev/null)
    done
    echo "$1_pid $pid"
    echo "$1_ticks $ticks"
    echo "$1_fds $fds"
}
reader_fds before
"""
SNAPSHOT = (
    READER_FDS
    + cap.MEMORY
    + cap.CGROUP
    + """
grep -E '^(anon|file) ' memory.stat
grep '^usage_usec ' cpu.stat
echo "peak $(cat memory.peak)"
echo "swap $(cat memory.swap.current)"
reader_fds after
"""
)


def snapshot(core, phase, limit, piece_layout=None):
    text = cap.docker(
        "pressure " + phase, "exec", core, "timeout", "-k", "1", "4", "bash", "-ec", SNAPSHOT, timeout=6
    )
    data = cap.memory(text, holders=True)
    stats = cap.matrix_stats(text)
    if piece_layout:
        keys = (BUDGET, PRESSURE, TRIMMED)
        cap.require(sum(line.startswith(keys) for line in text.splitlines()) == len(keys), "piece metrics")
        data.update({key: cap.gauge(text, key) for key in keys})
        cap.require(data[BUDGET] == cap.PIECE_BUDGET_MIB << 20, "piece budget")
        cap.require(data[PRESSURE] in (0, 1) and data[TRIMMED] < 1 << 63, "piece metrics")
        if piece_layout == "shared":
            cap.require(data[PRESSURE] == 0, "unexpected pressure")
    # Payload is already backed by the readahead holder. Preserve both
    # numbers and never sum them or add them to the Go or RSS gauges.
    data["readahead_payload_bytes"] = stats.pop("readahead_bytes")
    data.update(stats)
    usage = cap.cgroup_memory(text, 3)
    data.update(
        go_memory_limit_bytes=cap.gauge(text, "go_memory_limit_bytes"),
        go_memory_used_bytes=cap.gauge(text, "go_memory_used_bytes"),
        heap_inuse_bytes=cap.gauge(text, "go_memstats_heap_inuse_bytes"),
        sessions=cap.gauge(text, "flodni_sessions_open"),
        playing_pumps=cap.gauge(text, "flodni_playing_pumps"),
        piece_bytes=sum(data[k + "_bytes"] for k in ("piece_complete", "piece_partial", "piece_free")),
        loan_bytes=sum(
            data[k + "_bytes"] for k in ("demand", "pump", "prefetch", "readahead_copy", "warmup_write")
        ),
        cgroup_current_bytes=usage["current_bytes"],
        cgroup_peak_bytes=cap.gauge(text, "peak"),
        anon_bytes=cap.gauge(text, "anon"),
        file_bytes=cap.gauge(text, "file"),
        swap_bytes=cap.gauge(text, "swap"),
        cpu_usec=cap.gauge(text, "usage_usec"),
    )
    cap.require(data["go_memory_limit_bytes"] == limit << 20, "effective limit")
    cap.require(data["go_memory_used_bytes"] > 0 and data["heap_inuse_bytes"] > 0, "Go memory")
    cap.require(data["cgroup_peak_bytes"] >= data["cgroup_current_bytes"], "cgroup peak")
    cap.require(not usage["oom"] and not usage["oom_kill"], "oom")
    readers = cap.gauge(text, "readers")
    first, last = (
        tuple(cap.gauge(text, edge + "_" + key) for key in ("pid", "ticks", "fds"))
        for edge in ("before", "after")
    )
    cap.require(
        readers <= 1 and (phase == "active" or not readers and first == last == (0, 0, 0)), "reader count"
    )
    pid, ticks, fds = first
    active = readers == 1 and first == last and pid > 0 and ticks > 0 and fds == 16
    return cap.gauge(text, "start_ticks"), active, data


def observe(core, limit, pid_start, started, stop, samples, errors, piece_layout):
    # The reader has its own hard timeout. Bound both individual scrapes
    # and the observer lifetime if the surrounding Docker commands stall.
    try:
        while not stop.is_set():
            before = time.monotonic()
            cap.require(before - started < 180, "observer timeout")
            current, active, data = snapshot(core, "active", limit, piece_layout)
            after = time.monotonic()
            cap.require(current == pid_start, "Core restarted")
            if active and data["sessions"]:
                data.update(seconds=after - started, scrape_seconds=after - before)
                samples.append(data)
            stop.wait(max(0, 0.3 - (after - before)))
    except Exception as exc:  # noqa: BLE001 - a worker traceback could leak Docker data
        errors.append(exc if isinstance(exc, cap.Failure) else cap.Failure("observer failed"))


def measure(core, source, env, matrix, row):
    limit = row["gomemlimit_mib"]
    piece_layout = row["layout"] if "piece_cache_budget_mib" in row else None
    row["stage"] = "before"
    pid_start, _, before = snapshot(core, "before", limit, piece_layout)
    samples, errors = [], []
    stop = threading.Event()
    started = time.monotonic()
    observer = threading.Thread(
        target=observe,
        daemon=True,
        args=(core, limit, pid_start, started, stop, samples, errors, piece_layout),
    )
    row["stage"] = "read"
    observer.start()
    try:
        # read_batch validates every byte count and viewer, including overlap.
        result = cap.read_batch(core, source, env, "matrix", matrix)
    finally:
        stop.set()
        observer.join(timeout=8)
        row["samples"] = len(samples)
        if samples and not observer.is_alive():
            row["peak_buffer_sample"] = max(samples, key=lambda s: s["buffer_bytes"])
            row["active_max"] = {key: max(s[key] for s in samples) for key in samples[0]}
    row["stage"] = "after"
    current, _, after = snapshot(core, "after", limit, piece_layout)
    cap.require(current == pid_start, "Core restarted")
    cap.require(after["cpu_usec"] > before["cpu_usec"], "CPU counter")
    row.update(
        rss_bytes=after["rss_bytes"],
        peak_rss_bytes=after["peak_rss_bytes"],
        cpu_window="core_cgroup_around_read_batch",
        cpu_usage_usec=after["cpu_usec"] - before["cpu_usec"],
        seconds=time.monotonic() - started,
        cgroups=result["cgroups"],
    )
    if any(c["oom"] or c["oom_kill"] for c in row["cgroups"].values()):
        raise cap.Failure("oom")
    if "error" in result:
        row["stage"] = "read"
        raise cap.Failure(result["error"])
    row["stage"] = "observer"
    if errors:
        raise errors[0]
    cap.require(not observer.is_alive() and samples, "observer evidence")
    row["stage"] = "proof"
    viewers = result["viewers"]
    cap.require(all(v["first_ms"] > 0 and v["max_gap_ms"] > 0 for v in viewers), "viewer timings")
    counters = ["cpu_usec", "demand_retries", "cgroup_peak_bytes"]
    if piece_layout:
        counters.append(TRIMMED)
        if piece_layout == "separate":
            cap.require(row["active_max"][PRESSURE] == 1, "missing pressure")
    for first, last in zip([before, *samples], [*samples, after]):
        cap.require(
            all(first[k] <= last[k] for k in counters),
            "counter regression",
        )
    row.update(
        viewers=viewers,
        verified_bytes=sum(v["bytes"] for v in viewers),
        stalls=sum(v["stalls"] for v in viewers),
        demand_retries=after["demand_retries"] - before["demand_retries"],
    )
    return samples


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if args == ["--help"]:
        print("usage: pressure.py CORE SEEDER [--repeats 1|3] [--piece-budget]")
        return 0
    budget = {}
    if args[2:3] == ["--piece-budget"] or args[4:] == ["--piece-budget"]:
        budget = {"piece_cache_budget_mib": cap.PIECE_BUDGET_MIB}
        args = args.copy()
        args.pop(args.index("--piece-budget", 2))
    if (
        len(args) not in (2, 4)
        or any(not ref or ref.startswith("-") for ref in args[:2])
        or len(args) == 4
        and (args[2] != "--repeats" or args[3] not in ("1", "3"))
    ):
        cap.emit("failed", stage="arguments")
        return 2
    repeats = int(args[3]) if len(args) == 4 else 1
    row = {"stage": "images"}
    try:
        core, seeder = cap.local_image_ids(args[:2], 2)
        for repeat in range(1, repeats + 1):
            for layout, pump, limit in PROFILES if repeat % 2 else reversed(PROFILES):
                profile = {
                    "repeat": repeat,
                    "layout": layout,
                    "pump_on_open": pump,
                    "gomemlimit_mib": limit,
                    "viewer_count": 16,
                    "mbps": 25,
                    "budget_mib": 64,
                    **budget,
                }
                matrix = cap.OVERLOAD["16-25-" + layout]
                row = dict(profile, stage="stack")
                with cap.stack(
                    core,
                    seeder,
                    "matrix",
                    matrix,
                    pump_on_open=pump,
                    gomemlimit="1500MiB" if limit else "off",
                    **budget,
                ) as resources:
                    samples = measure(*resources, matrix, row)
                del row["stage"]
                for sample in samples:
                    cap.emit("sample", **profile, **sample)
                cap.emit("case", **row)
        cap.emit("summary", repeats=repeats, cases=len(PROFILES) * repeats, **budget)
    except (cap.Failure, OSError, ValueError, RuntimeError, OverflowError, KeyboardInterrupt) as exc:
        if isinstance(exc, cap.CleanupFailure):
            row["stage"] = "cleanup"
        elif isinstance(exc, cap.Failure) and (str(exc) == "oom" or ", OOM killed " in str(exc)):
            row["stage"] = "oom"
        elif isinstance(exc, cap.Failure):
            reason = str(exc)
            match = re.fullmatch(
                r"read viewer V(?:0[1-9]|1[0-6]): read [1-9][0-9]?: (wrong bytes|short read|read error)",
                reason,
            )
            if match:
                row["reason"] = match[1].replace(" ", "_")
            elif reason in (
                "effective limit",
                "piece budget",
                "piece metrics",
                "unexpected pressure",
                "missing pressure",
                "read insufficient matrix overlap",
                "Core restarted",
                "read timed out",
                "observer evidence",
                "counter regression",
            ):
                row["reason"] = reason.replace(" ", "_").lower()
        cap.emit("failed", **row)
        return 1
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    if hasattr(signal, "SIGHUP"):
        signal.signal(signal.SIGHUP, signal.default_int_handler)
    sys.exit(main())
