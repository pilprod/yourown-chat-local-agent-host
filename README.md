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
go build -o "${PWD}/bin/client-local" ./cmd/client-local
```

The managed `client-local` binary and the complete test suite require the
ExternalSlot Substrate module. `go.mod` preserves the canonical non-release
requirement `github.com/agent-substrate/substrate v0.0.0` and selects the exact
public fork release `github.com/pilprod/substrate v0.0.22`. The public tag
resolves to Substrate source `e9ed68e587b56df2aa2a7f0267a744598c4d48b4`,
and its module and `go.mod` checksums are committed. A developer may use an
external `go.work` for local integration, but every publication path runs with
`GOWORK=off`.

`client-local` makes the control-authority choice explicit:

- `client-local byd` keeps lifecycle and A2A exposure under the device owner. It
  delegates to the same runner dispatcher as `agent-hostctl`.
- `client-local managed` gives lifecycle authority for advertised slots to one
  enrolled Substrate external Worker registration. The cluster still cannot
  choose local executables, paths, provider homes, images, or launcher policy.

`native` and `docker` are launcher choices, not authority modes. BYD spells the
choice `--launcher native|docker`; the legacy
`agent-hostctl --mode native|docker` contract remains unchanged.

The managed surface now exposes read-only `doctor`, explicit owner-authorized
`prepare` and per-slot `provider login`, single-use `enroll`, and long-lived
`connect`. Prepare is the only managed command that creates capacity, slot,
workspace, and provider-home directories:

```bash
client-local managed prepare \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json
```

It binds those two owner-only documents before filesystem access, never accepts
paths from the cluster, and never reads or copies provider login state. Existing
symlinks, foreign ownership, or unsafe permissions fail without chmod or
replacement. Authenticate one prepared native slot with the exact provider
executable and private home already bound by those documents:

```bash
client-local managed provider login \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json \
  --slot codex-native-0000
```

For a headless Codex device, append `--device-auth` explicitly; that beta flow
is never selected automatically. A Claude slot invokes `claude auth login` and
rejects `--device-auth`. This owner-only command has no ClusterProfile or
Broker input, never runs from `connect`, and attaches the provider directly to
the operator terminal without capturing its output. See the
[official OpenAI authentication documentation](https://learn.chatgpt.com/docs/auth).
The ordinary browser callback can complete the login automatically, so a
separate code is expected only from an explicitly selected device-auth flow.
Login holds the same exclusive slot lifecycle lock as the runtime, pins the
exact provider-home directory before provider startup, quiesces the complete
process group, restores a provider-widened `0755` home to `0700`, and validates
the fixed empty kagent ownership marker without opening provider credentials.
Group/other write access taints the login: the pinned directory is contained
back to `0700`, no ownership marker is issued, and the command fails closed.
If complete process-group exit cannot be proven, the slot lock is durably
quarantined and later runtime/login acquisition fails closed until the device
owner proves no descendants remain and removes that exact owner-only lock file.
This advisory lock coordinates cooperating client-local processes; the
owner-pinned provider executable still runs as the same OS user, so containment
of a malicious same-UID binary requires a separate OS sandbox or user boundary.
Managed Codex login and every later managed Codex turn force file credential
storage, so `auth.json` stays below that slot's `CODEX_HOME` instead of falling
back to a shared OS keyring. Treat it as a password-equivalent mode-`0600`
secret: never inspect, commit, copy, log, or share it.

Production `managed connect` is wired for owner-configured native
slots: it opens one outbound TLS-authenticated Broker
`Connect` stream, constructs the exact slot controllers only after Broker
`Ready`, serves lifecycle and Actor-ingress channels, and drains every
session-owned controller before returning. Before any attempt reaches `Ready`,
it retains the registration lease, mints a fresh short-lived grant, and retries
transient Broker or transport failures with bounded exponential backoff and
jitter. Loss of a generation that reached `Ready` drains its local controllers
and fails closed: current Substrate cannot replay the exact existing
`Herder.Run` desired state onto a replacement generation, so reconnecting would
risk advertising a Worker with no corresponding local process. Protocol, local
binding, incomplete cleanup, and Broker `ABORTED` replacement errors are also
terminal; automatically taking a replaced generation back would make two
clients sharing one registration livelock. This local wiring is implemented and
tested, but it is not a claim that any particular Substrate, kagent, or Temporal
deployment has passed cluster end-to-end validation.

Enrollment requires the same capacity config and runtime policy as connect.
The client validates both the owner-supplied and resolved registration paths
against every capacity, slot, workspace, and provider-home root before writing
the durable refresh credential.

Managed transport is cluster-neutral gRPC over server-authenticated TLS 1.2 or
newer. ClusterProfile v1 accepts a strict HTTPS Broker endpoint plus either
system roots or a parsed inline CA bundle; there is no insecure fallback and no
Cloudflare dependency. Production should name a stable TLS endpoint on the
cluster load balancer or a dedicated authenticated gateway listener; a
developer `kubectl port-forward` is not a deployment dependency. The verified
TLS server name is also used as HTTP/2 `:authority`, including when the endpoint
itself is an IP address. Temporal does not connect to `client-local`: Temporal
workflows coordinate through kagent, while kagent and the cluster-side provider
path use Substrate to reach the outbound client session.

The single-registration plan fails closed above 256 advertised slots. Owner
config v3 advertises only runtime capacity, launcher choice, slot count,
isolated roots, and a reference to a server-issued slot profile. A separate,
owner-only runtime-policy v1 binds exact executables, image identity, provider
home roots, fixed child argv, readiness ports, and stop timeouts without giving
those choices to the cluster. Docker policies are rejected by the production
binding: managed Docker remains trusted-runtime-only and release-blocked by the
long-lived writable secret bind, missing workspace/provider/state mounts, and
absence of a certified managed image. The legacy `client-local-v2` runtime
rejects declarative resources. The explicit `kagent-codex-v1` and
`kagent-claude-v1` adapter ABIs accept the same standalone skill contract:
credential-free OCI artifacts pinned by digest and located below the exact
`<runtime-image-repository>/skills/` namespace derived from local owner policy.
External pulls are anonymous and never consult ambient Docker credentials;
private skill repositories remain unavailable until a separate explicit owner
credential binding exists. MCP, plugin, and shared-agent declarations remain
fail-closed. Both external
paths accept the
compiler's canonical credential-free v2 model/instruction selection and
translate it inside the corresponding adapter; private executable, version,
network, and protocol settings never enter the Revision. See
[docs/client-local.md](docs/client-local.md) for the exact schemas, per-slot
provider login, and security boundary. Durable registration state v3 binds the
ClusterProfile ID and revision to the immutable server-issued slot policy; v2
and earlier state is rejected rather than silently migrated.

Native runtime-policy also has an owner-only `runtimeContract`. Existing files
default to `client-local-v2`; `kagent-codex-v1` and `kagent-claude-v1` reserve
pinned external-host ABIs with per-activation state, dedicated marked per-slot
provider homes, fixed-safe dynamic argv, and no cluster-supplied executable,
argv, path, network-widening, or secret-environment authority. Native
activation is enabled on Linux and macOS only when local policy explicitly sets
`native.hostFilesystemAccess` to `host-read`. This gates the complete native
activation, not only skills: these adapters retain host reads for owner-selected
local tools and are not workspace-only. Provider credential paths remain
explicitly denied. The pinned Codex adapter must
complete its own official external-host preflight before constructing the
driver or binding its listener: the generated named permission profile must
allow workspace writes
while denying direct and symlink reads of the dedicated `CODEX_HOME/auth.json`.
The host commits activation only after authenticated readiness, so a failed
child preflight is terminated rather than exposed. Windows remains fail-closed.
The Claude adapter checks its exact owner-pinned executable and authenticated
provider home, disables user/project/local settings and hooks, refuses
permission bypass, and fails closed if Claude's OS sandbox is unavailable. The
portable kagent v2 activation maps Codex `serviceTier=fast` to the fixed child
speed and accepts the current `max` and `ultra` reasoning efforts; Claude
reasoning effort/service tier and unknown values remain fail-closed.
The ABI uses independent random 64-hex readiness and transport tokens. Its
transport v2 challenge/response proves the listener on every connection without
sending the raw transport key, closing the fixed-port rebind gap before Actor
bytes are released. Legacy `client-local-v2` keeps its existing single-token,
protocol-v1 behavior. The exact schema and boundary are documented in
[docs/client-local.md](docs/client-local.md).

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
client configuration from every other native slot. Codex authentication is
isolated only when its credential store is forced to `file`; Claude OAuth on
macOS remains shared through the current OS user's Keychain. Authenticate the
installed clients before starting the slot:

```bash
CODEX_HOME="${agent_slot_directory}/codex" \
  codex login --config 'cli_auth_credentials_store="file"'
CLAUDE_CONFIG_DIR="${agent_slot_directory}/claude" claude auth login
```

The normal Codex flow is `codex login`; use `--device-auth` only as an explicit
beta/headless choice. The managed command above sets the isolated home and
file credential-store override itself.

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

For BYD, model, effort, and speed are not CLI settings. Each discovered Codex or
Claude Code adapter advertises its validated combinations in its Agent Card,
which remains the authoritative execution-profile catalog. Managed authority
uses the separate enrollment and `connect` path described above; it does not
reinterpret BYD flags or local Agent Cards as cluster lifecycle authority.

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
immutable `@sha256:...` reference for automated BYD deployments.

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

# Available after the v0.0.22 Substrate tag is public and go.sum is refreshed.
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
| `AGENT_HOST_INSTANCE_ID` | none | `local` | Stable 1-63 character ID advertised by this stateful agent slot. |
| `AGENT_HOST_WORKSPACE` | `BRIDGE_WORKSPACE` | current directory | Fixed workspace boundary, resolved once at startup. |
| `AGENT_HOST_STATE_FILE` | `BRIDGE_STATE_FILE` | user cache directory | Persistent session and idempotency state file. |
| `AGENT_HOST_TURN_TIMEOUT` | `BRIDGE_TURN_TIMEOUT` | `30m` | Positive Go duration for one local-agent turn. |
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

## Connect a remote orchestrator

Do not bind this process directly to a public interface. Keep it on loopback
and place an authenticated, encrypted tunnel in front of it. Configure both
the tunnel and the remote A2A client with a long, random Bearer token:

```bash
export AGENT_HOST_LISTEN=127.0.0.1:8787
export AGENT_HOST_PUBLIC_BASE_URL=https://agent-host.example.com
export AGENT_HOST_BEARER_TOKEN="$(openssl rand -hex 32)"
export AGENT_HOST_WORKSPACE=/absolute/path/to/dedicated/worktree
go run ./cmd/local-agent-host
```

Then register one or both A2A v1 base URLs with the orchestrator:

```text
https://agent-host.example.com/codex/v1
https://agent-host.example.com/claude/v1
```

A non-loopback listener is rejected unless a token is configured. A
non-loopback public URL additionally requires HTTPS. These checks are minimum
guardrails, not a substitute for tunnel authentication, access policy, token
rotation, and network restrictions.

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
share it.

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

Canceling an A2A task terminates the active CLI process group and waits for the
complete group to disappear before releasing the shared runtime/login slot. If
that cannot be proven, the slot is durably quarantined instead of being reused.
The canceled message remains a cached terminal result and is not executed again
on retry.

## Scale agent slots

One process intentionally executes only one turn at a time. Scale capacity by
running additional stateful slots, not by applying `docker compose up --scale`
to one service definition. Every slot needs a unique:

- `COMPOSE_PROJECT_NAME`, `AGENT_HOST_INSTANCE_ID`, host port, and public URL;
- standalone clone or complete container-visible Git worktree topology;
- host-state, Codex-home, and Claude-home volume.

Create `.env.agent-02` from the example with those values changed, then run:

```bash
docker compose --env-file .env.agent-01 up --detach
docker compose --env-file .env.agent-02 up --detach
```

Register each slot URL as a distinct kagent external/remote agent. Routing must
keep an A2A `contextId`, follow-up turns, and cancellation on its owning slot.
Do not place these containers behind a stateless round-robin Service: the MVP
uses local durable JSON state and a slot-local workspace. A future shared
gateway can add context ownership, transactional state, leases, and fencing
before load-balanced replicas are safe.

## Release image

`cloudbuild.yaml` is the Google Cloud release entrypoint. Once every release
gate passes, it verifies Go, builds `linux/amd64` and `linux/arm64` with SBOM and
maximum provenance, publishes a registry-enforced immutable `git-<full-sha>`
candidate, resolves its digest, runs the Node-free and hardened Agent Host smoke
tests against that digest, and only then creates the exact immutable SemVer tag.
The release rail does not create `latest`, major, or minor moving aliases.

The release infrastructure must provide the separate public `docker-public`
repository, anonymous Artifact Registry Reader access, a repository-scoped
Cloud Build writer, registry-level immutable tags, and the existing private
GitHub connection. Publication fails before build if immutable-tag enforcement
cannot be proven. A tagged release additionally requires an annotated SemVer
tag that resolves to the trigger commit and is reachable from the configured
default branch. Publication is fail-closed until the release trigger explicitly
sets `_CLAUDE_COMMERCIAL_TERMS_ACCEPTED=true` after the applicable Anthropic
terms have been confirmed. Provider credentials are never embedded in the
image.

Before dependency download, Cloud Build, the Dockerfile, GitHub CI, the
`Container` workflow, and the native workflow all run the same public-Substrate
gate with `GOWORK=off`. It rejects `v0.0.0`, the zero pseudo-version, every local
filesystem replacement, and every unapproved fork. A replacement is accepted
only from the exact public `github.com/pilprod/substrate` module; a direct
immutable release of canonical `github.com/agent-substrate/substrate` is also
valid. Personal forks are never a fallback. Dependency download is then forced
through `proxy.golang.org` with `sum.golang.org` verification and `-mod=readonly`,
and the exact module and `go.mod` checksums must already be committed in
`go.sum`; therefore a syntactically plausible but nonexistent pin cannot publish
anything. The selected `github.com/pilprod/substrate v0.0.22` tag resolves to
source `e9ed68e587b56df2aa2a7f0267a744598c4d48b4`, and the exact public-proxy
checksums are committed in `go.sum`.

The GitHub `Container` workflow enforces the same boundary independently.
After the dependency gate passes, branch, pull-request, and manual runs are
build-only. It publishes only from an annotated SemVer tag and only when the
repository variable
`CLAUDE_COMMERCIAL_TERMS_ACCEPTED=true`. The tag must resolve to the workflow
commit and that commit must be reachable from the repository default branch.
Published coordinates are the exact SemVer and full source-SHA tags; there is
no `latest`, major, or minor moving tag. Existing coordinates, registry lookup
errors, and any response other than an authoritative missing-manifest result
fail closed instead of risking an overwrite.

The separate `Native release` workflow builds `local-agent-host`,
`agent-hostctl`, and `client-local` archives for Linux and macOS on amd64 and
arm64. Those archives contain no provider CLI or credential, so they do not use
the Claude image publication gate. The workflow runs with `GOWORK=off` and
verifies `github.com/pilprod/substrate v0.0.22` from the public Go proxy against
the exact committed checksums. Native tags have the same annotated-tag,
tag-to-commit, and default-branch ancestry requirements. Release artifacts are
checksum-verified after the job boundary, and an existing release or an
indeterminate GitHub API result blocks publication.

This release image is the BYD Agent Host image; it does not currently build the
`client-local` binary or claim the managed-runtime image ABI. The managed Docker
controller deliberately rejects it. A separately certified, digest-pinned
image must contain `/usr/local/bin/client-local`, declare
`dev.yourown-chat.managed-runtime-contract=v1`, and pass the fixed mounted-input
and command-contract tests before managed Docker can be released. Even then,
the current one-shot token contract leaves a long-lived writable host bind in
the container; managed Docker remains trusted-runtime-only and release-blocked
until a bounded bootstrap transport removes that write capability. The
production binding also lacks owner-pinned workspace, provider-home, and runtime
state mounts, so subscription-authenticated provider execution remains disabled
until those mount policies are implemented without accepting paths from the
cluster.

## Development

The commands below are the release-equivalent checks. They resolve the exact
`github.com/pilprod/substrate v0.0.22` release from the public Go proxy and
verify its committed checksums without relying on a local workspace. The
structural gate itself can also be tested without fetching Substrate:

```bash
GOWORK=off GOFLAGS=-mod=readonly go test ./scripts
./scripts/verify-public-substrate-pin.sh
./scripts/verify-public-substrate-pin.sh --resolve-public
```

```bash
go test ./...
go vet ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...
```

Before promoting a native `kagent-codex-v1` release, build the candidate
adapter and run the opt-in cross-repository conformance check against the exact
pinned official Codex binary. The test passes a compiler-shaped canonical v2
Revision to the real adapter, waits for its
credential-isolation preflight, completes transport v2 from the host package,
and verifies the authenticated readiness identity:

```bash
KAGENT_CODEX_INTEGRATION_BIN=/absolute/path/to/kagent-codex \
CODEX_INTEGRATION_BIN=/absolute/path/to/codex \
go test ./internal/managedtransport \
  -run TestKagentCodexExternalHostConformance -count=1 -v
```

The `kagent-claude-v1` host contract deliberately ships no Claude executable
or credential. Build the native adapter separately and authenticate the exact
owner-selected Claude installation on the client. Publication of any
Claude-preinstalled container remains blocked by the explicit Anthropic
commercial-terms gate in the container workflow.

The credential-free cross-repository ABI check uses the real adapter with a
temporary metadata-only provider stub; it does not read a user's Claude home:

```bash
KAGENT_CLAUDE_INTEGRATION_BIN=/absolute/path/to/kagent-claude \
go test ./internal/managedtransport \
  -run TestKagentClaudeExternalHostConformance -count=1 -v
```

See [AGENTS.md](AGENTS.md) for repository rules and [SECURITY.md](SECURITY.md)
for the vulnerability-reporting process and deployment guidance.
