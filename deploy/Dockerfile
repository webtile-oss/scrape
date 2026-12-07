# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27
ARG DEBIAN_IMAGE=debian:bookworm-slim
# Pin a specific Debian chromium package version at build time via:
#   --build-arg CHROMIUM_VERSION=<version>
ARG CHROMIUM_VERSION=

FROM golang:${GO_VERSION}-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/webtile-oss/scrape/internal/version.Version=${VERSION} -X github.com/webtile-oss/scrape/internal/version.Commit=${COMMIT} -X github.com/webtile-oss/scrape/internal/version.Date=${DATE}" \
    -o /out/webtile-scrape ./cmd/webtile-scrape

FROM ${DEBIAN_IMAGE}

ARG CHROMIUM_VERSION

RUN apt-get update && \
    CHROMIUM_PKG="chromium${CHROMIUM_VERSION:+=${CHROMIUM_VERSION}}" && \
    apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      poppler-utils \
      "${CHROMIUM_PKG}" && \
    rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/webtile-scrape /usr/local/bin/webtile-scrape

RUN groupadd --system --gid 10001 webtile && \
    useradd --system --uid 10001 --gid webtile --create-home --home-dir /home/webtile webtile && \
    mkdir -p /home/webtile/.cache/webtile/scrape /home/webtile/.config/webtile/scrape && \
    chown -R webtile:webtile /home/webtile

USER webtile
WORKDIR /home/webtile

ENV HOME=/home/webtile \
    WEBTILE_SCRAPE_BROWSER_BIN=/usr/bin/chromium

EXPOSE 4242

# Binding 0.0.0.0:4242 requires WEBTILE_SCRAPE_AUTH_TOKEN (or --auth-token); otherwise webtile-scrape serve exits with code 2
# (docs/SECURITY_AND_EGRESS.md section 3). GET /health/liveness does not require Bearer auth.
#
# Security posture (docs/SECURITY_AND_EGRESS.md section 4):
# - Recommended container run flags: --read-only --cap-drop=ALL --tmpfs /tmp:rw,noexec,nosuid,size=64m
#   --tmpfs /run:rw,noexec,nosuid,size=16m --shm-size=256m -e WEBTILE_SCRAPE_AUTH_TOKEN=...
# - Chromium keeps its OS sandbox enabled by default. Under --cap-drop=ALL without unprivileged user namespaces
#   or a Chromium seccomp profile, pass -e WEBTILE_SCRAPE_BROWSER_NO_SANDBOX=true (or --browser-no-sandbox).
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["curl", "-fsS", "http://127.0.0.1:4242/health/liveness"]

ENTRYPOINT ["/usr/local/bin/webtile-scrape"]
CMD ["serve", "--listen", "0.0.0.0:4242"]
