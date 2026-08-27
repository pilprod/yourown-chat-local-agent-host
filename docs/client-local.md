# client-local authority boundary

`client-local` separates who controls a local agent from how that agent will
eventually be launched:

- `client-local byd ...` keeps the current device-owner authority and local A2A
  bridge behavior. It uses the same dispatcher as `agent-hostctl`.
- `client-local managed ...` reserves cluster authority for a future outbound,
  enrolled Substrate external Worker. The repository has a transport-neutral
  local desired-state domain, but does not invent a replacement wire or
  lifecycle protocol while the public Substrate contract is unavailable.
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
client-local managed doctor \
  --config /absolute/private/path/managed.json \
  --cluster-profile /absolute/private/path/cluster.json
```

The capacity config is a trusted node-local owner document, not a kagent or Substrate
wire type. It advertises capacity and local launcher policy only; it is not an
agent desired-state document. It must be a normalized absolute, non-symlink,
owner-only regular file. Its exact v3 shape is:

```json
{
  "version": "v3",
  "capacities": [
    {
      "id": "codex-native",
      "runtime": "codex",
      "launcher": "native",
      "slotProfileId": "codex-hardened",
      "slots": 2,
      "root": "/absolute/private/path/managed-codex"
    }
  ]
}
```

All fields are required. Capacity IDs are sorted, unique lowercase DNS labels.
The accepted runtimes are `codex` and `claude`; a runtime is an offered host
capability, not a locally selected agent. Accepted launchers are `native` and
`docker`; the launcher is a local-owner policy boundary. A capacity creates a
deterministic read-only plan whose slot IDs are `<id>-0000`, `<id>-0001`, and
so on. Planned slot and workspace paths are isolated below `<root>/slots` and
`<root>/workspaces`.

`slotProfileId` is an explicit reference to an opaque profile issued by the
Substrate registration. It lets the local owner map one runtime/launcher
capacity to granted scheduling authority, but cannot define or extend the
profile's sandbox class, labels, CPU, memory, or slot bound. Before Connect,
the managed domain binds every planned slot to the fresh server policy,
rejects unknown profiles and aggregate use above each profile's `maxSlots`,
and produces only `slot_id`, `profile_id`, and the policy digest. There is no
client field from which sandbox, labels, or capacity can be forged.

The single-registration MVP accepts at most 256 advertised slots across the
sum of all capacity `slots`, matching the maximum slot declaration in one
Substrate `ConnectHello`. Capacities may still scale independently and mix
`native` and `docker` launchers within that total. A plan above 256 fails with
an explicit registration-sharding error; supporting larger nodes requires
multiple durable registrations and is a later slice. Slots are never silently
truncated or split across implicit identities.

Unknown and duplicate fields are rejected. In particular, the document cannot
contain a `runnerProfile`, instructions, skills, MCP definitions, memory/RAG
bindings, credentials, environment variables, network endpoints, executable
commands, arguments, enrollment tokens, or provider OAuth state. Provider
authentication stays in private per-slot homes and remains owned by the user
and provider CLI. Cluster-owned execution desired state must arrive later over
the authenticated Substrate assignment channel; it is never inferred from this
owner document. The old v2 and earlier shapes are rejected rather than
reinterpreted.

## Managed runtime domain contract

The internal managed domain accepts cluster desired state only after an
authenticated transport adapter has produced it. It is deliberately not JSON,
gRPC, or Substrate wire compatibility. One desired generation contains sorted,
unique slot assignments with an `agentId`, immutable `configRevision`, model,
effort, immutable skill references, logical MCP grant IDs plus explicit tool
allowlists, and immutable memory references. A desired slot cannot contain a
runtime, launcher, root, workspace, executable, command, environment, endpoint,
credential, upstream MCP URL, or bearer capability.

Every assignment is validated against the deterministic owner capacity plan.
The resulting runtime and `native|docker` launcher always come from
`managed.json`; the cluster cannot override them. Each validated desired slot
has a versioned SHA-256 identity. Local observed state is fenced by that exact
identity and phase, so a stale process must stop before a replacement can be
prepared, and a prepared revision must be observed before it can start.
The accepted global generation and its complete desired-state digest must be
persisted together before actions execute; older generations and conflicting
contents for an already accepted generation fail closed.
Reconcile output is deterministic, carries at most one next action per slot,
and has redacted diagnostics that omit models, revisions, references, tools,
paths, and desired contents.

This layer performs no transport I/O, persistence, materialization, or process
operation. The future Substrate adapter must map its authenticated assignment
into this domain; native and Docker executors will consume the resulting plan
in later slices. BYD does not call this contract and remains unchanged.

The cluster profile is a separate owner-trusted connection document. It does
not change capacity, launcher, or cluster-owned desired state. Its exact v1
shape with operating-system trust roots is:

```json
{
  "version": "v1",
  "id": "production-eu",
  "brokerEndpoint": "https://broker.example.com",
  "tls": {
    "trustMode": "system-roots"
  }
}
```

For a private CA, `tls` instead uses the exact shape below. `serverName` is an
optional DNS-only TLS verification/SNI override in either trust mode.

```json
{
  "trustMode": "inline-ca",
  "caBundlePem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n",
  "serverName": "broker.internal.example.com"
}
```

The broker endpoint accepts only `https://host[:port]`: no credentials, query,
fragment, path, non-ASCII host, zone-scoped address, or ambiguous IP spelling.
Default port 443, host case, a DNS root dot, IP spelling, SNI, and CA bundles are
normalized before producing canonical JSON and a deterministic
`sha256:<64-lowercase-hex>` revision. TLS trust is explicit: exactly one of
`system-roots` or a parsed inline bundle containing only CA certificates.
There is no insecure mode and no Cloudflare dependency. Both the cluster
profile and capacity config must be owner-only, stable, regular non-symlink
files below safe parent directories.

The managed Broker transport derives `host:port`, the verified TLS server name,
and a fresh TLS configuration directly from that normalized profile. It always
requires server-authenticated TLS 1.2 or newer. `system-roots` delegates only
to the operating-system root store; `inline-ca` constructs a private root pool
from the validated bundle. Returned TLS values do not alias the trusted profile,
and transport formatting/JSON paths redact the endpoint, SNI, and trust
material. This is connection configuration only: it does not dial, enroll, or
send credentials by itself.

Durable registration state is v3 and atomically binds the cluster profile ID,
its exact revision, the refresh credential, and the immutable server-issued
slot-policy projection. State v2 and earlier is rejected rather than migrated;
changing the trusted endpoint, SNI, CA, or enrollment policy requires an
explicit re-enrollment/recovery decision. Minted sessions must repeat the exact
persisted policy or the client destroys the session grant and fails closed.

## What doctor proves

`managed doctor` proves only that:

- the owner config is syntactically strict and owner-only;
- the cluster profile has a strict HTTPS endpoint and explicit TLS trust;
- every advertised runtime and local launcher policy is supported;
- the single-registration advertised-slot bound is respected;
- slot expansion and private local slot/workspace paths are deterministic.

It does **not** create the configured root, receive or materialize cluster
desired state, select or probe an executable, check Codex/Claude login, start
native or Docker launchers, enroll a node, contact kagent, or claim
cluster/runtime readiness. There are intentionally no managed `run`, `enroll`,
`connect`, or `scale` placeholders in this slice. Those actions must be driven
by the public provider-neutral Substrate external-Worker lifecycle when that
protocol is available.

Doctor prints only the cluster profile ID and revision plus capacity and slot
counts. It never prints the endpoint, SNI, CA bundle, local paths, or
credentials.

The managed authentication package can safely read a future single-use
enrollment credential from an explicitly selected absolute owner-only file.
It accepts one canonical credential with an optional terminal LF or CRLF, does
not accept credentials through argv or environment variables, and never
deletes the source file implicitly. No CLI enrollment command is exposed until
the real Substrate broker adapter is available.
