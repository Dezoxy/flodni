FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS source
WORKDIR /src
COPY . .

FROM source AS build
ARG TARGETARCH
RUN --network=none CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH \
    go build -trimpath -buildvcs=false -o /out/flodni-dashboard .

FROM scratch
LABEL org.opencontainers.image.title="Flodni Dashboard" \
      org.opencontainers.image.source="https://github.com/dezoxy/flodni" \
      org.opencontainers.image.licenses="GPL-3.0-only"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /usr/share/common-licenses/GPL-3 /usr/share/common-licenses/GPL-3
COPY --from=build /usr/local/go/LICENSE /usr/local/go/LICENSE
COPY --from=build /out/flodni-dashboard /flodni-dashboard
USER 65534:65534
EXPOSE 8091
ENTRYPOINT ["/flodni-dashboard"]
