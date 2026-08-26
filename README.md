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

## Configuration

`AGENT_HOST_*` variables are the canonical configuration interface. The old
`BRIDGE_*` names remain compatibility aliases: the canonical variable wins
when both are set.

| Canonical variable | Legacy alias | Default | Purpose |
| --- | --- | --- | --- |
| `AGENT_HOST_LISTEN` | `BRIDGE_LISTEN` | `127.0.0.1:8787` | HTTP listener in `host:port` form. |
| `AGENT_HOST_PUBLIC_BASE_URL` | `BRIDGE_PUBLIC_BASE_URL` | `http://<listen>` | Absolute base URL written into Agent Cards. |
| `AGENT_HOST_BEARER_TOKEN` | `BRIDGE_BEARER_TOKEN` | unset | Bearer secret; when set, it must contain at least 32 bytes. |
| `AGENT_HOST_WORKSPACE` | `BRIDGE_WORKSPACE` | current directory | Fixed workspace boundary, resolved once at startup. |
| `AGENT_HOST_STATE_FILE` | `BRIDGE_STATE_FILE` | user cache directory | Persistent session and idempotency state file. |
| `AGENT_HOST_TURN_TIMEOUT` | `BRIDGE_TURN_TIMEOUT` | `30m` | Positive Go duration for one local-agent turn. |
| `CODEX_BIN` | none | auto-discovered | Explicit Codex executable path or command. |
| `CODEX_SANDBOX` | none | `workspace-write` | Codex sandbox mode. |
| `CLAUDE_BIN` | none | auto-discovered | Explicit Claude Code executable path or command. |
| `CLAUDE_PERMISSION_MODE` | none | `dontAsk` | Claude Code permission mode. |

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

The default Codex mode is `workspace-write`. The default Claude Code mode is
`dontAsk`, so operations that require an interactive approval are denied.
Review these settings and the local client configuration before allowing a
remote caller to submit work.

The persistent state file contains session identifiers, prompt digests, and
terminal results. Treat it as sensitive local data and do not commit, sync, or
share it.

## Durable retries and cancellation

Before starting a CLI process, the host writes a durable reservation for
`<runtime>/<contextId>/<messageId>`. Repeating the same message ID and prompt
inside that context returns the cached terminal result without starting another
process. Reusing an ID with a different prompt in the same context is rejected
as a conflict; the same message ID in a different context is independent.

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

## Development

```bash
go test ./...
go vet ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...
```

See [AGENTS.md](AGENTS.md) for repository rules and [SECURITY.md](SECURITY.md)
for the vulnerability-reporting process and deployment guidance.
