"""Fill or release the isolated Bridge's torrent slots with synthetic magnets."""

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
