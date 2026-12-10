# Conduit Gateway Container Image
# Multi-stage build for minimal production image

# =============================================================================
# Build Stage
# =============================================================================
# The release line go.mod names (the image sets GOTOOLCHAIN=local, so an
# older one refuses to build). The tag follows 1.27.x patch releases; bump
# it together with the go directive.
#
# The builder always runs on the build machine's own architecture
# (BUILDPLATFORM) and cross-compiles for the target (GOARCH below, no cgo).
# Without --platform a multi-platform build runs the Go compiler for arm64
# under QEMU emulation, which took the full image past 35 minutes.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS builder

# Install build dependencies
RUN apk add --no-cache git make ca-certificates tzdata

WORKDIR /build

# Copy go.mod and go.sum first for better layer caching
COPY go.mod go.sum ./

# Copy the local vecgo dependency (required by go.mod replace directive)
COPY vecgo/ ./vecgo/

# Download dependencies
RUN go mod download

# Copy source code
COPY . .

# Build arguments for version information
ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG GIT_TAG=
ARG BUILD_DATE=unknown
ARG BUILD_TAGS=

# Build the binary with production flags
# BUILD_TAGS: optional comma-separated build tags (e.g., "with_datadog,with_k8s,with_mqtt")
# TARGETARCH: injected by Docker BuildKit for multi-platform builds
ARG TARGETARCH
RUN if [ -n "${BUILD_TAGS}" ]; then \
      TAGS_FLAG="-tags ${BUILD_TAGS}"; \
    fi && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build \
        -buildvcs=false \
        ${TAGS_FLAG} \
        -ldflags="-s -w \
            -X 'conduit/internal/version.Version=${VERSION}' \
            -X 'conduit/internal/version.GitCommit=${GIT_COMMIT}' \
            -X 'conduit/internal/version.GitTag=${GIT_TAG}' \
            -X 'conduit/internal/version.BuildDate=${BUILD_DATE}'" \
        -o conduit \
        ./cmd/gateway

# =============================================================================
# Runtime base (shared by the core and toolbox images)
# =============================================================================
# Pinned to a release line so a rebuild does not pick up a new Alpine by
# surprise; bump it deliberately.
FROM docker.io/library/alpine:3.22 AS runtime

# ca-certificates: outbound TLS (AI providers, Telegram, Home Assistant).
# tzdata: TZ=Area/City works (quiet hours, cron schedules, log times).
# tini: PID 1. It forwards SIGTERM/SIGINT/SIGHUP to the gateway, which
# drains, and reaps orphaned grandchildren of the Bash tool and skills
# (a backgrounded command, an ssh ControlMaster), which the gateway does not
# wait for and which would otherwise pile up as zombies.
RUN apk add --no-cache ca-certificates tzdata tini

# Create non-root user for security
RUN addgroup -g 1000 conduit && \
    adduser -u 1000 -G conduit -s /bin/sh -D conduit

# Writable state lives on two volumes owned by the runtime user (conduit-utxe):
#   /data       data_dir: gateway.db (+ search/brain DBs), auth/token_secret,
#               auth.json (OAuth), MCP token, ssh keys, tls/, .env,
#               config/ (approved-config snapshot and hash), conduit.pid
#   /workspace  agent workspace and tool sandbox root
# Named volumes inherit this ownership on first use; bind mounts must be
# writable by uid 1000 (see DEPLOYMENT.md, "Container").
# Everything else may be read-only (docker run --read-only, Kubernetes
# readOnlyRootFilesystem) given a writable /tmp; $HOME is only written by
# the agent's own commands (ssh known_hosts, git config).
RUN mkdir -p /data /workspace /etc/conduit && \
    chown conduit:conduit /data /workspace && \
    chmod 0700 /data

# Binary (root-owned, not writable by the runtime user)
COPY --from=builder /build/conduit /usr/local/bin/conduit

# Container default config: port 18789, DB under /data, workspace /workspace,
# secrets via ${ENV} expansion. Read-only; override by mounting a file over
# /etc/conduit/config.json. Meant for a first run: an image upgrade that
# changes it needs `conduit config accept` (the approved snapshot is on
# /data), so long-lived deployments mount their own config.
COPY configs/container/conduit.json /etc/conduit/config.json

# data_dir for the token secret, MCP token, .env and pidfile. Relative paths
# in a custom config resolve under /data, which is writable.
# CONDUIT_CONFIG is the --config default, so CLI commands run with
# `docker exec` / `kubectl exec` use the same config as the server.
# TINI_SUBREAPER keeps zombie reaping working when another init (docker
# run --init) is PID 1 and tini is not.
ENV CONDUIT_DATA_DIR=/data \
    CONDUIT_CONFIG=/etc/conduit/config.json \
    TINI_SUBREAPER=1 \
    TMPDIR=/tmp
WORKDIR /data

# Switch to non-root user
USER conduit:conduit

# Ports (all unprivileged):
#   18789  HTTP + WebSocket API, /health (matches configs/container/conduit.json)
#   18790  optional HTTPS listener (config "tls"; docs/rich-client.md)
#   2222   optional SSH/TUI server (config "ssh")
# The MCP server (claude-code provider, default 18791) binds 127.0.0.1 only
# and is not reachable from outside the container. EXPOSE is documentation; publish only what the config enables.
EXPOSE 18789
EXPOSE 18790 2222

# Volume mount points
VOLUME ["/data", "/workspace"]

# Health check (port must match "port" in the config)
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:18789/health || exit 1

STOPSIGNAL SIGTERM
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/conduit"]
CMD ["server", "--config", "/etc/conduit/config.json", "--verbose"]

# =============================================================================
# Toolbox image (target "toolbox")
# =============================================================================
# The core image has only busybox. The agent's Bash tool runs `sh -c`, which
# busybox covers, but skills run `bash`/`python3` scripts, the Context tool
# runs `git`, and SRE work wants ssh, curl, jq and friends. Build with
#   --target toolbox
# CI publishes it as :toolbox (all optional build tags). Not included:
# ffmpeg/edge-tts (TTS), node and the claude CLI (claude-code provider),
# gws/gog (Google Workspace): extend this stage for those.
FROM runtime AS toolbox
USER root
RUN apk add --no-cache \
        bash coreutils findutils grep sed gawk diffutils file less procps-ng \
        git openssh-client rsync curl jq \
        python3 py3-yaml py3-requests \
        sqlite bind-tools netcat-openbsd \
        tar gzip xz zstd unzip
USER conduit:conduit

# =============================================================================
# Core image (default target: the last stage)
# =============================================================================
FROM runtime AS core
