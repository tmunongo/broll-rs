FROM golang:1.27.4-bookworm AS builder

WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o broll-rs .

FROM ghcr.io/denoland/deno:bin-2.9.7@sha256:bc5aa4466e21b6d3021226a85ba2e1911f7c386254d97b9d797903ab74edace2 AS javascript
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg curl ca-certificates python3 \
    && rm -rf /var/lib/apt/lists/*

# The checksum is for the platform-independent Unix asset in the pinned release.
ARG YT_DLP_VERSION=2026.11.23
ARG YT_DLP_SHA256=e8665ed64d6b9172773e812f891fb707a0cb1ee8d9ef4fc1acb00cabee4c5256
RUN curl --fail --silent --show-error --location \
    "https://github.com/yt-dlp/yt-dlp/releases/download/${YT_DLP_VERSION}/yt-dlp" \
    -o /usr/local/bin/yt-dlp \
    && echo "${YT_DLP_SHA256}  /usr/local/bin/yt-dlp" | sha256sum --check \
    && chmod 0755 /usr/local/bin/yt-dlp

COPY --from=javascript /deno /usr/local/bin/deno
COPY --from=builder /build/broll-rs /usr/local/bin/broll-rs

RUN groupadd --gid 10001 broll && useradd --uid 10001 --gid 10001 --create-home broll \
    && mkdir -p /app/data /app/downloads \
    && chown -R broll:broll /app/data /app/downloads

WORKDIR /app
USER broll
VOLUME ["/app/data", "/app/downloads"]
EXPOSE 8000
ENV DATABASE_URL=sqlite:///app/data/library.db \
    DOWNLOADS_DIR=/app/downloads \
    BIND_HOST=0.0.0.0
CMD ["broll-rs"]
