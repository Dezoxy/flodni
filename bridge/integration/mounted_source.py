"""Serve only the disposable indexer, generated video articles and metainfo."""

import functools
import socketserver
import ssl
import threading
from http.server import ThreadingHTTPServer
from pathlib import Path


def manifest(news, path):
    final = path.stat().st_size - (news.ARTICLE_COUNT - 1) * news.ARTICLE_SIZE
    return (
        news.nzb("original")
        .replace(b"Synthetic.original.2020.mkv", path.name.encode())
        .replace(
            f'bytes="{news.ARTICLE_SIZE}" number="{news.ARTICLE_COUNT}"'.encode(),
            f'bytes="{final}" number="{news.ARTICLE_COUNT}"'.encode(),
        )
    )


def install_news(news, path):
    """Reuse the TLS fixture and its encoder, including a short final part."""
    size = path.stat().st_size
    stride = news.ARTICLE_SIZE
    news.ARTICLE_COUNT = (size + stride - 1) // stride
    encode = news.yenc

    def read(case, number):
        with path.open("rb") as stream:
            stream.seek((number - 1) * stride)
            return stream.read(stride)

    @functools.lru_cache(maxsize=256)
    def article(case, number):
        _, _, body = encode(case, number).split(b"\r\n", 2)
        if number == news.ARTICLE_COUNT:
            final = size - (number - 1) * stride
            body = body.replace(
                f"\r\n=yend size={stride} ".encode(),
                f"\r\n=yend size={final} ".encode(),
            )
        return (
            f"=ybegin part={number} total={news.ARTICLE_COUNT} line=128 "
            f"size={size} name={path.name}\r\n"
            f"=ypart begin={(number - 1) * stride + 1} end={min(size, number * stride)}\r\n"
        ).encode() + body

    news.article_data = read
    news.yenc = article


def serve():
    import fixtures as news
    import upstream

    (path,) = Path("/input").glob("*.mkv")
    install_news(news, path)
    upstream.nzb = lambda release: manifest(news, path)
    upstream.torrent = lambda release: Path("/fixtures/private.torrent").read_bytes()

    class Indexer(upstream.Upstream):
        def do_GET(self):
            if self.path.startswith(("/nzb/api", "/torrent/api", "/download/")):
                return super().do_GET()
            self.send(404)

        def do_POST(self):
            self.send(404)

    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(news.SECRETS / "news.crt", news.SECRETS / "news.key")
    with (
        socketserver.ThreadingTCPServer(("0.0.0.0", 5630), news.News) as articles,
        ThreadingHTTPServer(("0.0.0.0", 9080), Indexer) as indexer,
    ):
        articles.socket = tls.wrap_socket(
            articles.socket, server_side=True, do_handshake_on_connect=False
        )
        threading.Thread(target=articles.serve_forever, daemon=True).start()
        indexer.serve_forever()


if __name__ == "__main__":
    serve()
