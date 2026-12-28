"""Test-only Bridge entry point and direct loopback replays inside its container."""

import contextlib
import hashlib
import http.client
import io
import json
import secrets
import sys
import threading
import time
from urllib.parse import urlencode

WINDOW = 10
CASES = ("busy", "hint", "lost")
LIMIT = 32


def instrument(bridge, fault):
    """Keep normal authentication, admission, workers and journal writes."""
    lock = threading.Lock()
    seen = set()
    attempts = bridge.STATE_DIR / "attempts"
    count = 0

    class Fixture(bridge.Bridge):
        def sab(self, method, fields):
            nonlocal count
            # Reject through the normal handler before touching a fault or body.
            # Eligible requests still pass through Bridge's own authentication.
            backend = self.usenet
            if (
                fields.get("mode") != "addfile"
                or not backend
                or not secrets.compare_digest(
                    fields.get("apikey", "").encode(), backend.key.encode()
                )
            ):
                return super().sab(method, fields)
            with lock, contextlib.ExitStack() as held:
                count += 1
                if count > 2 * LIMIT:
                    (bridge.STATE_DIR / "overflow").touch()
                    return self.reply("busy", 503)
                event = {"ns": time.monotonic_ns()}
                stream = self.rfile
                try:
                    category = fields.get("cat")
                    if category not in bridge.USENET_CATEGORIES or method != "POST":
                        raise ValueError
                    manual = self.headers.get("X-Fixture-Replay")
                    if manual is not None and (
                        self.client_address[0] != "127.0.0.1"
                        or manual not in ("1", "2")
                    ):
                        raise ValueError
                    # Drain even the refused request and compare the actual NZB,
                    # independent of the client's multipart boundary and filename.
                    size = int(self.headers["Content-Length"])
                    if not 0 < size <= 65536:
                        raise ValueError
                    self.connection.settimeout(10)
                    body = stream.read(size)
                    _, ((name, data),) = bridge.parse_form(
                        self.headers["Content-Type"], body
                    )
                    if len(body) != size or name != "name" or not data:
                        raise ValueError
                    self.rfile = io.BytesIO(body)
                    event.update(
                        category=category,
                        digest=hashlib.sha256(data).hexdigest(),
                        manual=int(manual or 0),
                    )
                    first = category not in seen
                    seen.add(category)
                    if first and fault != "lost":
                        # Occupy both real upload slots only for this dispatch.
                        for _ in range(2):
                            if not self.usenet.uploads.acquire(blocking=False):
                                raise RuntimeError
                            held.callback(self.usenet.uploads.release)
                    self.attempt = event, fault if first else "accepted"
                    return super().sab(method, fields)
                finally:
                    self.rfile = stream
                    self.attempt = None
                    with attempts.open("a") as out:
                        print(json.dumps(event), file=out)

        def reply(self, body, status=200, content_type="text/plain", headers=()):
            if not getattr(self, "attempt", None):
                return super().reply(body, status, content_type, headers)
            event, result = self.attempt
            if result in ("hint", "busy"):
                if status != 503 or body != "busy" or headers:
                    raise RuntimeError
                if result == "hint":
                    headers = [("Retry-After", "5")]
                uid = None
            else:
                if status != 200 or body["status"] is not True:
                    raise RuntimeError
                (uid,) = body["nzo_ids"]
                row = self.usenet.load_jobs()[uid]
                if (
                    row["digest"] != event["digest"]
                    or row["category"] != event["category"]
                ):
                    raise RuntimeError
            # Only the deliberate loss can count without a completed write.
            if result == "lost":
                self.close_connection = True
            else:
                super().reply(body, status, content_type, headers)
            event.update(result=result, uid=uid)

    return Fixture


def post(client, key, category, data, manual):
    query = urlencode(
        {"mode": "addfile", "cat": category, "apikey": key, "output": "json"}
    )
    body = (
        b'--fixture\r\nContent-Disposition: form-data; name="name"; filename="replay.nzb"\r\n'
        b"Content-Type: application/x-nzb\r\n\r\n" + data + b"\r\n--fixture--\r\n"
    )
    headers = {"Content-Type": "multipart/form-data; boundary=fixture"}
    if manual:
        headers["X-Fixture-Replay"] = str(manual)
    client.request("POST", "/api?" + query, body, headers)


def replay(bridge, category):
    data = sys.stdin.buffer.read(65536)
    start = time.monotonic_ns()
    time.sleep(WINDOW)
    original = None
    for manual in (1, 2):
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", 8080, timeout=10)
        ) as client:
            post(client, bridge.usenet_key(), category, data, manual)
            response = client.getresponse()
            reply = json.loads(response.read(4096))
            (uid,) = reply["nzo_ids"]
            if (
                response.status != 200
                or reply["status"] is not True
                or not uid
                or (manual == 2 and uid != original)
            ):
                raise RuntimeError
            original = uid
    print(start)


if __name__ == "__main__":
    import flodni_bridge as bridge

    if sys.argv[1] in CASES:
        bridge.Bridge = instrument(bridge, sys.argv[1])
        bridge.main([])
    elif sys.argv[1] in bridge.USENET_CATEGORIES:
        replay(bridge, sys.argv[1])
    else:
        sys.exit(1)
