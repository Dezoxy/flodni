"""Measure mixed FUSE playback and concurrent Bridge imports on one isolated stack."""

import argparse
import hashlib
import json
import math
import re
import secrets
import signal
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

if __package__:
    from . import capacity as cap
else:
    import capacity as cap

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
from bridge.e2e import fixtures, run

require = run.require
PROFILES = {"smoke": 0, "1h": 3600, "24h": 86400}
LIMITS_MIB = {"flodni": 2048, "bridge": 256, "fixtures": 256, "seeder": 1024}
BUDGET_MIB = 8
TORRENT = "/library/Torrent.mkv"
USENET = "/library/Usenet.mkv"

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
    for fd in /proc/[0-9]*/fd/*; do
        case "$(readlink "$fd" || :)" in /mnt/flodni-virtual/*) exit 1 ;; esac
    done
fi
awk '{print "ticks", $22}' "$proc/stat"
awk '/^VmRSS:/ {print "rss_kib", $2}' "$proc/status"
ls "$proc/fd" | wc -l | awk '{print "fds", $1}'
"""


def read_report(payload, size, block, expected, imports, scan):
    lines = payload.splitlines()
    require(len(lines) == math.ceil(size / block) + 1 and lines.pop() == expected + "  -", "bytes")
    reads = [tuple(map(float, line.split())) for line in lines]
    previous = 0
    durations = []
    for before, after in reads:
        require(previous < before < after and math.isfinite(after), "read clock")
        durations.append((after - before) * 1000)
        previous = after

    def progress(start, end):
        require(reads[0][1] < start < end < reads[-1][0], "viewer overlap")
        during = sum(start < before < after < end for before, after in reads)
        require(during > 0, "viewer progress")
        return during

    first = durations.pop(0)
    durations.sort()
    return {
        "bytes": size, "first_ms": first, "reads_during_imports": progress(*imports),
        "reads_during_scan": progress(*scan),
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
    result = {key: value - before[key] for key, value in after.items()}
    require(after.keys() == before.keys() and min(result.values()) >= 0, "counter reset")
    seconds = result["confirmed_seconds"]
    require(seconds > 0, "missing confirmation")
    result["failed_starts_per_confirmed_hour"] = result["failed_starts"] * 3600 / seconds
    result["stalls_per_confirmed_hour"] = result["confirmed_stalls"] * 3600 / seconds
    return result


class MixedStack(run.Stack):
    certificate_days = 2  # Allow a full day plus setup and the final cycle.

    def __init__(self, args, work):
        super().__init__(args, work)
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
        target, _ = self.import_torrent(TORRENT)
        self.movie_name = Path(target.decode().strip()).name
        self.import_nzb(USENET, "original")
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
        return float(self.execute("flodni", "bash", "-ec", 'echo "$EPOCHREALTIME"'))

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
            imports = (begin, max(torrent.result()[1], nzb.result()))
            scan_window = scan.result()
            self.stage_name = "pressure"
            active = self.control("GET /metrics/prometheus")
            require(cap.gauge(active, "flodni_piece_cache_budget_bytes") == BUDGET_MIB << 20
                    and cap.gauge(active, "flodni_piece_cache_pressure") == 1, "pressure")
            self.stage_name = "import verification"
            self.compare_torrent(movie)
            self.compare_nzb(news, "upgrade")
            self.assert_canary_silent()
            self.stage_name = "viewer verification"
            results = {role: read_report(f.result(), *self.readers[role][1:], imports, scan_window)
                       for role, f in viewers.items()}
            self.webhook("stop")
        return {"viewers": results, "imports": 2, "scans": 1, "piece_pressure": 1}

    def idle(self):
        info = run.docker(
            "inspect", "--format", "{{.Id}} {{.State.Running}} {{.State.StartedAt}} "
            "{{.RestartCount}} {{.State.OOMKilled}}", *(self.name(role) for role in LIMITS_MIB)
        ).decode().splitlines()
        require(len(set(info)) == len(info) == len(LIMITS_MIB) and all(
            re.fullmatch(r"[a-f0-9]{64} true [0-9T:.Z-]+ 0 false", line) for line in info
        ), "services")
        sample = {}
        for role, limit in LIMITS_MIB.items():
            proc = self.execute(role, "sh", "-ec", PROCESS, "_", role).decode()
            if role == "flodni":
                core = proc
            ticks = cap.gauge(proc, "ticks")
            require(ticks > 0 and cap.gauge(proc, "limit") == limit << 20, "process")
            info.append(ticks)
            for key in ("rss_kib", "fds", "current"):
                value = cap.gauge(proc, key)
                require(value > 0, "process metrics")
                sample[role + "_" + key] = value
            require(cap.gauge(proc, "oom") == cap.gauge(proc, "oom_kill") == 0, "OOM")
        text = self.control("GET /metrics/prometheus")
        sample.update(cap.memory(text + "\n" + core, holders=True))
        sample["heap_inuse_bytes"] = cap.gauge(text, "go_memstats_heap_inuse_bytes")
        sample["goroutines"] = cap.gauge(text, "go_goroutines")
        for key in ("sessions_open", "playing_pumps", "fuse_oldest_in_flight_read_seconds"):
            require(cap.gauge(text, "flodni_" + key) == 0, "reader leak")
        stats = cap.matrix_stats(text)
        for key in ("demand_in_flight", "data_slot_waiters", "wake_lifecycle_waiters"):
            require(stats[key] == 0, "fetch leak")
        for holder in ("demand", "pump", "prefetch", "readahead_copy", "warmup_write"):
            require(sample[holder + "_bytes"] == 0, "buffer leak")
        return info, sample, counters(text)


def run_cycles(stack, profile):
    stack.stage_name = "baseline"
    identity, _, initial = stack.idle()
    before = initial
    started, wall = time.monotonic(), time.time()
    cycle = elapsed = wall_elapsed = 0
    while cycle < 2 or min(elapsed, wall_elapsed) < PROFILES[profile]:
        cycle += 1
        result = stack.workload(cycle)
        stack.stage_name = "idle"
        closed = time.monotonic()
        time.sleep(130)
        idle_seconds = time.monotonic() - closed
        require(130 <= idle_seconds <= 145, "idle interval")
        current, idle, after = stack.idle()
        require(current == identity, "restart")
        stack.stage_name = "timing"
        now, timestamp = time.monotonic() - started, time.time()
        require(130 <= now - elapsed <= 300 and abs(timestamp - wall - now) <= 10, "timing")
        elapsed, wall_elapsed = now, timestamp - wall
        if cycle == 1:
            baseline = idle
        change = {key: value - baseline[key] for key, value in idle.items()}
        stack.stage_name = "playback counters"
        measured = delta(before, after)
        cap.emit("cycle", profile="mixed-day-" + profile, cycle=cycle, timestamp=timestamp,
                 elapsed_seconds=elapsed, idle_seconds=idle_seconds, idle=idle, idle_change=change,
                 counters=measured, **result)
        require(measured["starts"] == measured["served"] == 1 and measured["failed_starts"] == 0,
                "playback outcome")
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
            finally:
                stage = "cleanup"
                cap.cleanup(stack.label)
                stage = stack.stage_name
    except (Exception, KeyboardInterrupt):  # noqa: BLE001 - never echo Docker errors or credentials
        cap.emit("failure", profile=profile, stage=stage)
        return 1
    cap.emit("complete", profile=profile, **summary)
    return 0


if __name__ == "__main__":
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, signal.default_int_handler)
    sys.exit(main())
