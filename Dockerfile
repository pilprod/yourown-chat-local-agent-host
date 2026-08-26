# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26.6
ARG NODE_VERSION=22
ARG GO_IMAGE_DIGEST=sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36
ARG NODE_IMAGE_DIGEST=sha256:83f487e0a63425e5b4d146fb5e5be574bcbe1b7b843d3ebafdd95eaf7767a7e5

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm@${GO_IMAGE_DIGEST} AS host-build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

COPY cmd ./cmd
COPY internal ./internal

RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build \
      -trimpath \
      -buildvcs=false \
      -ldflags="-s -w" \
      -o /out/local-agent-host \
      ./cmd/local-agent-host

# Keep a target-architecture Go toolchain in the runtime so an agent can test
# Go workspaces instead of only editing them. Project-specific images can add
# further toolchains without changing the host binary.
FROM --platform=$TARGETPLATFORM golang:${GO_VERSION}-bookworm@${GO_IMAGE_DIGEST} AS go-toolchain

# npm selects platform-specific native packages, so this stage intentionally
# runs on TARGETPLATFORM. Native amd64/arm64 CI runners are preferred; QEMU is
# a compatible fallback for multi-platform builds.
FROM --platform=$TARGETPLATFORM node:${NODE_VERSION}-bookworm-slim@${NODE_IMAGE_DIGEST} AS cli-build

WORKDIR /opt/agent-tools

COPY container/package.json container/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --omit=dev --no-audit --no-fund \
    && ./node_modules/.bin/codex --version \
    && ./node_modules/.bin/claude --version

FROM node:${NODE_VERSION}-bookworm-slim@${NODE_IMAGE_DIGEST} AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
      bash \
      build-essential \
      ca-certificates \
      curl \
      git \
      jq \
      openssh-client \
      python3 \
      ripgrep \
      tini \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o node -g node -m 0700 \
      /home/node/.codex \
      /home/node/.claude \
      /home/node/.cache \
      /var/lib/local-agent-host \
    && install -d -o node -g node -m 0750 /workspace

COPY --from=host-build /out/local-agent-host /usr/local/bin/local-agent-host
COPY --from=go-toolchain /usr/local/go /usr/local/go
COPY --from=cli-build /opt/agent-tools /opt/agent-tools
COPY --chmod=0755 container/entrypoint.sh /usr/local/bin/container-entrypoint

ENV PATH="/usr/local/go/bin:/opt/agent-tools/node_modules/.bin:${PATH}" \
    HOME="/home/node" \
    XDG_CACHE_HOME="/home/node/.cache" \
    CODEX_HOME="/home/node/.codex" \
    CLAUDE_CONFIG_DIR="/home/node/.claude" \
    CODEX_BIN="/opt/agent-tools/node_modules/.bin/codex" \
    CLAUDE_BIN="/opt/agent-tools/node_modules/.bin/claude" \
    DISABLE_AUTOUPDATER="1" \
    AGENT_HOST_WORKSPACE="/workspace" \
    AGENT_HOST_STATE_FILE="/var/lib/local-agent-host/sessions.json"

USER node
WORKDIR /workspace

EXPOSE 8787

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD curl --fail --silent --show-error http://127.0.0.1:8787/healthz || exit 1

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/container-entrypoint"]
CMD ["/usr/local/bin/local-agent-host"]
