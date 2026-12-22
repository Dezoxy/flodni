"""Measure two buffered header opens after a clean offline Core restart."""

import re

if __package__:
    from . import repair
else:
    import repair


HEADER = 128 << 10
# The wall clock includes dd startup, open/read/close and tmpfs output.
# Docker, health checks and the exact reference comparison are outside it.
# bash -e makes any failed read, size check or comparison fail the sample.
READ = (
    repair.FIXTURE_PATH
    + r"""
export LC_ALL=C
[[ -f /e2e/original && ! -L /e2e/original && $(stat -c %s /e2e/original) == 4194304 ]]
out=$(mktemp /dev/shm/header.XXXXXXXX)
start=$EPOCHREALTIME
dd if="$path" of="$out" bs=131072 count=1 iflag=fullblock status=none
end=$EPOCHREALTIME
[[ "$start" =~ ^[0-9]+[.][0-9]{6}$ && "$end" =~ ^[0-9]+[.][0-9]{6}$ ]]
[[ $(stat -c %s "$out") == 131072 ]]
cmp -s -n 131072 "$out" /e2e/original
printf '%s\n' "$(( 10#${end/./} - 10#${start/./} ))"
"""
)


def _measure_headers(core):
    times = {}
    previous = 0
    for key in ("first_ms", "reopen_ms"):
        raw = repair.cap.docker(
            "offline read",
            "exec",
            core,
            "timeout",
            "-k",
            "5",
            "60",
            "bash",
            "-ec",
            READ,
            timeout=75,
        )
        repair.cap.require(
            re.fullmatch(r"[1-9][0-9]{0,7}", raw) and int(raw) <= 60_000_000,
            "invalid buffered header timing",
        )
        body = repair.metrics(core)
        total = repair.sample(body, 'flodni_read_bytes_total{source="warmup_head"}')
        repair.check_reads(body, total)
        # Readahead may exceed the request. Linux may retain pages for the reopen.
        repair.cap.require(
            total >= max(HEADER, previous), "missing SSD header evidence"
        )
        previous = total
        times[key] = int(raw) / 1000
    return times


def _measure_checked_headers(core):
    repair.cap.docker(
        "proof",
        "exec",
        core,
        "bash",
        "-ec",
        r"""
[[ -f /e2e/hash && ! -L /e2e/hash ]]
hash=$(cat /e2e/hash)
[[ "$hash" =~ ^[a-f0-9]{40}$ ]]
proof=/cache/index/$hash-1.warmup.checks
[[ -f "$proof" && ! -L "$proof" && $(stat -c %s "$proof") == 224 ]]
""",
    )
    return _measure_headers(core)


def measure(core_image, seeder_image, *, verify=False):
    """Return first_ms and reopen_ms only after both checks and fixture cleanup."""
    return repair.run(
        core_image,
        seeder_image,
        repair_only=True,
        measure_clean=_measure_checked_headers if verify else _measure_headers,
        verify_clean=verify,
    )
