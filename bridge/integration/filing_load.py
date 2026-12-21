"""Inspect a held download or exercise the isolated Bridge's filing limits."""

import http.client
import json
import sys
import urllib.parse
from pathlib import Path

client = http.client.HTTPConnection("127.0.0.1", 8080, timeout=5)
headers = {"Content-Type": "application/x-www-form-urlencoded"}


def post(path, **fields):
    client.request("POST", "/api/v2/" + path, urllib.parse.urlencode(fields), headers)
    response = client.getresponse()
    body = response.read()
    if response.status != 200:
        raise RuntimeError("unexpected fixture response")
    return response, body


password = Path("/run/secrets/cloud-bridge-password").read_text().strip()
response, _ = post("auth/login", password=password)
headers["Cookie"] = response.getheader("Set-Cookie").split(";")[0]
if sys.argv[1] == "held":
    _, body = post("torrents/info")
    rows = json.loads(body)
    if len(rows) != 1 or rows[0]["hash"] != sys.argv[2]:
        raise RuntimeError("expected one held torrent")
    job = rows[0]
    expected_size = int(sys.argv[3])
    _, files = post("torrents/files", hash=job["hash"])
    if (
        job["state"] != "checkingDL"
        or job["progress"] != 0
        or expected_size <= 0
        or job["size"] != expected_size
        or job["total_size"] != expected_size
        or job["completion_on"] >= 0
        or job["content_path"] != ""
        or job["save_path"] != ""
        or json.loads(files) != []
    ):
        raise RuntimeError("incorrect state, size or import paths while held")
    sys.exit(0)

hashes = [f"{i:040x}" for i in range(1, 9)]
if sys.argv[1] == "add":
    urls = "\n".join("magnet:?xt=urn:btih:" + h for h in hashes)
    _, body = post("torrents/add", category="radarr-cloud", urls=urls)
    if body != b"Ok.":
        raise RuntimeError("could not fill torrent jobs")
else:
    post("torrents/delete", hashes="|".join(hashes))
_, body = post("torrents/info")
rows = json.loads(body)
expected = set(hashes) if sys.argv[1] == "add" else set()
if {row["hash"] for row in rows} != expected or any(
    row["state"] != "metaDL" for row in rows
):
    raise RuntimeError("unexpected torrent jobs")
