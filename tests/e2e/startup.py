"""Compare verified synthetic FUSE reads on two local Core images."""

import json
import math
import re
import signal
import statistics
import sys
import tempfile
import uuid
from pathlib import Path

if __package__:
    from . import capacity as cap
    from . import startup_cache
else:
    import capacity as cap
    import startup_cache


CONFIG = dict(cap.CONFIG, pump_on_open=False, read_ahead_budget_mb=2048, warm_on_add=False)
CASE = "mixed-baseline"
MOVIE_FIELDS = ("movie_first_ms", "movie_reopen_ms", "resume_ms", "seek_ms")
HEADER_FIELDS = ("first_ms", "reopen_ms")

# The seeder publishes source.served after checking the reader's receipt
# and upload stats. Allow the same two seconds as capacity.read_batch.
SERVED = r"""
for ((i=0; i<20; i++)); do
    if [[ -f /e2e/source.served ]]; then break; fi
    sleep 0.1
done
for marker in source.held source.resumed viewer.received source.served; do
    file=/e2e/$marker
    [[ -f "$file" && ! -L "$file" && $(wc -c <"$file") -eq 1 && $(cat "$file") == 1 ]]
done
"""

# Only release A from seeder/replacement.go. The second release requires
# a separate signal which this test never sends.
TV_READ = r"""
export LC_ALL=C
for marker in /e2e/a.path /e2e/a.hash /e2e/a.sha256; do
    [[ -f "$marker" && ! -L "$marker" ]]
done
hash=$(cat /e2e/a.hash)
want=$(cat /e2e/a.sha256)
[[ $hash =~ ^[0-9a-f]{40}$ && $want =~ ^[0-9a-f]{64}$ ]]
relative="tv/Flodni_E2E (2026)/Season.01/Flodni_E2E_S01E01_${hash:0:8}.mkv"
printf '%s' "$relative" | cmp -s - /e2e/a.path
path="/mnt/flodni-virtual/$relative"
[[ $(realpath -e "$path") == "$path" && -f "$path" && $(stat -c %s "$path") == 31461601 ]]
work=$(mktemp -d)
cd "$work"
first_header=$(mktemp /dev/shm/first.XXXXXXXX)
second_header=$(mktemp /dev/shm/second.XXXXXXXX)
first=$EPOCHREALTIME
dd if="$path" of="$first_header" bs=131072 count=1 iflag=fullblock status=none
between=$EPOCHREALTIME
dd if="$path" of="$second_header" bs=131072 count=1 iflag=fullblock status=none
last=$EPOCHREALTIME
for t in "$first" "$between" "$last"; do
    [[ "$t" =~ ^[0-9]+[.][0-9]{6}$ ]]
done
[[ $(stat -c %s "$first_header") == 131072 && $(stat -c %s "$second_header") == 131072 ]]
dd if="$path" of=episode bs=1048576 status=none
[[ $(stat -c %s episode) == 31461601 ]]
printf '%s  episode\n' "$want" | sha256sum --check --status
cmp -s -n 131072 "$first_header" episode
cmp -s -n 131072 "$second_header" episode
echo "$((10#${between/./} - 10#${first/./})) $((10#${last/./} - 10#${between/./}))"
"""


def images(refs):
    # Resolve each tag once. Every subsequent create gets the local content ID.
    ids = []
    architectures = set()
    for ref in refs:
        info = cap.docker("image", "image", "inspect", "--format", "{{.Id}} {{.Os}} {{.Architecture}}", ref)
        match = re.fullmatch(r"(sha256:[0-9a-f]{64}) linux ([a-z0-9_]+)", info)
        cap.require(match, "Linux image")
        ids.append(match[1])
        architectures.add(match[2])
    cap.require(len(set(ids)) == 3 and len(architectures) == 1, "image comparison")
    return ids


def movie(core_image, seeder_image):
    # The runner is serial. Scope the alternate stack settings to this case.
    original = cap.CONFIG
    try:
        cap.CONFIG = CONFIG
        with cap.stack(core_image, seeder_image, CASE) as (core, source, env):
            # Keep the verified Go workload without read_batch's later memory
            # and demand counters, which older Core images do not expose.
            raw = cap.docker("read", "exec", *env, core, "timeout", "-k", "5", "120",
                             "/tmp/capacity", "-mode", "capacity-read", "-out", "/e2e", timeout=135)
            cap.docker("served", "exec", core, "bash", "-ec", SERVED, timeout=6)
            cap.alive(core, source)
            report = cap.validate(json.loads(raw, object_pairs_hook=cap.unique_fields), CASE)
            return {
                "movie_first_ms": report["cold_ms"], "movie_reopen_ms": report["reopen_ms"],
                "resume_ms": report["viewers"][1]["first_ms"], "seek_ms": report["viewers"][3]["seek_ms"],
            }
    finally:
        cap.CONFIG = original


def tv(core_image, seeder_image):
    name = "flodni-startup-" + uuid.uuid4().hex
    label = "flodni.startup=" + name
    core, source = name + "-core", name + "-source"
    try:
        cap.docker("network", "network", "create", "--internal", "--label", label, name)
        shared = cap.docker("volume", "volume", "create", "--label", label)
        cap.require(re.fullmatch("[a-f0-9]{64}", shared), "test volume")
        common = ("create", "--pull=never", "--label", label, "--network", name,
                  "-v", shared + ":/e2e")
        cap.docker("core create", *common, "--name", core, "--network-alias", "flodni", "--no-healthcheck",
                   "--cpus=3", "--memory=3g", "--device", "/dev/fuse", "--cap-add", "SYS_ADMIN",
                   "--security-opt", "apparmor:unconfined", "-v", "/state", core_image)
        cap.docker("source create", *common, "--name", source, "--network-alias", "seeder",
                   "--cpus=2", "--memory=2g", seeder_image, "-mode", "replacement", "-out", "/e2e")
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / "config.json"
            config.write_text(json.dumps(CONFIG), encoding="utf-8")
            cap.docker("config", "cp", str(config), core + ":/config.json")
        cap.docker("start core", "start", core)
        cap.docker("start source", "start", source)
        cap.docker("tv ready", "exec", core, "timeout", "-k", "5", "180", "bash", "-ec",
                   "until [[ -s /e2e/a.path ]]; do sleep 0.1; done", timeout=190)
        cap.alive(core, source)
        raw = cap.docker("tv read", "exec", core, "timeout", "-k", "5", "145", "bash", "-euc",
                         TV_READ, timeout=155)
        cap.alive(core, source)
        cap.require(re.fullmatch(r"[1-9][0-9]{0,8} [1-9][0-9]{0,8}", raw), "TV timings")
        first, reopen = map(int, raw.split())
        cap.require(first + reopen <= 145_000_000, "TV duration")
        return {"first_ms": first / 1000, "reopen_ms": reopen / 1000}
    finally:
        cap.cleanup(label)


def measurements(sample, fields, prefix):
    cap.require(isinstance(sample, dict) and sample.keys() == set(fields), "timing fields")
    for value in sample.values():
        cap.require(type(value) in (float, int) and math.isfinite(value) and value > 0, "timing")
    return {prefix + key: sample[key] for key in fields}


def stats(values):
    ordered = sorted(values)
    return {"median": statistics.median(ordered), "p95": ordered[math.ceil(0.95 * len(ordered)) - 1]}


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if args == ["--help"]:
        print("usage: startup.py BASE CANDIDATE SEEDER [--pairs 1|10]")
        return 0
    if ((len(args) != 3 and not (len(args) == 5 and args[3] == "--pairs" and args[4] in ("1", "10")))
            or any(not ref or ref.startswith("-") for ref in args[:3])):
        cap.emit("failed", stage="arguments")
        return 2
    pairs = int(args[4]) if len(args) == 5 else 10
    stage = "images"
    try:
        base, candidate, seeder = images(args[:3])
        cores = {"base": base, "candidate": candidate}
        rows = []
        for pair in range(1, pairs + 1):
            order = ("base", "candidate") if pair % 2 else ("candidate", "base")
            row = {}
            for side in order:
                core = cores[side]
                stage = "movie"
                sample = measurements(movie(core, seeder), MOVIE_FIELDS, "")
                stage = "tv"
                sample.update(measurements(tv(core, seeder), HEADER_FIELDS, "tv_"))
                stage = "cache"
                sample.update(measurements(startup_cache.measure(core, seeder), HEADER_FIELDS, "cache_"))
                row[side] = sample
            row["delta"] = {key: row["candidate"][key] - value for key, value in row["base"].items()}
            cap.emit("pair", pair=pair, first=order[0], **row)
            rows.append(row)
        stage = "summary"
        metrics = {
            key: {side: stats(row[side][key] for row in rows) for side in ("base", "candidate", "delta")}
            for key in rows[0]["base"]
        }
        cap.emit("summary", pairs=pairs, metrics=metrics)
    except cap.CleanupFailure:
        cap.emit("failed", stage="cleanup")
        return 1
    except (cap.Failure, OSError, ValueError, RecursionError, OverflowError, KeyboardInterrupt):
        cap.emit("failed", stage=stage)
        return 1
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    if hasattr(signal, "SIGHUP"):
        signal.signal(signal.SIGHUP, signal.default_int_handler)
    sys.exit(main())
