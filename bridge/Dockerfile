ARG PYTHON_IMAGE=python:3.15.3-slim-bookworm@sha256:703fe652e2a2e47adbeaad9e7513221004a80f013c7c2e01a5ddccf2854c43cc

# Create mount points on the builder platform. The final image uses the
# target platform's Python and needs no emulation to build.
FROM --platform=$BUILDPLATFORM ${PYTHON_IMAGE} AS layout
RUN install -d -o 65534 -g 65534 -m 0700 /layout/state /layout/media/cloud-downloads

FROM ${PYTHON_IMAGE}
# Debian supplies the full GPL 3 text at /usr/share/common-licenses/GPL-3.
LABEL org.opencontainers.image.title="Flodni Bridge" \
      org.opencontainers.image.source="https://github.com/dezoxy/flodni" \
      org.opencontainers.image.licenses="GPL-3.0-only"

WORKDIR /app
COPY --from=layout /layout/ /
COPY --chmod=0444 flodni_bridge.py status.html VERSION ./
COPY --chmod=0555 cloud-import /usr/local/bin/cloud-import

USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["python3", "-B", "/app/flodni_bridge.py"]
