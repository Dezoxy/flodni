"""Synthetic TLS NNTP and narrowly scoped HTTP inputs for the Docker test."""

import base64
import contextlib
import http.client
import json
import random
import socket
import socketserver
import ssl
import sys
import threading
import urllib.parse
import uuid
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

SECRETS = Path("/fixtures-secrets")
TORRENT = Path("/tmp/fixture.torrent")
HASH = Path("/tmp/fixture.hash")
CANARY = Path("/tmp/fixture-canary")
ARTICLE_SIZE = 256 * 1024
ARTICLE_COUNT = 5
CASES = {"original", "upgrade", "gap", "missing", "corrupt", "corrupt-middle"}


def credential(name):
    directory = SECRETS if name == "news-password" else Path("/run/secrets")
    return (directory / name).read_text().strip()


def article_data(case, number):
    data = random.Random(f"{case}-{number}").randbytes(ARTICLE_SIZE - 4)
    prefix = b"\x1a\x45\xdf\xa3" if number == 1 else b"\xff\x00=."
    return prefix + data


def nzb(case):
    numbers = range(1, ARTICLE_COUNT + 1)
    segments = "".join(
        f'<segment bytes="{ARTICLE_SIZE}" number="{number}">'
        f"{case}-{number}@fixture.invalid</segment>"
        for number in numbers
        if case != "gap" or number != 3
    )
    return (
        '<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">'
        f"<file subject='\"Synthetic.{case}.2020.mkv\" yEnc (1/{ARTICLE_COUNT})'>"
        f"<groups><group>alt.binaries.fixture</group></groups><segments>{segments}"
        "</segments></file></nzb>"
    ).encode()


def yenc(case, number):
    data = article_data(case, number)
    crc = zlib.crc32(data)
    if (case, number) in {("corrupt", 1), ("corrupt-middle", 3)}:
        crc ^= 1
    body = []
    for offset in range(0, len(data), 62):
        line = bytearray()
        for value in data[offset : offset + 62]:
            value = (value + 42) & 255
            if value in (0, 9, 10, 13, 32, 46, 61):
                line.append(61)
                value = (value + 64) & 255
            line.append(value)
        body.append(line)
    header = (
        f"=ybegin part={number} total={ARTICLE_COUNT} line=128 "
        f"size={ARTICLE_COUNT * ARTICLE_SIZE} name=Synthetic.{case}.2020.mkv\r\n"
        f"=ypart begin={(number - 1) * ARTICLE_SIZE + 1} end={number * ARTICLE_SIZE}\r\n"
    ).encode()
    return (
        header
        + b"\r\n".join(body)
        + (
            f"\r\n=yend size={ARTICLE_SIZE} part={number} pcrc32={crc:08x}\r\n.\r\n"
        ).encode()
    )


class News(socketserver.StreamRequestHandler):
    def handle(self):
        self.connection.settimeout(30)
        self.wfile.write(b"200 fixture ready\r\n")
        if self.rfile.readline(512).strip().decode() != "AUTHINFO USER synthetic":
            return
        self.wfile.write(b"381 password required\r\n")
        if (
            self.rfile.readline(512).strip().decode()
            != f"AUTHINFO PASS {credential('news-password')}"
        ):
            return
        self.wfile.write(b"281 authenticated\r\n")
        for raw in iter(lambda: self.rfile.readline(512), b""):
            verb, _, identifier = raw.strip().decode().partition(" ")
            case, _, part = identifier.removeprefix("<").partition("@")
            case, _, number = case.rpartition("-")
            if verb == "QUIT":
                self.wfile.write(b"205 closing\r\n")
                return
            if (
                verb not in {"BODY", "STAT"}
                or case not in CASES
                or part != "fixture.invalid>"
                or number not in {str(n) for n in range(1, ARTICLE_COUNT + 1)}
            ):
                self.wfile.write(b"500 unsupported fixture command\r\n")
                continue
            number = int(number)
            if (case, number) == ("missing", 3):
                self.wfile.write(b"430 missing: synthetic-private-marker\r\n")
            elif verb == "STAT":
                self.wfile.write(f"223 0 {identifier}\r\n".encode())
            else:
                self.wfile.write(
                    f"222 0 {identifier}\r\n".encode() + yenc(case, number)
                )


class TrackerCanary(socketserver.BaseRequestHandler):
    def handle(self):
        packet, listener = self.request
        with CANARY.open("ab") as events:
            events.write(b"1\n")
        if packet == b"fixture canary control":
            listener.sendto(b"seen", self.client_address)


class History(BaseHTTPRequestHandler):
    """Handoff for the existing seeder and the bridge's Radarr history read."""

    def reply(self, body, status=200):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        path = urllib.parse.urlsplit(self.path)
        if path.path in {"/echo", "/api/live"}:
            return self.reply({})
        if self.headers.get("X-Api-Key") != credential("radarr-key"):
            return self.reply({}, 403)
        if path.path == "/api/v3/history":
            query = urllib.parse.parse_qs(path.query)
            found = HASH.exists() and query.get("downloadId") == [
                HASH.read_text().upper()
            ]
            return self.reply({"records": [{"movieId": 1}] if found else []})
        if path.path == "/api/v3/movie/1":
            return self.reply({"title": "Flodni E2E", "year": 2026})
        return self.reply({}, 404)

    def do_POST(self):
        if self.path != "/api/library/add" or HASH.exists():
            return self.reply({}, 404)
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        TORRENT.write_bytes(base64.b64decode(body["torrent_file"], validate=True))
        HASH.write_text(body["hash"])
        # The seeder only uses this marker to publish its expected file digest.
        return self.reply({"files": [{"fuse_path": "fixture-captured"}]})

    def log_message(self, *_):
        pass


def serve():
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.minimum_version = ssl.TLSVersion.TLSv1_2
    tls.load_cert_chain(SECRETS / "news.crt", SECRETS / "news.key")
    with (
        ThreadingHTTPServer(("0.0.0.0", 9080), History) as history,
        ThreadingHTTPServer(("0.0.0.0", 8090), History) as echo,
        socketserver.ThreadingTCPServer(("0.0.0.0", 5630), News) as news,
        socketserver.UDPServer(("0.0.0.0", 6970), TrackerCanary) as canary,
    ):
        news.socket = tls.wrap_socket(
            news.socket, server_side=True, do_handshake_on_connect=False
        )
        for server in (echo, news, canary):
            threading.Thread(target=server.serve_forever, daemon=True).start()
        history.serve_forever()


def call():
    """HTTP client run inside the internal network, without published ports."""
    args = json.load(sys.stdin)
    query = args.get("query", {})
    headers = args.get("headers", {})
    body = None
    address = "bridge:8080"
    if args["path"] == "/api":
        query["apikey"] = credential("cloud-bridge-usenet-key")
    if args.get("login"):
        args["form"] = {
            "username": "fixture",
            "password": credential("cloud-bridge-password"),
        }
    if args["path"] == "/api/library/readiness":
        address = "flodni:9080"
        headers = {
            "Authorization": "Bearer " + credential("flodni-token"),
            "Content-Type": "application/json",
        }
        body = json.dumps(args["target"]).encode()
    elif "upload" in args:
        case = args["upload"]
        if case == "torrent":
            field, name, data = "torrents", "fixture.torrent", TORRENT.read_bytes()
        else:
            field, name, data = "name", f"Synthetic.{case}.2020.nzb", nzb(case)
        boundary = uuid.uuid4().hex
        headers["Content-Type"] = f"multipart/form-data; boundary={boundary}"
        body = (
            (
                f'--{boundary}\r\nContent-Disposition: form-data; name="{field}"; '
                f'filename="{name}"\r\nContent-Type: application/octet-stream\r\n\r\n'
            ).encode()
            + data
            + f"\r\n--{boundary}--\r\n".encode()
        )
    elif "form" in args:
        headers["Content-Type"] = "application/x-www-form-urlencoded"
        body = urllib.parse.urlencode(args["form"]).encode()
    with contextlib.closing(http.client.HTTPConnection(address, timeout=10)) as client:
        path = args["path"] + ("?" + urllib.parse.urlencode(query) if query else "")
        client.request(args.get("method", "GET"), path, body=body, headers=headers)
        response = client.getresponse()
        print(
            json.dumps(
                {
                    "status": response.status,
                    "body": response.read().decode(),
                    "cookie": response.getheader("Set-Cookie", "").partition(";")[0],
                }
            )
        )


if __name__ == "__main__":
    command, *args = sys.argv[1:]
    if command == "serve":
        serve()
    elif command == "call":
        call()
    elif command == "check-canary":
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sender:
            sender.settimeout(3)
            sender.sendto(b"fixture canary control", ("fixtures", 6970))
            if sender.recv(32) != b"seen":
                sys.exit("Fixture tracker canary did not answer its positive control")
    elif command == "chunk":
        case, number = args
        sys.stdout.buffer.write(article_data(case, int(number)))
    else:
        sys.exit("Unknown fixture command")
