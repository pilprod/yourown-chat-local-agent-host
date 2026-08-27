# client-local authority boundary

`client-local` separates who controls a local agent from how that agent will
eventually be launched:

- `client-local byd ...` keeps the current device-owner authority and local A2A
  bridge behavior. It uses the same dispatcher as `agent-hostctl`.
- `client-local managed ...` reserves cluster authority for a future outbound,
  enrolled Substrate external Worker. This repository does not invent a
  replacement desired-state or lifecycle protocol while that public contract
  is unavailable.
- `native` and `docker` are launcher choices, not authority modes. BYD selects
  them with `--launcher native|docker`; managed capacities declare a
  `launcher` field. The legacy `agent-hostctl --mode native|docker` spelling is
  unchanged for compatibility.

## BYD compatibility surface

The new entrypoint delegates to the existing runner implementation:

```bash
client-local byd doctor \
  --launcher native \
  --instance-id agent-01 \
  --workspace /absolute/path/to/agent-01-worktree \
  --slot-directory /absolute/private/path/agent-01

client-local byd run \
  --launcher docker \
  --instance-id agent-02 \
  --workspace /absolute/path/to/agent-02-clone \
  --compose-file /absolute/path/to/compose.yaml \
  --env-file /absolute/private/path/.env.agent-02
```

Runner validation, process behavior, environment allowlisting, and output are
shared with `agent-hostctl`; only the launcher flag and its label differ.

## Managed doctor surface

The only managed command in this slice is:

```bash
client-local managed doctor --config /absolute/private/path/managed.json
```

The config is a trusted node-local owner document, not a kagent or Substrate
wire type. It must be a normalized absolute, non-symlink, owner-only regular
file. Its exact v1 shape is:

```json
{
  "version": "v1",
  "capacities": [
    {
      "id": "codex-native",
      "runtime": "codex",
      "launcher": "native",
      "replicas": 2,
      "runnerProfile": "/absolute/private/path/codex-runner-profile.json",
      "root": "/absolute/private/path/managed-codex"
    }
  ]
}
```

All fields are required. Capacity IDs are sorted, unique lowercase DNS labels.
The accepted runtimes are `codex` and `claude`; accepted launchers are `native`
and `docker`. A capacity creates a deterministic read-only plan whose replica
IDs are `<id>-0000`, `<id>-0001`, and so on. Planned slot and workspace paths
are isolated below `<root>/slots` and `<root>/workspaces`.

The single-registration MVP accepts at most 256 planned slots across the sum of
all capacity `replicas`, matching the maximum slot declaration in one Substrate
`ConnectHello`. Capacities may still scale independently and mix `native` and
`docker` launchers within that total. A plan above 256 fails before profile
loading or materialization with an explicit registration-sharding error;
supporting larger nodes requires multiple durable registrations and is a later
slice. Slots are never silently truncated or split across implicit identities.

Unknown and duplicate fields are rejected. In particular, the document cannot
contain credentials, environment variables, raw MCP definitions, network
endpoints, executable commands, arguments, enrollment tokens, or provider OAuth
state. Provider authentication stays in private per-slot homes and remains
owned by the user and provider CLI.

The referenced `runnerProfile` is loaded through the strict declarative runtime
profile validator. v1 runner profiles require immutable digests and keep
`mcpServers` empty until a trusted logical MCP mapping or relay exists.

## What doctor proves

`managed doctor` proves only that:

- the owner config is syntactically strict and owner-only;
- referenced runnerProfile documents pass their declarative validation;
- each selected runtime is present in its profile;
- replica expansion and private local slot/workspace paths are deterministic.

It does **not** create the configured root, materialize or pin a production
slot, hash or probe an executable, check Codex/Claude login, start native or
Docker launchers, enroll a node, contact kagent, or claim cluster/runtime
readiness. There are intentionally no managed `run`, `enroll`, `connect`, or
`scale` placeholders in this slice. Those actions must be driven by the public
provider-neutral Substrate external-Worker lifecycle when that protocol is
available.
