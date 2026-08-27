# client-local authority boundary

`client-local` separates who controls a local agent from how that agent will
eventually be launched:

- `client-local byd ...` keeps the current device-owner authority and local A2A
  bridge behavior. It uses the same dispatcher as `agent-hostctl`.
- `client-local managed ...` gives lifecycle authority to an enrolled
  Substrate external Worker. Enrollment and the outbound authenticated
  provider session use Substrate's provider-neutral public protocol; the
  cluster still cannot choose local executables, paths, or launcher policy.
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

## Managed doctor and enrollment surfaces

Validate the local capacity and trusted cluster profile without contacting the
cluster:

```bash
client-local managed doctor \
  --config /absolute/private/path/managed.json \
  --cluster-profile /absolute/private/path/cluster.json
```

Enroll once with a single-use credential supplied only through an owner-only
file:

```bash
client-local managed enroll \
  --cluster-profile /absolute/private/path/cluster.json \
  --state-root /absolute/private/path/registration \
  --enrollment-token-file /absolute/private/path/enrollment-token
```

Enrollment performs one TLS-authenticated Broker RPC, persists the returned
registration identity, refresh credential, and exact slot-policy projection
atomically, and never retries an uncertain single-use exchange. It does not
delete the input token file; the owner decides when to remove it after checking
the command outcome.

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
and provider CLI. Cluster-owned execution desired state arrives only over the
authenticated Substrate assignment channel; it is never inferred from this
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

This domain layer itself performs no transport I/O, materialization, or process
operation. The Substrate adapter and local Herder are separate packages: they
authenticate the session, validate the exact slot assignment, and translate a
cold `Run`/`Terminate` lifecycle into a local controller. BYD does not call
this contract and remains unchanged.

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
material. The connection value itself carries no credential; the Broker
adapter adds short-lived credentials only as gRPC authorization metadata.

Durable registration state is v3 and atomically binds the cluster profile ID,
its exact revision, the refresh credential, and the immutable server-issued
slot-policy projection. State v2 and earlier is rejected rather than migrated;
changing the trusted endpoint, SNI, CA, or enrollment policy requires an
explicit re-enrollment/recovery decision. Minted sessions must repeat the exact
persisted policy or the client destroys the session grant and fails closed.

The internal Connect client sends a sorted protocol-v2 `ConnectHello`, consumes
one short-lived session grant, and serves broker-opened `EXECUTION_GRPC`
channels through a bounded, generation-fenced byte transport. The local Herder
accepts only digest-pinned, command-free Codex/Claude workload specs with the
two declarative kagent JSON values; snapshot operations are explicitly
unsupported. `ACTOR_INGRESS` is still rejected until the corresponding
provider-aware route from kagent is complete, so this slice deliberately does
not expose a managed long-running CLI command yet.

The internal managed runtime controller now provides the launcher boundary
behind that Herder. It is bound to one advertised slot and one provider-session
generation. Exact concurrent starts/stops join the in-flight operation, while a
different Actor or activation cannot affect the active runtime. An exact Run
retry rechecks native liveness or the exact Docker state, nonce, and readiness;
an exited container is never reported as running. A start is not
accepted until the fixed loopback `/readyz` endpoint succeeds within 30
seconds and echoes the random per-launch nonce in
`X-YourOwn-Chat-Readiness-Token`; an unrelated or stale loopback service cannot
commit readiness. The generation value is the Broker Ready
`session_generation`, never a local process counter. The session adapter must
construct the controller only after Broker Ready supplies that generation and
call `Drain` before discarding it or advancing generations. An owner-only
advisory lock serializes the slot across client-local processes for the entire
controller lifetime; ordinary Stop does not release it, while Drain permanently
fences new starts and releases it. Docker also removes exactly labelled older
generations before a new launch; native session-loss teardown still requires
the live controller and is an integration precondition for the eventual
managed command.

Terminate validates the complete immutable WorkloadSpec projection as
strictly as Run. A fresh Herder process never treats `current == nil` as proof
that the runtime is absent: the controller must recovery-stop the exact
termination identity first. The Docker lease records a separate termination
digest for the fields available in both Run and Terminate and makes that path
idempotent. Native recovery-stop intentionally returns lifecycle-unknown until
a durable process identity/supervisor exists.

For `native`, the local owner maps one digest-pinned workload image identity to
one absolute executable, fixed argv, workspace, private provider homes, and a
fixed loopback readiness URL. The executable is invoked directly, without a
shell, and termination targets its complete process group. Native CPU or memory
limits are rejected because this launcher does not yet enforce them. The slot,
workspace, and provider-home directories must be owned by the current user,
must not be group/world writable, and must have a safe parent chain. The
`codex` or `claude` private home must already contain a valid owner-created
provider login; the controller neither performs OAuth nor copies credentials.
Only the selected provider home is exposed to the child. A host-process crash
can still leave a native child group without a durable, safely verifiable
owner lease; managed native launch is therefore not restart-safe until that
lease/supervisor contract is implemented. The loopback nonce prevents a new
controller from falsely accepting the orphan as its own, but does not terminate
it.

For `docker`, the activation image must exactly equal the owner's single
digest-pinned image mapping, and that exact digest must already exist in the selected Docker daemon.
The controller uses `docker container create` directly with a deterministic
slot/generation name, ownership, activation, and readiness labels, the explicit
`bridge` network, a random host-loopback-published readiness port, and exact
CPU/memory flags. Only an effective local Unix-socket Docker daemon is accepted; ambient
remote hosts and contexts fail before lifecycle mutation. Containers are
non-root, read-only, capability-free, no-new-privileges, PID-bounded, and get
only bounded tmpfs scratch paths.
Workload volumes, host mounts, host networking, mutable tags, and cluster
commands remain unsupported. The two declarative JSON values travel through a
temporary owner-only env file, not Docker CLI argv, and that file is removed
after create. Stop verifies labels and image before it stops or removes a
container. Before create, the controller durably records an owner-only,
canonical launch lease containing the exact slot, Broker generation,
activation, local policy digest, and unpredictable readiness nonce. A fresh
controller never adopts an existing same-generation container from
self-declared labels alone; recovery additionally requires that durable lease,
the exact container identity, and the nonce held by the runtime. Generation
replacement drains an exactly labelled stale container and its lease before
creating the new one.

The cached owner-mapped image is also rejected if its Dockerfile declares any
`VOLUME`, because that would create writable anonymous storage outside the
bounded tmpfs policy. Building and certifying the release image's default
ENTRYPOINT/CMD remains an image-pipeline integration responsibility; the
cluster cannot override either through WorkloadSpec.

If the Docker CLI loses the result of an already-issued `create`, the
controller retains the exact activation and Herder termination authority. It
may reconcile and remove a container if it appears, but a missing name is never
treated as proof that the daemon cannot materialize it later. Repeated Run and
Terminate calls consequently remain fail-closed with lifecycle-unknown until
the side effect becomes observable; an explicit daemon-reset/operator recovery
contract is still required for the permanently-absent case. An owner-only slot
lock and a scan of every older-generation lease prevent a new Broker generation
from bypassing such an uncertain create; an older `creating` lease with no
observable container blocks launch until exact reconciliation or explicit
operator recovery.

Because host mounts and named volumes are intentionally not part of this slice,
the managed Docker launcher does not yet receive persistent `CODEX_HOME`,
`CLAUDE_CONFIG_DIR`, workspace, or runtime-state storage. The public image also
contains no provider credential. Subscription-authenticated Codex/Claude work
in Docker is therefore a release-blocking integration gap until an
owner-controlled, image-allowlisted mount policy is added; such mounts must
never be accepted from `WorkloadSpec`.

The Docker env file in this slice carries the two validated kagent JSON values
and the readiness nonce. Although it never enters Docker CLI argv or the CLI
process environment and container logging is disabled, Docker persists that
payload in container `Config.Env`; this is not a release-safe instruction
transport. The runtime-side activation fence additionally needs the exact
activation identity. The integration slice must replace those payload env
values with owner-only per-activation files on fixed read-only mounts (and make
the runtime consume file-or-env during migration) before connecting managed
Docker; it must not expose an operator-selected mount through `WorkloadSpec`.
Likewise, the published 8081 listener is not considered connected or
release-safe until the runtime preamble is mandatory for both readiness and
A2A dials and unauthenticated connections are proven unable to reach HTTP or
gRPC handlers; the response-only readiness echo in this slice is not request
authentication for Docker's bridge network.

Skills, MCP grants, plugins, and shared-agent declarations still fail closed in
the local controller. They will be accepted only after their immutable artifact
and authenticated relay materializers are connected; no placeholder files or
fake capabilities are produced.

The controller also does not implement `ACTOR_INGRESS` or an
`ActorRuntimeDialer`. The next integration must publish the activation's exact
loopback A2A endpoint (native configured host/port or Docker's resolved host
mapping for container port 8081) as an activation-scoped lease. A dial already
in progress must remain fenced to slot, Broker generation, activation digest,
and launch nonce and must fail rather than reconnect to a replacement runtime.

## What doctor proves

`managed doctor` proves only that:

- the owner config is syntactically strict and owner-only;
- the cluster profile has a strict HTTPS endpoint and explicit TLS trust;
- every advertised runtime and local launcher policy is supported;
- the single-registration advertised-slot bound is respected;
- slot expansion and private local slot/workspace paths are deterministic.

It does **not** create the configured capacity root, receive or materialize cluster
desired state, select or probe an executable, check Codex/Claude login, start
native or Docker launchers, contact kagent, or claim cluster/runtime readiness.
There are intentionally no managed `run`, `connect`, or `scale` placeholders
in this slice. Those actions will be exposed only after the provider-neutral
Substrate lifecycle and actor-ingress path are wired end to end.

Doctor prints only the cluster profile ID and revision plus capacity and slot
counts. It never prints the endpoint, SNI, CA bundle, local paths, or
credentials.

The managed authentication package safely reads a single-use
enrollment credential from an explicitly selected absolute owner-only file.
It accepts one canonical credential with an optional terminal LF or CRLF, does
not accept credentials through argv or environment variables, and never
deletes the source file implicitly. `client-local managed enroll` is the only
CLI path that consumes that value and passes it to the real Substrate Broker.
