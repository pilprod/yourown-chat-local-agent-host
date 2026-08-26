# YourOwn.Chat Local Agent Host

YourOwn.Chat Local Agent Host exposes authenticated Codex and Claude Code
clients on a user's machine as [Agent2Agent (A2A)](https://a2a-protocol.org/)
agents. It lets a remote orchestrator such as kagent delegate work to local
coding agents without copying the user's OpenAI or Anthropic credentials into
the cluster.

The host maps each A2A `contextId` to a persistent CLI session. Codex and
Claude Code are independent adapters: only clients discovered at startup are
advertised, and at least one supported client must be available.

## Capabilities

- Native A2A v1 Agent Cards and JSON-RPC endpoints for Codex and Claude Code.
- A2A `message/send`, task state, result, and cancellation handling.
- Persistent `contextId -> CLI session` mappings across host restarts.
- Durable idempotency by runtime, A2A `contextId`, and incoming `messageId`.
- Process-group cancellation for active local agent turns.
- Existing ChatGPT/Codex and Claude subscription authentication; no provider
  API keys are accepted or stored.
- Per-request model, reasoning effort, and speed selection through a declared
  A2A extension, with model and effort pinned to the A2A context.
- A multi-stage non-root Docker image with pinned Codex and Claude Code CLIs.
- Stateful agent slots that can be scaled without sharing workspaces, sessions,
  or CLI authentication volumes.
- Loopback-only listener by default and Bearer authentication for remote use.
- Outbound HTTPS registration and long polling through a cluster-owned kagent
  gateway, with no inbound client connection required.
- Legacy A2A v0.3 endpoints for existing integrations.

This project is an execution bridge, not a coordinator. A parent kagent agent
still needs a model or deterministic routing policy to decide when to delegate
to it.

## Requirements

- Go 1.26.6 or newer.
- At least one supported local client:
  - Codex CLI or the Codex binary bundled with ChatGPT for macOS;
  - Claude Code CLI or the Claude Code binary bundled with Claude Desktop for
    macOS.
- An existing workspace directory. Codex also requires the workspace to be a
  Git repository.
- Docker with Compose v2 when using the containerized setup.

## Manage a local slot

`agent-hostctl` is a Go-only management CLI for the two supported execution
modes. `doctor` validates the selected runner and reports its credential-free
state. `run` supervises a native child until it exits or receives `SIGINT` or
`SIGTERM`; Docker Compose starts detached and the command succeeds only after
the service reports a running container.

Build the host and manager without Node.js:

```bash
go build -o "${PWD}/bin/local-agent-host" ./cmd/local-agent-host
go build -o "${PWD}/bin/agent-hostctl" ./cmd/agent-hostctl
```

For a native slot, keep host configuration in canonical `AGENT_HOST_*`
variables and pass credentials only by file path. The manager deliberately
does not accept raw Agent Host tokens or OpenAI/Anthropic credentials and does
not read them from the environment:

```bash
export AGENT_HOST_BEARER_TOKEN_FILE=/absolute/private/path/agent-host-token
export AGENT_HOST_PUBLIC_BASE_URL=http://127.0.0.1:8787
agent_slot_directory=/absolute/private/path/agent-slots/agent-01
mkdir -p "${agent_slot_directory}/codex" "${agent_slot_directory}/claude"
chmod 700 \
  "${agent_slot_directory}" \
  "${agent_slot_directory}/codex" \
  "${agent_slot_directory}/claude"

"${PWD}/bin/agent-hostctl" doctor \
  --mode native \
  --instance-id agent-01 \
  --workspace /absolute/path/to/dedicated/agent-01-worktree \
  --slot-directory "${agent_slot_directory}" \
  --native-executable "${PWD}/bin/local-agent-host"

"${PWD}/bin/agent-hostctl" run \
  --mode native \
  --instance-id agent-01 \
  --workspace /absolute/path/to/dedicated/agent-01-worktree \
  --slot-directory "${agent_slot_directory}" \
  --native-executable "${PWD}/bin/local-agent-host"
```

The slot-directory basename must equal `--instance-id`. Its derived
`sessions.json`, `codex/`, and `claude/` paths isolate host state and local
client authentication from every other native slot. Authenticate the installed
clients against those dedicated homes before starting the slot:

```bash
CODEX_HOME="${agent_slot_directory}/codex" codex login --device-auth
CLAUDE_CONFIG_DIR="${agent_slot_directory}/claude" claude auth login
```

For a Docker slot, the existing owner-only environment file remains the
Compose configuration source. The manager pins both `AGENT_HOST_WORKSPACE` and
`AGENT_WORKSPACE` to the validated `--workspace` value, overriding ambient or
environment-file values so the logical slot and mounted workspace cannot
diverge:

```bash
"${PWD}/bin/agent-hostctl" doctor \
  --mode docker \
  --instance-id agent-01 \
  --workspace /absolute/path/to/dedicated/agent-01-clone \
  --compose-file "${PWD}/compose.yaml" \
  --env-file "${PWD}/.env.agent-01"

"${PWD}/bin/agent-hostctl" run \
  --mode docker \
  --instance-id agent-01 \
  --workspace /absolute/path/to/dedicated/agent-01-clone \
  --compose-file "${PWD}/compose.yaml" \
  --env-file "${PWD}/.env.agent-01"
```

That command remains local-only because it supplies only the base file. When
`.env.agent-01` contains the complete connector configuration, add the single
validated connector overlay after the base file:

```bash
"${PWD}/bin/agent-hostctl" run \
  --mode docker \
  --instance-id agent-01 \
  --workspace /absolute/path/to/dedicated/agent-01-clone \
  --compose-file "${PWD}/compose.yaml" \
  --compose-override "${PWD}/compose.connector.yaml" \
  --env-file "${PWD}/.env.agent-01"
```

Use the same `--compose-override` flag with `doctor` to validate the merged
configuration without starting it. The CLI supports one override path in this
MVP and passes it as the second Compose `--file` argument.

The Docker command prints `started detached` when the slot is running. Its
Compose project name is always exactly `--instance-id`; stop it with that same
isolated project and environment file:

```bash
docker compose \
  --project-name agent-01 \
  --file "${PWD}/compose.yaml" \
  --env-file "${PWD}/.env.agent-01" \
  stop agent-host
```

Model, effort, and speed are not CLI settings. Each discovered Codex or Claude
Code adapter advertises its validated combinations in its Agent Card, which
remains the authoritative execution-profile catalog. When outbound connector
variables are present, `run` passes their non-secret profile fields and
owner-only token-file path to the child. The host waits for every discovered
runtime connector to become ready before opening its local listener.

## Run with Docker

The image contains the Go host, Go/Python build basics, and the native Linux
binaries from `@openai/codex@0.149.1` and
`@anthropic-ai/claude-code@2.1.246`. Their platform-specific archives are
verified against SHA-512 digests pinned in `container/native-clis.lock`.
Node.js and npm are not used in any image stage. The runtime is an unprivileged
user on a read-only root filesystem. The workspace, host state, Codex home, and
Claude home are separate writable mounts. Derive a project-specific image when
an agent needs extra tools such as Node, Terraform, kubectl, cloud CLIs, or
language SDKs.

The public release target is
`europe-west3-docker.pkg.dev/yourown-chat/docker-public/yourown-chat-local-agent-host`.
It is intentionally separate from the internal `docker` repository so making
the client image anonymously readable cannot expose unrelated platform images.
Set `AGENT_HOST_IMAGE_REF` to a version tag for interactive testing and to an
immutable `@sha256:...` reference for managed client deployments.

The image keeps the Codex Apache 2.0 license/NOTICE and Claude Code's published
license file. Claude Code is copied without modification and every end user
must authenticate through Anthropic's own flow with their own eligible account
or credential. Operating or distributing the Claude-enabled image remains
subject to [Anthropic's applicable commercial and product terms](https://code.claude.com/docs/en/legal-and-compliance).

Create a private token file, copy the example environment, and set the absolute
workspace path and public URL:

```bash
mkdir -m 700 .secrets
openssl rand -hex 32 > .secrets/agent-host-token
chmod 600 .secrets/agent-host-token
cp .env.example .env.agent-01
chmod 600 .env.agent-01
```

Set `AGENT_HOST_BEARER_TOKEN_PATH` in `.env.agent-01` to the absolute token-file
path. The workspace must be a dedicated clone or worktree for this slot. Log in
once inside the persistent CLI volumes:

```bash
docker compose --env-file .env.agent-01 run --rm \
  --entrypoint codex agent-host login --device-auth
docker compose --env-file .env.agent-01 run --rm \
  --entrypoint claude agent-host auth login
```

Pull and start a published release without a local toolchain or source build:

```bash
docker compose --env-file .env.agent-01 pull
docker compose --env-file .env.agent-01 up --detach --no-build
docker compose --env-file .env.agent-01 ps
curl --fail http://127.0.0.1:8787/healthz
```

`compose.yaml` remains strictly local-only when connector variables are empty;
it does not mount a placeholder connector secret. To enable outbound kagent
registration, fill the connector fields in `.env.agent-01` and add the
fail-closed overlay:

```bash
docker compose \
  --file compose.yaml \
  --file compose.connector.yaml \
  --env-file .env.agent-01 \
  config --quiet
docker compose \
  --file compose.yaml \
  --file compose.connector.yaml \
  --env-file .env.agent-01 \
  up --detach --no-build
```

File-backed Compose secrets do not portably remap `uid`, `gid`, or `mode` in
every Docker Compose implementation. The connector token source file therefore
must be readable by container UID `1000`; startup fails closed when it is not.
Once readable, the entrypoint copies the secret into its private tmpfs with mode
`0600` before the Go process validates it. Omitting the overlay preserves the
existing local-only startup and requires no connector token file.

For local image development, build the same slot from source:

```bash
docker compose --env-file .env.agent-01 up --build --detach
docker compose --env-file .env.agent-01 ps
curl --fail http://127.0.0.1:8787/healthz
```

The login state is stored in slot-specific Docker volumes, not in the image.
Do not mount a home directory, Docker socket, SSH directory, cloud credential
directory, or shared repository collection into the container.

## Run locally

The safest development setup keeps the listener on loopback, limits the agent
to a dedicated Git worktree, and uses a token even for local requests:

```bash
git clone https://github.com/pilprod/yourown-chat-local-agent-host.git
cd yourown-chat-local-agent-host

go test ./...

export AGENT_HOST_WORKSPACE=/absolute/path/to/dedicated/worktree
export AGENT_HOST_BEARER_TOKEN="$(openssl rand -hex 32)"
go run ./cmd/local-agent-host
```

The default listener is `127.0.0.1:8787`. Verify it from another terminal:

```bash
curl --fail http://127.0.0.1:8787/healthz
curl --fail \
  --header "Authorization: Bearer ${AGENT_HOST_BEARER_TOKEN}" \
  http://127.0.0.1:8787/codex/v1/.well-known/agent-card.json
```

An unavailable adapter returns `404`. Startup fails only when neither Codex
nor Claude Code can be discovered. `/healthz` intentionally remains
unauthenticated and returns only `ok`.

## A2A v1 endpoints

For each available runtime, the host serves an A2A v1 Agent Card and a JSON-RPC
invocation endpoint:

| Runtime | Agent Card | JSON-RPC invocation | A2A base URL |
| --- | --- | --- | --- |
| Codex | `/codex/v1/.well-known/agent-card.json` | `/codex/v1/invoke` | `<base>/codex/v1` |
| Claude Code | `/claude/v1/.well-known/agent-card.json` | `/claude/v1/invoke` | `<base>/claude/v1` |

The Agent Card advertises A2A protocol `1.0`, JSON-RPC transport, text input and
output, and the absolute invocation URL derived from
`AGENT_HOST_PUBLIC_BASE_URL`. When a Bearer token is configured, the card also
declares the `bearerAuth` security requirement. Discovery and invocation use
the same `Authorization: Bearer <token>` header.

Legacy A2A v0.3 compatibility remains available at:

- `/{runtime}/.well-known/agent-card.json`
- `/{runtime}/invoke`

New integrations should use the v1 endpoints.

## Execution profile extension

Each Agent Card declares
`https://yourown.chat/a2a/extensions/execution-profile/v1` under
`capabilities.extensions`. Its parameters contain the slot ID, concurrency
limit, option scopes, and the model/effort/speed combinations exposed by that
runtime. A caller selects a profile in the top-level `message/send` request
metadata, not in message metadata:

```json
{
  "metadata": {
    "https://yourown.chat/a2a/extensions/execution-profile/v1": {
      "model": "gpt-5.6-sol",
      "effort": "high",
      "speed": "fast"
    }
  }
}
```

The first profiled request for a `contextId` must include `model`. The selected
model and effort are then fixed for that context; use a new context to change
either. Speed is a turn-level option and may change on later requests by
submitting only `speed`. The result artifact repeats the effective profile in
its metadata under the same extension URI.

Codex options map to `--model`, `model_reasoning_effort`, and the standard or
fast service tier. Claude options map to `--model`, `--effort`, and Fast Mode.
The Agent Card is authoritative because provider/account availability can
differ. Codex model allowlists are optional; Claude defaults to
`opus,sonnet,haiku`.

## External agent profile extension

The Agent Card returned through the process-local reverse connector also
declares
`https://yourown.chat/a2a/extensions/external-agent-profile/v1` with the exact
capability parameters `{"version":"v1","instruction":true,"tools":false}`.
The network Handler never advertises or accepts this extension, even with its
local Bearer token. An unexported request-context marker set only by
`InternalHandler` is the trust boundary; the reverse connector is the only
production caller of that handler.

kagent supplies the immutable compiled profile in top-level request metadata:

```json
{
  "version": "v1",
  "revision": "<64 lowercase SHA-256 hex characters>",
  "instruction": "Review the requested change.",
  "tools": []
}
```

All four fields are required. Unknown or duplicate fields, message-level
metadata, malformed revisions, and nonempty tool lists fail closed before a
local CLI starts. Tools remain disabled until the host has explicit logical
MCP mappings and per-slot isolation. Model, effort, speed, credentials,
workspace paths, executable paths, and sandbox settings are not valid fields;
model/effort/speed selection remains a separate request against the local
execution-profile catalog above.

The first successful turn pins the revision and canonical profile digest to
the A2A context. Later turns must provide the identical profile, and the
canonical invocation digest includes it for durable idempotency. Only the
revision and digest are persisted, never the instruction text. Codex receives
the instruction as an invocation-scoped `developer_instructions` override on
both `codex exec` and `codex exec resume`; `--ignore-user-config` prevents
unreviewed user configuration from changing the run while authentication still
comes from `CODEX_HOME`. Claude receives it only through
`--append-system-prompt`. The user prompt remains separate stdin input; there
is no prompt-concatenation fallback.

## Configuration

`AGENT_HOST_*` variables are the canonical configuration interface. The old
`BRIDGE_*` names remain compatibility aliases: the canonical variable wins
when both are set.

| Canonical variable | Legacy alias | Default | Purpose |
| --- | --- | --- | --- |
| `AGENT_HOST_LISTEN` | `BRIDGE_LISTEN` | `127.0.0.1:8787` | HTTP listener in `host:port` form. |
| `AGENT_HOST_PUBLIC_BASE_URL` | `BRIDGE_PUBLIC_BASE_URL` | `http://<listen>` | Absolute base URL written into Agent Cards. |
| `AGENT_HOST_BEARER_TOKEN` | `BRIDGE_BEARER_TOKEN` | unset | Bearer secret; when set, it must contain at least 32 bytes. |
| `AGENT_HOST_BEARER_TOKEN_FILE` | `BRIDGE_BEARER_TOKEN_FILE` | unset | Read the Bearer secret from a file; mutually exclusive with the token variable. |
| `AGENT_HOST_INSTANCE_ID` | none | `local` | Stable 1-63 character lowercase DNS label advertised by this stateful agent slot. |
| `AGENT_HOST_WORKSPACE` | `BRIDGE_WORKSPACE` | current directory | Fixed workspace boundary, resolved once at startup. |
| `AGENT_HOST_STATE_FILE` | `BRIDGE_STATE_FILE` | user cache directory | Persistent session and idempotency state file. |
| `AGENT_HOST_TURN_TIMEOUT` | `BRIDGE_TURN_TIMEOUT` | `30m` | Positive Go duration for one local-agent turn. |
| `AGENT_HOST_CONNECTOR_CLUSTER_ID` | none | unset | Stable lowercase DNS-label identifier for the remote cluster profile; setting any connector field enables strict connector configuration. |
| `AGENT_HOST_CONNECTOR_CONTROL_PLANE_URL` | none | unset | Absolute HTTPS control-plane URL for the cluster profile. |
| `AGENT_HOST_CONNECTOR_ENDPOINT` | none | unset | Absolute HTTPS base URL for the cluster-owned reverse-connector broker. |
| `AGENT_HOST_CONNECTOR_DEVICE_ID` | none | unset | Enrolled lowercase DNS-label device identity authorized by the connector token. |
| `AGENT_HOST_CONNECTOR_SLOT_ID` | none | `AGENT_HOST_INSTANCE_ID` | Stateful slot identity registered for every locally available runtime. |
| `AGENT_HOST_CONNECTOR_MAX_CONCURRENCY` | none | `1` | Broker concurrency for this process. The current single-workspace host accepts only `1`; scale with isolated slots. |
| `AGENT_HOST_CONNECTOR_TOKEN_FILE` | none | unset | Absolute owner-only regular file containing only the device connector token. Raw connector-token environment variables are not supported. |
| `CODEX_BIN` | none | auto-discovered | Explicit Codex executable path or command. |
| `CODEX_SANDBOX` | none | `workspace-write` (`danger-full-access` in Compose) | Codex sandbox mode; see the container boundary note below. |
| `CODEX_ALLOWED_MODELS` | none | CLI catalog | Optional comma-separated model allowlist advertised in the Agent Card. |
| `CLAUDE_BIN` | none | auto-discovered | Explicit Claude Code executable path or command. |
| `CLAUDE_PERMISSION_MODE` | none | `dontAsk` | Claude Code permission mode. |
| `CLAUDE_ALLOWED_MODELS` | none | `opus,sonnet,haiku` | Comma-separated model allowlist advertised in the Agent Card. |

By default, state is stored in the platform user-cache directory under
`yourown-chat-local-agent-host/sessions.json`. If the former
`yourown-chat-client-bridge/sessions.json` file exists and the new file does
not, it is reused automatically for migration. The state file and its parent
directory are protected with owner-only permissions.

Example with explicit client binaries:

```bash
export AGENT_HOST_WORKSPACE=/absolute/path/to/dedicated/worktree
export AGENT_HOST_STATE_FILE=/absolute/private/path/sessions.json
export AGENT_HOST_TURN_TIMEOUT=20m
export AGENT_HOST_BEARER_TOKEN="$(openssl rand -hex 32)"
export CODEX_BIN=/absolute/path/to/codex
export CLAUDE_BIN=/absolute/path/to/claude
go run ./cmd/local-agent-host
```

## Connect to kagent

The standard remote path is outbound: keep the local listener on loopback and
let the host register each actually discovered runtime with the cluster-owned
kagent gateway. Temporal and other orchestrators call kagent only; they never
call this client process or its connector endpoint directly.

For this MVP, provision a device token manually in the cluster, store it in a
dedicated owner-only file, and configure the cluster profile. Automated client
enrollment is not implemented yet:

```bash
export AGENT_HOST_LISTEN=127.0.0.1:8787
export AGENT_HOST_WORKSPACE=/absolute/path/to/dedicated/worktree
export AGENT_HOST_CONNECTOR_CLUSTER_ID=gke-yourown-chat
export AGENT_HOST_CONNECTOR_CONTROL_PLANE_URL=https://kagent.example.com
export AGENT_HOST_CONNECTOR_ENDPOINT=https://kagent.example.com/external-agents
export AGENT_HOST_CONNECTOR_DEVICE_ID=device-01
export AGENT_HOST_CONNECTOR_SLOT_ID=agent-01
export AGENT_HOST_CONNECTOR_MAX_CONCURRENCY=1
export AGENT_HOST_CONNECTOR_TOKEN_FILE=/absolute/private/path/kagent-device-token
chmod 600 "${AGENT_HOST_CONNECTOR_TOKEN_FILE}"
go run ./cmd/local-agent-host
```

Configuration is atomic: if any connector variable is non-empty, cluster ID,
both HTTPS URLs, device ID, and token file are all required. Slot ID defaults
to `AGENT_HOST_INSTANCE_ID`. Startup registers one connector for Codex and/or
Claude only when that runtime was discovered locally, and returns ready only
after all registrations succeed. Connector polling forwards exactly the fixed
A2A v1 invoke and Agent Card paths; it does not expose an inbound listener.

This startup barrier is the MVP readiness guarantee. A later fatal connector
failure stops its poll loop and must be detected cluster-side; the local
`/healthz` endpoint currently reports only process and local-HTTP health and
does not yet publish continuous connector readiness.

The connector token authenticates the device to the kagent gateway only. It is
not the local HTTP Bearer token, is never forwarded to Codex or Claude, and is
never accepted as raw environment content. The control-plane URL is validated
and reserved for future enrollment/management; this manual-token MVP does not
call it. Long polling uses `AGENT_HOST_CONNECTOR_ENDPOINT`.

Cloudflare Access or another authenticated tunnel can still protect the local
HTTP UI/API when a deployment wants remote human access, but it is optional
and not part of the Temporal-to-kagent execution path. A non-loopback local
listener remains rejected without its separate local Bearer token and HTTPS
public URL.

## Workspace and execution safety

The configured workspace is a security boundary for this MVP. Requests cannot
select another path, but the local clients may still access resources allowed
by their own sandbox, permissions, environment, and operating-system account.
Use a dedicated worktree containing only the repository the agent should
modify; never point the host at a home directory or a directory containing
unrelated credentials.

The native-host Codex default is `workspace-write`. The Compose profile uses
`danger-full-access` inside the container because Codex's nested Linux
bubblewrap sandbox needs capabilities and relaxed seccomp/AppArmor that this
profile intentionally does not grant. In this mode the adapter passes Codex's
external-sandbox flag, while Docker remains the process/filesystem boundary:
non-root UID, read-only root, all capabilities dropped, no-new-privileges, and
only explicit workspace/auth/state mounts. Do not use this setting outside an
equivalent external sandbox or add broad host mounts. Claude Code defaults to
`dontAsk`, so operations that require an interactive approval are denied.

The persistent state file contains session identifiers, prompt digests, and
terminal results. Treat it as sensitive local data and do not commit, sync, or
share it. This release reads version-2 state and writes version 3 on the next
transition; older binaries intentionally reject version-3 state so they cannot
resume an external-profile session without its pinned policy.

## Durable retries and cancellation

Before starting a CLI process, the host writes a durable reservation for
`<runtime>/<contextId>/<messageId>`. Repeating the same message ID, prompt, and
requested execution profile inside that context returns the cached terminal
result without starting another process. Reusing an ID with a different prompt
or profile in the same context is rejected as a conflict; the same message ID
in a different context is independent.

Requests are limited to 2 MiB, prompt text to 1 MiB, persisted responses to
256 KiB, and retained sessions and invocation records to 256 each. The MVP runs
one Codex or Claude turn at a time so two remote tasks cannot mutate the same
workspace concurrently.

If the host restarts while a reservation is still running, it records an
`unknown_outcome` and refuses to execute that message ID automatically. An
operator must inspect the workspace and submit a deliberate new message ID if
another attempt is safe.

Canceling an A2A task terminates the active CLI process group. The canceled
message remains a cached terminal result and is not executed again on retry.

## Scale agent slots

One process intentionally executes only one turn at a time. Scale capacity by
running additional stateful slots, not by applying `docker compose up --scale`
to one service definition. Every slot needs a unique:

- `COMPOSE_PROJECT_NAME`, `AGENT_HOST_INSTANCE_ID`, connector slot ID, host
  port, and public URL;
- standalone clone or complete container-visible Git worktree topology;
- host-state, Codex-home, and Claude-home volume.

Create `.env.agent-02` from the example with those values changed, then run:

```bash
docker compose --env-file .env.agent-01 up --detach
docker compose --env-file .env.agent-02 up --detach
```

Enroll each device and run every process/container with a distinct connector
slot ID. The kagent gateway registers Codex and Claude independently under that
slot and keeps A2A `contextId`, follow-up turns, and cancellation on its owning
stateful slot. Do not clone one slot's state, workspace, or CLI-auth home across
replicas; scale by creating another isolated slot.

## Release image

`cloudbuild.yaml` is the Google Cloud release entrypoint. It verifies Go,
builds `linux/amd64` and `linux/arm64` with SBOM and maximum provenance,
publishes an immutable `git-<full-sha>` candidate, runs the Node-free and
hardened Agent Host smoke tests, and only then promotes SemVer and moving tags.

The release infrastructure must provide the separate public `docker-public`
repository, anonymous Artifact Registry Reader access, a repository-scoped
Cloud Build writer, and the existing private GitHub connection. Publication is
fail-closed until the release trigger explicitly sets
`_CLAUDE_COMMERCIAL_TERMS_ACCEPTED=true` after the applicable Anthropic terms
have been confirmed. Provider credentials are never embedded in the image.

## Development

```bash
go test ./...
go vet ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...
```

See [AGENTS.md](AGENTS.md) for repository rules and [SECURITY.md](SECURITY.md)
for the vulnerability-reporting process and deployment guidance.
