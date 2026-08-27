# Security policy

YourOwn.Chat Local Agent Host gives remote A2A callers access to coding agents
authenticated on a user's machine. Treat every deployment and change as
security-sensitive.

## Supported versions

| Version | Security support |
| --- | --- |
| Current `main` branch | Supported |
| Older commits, forks, and untagged builds | Not supported |

Until tagged releases are published, security fixes are made only on `main`.

## Report a vulnerability

Do not disclose a suspected vulnerability in a public issue, discussion, pull
request, log, or chat transcript.

Use the repository's **Security > Advisories > Report a vulnerability** flow to
open a private report. Include:

- the affected commit or version;
- the operating system and local agent involved;
- reproduction steps or a minimal proof of concept;
- the expected and observed security boundary;
- potential impact and any known mitigations.

If private vulnerability reporting is unavailable, contact the repository
owner privately through GitHub before sharing technical details. Maintainers
will acknowledge the report, assess impact, coordinate a fix, and agree on a
disclosure timeline with the reporter.

## Deployment guidance

- Keep `AGENT_HOST_LISTEN` on loopback. Put an authenticated and encrypted
  tunnel or relay in front of the host instead of exposing it directly.
- Always configure a unique `AGENT_HOST_BEARER_TOKEN` with at least 32 random
  bytes for remote use. Store it in a secret manager, never in source control or
  command history, and rotate it after suspected exposure.
- Prefer `AGENT_HOST_BEARER_TOKEN_FILE` for container secret mounts. The host
  removes all Agent Host token variables before starting Codex or Claude.
- Use an HTTPS `AGENT_HOST_PUBLIC_BASE_URL` whose routing is restricted to the
  intended orchestrator. Apply identity-aware access and network policy in
  addition to the host's Bearer check.
- Limit `AGENT_HOST_WORKSPACE` to a dedicated Git worktree. Do not use a home
  directory, credentials directory, broad projects directory, or shared
  workspace.
- Run the process as an unprivileged user. Restrict that account's filesystem,
  SSH agent, cloud credentials, keychain, and network access.
- Review `CODEX_SANDBOX`, `CLAUDE_PERMISSION_MODE`, and the local clients' own
  permissions before accepting remote tasks.
- The Compose profile deliberately runs Codex with its external-sandbox mode:
  nested bubblewrap is incompatible with the profile's dropped capabilities
  and default seccomp/AppArmor. Docker must remain the outer boundary; never
  reuse `danger-full-access` on an unsandboxed host process.
- Treat the Agent Host state file as sensitive. It contains session identifiers
  and terminal invocation results and must remain owner-readable only.
- Give every scaled slot a separate workspace, host-state volume, Codex home,
  Claude home, public URL, and token. Do not use stateless round-robin routing.
- Keep a `client-local managed` owner config owner-only. Its v3 shape advertises
  runtime capacity, local launcher policy, slot count, isolated roots, and an
  opaque server-issued slot-profile ID. It cannot define sandbox, labels, or
  compute capacity and intentionally cannot carry runner profiles, agent
  instructions, skills, MCP or memory bindings, credentials, environment
  variables, endpoints, or commands. v2 and earlier fail closed. `managed
  doctor` reads and plans only: it does not
  receive cluster desired state, materialize slots, validate provider login,
  launch a runtime, enroll a node, or contact a cluster.
- Run `client-local managed prepare` only as an explicit device-owner action.
  It binds the owner config and runtime policy before creating owner-private
  slot, workspace, and provider-home directories. It does not accept cluster
  paths or inspect provider-home contents. Symlinks, foreign ownership, and
  unsafe existing modes fail closed; the command never chmods, replaces, or
  deletes an unsafe path. A failure can leave only the safe directories already
  created, which may be revalidated by a later explicit retry.
- Run `client-local managed provider login` only as an interactive device-owner
  action after `prepare`. It rebinds both owner documents, selects one exact
  native slot, fixes the provider executable and home, and inherits only direct
  terminal streams plus a minimal allowlisted environment. The command has no
  cluster profile or Broker path, and `connect` never invokes it. Managed Codex
  login and turns force file credential storage below the per-slot `CODEX_HOME`;
  keep `auth.json` mode `0600` and treat it like a password. Never inspect,
  copy, log, or persist provider credential contents. On macOS, Claude OAuth
  remains in the current OS user's Keychain and is therefore shared across that
  user's managed Claude slots despite separate `CLAUDE_CONFIG_DIR` paths.
- Build managed Broker TLS only from the validated ClusterProfile. The derived
  transport has no insecure/skip-verification path, uses TLS 1.2 or newer, and
  must not be formatted or serialized to reveal its endpoint, SNI, or CA
  material.
- Keep managed registration state v3 owner-only. It atomically binds the
  trusted cluster profile revision and server-issued slot-policy projection to
  the refresh credential; v2 and earlier fail closed. A session policy that
  differs from enrollment must be rejected before Connect.
- Pin public client deployments with `AGENT_HOST_IMAGE_REF` set to an immutable
  image digest; moving tags are suitable only for explicit test upgrades.
- Keep the host, Go toolchain, local clients, tunnel software, and operating
  system patched.

The unauthenticated `/healthz` endpoint intentionally returns only `ok` and must
not expose adapter availability, paths, versions, tokens, sessions, or request
data.

## Security boundaries and non-goals

The host does not store provider API keys and cannot grant a local agent more
access than the operating-system account and client configuration already
allow. It does, however, let an authorized remote caller exercise that access.
Bearer authentication alone does not provide caller authorization, task-level
policy, human approval, network isolation, or audit retention.

Codex and Claude run under the same container identity as the host in the Docker
MVP. They can read files available to that identity, including provider login
volumes and mounted Docker secrets. Removing host-token variables from the CLI
environment prevents accidental inheritance but is not a process-isolation
boundary. Deploy a separate authentication proxy or stronger sandbox when the
agent itself is not fully trusted.

The fixed workspace prevents an A2A request from choosing an arbitrary working
directory, but it is not a complete filesystem sandbox. Symlinks, invoked
tools, subprocesses, local client settings, and ambient credentials can cross
repository boundaries unless the operating system and local client prevent it.

## Suspected compromise

Stop the host and its tunnel, revoke or rotate the Bearer token, preserve logs
and the state file without publishing them, inspect the workspace and Git
history, terminate affected local agent sessions, and rotate any ambient
credentials the agent could access. Resume service only after the exposure path
has been understood and remediated.
