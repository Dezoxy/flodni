FROM golang:1.27-bookworm AS build

# The Dockerfile-specific ignore file restricts this read-only build mount.
# Let go build fetch only the probe's dependencies.
RUN --mount=type=bind,target=/src \
    cd /src && CGO_ENABLED=1 go build -mod=readonly -trimpath -o /out/usenetprobe ./tests/usenetprobe

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libstdc++6 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/usenetprobe /usr/local/bin/usenetprobe
COPY internal/nntppool/LICENSE /usr/share/doc/flodni/nntppool-LICENSE
# Supply the provider JSON line and NZB on stdin. Run with a tmpfs at /tmp.
USER 65534:65534
WORKDIR /tmp
ENTRYPOINT ["/usr/local/bin/usenetprobe"]
