"""Measure one synthetic mixed-cut profile, including evidence on failed reads."""

import re
import signal
import sys

if __package__:
    from . import capacity as cap
else:
    import capacity as cap


CASE = "mixed-cut"
MTIME_SLACK_MS = 5
REDIAL_DELAY_MS = 3000  # internal/gostorm/torr/redial.go
MARKERS = ("viewer.cut", "viewer.confirmed", "viewer.seek", "source.held",
           "viewer.release", "source.resumed", "viewer.received", "source.served")
COUNTERS = {
    "fuse_read_timeouts": "flodni_fuse_read_timeouts_total",
    "peer_redials": "flodni_engine_peer_redials_total",
    "webhooks_matched": 'flodni_playback_webhooks_received_total{matched="true"}',
    "webhooks_unmatched": 'flodni_playback_webhooks_received_total{matched="false"}',
}

# Check contents inside the container. Only fixed keys and numeric values
# leave it. The shared volume supplies marker mtimes on one wall clock.
MARKERS_SCRIPT = r"""
for marker in viewer.cut viewer.confirmed viewer.seek source.held viewer.release \
              source.resumed viewer.received source.served; do
    file=/e2e/$marker
    if [[ -e "$file" || -L "$file" ]]; then
        [[ -f "$file" && ! -L "$file" ]]
        expected=1
        if [[ "$marker" == viewer.cut ]]; then expected="$1 $2"; fi
        printf '%s' "$expected" | cmp -s - "$file"
        date -r "$file" "+$marker %s%3N"
    fi
done
"""
SNAPSHOT = MARKERS_SCRIPT + r"""
exec 3<>/dev/tcp/127.0.0.1/9080
printf 'GET /metrics/prometheus HTTP/1.0\r\nHost: localhost\r\n\r\n' >&3
grep -E '^flodni_(fuse_read_timeouts_total|engine_peer_redials_total|playback_webhooks_received_total)(\{| )' <&3
"""


def arguments(args):
    if len(args) not in (8, 10) or any(not ref or ref.startswith("-") for ref in args[:2]):
        return None
    options = dict(zip(args[2::2], args[3::2]))
    if (len(options) * 2 != len(args) - 2
            or options.keys() - {"--hold-ms", "--playback", "--redial", "--repeats"}
            or options.get("--hold-ms") not in ("2000", "4000")
            or options.get("--playback") not in ("confirmed", "unconfirmed")
            or options.get("--redial") not in ("on", "off")
            or options.get("--repeats", "1") not in ("1", "3")):
        return None
    return {"requested_hold_ms": int(options["--hold-ms"]), "playback": options["--playback"],
            "redial": options["--redial"], "repeats": int(options.get("--repeats", "1"))}


def snapshot(core, hold, playback):
    raw = cap.docker("snapshot", "exec", core, "bash", "-ec", SNAPSHOT, "--", str(hold), playback, timeout=10)
    values = cap.unique_fields([line.partition(" ")[::2] for line in raw.splitlines()])
    cap.require(not values.keys() - set(MARKERS) - set(COUNTERS.values()), "unknown sample")
    counters = {}
    for key, name in COUNTERS.items():
        value = values.get(name, "")
        cap.require(re.fullmatch(r"0|[1-9][0-9]{0,18}", value) and int(value) < 1 << 63, "counter")
        counters[key] = int(value)
    stamps = {}
    for name in MARKERS:
        if name in values:
            cap.require(re.fullmatch(r"[1-9][0-9]{12}", values[name]), "marker time")
            stamps[name] = int(values[name])
    return counters, stamps


def read_outcome(exc):
    reason = str(exc)
    if re.fullmatch(r"read viewer [A-D]: read (?:[1-9][0-9]?|1[0-8][0-9]|19[0-2]): "
                    r"(?:read error|short read|wrong bytes|unexpected read status)", reason):
        return reason
    if re.fullmatch(r"read viewer [A-C]: insufficient reads during outage", reason):
        return reason
    if reason in {"missing peer redial", "unexpected peer redial", "read timed out",
                  "read viewer D: seek completed before release", "read viewer D: seek did not span source hold",
                  "read viewer D: unexpected resume before release", "read source hold too short",
                  "read capacity reader timeout", "read viewer D: source resume timeout",
                  "read viewer D: source hold timeout", "served exited 1", "container exited"}:
        return reason
    return "batch_failed"


def evidence(row, before, after, stamps):
    row["delta"] = {key: after[key] - before[key] for key in before}
    row["markers"] = {name: name in stamps for name in MARKERS}
    if "viewer.seek" in stamps and "source.resumed" in stamps:
        row["seek_to_resume_ms"] = stamps["source.resumed"] - stamps["viewer.seek"]
    if "source.held" in stamps:
        for name, field in (("viewer.release", "held_to_release_ms"), ("source.resumed", "held_to_resume_ms")):
            if name in stamps:
                row[field] = stamps[name] - stamps["source.held"]


def short_hold_overrun(row):
    # The peer drops between viewer.seek and source.held. Include the
    # whole withdrawal, but exclude any read latency after restoration.
    spans = ("hold_ms", "held_to_resume_ms", "seek_to_resume_ms")
    return row["requested_hold_ms"] == 2000 and any(row.get(key, 0) >= REDIAL_DELAY_MS for key in spans)


def verify(row, stamps, result):
    confirmed = row["playback"] == "confirmed"
    delta = row["delta"]
    cap.require(delta["fuse_read_timeouts"] == 0, "FUSE timeout")
    cap.require(delta["webhooks_matched"] == int(confirmed) and delta["webhooks_unmatched"] == 0,
                "playback counters")
    cap.require(delta["peer_redials"] >= result["core"]["peer_redials"]
                and (delta["peer_redials"] > 0) == (row["redial"] == "on"), "peer redials")
    cap.require(all(seen == (name != "viewer.confirmed" or confirmed)
                    for name, seen in row["markers"].items()), "marker set")
    # Restoration can serve data while the seeder publishes source.resumed.
    # Both receipt and resume must precede the seeder's final proof.
    seek = stamps["viewer.seek"]
    held, released = stamps["source.held"], stamps["viewer.release"]
    served = stamps["source.served"]
    cap.require(stamps["viewer.cut"] <= seek <= held <= released
                and (not confirmed or stamps["viewer.confirmed"] <= stamps["viewer.cut"])
                and released <= stamps["source.resumed"] <= served
                and released <= stamps["viewer.received"] <= served, "marker order")
    # Only the enclosing marker spans get slack for coarse filesystem
    # timestamps and millisecond truncation. The monotonic minimum is exact.
    cap.require(row["hold_ms"] >= row["requested_hold_ms"]
                and row["hold_ms"] <= released - held + MTIME_SLACK_MS
                and row["seek_ms"] <= stamps["viewer.received"] - held + MTIME_SLACK_MS, "reader timing")
    cap.require(not short_hold_overrun(row), "short hold overrun")


def measure(core, source, env, row):
    hold, playback = row["requested_hold_ms"], row["playback"]
    row["stage"] = "before"
    before, initial = snapshot(core, hold, playback)
    cap.require(not initial and not any(before.values()), "stale evidence")
    env += ("-e", f"CAPACITY_CUT_HOLD_MS={hold}", "-e", "CAPACITY_CUT_PLAYBACK=" + playback)
    row["stage"] = "read"
    try:
        # read_batch validates the full Go report, all four verified streams,
        # the concurrent scan, delivery proof and the redial policy.
        result = cap.read_batch(core, source, env, CASE, None, redial=row["redial"] == "on")
        viewers = result["viewers"]
        row.update(hold_ms=result["hold_ms"], seek_ms=viewers[3]["seek_ms"],
                   bytes={v["id"]: v["bytes"] for v in viewers},
                   during_hold={v["id"]: v["during_hold"] for v in viewers[:3]},
                   stalls={v["id"]: v["stalls"] for v in viewers[:3]})
    except cap.Failure as exc:
        row["outcome"] = read_outcome(exc)
        raise
    finally:
        row["stage"] = "after"
        after, stamps = snapshot(core, hold, playback)
        evidence(row, before, after, stamps)
        row["stage"] = "read"
    row["stage"] = "proof"
    verify(row, stamps, result)


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if args == ["--help"]:
        print("usage: reconnect.py CORE SEEDER --hold-ms 2000|4000 --playback confirmed|unconfirmed "
              "--redial on|off [--repeats 1|3]")
        return 0
    options = arguments(args)
    if not options:
        cap.emit("failed", stage="arguments")
        return 2
    repeats = options.pop("repeats")
    row = dict(options, stage="images")
    try:
        core, seeder = cap.local_image_ids(args[:2], 2)
        for repeat in range(1, repeats + 1):
            row = dict(options, repeat=repeat, stage="stack")
            with cap.stack(core, seeder, CASE, redial=options["redial"] == "on") as resources:
                measure(*resources, row)
            del row["stage"]
            cap.emit("case", outcome="verified", **row)
        cap.emit("summary", repeats=repeats, **options)
    except (cap.Failure, OSError, ValueError, RecursionError, OverflowError, KeyboardInterrupt) as exc:
        if isinstance(exc, cap.CleanupFailure):
            row["stage"] = "cleanup"
        if short_hold_overrun(row):
            if "outcome" in row:
                row["read_outcome"] = row["outcome"]
            row.update(outcome="inconclusive", reason="short_hold_overrun")
        row.setdefault("outcome", "incomplete")
        cap.emit("failed", **row)
        return 1
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    if hasattr(signal, "SIGHUP"):
        signal.signal(signal.SIGHUP, signal.default_int_handler)
    sys.exit(main())
