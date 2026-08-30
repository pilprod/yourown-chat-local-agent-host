# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26.6
ARG GO_IMAGE_DIGEST=sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36
ARG DEBIAN_RELEASE=trixie
ARG DEBIAN_IMAGE_DIGEST=sha256:d7e12182ce18b85b93007c1dedf31f2d29e01ccf3182cc4017c709b6259bc132

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm@${GO_IMAGE_DIGEST} AS host-build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src

ENV GOFLAGS=-mod=readonly \
    GOWORK=off \
    GOPROXY=https://proxy.golang.org \
    GOSUMDB=sum.golang.org \
    GOPRIVATE="" \
    GONOPROXY="" \
    GONOSUMDB=""

COPY go.mod go.sum ./
COPY scripts/verify-public-substrate-pin.sh scripts/verify_public_substrate_pin.go ./scripts/
RUN --mount=type=cache,target=/go/pkg/mod \
    ./scripts/verify-public-substrate-pin.sh --resolve-public \
    && go mod download \
    && go mod verify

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

# Fetch the platform-specific native CLI archives directly. Their SHA-512
# digests are pinned in source control, so Node.js/npm is not part of any image
# stage. Native amd64/arm64 CI runners are preferred; QEMU is a compatible
# fallback for multi-platform builds.
FROM --platform=$TARGETPLATFORM debian:${DEBIAN_RELEASE}-slim@${DEBIAN_IMAGE_DIGEST} AS cli-fetch

ARG TARGETARCH

COPY container/native-clis.lock /tmp/native-clis.lock

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl tar \
    && rm -rf /var/lib/apt/lists/* \
    && . /tmp/native-clis.lock \
    && case "${TARGETARCH}" in \
      amd64) \
        codex_url="${CODEX_LINUX_AMD64_URL}"; \
        codex_sha512="${CODEX_LINUX_AMD64_SHA512}"; \
        codex_target=x86_64-unknown-linux-musl; \
        claude_url="${CLAUDE_LINUX_AMD64_URL}"; \
        claude_sha512="${CLAUDE_LINUX_AMD64_SHA512}" \
        ;; \
      arm64) \
        codex_url="${CODEX_LINUX_ARM64_URL}"; \
        codex_sha512="${CODEX_LINUX_ARM64_SHA512}"; \
        codex_target=aarch64-unknown-linux-musl; \
        claude_url="${CLAUDE_LINUX_ARM64_URL}"; \
        claude_sha512="${CLAUDE_LINUX_ARM64_SHA512}" \
        ;; \
      *) echo "unsupported target architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl --proto '=https' --tlsv1.2 --fail --location --silent --show-error --retry 3 \
      --output /tmp/codex.tgz "${codex_url}" \
    && curl --proto '=https' --tlsv1.2 --fail --location --silent --show-error --retry 3 \
      --output /tmp/claude.tgz "${claude_url}" \
    && printf '%s  %s\n' "${codex_sha512}" /tmp/codex.tgz | sha512sum --check --strict \
    && printf '%s  %s\n' "${claude_sha512}" /tmp/claude.tgz | sha512sum --check --strict \
    && install -d \
      /tmp/codex-package \
      /tmp/claude-package \
      /out/codex \
      /out/bin \
      /out/licenses/claude-code \
    && tar --extract --gzip --file /tmp/codex.tgz --directory /tmp/codex-package \
      --strip-components=1 --no-same-owner \
    && tar --extract --gzip --file /tmp/claude.tgz --directory /tmp/claude-package \
      --strip-components=1 --no-same-owner \
    && cp -a "/tmp/codex-package/vendor/${codex_target}/." /out/codex/ \
    && install -m 0755 /tmp/claude-package/claude /out/bin/claude \
    && install -m 0644 /tmp/claude-package/LICENSE.md /out/licenses/claude-code/LICENSE.md \
    && test "$(/out/codex/bin/codex --version)" = "codex-cli ${CODEX_VERSION}" \
    && test "$(/out/bin/claude --version)" = "${CLAUDE_VERSION} (Claude Code)"

FROM debian:${DEBIAN_RELEASE}-slim@${DEBIAN_IMAGE_DIGEST} AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
      bash \
      build-essential \
      ca-certificates \
      curl \
      git \
      jq \
      libgcc-s1 \
      libtinfo6 \
      openssh-client \
      python3 \
      ripgrep \
      tini \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 agent \
    && useradd --uid 1000 --gid agent --create-home --home-dir /home/agent --shell /bin/bash agent \
    && install -d -o agent -g agent -m 0700 \
      /home/agent/.codex \
      /home/agent/.claude \
      /home/agent/.cache \
      /var/lib/local-agent-host \
    && install -d -o agent -g agent -m 0750 /workspace \
    && install -d /usr/share/licenses/agent-tools/codex \
    && install -m 0644 \
      /usr/share/common-licenses/Apache-2.0 \
      /usr/share/licenses/agent-tools/codex/LICENSE

COPY --from=host-build /out/local-agent-host /usr/local/bin/local-agent-host
COPY --from=go-toolchain /usr/local/go /usr/local/go
COPY --from=cli-fetch /out/codex /opt/codex
COPY --from=cli-fetch /out/bin/claude /usr/local/bin/claude
COPY --from=cli-fetch /out/licenses /usr/share/licenses/agent-tools
COPY container/licenses/CODEX-NOTICE /usr/share/licenses/agent-tools/codex/NOTICE
COPY --chmod=0755 container/entrypoint.sh /usr/local/bin/container-entrypoint

ENV PATH="/usr/local/go/bin:/opt/codex/bin:/opt/codex/codex-path:${PATH}" \
    HOME="/home/agent" \
    XDG_CACHE_HOME="/home/agent/.cache" \
    CODEX_HOME="/home/agent/.codex" \
    CLAUDE_CONFIG_DIR="/home/agent/.claude" \
    CODEX_BIN="/opt/codex/bin/codex" \
    CLAUDE_BIN="/usr/local/bin/claude" \
    DISABLE_AUTOUPDATER="1" \
    AGENT_HOST_WORKSPACE="/workspace" \
    AGENT_HOST_STATE_FILE="/var/lib/local-agent-host/sessions.json"

RUN /usr/local/go/bin/go version \
    && /opt/codex/bin/codex --version \
    && /opt/codex/codex-path/rg --version \
    && /opt/codex/codex-resources/zsh/bin/zsh --version \
    && /opt/codex/codex-resources/bwrap --version \
    && /usr/local/bin/claude --version \
    && ! command -v node

USER agent
WORKDIR /workspace

EXPOSE 8787

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD curl --fail --silent --show-error http://127.0.0.1:8787/healthz || exit 1

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/container-entrypoint"]
CMD ["/usr/local/bin/local-agent-host"]
