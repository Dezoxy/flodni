"""Measure mixed FUSE playback and concurrent Bridge imports on one isolated stack."""

import argparse
import hashlib
import json
import math
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from pathlib import Path

if __package__:
    from . import capacity as cap
else:
    import capacity as cap

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
from bridge.e2e import fixtures, run

require = run.require
PROFILES = {"smoke": 0, "1h": 3600, "6h": 21600, "12h": 43200, "24h": 86400}
LIMITS_MIB = {"flodni": 2048, "bridge": 256, "fixtures": 256, "seeder": 1024}
BUDGET_MIB = 8
TORRENT = "/library/Torrent.mkv"
USENET = "/library/Usenet.mkv"

# Only these locally defined labels and bounded numbers may cross the failure
# reporting boundary. Never derive labels from exception text or command output.
STAGES = {
    "images", "temporary directory", "setup", "configuration", "startup", "seed", "initial imports",
    "baseline", "playback", "concurrent imports and scan", "pressure", "import verification",
    "viewer verification", "idle", "timing", "playback counters", "canary", "cleanup", "temporary cleanup",
}
BORROWED = ("demand", "pump", "prefetch", "readahead_copy", "warmup_write")
REASONS = {
    "service_sample_unavailable", "service_stopped", "service_restarted", "service_oom",
    "container_identity", "process_identity", "process_sample_unavailable", "memory_limit",
    "cgroup_oom", "cgroup_oom_kill", "media_descriptors", "core_sample_unavailable",
    "sessions_open", "playing_pumps", "read_in_flight", "demand_in_flight",
    "data_slot_waiters", "wake_lifecycle_waiters", "counter_sample_unavailable",
    "idle_interval", "cycle_interval", "clock_divergence", "counter_reset", "missing_confirmation",
    "playback_outcome", "torrent_import", "usenet_import", "scan", "pressure_sample_unavailable",
    "piece_budget", "piece_pressure", "torrent_verification", "usenet_verification", "canary",
    "viewer_read", "viewer_bytes", "viewer_clock", "viewer_progress_imports", "viewer_progress_scan",
    "viewer_overlap_imports", "viewer_overlap_scan", "play_webhook", "stop_webhook", "workload_clock",
    *("borrowed_" + holder + "_bytes" for holder in BORROWED),
}


class CheckFailure(RuntimeError):
    def __init__(self, reason, observed=None, role=None):
        super().__init__(reason.replace("_", " "))
        self.reason, self.observed, self.role = reason, observed, role


def check(ok, reason, observed=None):
    if not ok:
        raise CheckFailure(reason, observed)


@contextmanager
def checking(reason, role=None):
    """Classify external failures at their call site, preserving more specific checks."""
    try:
        yield
    except CheckFailure as exc:
        if exc.role is None:
            exc.role = role
        raise
    except (cap.Failure, RuntimeError, subprocess.SubprocessError, OSError, ValueError, LookupError, TypeError):
        raise CheckFailure(reason, role=role) from None


def failure_fields(exc, stage, cycle):
    reason = "interrupted" if isinstance(exc, KeyboardInterrupt) else "operation_failed"
    fields = {"stage": stage if stage in STAGES else "unknown", "reason": reason}
    # At least 130 s per completed cycle with up to 10 s of clock drift.
    if type(cycle) is int and 1 <= cycle <= math.ceil((PROFILES["24h"] + 10) / 130):
        fields["cycle"] = cycle
    if isinstance(exc, CheckFailure) and exc.reason in REASONS:
        fields["reason"] = exc.reason
        if exc.role in (*LIMITS_MIB, "torrent", "usenet"):
            fields["role"] = exc.role
        if type(exc.observed) in (int, float) and abs(exc.observed) < 1 << 53:
            fields["observed"] = exc.observed
    return fields


# Keep a single descriptor open for the entire paced read. Pipe only payload
# bytes to sha256sum. The clock samples and final digest never include paths.
READER = r"""
set -o pipefail
test "$(stat -Lc %s "$1")" = "$2"
exec 3>&1
{
    start=$EPOCHREALTIME
    exec 4<"$1"
    for ((i=0; i<$2; i+=$3)); do
        if ((i)); then sleep 0.16; start=$EPOCHREALTIME; fi
        dd bs="$3" count=1 iflag=fullblock status=none <&4
        printf '%s %s\n' "$start" "$EPOCHREALTIME" >&3
    done
    exec 4<&-
} | sha256sum
"""

CONTROL = r"""
exec 3<>/dev/tcp/127.0.0.1/9080
printf '%s HTTP/1.0\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s' \
    "$1" "$(</fixtures-secrets/observer)" "${#2}" "$2" >&3
read -r status <&3
[[ "$status" == HTTP/*" 200 "* ]]
cat <&3
"""

# The service is PID 1 except for Core, which has tini as its parent.
PROCESS = cap.CGROUP + r"""
proc=/proc/1
if [ "$1" = flodni ]; then
    proc=
    for item in /proc/[0-9]*; do
        # Skip transient flodni healthcheck processes from Docker.
        if [ "$(readlink "$item/exe")" = /usr/local/bin/flodni ] &&
            grep -zqx -- --path "$item/cmdline"; then
            test -z "$proc"
            proc=$item
        fi
    done
    test -n "$proc"
    grep -E '^Vm(HWM|RSS):' "$proc/status"
    # Check every process including readers blocked inside a FUSE request.
    media_fds=0
    for fd in /proc/[0-9]*/fd/*; do
        if link=$(readlink "$fd"); then
            case "$link" in /mnt/flodni-virtual/*) media_fds=$((media_fds+1)) ;; esac
        elif [ -L "$fd" ]; then
            exit 1
        fi
    done
    echo "media_fds $media_fds"
fi
awk '{print "ticks", $22}' "$proc/stat"
awk '/^VmRSS:/ {print "rss_kib", $2}' "$proc/status"
ls "$proc/fd" | wc -l | awk '{print "fds", $1}'
"""


def read_report(payload, size, block, expected, imports, scan):
    lines = payload.splitlines()
    check(len(lines) == math.ceil(size / block) + 1 and lines.pop() == expected + "  -", "viewer_bytes")
    with checking("viewer_clock"):
        reads = [tuple(map(float, line.split())) for line in lines]
        check(all(len(row) == 2 for row in reads), "viewer_clock")
    previous = 0
    durations = []
    for before, after in reads:
        check(previous < before < after and math.isfinite(after), "viewer_clock")
        durations.append((after - before) * 1000)
        previous = after

    def progress(window, start, end):
        check(reads[0][1] < start < end < reads[-1][0], "viewer_overlap_" + window)
        during = sum(start < before < after < end for before, after in reads)
        check(during > 0, "viewer_progress_" + window)
        return during

    first = durations.pop(0)
    durations.sort()
    return {
        "bytes": size, "first_ms": first, "reads_during_imports": progress("imports", *imports),
        "reads_during_scan": progress("scan", *scan),
        "p95_ms": durations[math.ceil(0.95 * len(durations)) - 1],
        "p99_ms": durations[math.ceil(0.99 * len(durations)) - 1],
        "longest_ms": max(first, durations[-1]),
        "mbps": 8 * size / (reads[-1][1] - reads[0][0]) / 1e6,
    }


def counters(text):
    def gauge(key):
        return cap.gauge(text, "flodni_" + key)

    stats = cap.matrix_stats(text)
    result = {k: v for k, v in stats.items() if k.endswith(("_waits", "_wait_seconds"))}
    for resource in ("data_slot", "wake_lifecycle"):
        for outcome in ("cancelled", "timeout"):
            result[resource + "_" + outcome] = gauge(
                f'engine_waits_total{{resource="{resource}",result="{outcome}"}}'
            )
    for name in ("served", "interrupted", "short", "failed_start"):
        result["failed_starts" if name == "failed_start" else name] = gauge(
            f'play_outcomes_total{{outcome="{name}"}}'
        )
    for name in ("wake_refused", "unconfirmed_read_refused_reads", "cache_volume_refusals",
                 "usenet_window_cache_refusals", "play_failed_reads", "fuse_read_timeouts"):
        result[name] = gauge(name + "_total")
    result["starts"] = gauge("playback_starts_total")
    result["usenet_stalls"] = sum(
        gauge(f'usenet_fuse_read_stalls_total{{cause="{cause}"}}') for cause in ("seek", "other")
    )
    result["usenet_failures"] = sum(
        gauge(f'usenet_fuse_read_failures_total{{reason="{reason}"}}') for reason in ("eio", "timeout")
    )
    result["confirmed_stalls"] = sum(
        gauge(f'read_stalls_total{{confirmed="true",cause="{cause}",origin="{origin}",role="{role}"}}')
        for cause in ("seek", "playback")
        for origin in ("evicted", "pump_behind", "no_pump", "swarm")
        for role in ("primary", "second")
    )
    seconds = re.findall(r"^flodni_confirmed_playback_seconds_total (\S+)$", text, re.MULTILINE)
    require(len(seconds) == 1 and 0 <= float(seconds[0]) < math.inf, "confirmed seconds")
    result["confirmed_seconds"] = float(seconds[0])
    return result


def delta(before, after):
    check(after.keys() == before.keys(), "counter_sample_unavailable")
    result = {key: value - before[key] for key, value in after.items()}
    check(all(value >= 0 for value in result.values()), "counter_reset")
    seconds = result["confirmed_seconds"]
    check(seconds > 0, "missing_confirmation")
    result["failed_starts_per_confirmed_hour"] = result["failed_starts"] * 3600 / seconds
    result["stalls_per_confirmed_hour"] = result["confirmed_stalls"] * 3600 / seconds
    return result


class MixedStack(run.Stack):
    certificate_days = 2  # Allow a full day plus setup and the final cycle.

    def __init__(self, args, work):
        super().__init__(args, work)
        self.cycle = 0
        self.label = "flodni.mixed-day=" + secrets.token_hex(16)
        self.labels = ("--label", self.label)
        self.container_flags = (*self.labels, "--log-driver=none")

    def volume(self, name):
        volume = run.docker("volume", "create", *self.labels).decode().strip()
        require(re.fullmatch("[0-9a-f]{64}", volume), "volume")
        return volume

    def start(self, role, image, flags, *args):
        flags = [*flags, "--memory", f"{LIMITS_MIB[role]}m"]
        if role == "flodni":
            flags.extend(("-e", "FLODNI_LOG_FILE=/dev/null"))
        super().start(role, image, flags, *args)

    def setup(self):
        self.prepare()
        self.stage_name = "configuration"
        provider = self.work / "provider"
        config = provider / "config.json"
        config.write_text(json.dumps({
            **json.loads(config.read_text()), "telemetry": False, "telemetry_url": "",
            "scheduler": {"enabled": False}, "master_concurrency_limit": 1,
            "read_ahead_budget_mb": 64, "piece_cache_budget_mib": BUDGET_MIB,
        }))
        # Keep the Bridge token unchanged. Only the disposable Core sees
        # this second token, used by the local observer over loopback.
        token, entry = run.docker(
            "run", "--pull=never", "--rm", *self.container_flags, "--network", "none",
            "--entrypoint", "flodni", self.args.core, "auth", "new-token",
            "--name", "mixed-observer", "--scopes", "metrics,webhook",
        ).decode().splitlines()
        (provider / "observer").write_text(token)
        (provider / "observer").chmod(0o600)
        tokens = provider / "tokens.json"
        data = json.loads(tokens.read_text())
        data["tokens"].append(json.loads(entry))
        tokens.write_text(json.dumps(data))
        self.stage_name = "startup"
        self.start_core()
        self.start_bridge(self.args.bridge)
        self.install_importer()
        self.execute("fixtures", "python3", "-B", "/fixtures.py", "check-canary")
        self.stage_name = "seed"
        self.info_hash = self.seed_torrent()
        _, size = self.torrent_reference()
        digest = self.execute("seeder", "cat", "/e2e/expected.sha256").decode()
        require(size == (150 << 20) + 12345 and re.fullmatch("[0-9a-f]{64}", digest), "fixture")
        news = b"".join(fixtures.article_data("original", n) for n in range(1, fixtures.ARTICLE_COUNT + 1))
        self.readers = {
            "torrent": (TORRENT, size, 1 << 20, digest),
            "usenet": (USENET, len(news), 8192, hashlib.sha256(news).hexdigest()),
        }
        self.stage_name = "initial imports"
        with checking("torrent_import"):
            target, _ = self.import_torrent(TORRENT)
            self.movie_name = Path(target.decode().strip()).name
        with checking("usenet_import"):
            self.import_nzb(USENET, "original")
        with checking("canary"):
            self.assert_canary_silent()

    def import_torrent(self, dest):
        job = self.submit_torrent(self.info_hash)
        source = self.torrent_source(job, self.info_hash)
        self.assert_missing(dest)
        target = self.import_media(source, dest)
        acknowledged = self.clock()
        self.assert_missing(source)
        self.remove_torrent(job)
        return target, acknowledged

    def import_nzb(self, dest, case):
        job = self.submit_nzb(case, "Completed")
        source = self.nzb_source(job)
        self.assert_missing(dest)
        self.import_media(source, dest)
        acknowledged = self.clock()
        require(self.nzb_source(job) == source, "staging")
        self.remove_nzb(job)
        self.assert_missing(job["storage"])
        require(not self.sab("history", category=run.NZB_CATEGORY)["history"]["slots"], "history")
        return acknowledged

    def control(self, request, body=""):
        return self.execute("flodni", "timeout", "8", "bash", "-ec", CONTROL, "_", request, body,
                            timeout=12).decode()

    def webhook(self, event):
        payload = {"event": "media." + event, "Metadata": {
            "title": "Flodni E2E", "year": 2026, "librarySectionType": "movie",
            "Media": [{"Part": [{"file": "/data/movies/" + self.movie_name}]}],
        }}
        self.control("POST /plex/webhook", json.dumps(payload))

    def clock(self):
        with checking("workload_clock"):
            stamp = float(self.execute("flodni", "bash", "-ec", 'echo "$EPOCHREALTIME"'))
            check(0 < stamp < math.inf, "workload_clock")
            return stamp

    def viewer(self, path, size, block, digest):
        return self.execute("flodni", "timeout", "-k", "2", "100", "bash", "-ec",
                            READER, "_", path, str(size), str(block), timeout=110).decode()

    def scan(self):
        begin = self.clock()
        self.compare_torrent(TORRENT)
        return begin, self.clock()

    def workload(self, cycle):
        self.stage_name = "playback"
        with ThreadPoolExecutor(max_workers=5) as pool:
            viewers = {role: pool.submit(self.viewer, *spec) for role, spec in self.readers.items()}
            time.sleep(2)
            with checking("play_webhook"):
                self.webhook("play")
            self.stage_name = "concurrent imports and scan"
            begin = self.clock()
            movie = f"/library/ImportedTorrent-{cycle}.mkv"
            news = f"/library/ImportedUsenet-{cycle}.mkv"
            torrent = pool.submit(self.import_torrent, movie)
            nzb = pool.submit(self.import_nzb, news, "upgrade")
            scan = pool.submit(self.scan)
            # Each importer records its acknowledgement before client cleanup.
            # Waiting for the scan or cleanup must not extend the import window.
            with checking("torrent_import"):
                movie_ack = torrent.result()[1]
            with checking("usenet_import"):
                imports = (begin, max(movie_ack, nzb.result()))
            with checking("scan"):
                scan_window = scan.result()
            self.stage_name = "pressure"
            with checking("pressure_sample_unavailable"):
                active = self.control("GET /metrics/prometheus")
                budget = cap.gauge(active, "flodni_piece_cache_budget_bytes")
                check(budget == BUDGET_MIB << 20, "piece_budget", budget)
                pressure = cap.gauge(active, "flodni_piece_cache_pressure")
                check(pressure == 1, "piece_pressure", pressure)
            self.stage_name = "import verification"
            with checking("torrent_verification"):
                self.compare_torrent(movie)
            with checking("usenet_verification"):
                self.compare_nzb(news, "upgrade")
            with checking("canary"):
                self.assert_canary_silent()
            self.stage_name = "viewer verification"
            results = {}
            for role, future in viewers.items():
                with checking("viewer_read", role):
                    results[role] = read_report(future.result(), *self.readers[role][1:], imports, scan_window)
            with checking("stop_webhook"):
                self.webhook("stop")
        return {"viewers": results, "imports": 2, "scans": 1, "piece_pressure": 1}

    def idle(self):
        with checking("service_sample_unavailable"):
            info = run.docker(
                "inspect", "--format", "{{.Id}} {{.State.Running}} {{.State.StartedAt}} "
                "{{.RestartCount}} {{.State.OOMKilled}}", *(self.name(role) for role in LIMITS_MIB)
            ).decode().splitlines()
            check(len({line[:64] for line in info}) == len(info) == len(LIMITS_MIB), "service_sample_unavailable")
        for role, line in zip(LIMITS_MIB, info):
            with checking("service_sample_unavailable", role):
                state = re.fullmatch(
                    r"[a-f0-9]{64} (true|false) [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}"
                    r"(?:\.[0-9]{1,9})?Z (0|[1-9][0-9]{0,18}) (true|false)", line
                )
                check(state, "service_sample_unavailable")
                check(state[3] == "false", "service_oom")
                check(state[2] == "0", "service_restarted", int(state[2]))
                check(state[1] == "true", "service_stopped")
        sample = {}
        for role, limit in LIMITS_MIB.items():
            with checking("process_sample_unavailable", role):
                proc = self.execute(role, "sh", "-ec", PROCESS, "_", role).decode()
                if role == "flodni":
                    core = proc
                    descriptors = cap.gauge(proc, "media_fds")
                    check(descriptors == 0, "media_descriptors", descriptors)
                ticks = cap.gauge(proc, "ticks")
                check(ticks > 0, "process_sample_unavailable")
                info.append(ticks)
                actual = cap.gauge(proc, "limit")
                check(actual == limit << 20, "memory_limit", actual)
                for key in ("rss_kib", "fds", "current"):
                    value = cap.gauge(proc, key)
                    check(value > 0, "process_sample_unavailable")
                    sample[role + "_" + key] = value
                for key in ("oom_kill", "oom"):
                    value = cap.gauge(proc, key)
                    check(value == 0, "cgroup_" + key, value)
        with checking("core_sample_unavailable", "flodni"):
            text = self.control("GET /metrics/prometheus")
            sample.update(cap.memory(text + "\n" + core, holders=True))
            sample["heap_inuse_bytes"] = cap.gauge(text, "go_memstats_heap_inuse_bytes")
            sample["goroutines"] = cap.gauge(text, "go_goroutines")
            for key in ("sessions_open", "playing_pumps"):
                value = cap.gauge(text, "flodni_" + key)
                check(value == 0, key, value)
            # Core exports fractional seconds. Never round a tiny positive
            # age down to zero or interpret missing evidence as a leak.
            # Count exact metric names before validating the one allowed
            # sample. A malformed duplicate must not disappear behind a zero.
            name = "flodni_fuse_oldest_in_flight_read_seconds"
            lines = re.findall(r"^[ \t]*" + name + r"(?![A-Za-z0-9_:]).*$", text, re.MULTILINE)
            check(len(lines) == 1, "core_sample_unavailable")
            match = re.fullmatch(name + r" ([0-9]+(?:\.[0-9]+)?(?:e[+-]?[0-9]+)?)", lines[0])
            check(match, "core_sample_unavailable")
            age = float(match[1])
            check(math.isfinite(age) and (age > 0 or re.fullmatch(r"0+(?:\.0+)?", match[1])),
                  "core_sample_unavailable")
            check(age == 0, "read_in_flight", age)
            stats = cap.matrix_stats(text)
            for key in ("demand_in_flight", "data_slot_waiters", "wake_lifecycle_waiters"):
                check(stats[key] == 0, key, stats[key])
            for holder in BORROWED:
                value = sample[holder + "_bytes"]
                check(value == 0, "borrowed_" + holder + "_bytes", value)
        with checking("counter_sample_unavailable", "flodni"):
            return info, sample, counters(text)


def run_cycles(stack, profile):
    stack.stage_name = "baseline"
    identity, _, initial = stack.idle()
    before = initial
    started, wall = time.monotonic(), time.time()
    cycle = elapsed = wall_elapsed = 0
    while cycle < 2 or min(elapsed, wall_elapsed) < PROFILES[profile]:
        cycle += 1
        stack.cycle = cycle
        result = stack.workload(cycle)
        stack.stage_name = "idle"
        closed = time.monotonic()
        time.sleep(130)
        idle_seconds = time.monotonic() - closed
        check(130 <= idle_seconds <= 145, "idle_interval", idle_seconds)
        current, idle, after = stack.idle()
        check(len(current) == len(identity) == 2 * len(LIMITS_MIB), "service_sample_unavailable")
        for i, role in enumerate(LIMITS_MIB):
            if current[i] != identity[i]:
                raise CheckFailure("container_identity", role=role)
            if current[i + len(LIMITS_MIB)] != identity[i + len(LIMITS_MIB)]:
                raise CheckFailure("process_identity", role=role)
        stack.stage_name = "timing"
        now, timestamp = time.monotonic() - started, time.time()
        check(130 <= now - elapsed <= 300, "cycle_interval", now - elapsed)
        drift = timestamp - wall - now
        check(abs(drift) <= 10, "clock_divergence", drift)
        elapsed, wall_elapsed = now, timestamp - wall
        if cycle == 1:
            baseline = idle
        change = {key: value - baseline[key] for key, value in idle.items()}
        stack.stage_name = "playback counters"
        measured = delta(before, after)
        cap.emit("cycle", profile="mixed-day-" + profile, cycle=cycle, timestamp=timestamp,
                 elapsed_seconds=elapsed, idle_seconds=idle_seconds, idle=idle, idle_change=change,
                 counters=measured, **result)
        check(measured["starts"] == measured["served"] == 1 and measured["failed_starts"] == 0,
              "playback_outcome")
        before = after
    return {"cycles": cycle, "elapsed_seconds": elapsed, "wall_seconds": wall_elapsed,
            "totals": delta(initial, after)}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--core", default="flodni:ci")
    parser.add_argument("--seeder", default="flodni-e2e-seeder:ci")
    parser.add_argument("--bridge", default="flodni-bridge:ci")
    parser.add_argument("--profile", required=True, choices=PROFILES)
    args = parser.parse_args(argv)
    args.enforce = False
    profile = "mixed-day-" + args.profile
    stage = "images"
    stack = primary = None
    try:
        args.core, args.seeder, args.bridge = cap.local_image_ids((args.core, args.seeder, args.bridge), 3)
        cap.emit("environment", profile=profile, core=args.core, seeder=args.seeder, bridge=args.bridge,
                 limits_mib=LIMITS_MIB, piece_budget_mib=BUDGET_MIB, data_slots=1)
        stage = "temporary directory"
        with tempfile.TemporaryDirectory(prefix="flodni-mixed-") as temp:
            stack = MixedStack(args, Path(temp))
            try:
                stack.stage_name = "setup"
                stack.setup()
                summary = run_cycles(stack, args.profile)
                stack.stage_name = "canary"
                stack.execute("fixtures", "python3", "-B", "/fixtures.py", "check-canary")
                stack.assert_canary_silent(controls=2)
                stack.stage_name = "temporary cleanup"
            except (Exception, KeyboardInterrupt) as exc:
                primary = exc
                raise
            finally:
                stage = "cleanup"
                cap.cleanup(stack.label)
                stage = stack.stage_name
    except (Exception, KeyboardInterrupt) as exc:  # noqa: BLE001 - never echo command output or credentials
        # Keep the original failed check even if resource cleanup also fails.
        fields = failure_fields(primary if primary is not None else exc,
                                stack.stage_name if primary is not None else stage,
                                getattr(stack, "cycle", 0))
        if (primary is not None and primary is not exc) or stage in ("cleanup", "temporary cleanup"):
            fields["cleanup_failed"] = True
        cap.emit("failure", profile=profile, **fields)
        return 1
    cap.emit("complete", profile=profile, **summary)
    return 0


if __name__ == "__main__":
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, signal.default_int_handler)
    sys.exit(main())
