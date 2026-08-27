# client-local authority boundary

`client-local` separates who controls a local agent from how that agent is
launched:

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

## Managed doctor, prepare, provider login, enrollment, and connection surfaces

Validate the local capacity and trusted cluster profile without contacting the
cluster:

```bash
client-local managed doctor \
  --config /absolute/private/path/managed.json \
  --cluster-profile /absolute/private/path/cluster.json
```

Materialize the local directory layout only after the device owner explicitly
selects both local documents:

```bash
client-local managed prepare \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json
```

Prepare authoritatively binds the exact config plan to runtime-policy v1 before
filesystem access. It creates or validates each capacity root, `slots` and
`workspaces` root, per-slot directory and `slot/home`, per-slot workspace,
provider-home base, and derived per-slot provider home. Newly created
directories use mode `0700`. Existing private targets must already be
current-owner mode `0700`; an existing workspace may additionally expose read
or execute access, but must grant owner `rwx` and must not be group/world
writable. Every path component is opened without following symlinks. Existing
ancestors must be owned by the current user or root and cannot be group/world
writable unless protected by the sticky bit. Distinct owner paths that resolve
to one filesystem directory identity are rejected rather than sharing a slot or
provider boundary on an aliased filesystem.

The operation is idempotent and uses descriptor-relative traversal plus a final
identity and permission recheck. It never enumerates, reads, copies, validates,
or authenticates provider credentials already present below a provider home. It
does not load a ClusterProfile, receive desired state, probe executables, start a
runtime, enroll, or contact the Broker. `doctor`, `enroll`, and `connect` do not
invoke it implicitly. If a later path fails validation or the process is
interrupted, already-created safe directories remain; prepare performs no
rollback, deletion, chmod, or replacement, and a corrected invocation can be
retried.

Authenticate each prepared native slot only through the explicit owner command:

```bash
client-local managed provider login \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json \
  --slot codex-native-0000
```

This command repeats authoritative config load, plan construction, policy load,
and binding before selecting the exact slot. It accepts no ClusterProfile,
Broker, state-root, workspace, provider-home, executable, launcher, or container
override. `prepare`, `enroll`, and `connect` never invoke it automatically.
Only a native slot is accepted; Docker authentication remains part of the
separate, currently release-blocked container authority.

Enroll once with a single-use credential supplied only through an owner-only
file:

```bash
client-local managed enroll \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json \
  --cluster-profile /absolute/private/path/cluster.json \
  --state-root /absolute/private/path/registration \
  --enrollment-token-file /absolute/private/path/enrollment-token
```

The capacity config and runtime policy are required during enrollment so the
owner-supplied and resolved registration roots can both be proven disjoint from
every capacity, slot, workspace, and provider-home root before any durable
credential is written. Enrollment then performs one TLS-authenticated Broker
RPC, persists the returned registration identity, refresh credential, and
exact slot-policy projection
atomically, and never retries an uncertain single-use exchange. It does not
delete the input token file; the owner decides when to remove it after checking
the command outcome. If durable enrollment succeeded but closing the Broker
client or releasing the local lease reports an error, the CLI still prints the
stored outcome, emits an explicit `do not retry` cleanup warning, and exits
successfully; process exit releases any remaining descriptors.

After enrollment, start one long-lived managed provider session explicitly:

```bash
client-local managed connect \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json \
  --cluster-profile /absolute/private/path/cluster.json \
  --state-root /absolute/private/path/registration
```

`connect` is wired for native capacities. It acquires the durable registration
lease before minting a session and retains that lease across the complete
Broker stream and post-stream controller `Drain`; only then are the Broker
client and registration lease released. It opens one outbound session and has
no automatic reconnect loop. Any terminal stream, binding, or drain result is
returned to the operator, who must decide whether and when to invoke `connect`
again. A Docker capacity fails closed in the local runtime-policy binding before
the Broker connection is opened.

This command wiring is locally implemented and tested. It is not evidence that
a particular Substrate deployment, kagent integration, or Temporal workflow has
passed cluster end-to-end validation.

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
configuration stays in private per-slot homes and remains owned by the user and
provider CLI. Managed Codex forces file-backed per-slot authentication; Claude
OAuth on macOS remains in the current user's shared Keychain. Cluster-owned
execution desired state arrives only over the
authenticated Substrate assignment channel; it is never inferred from this
owner document. The old v2 and earlier shapes are rejected rather than
reinterpreted.

## Runtime policy v1 and per-slot provider login

The runtime policy is a second, explicitly selected owner-only document. It is
not part of the capacity advertisement or any cluster message: it maps each
capacity ID to exact local executable, image, provider-home, readiness, and stop
authority. BYD does not load it. The production native shape is exactly:

```json
{
  "version": "v1",
  "capacities": [
    {
      "id": "codex-native",
      "launcher": "native",
      "image": "registry.example.com/yourown-chat/client-local@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "providerHome": "/absolute/private/path/provider-homes/codex",
      "stopTimeoutSeconds": 45,
      "native": {
        "runtimeExecutable": "/absolute/path/to/client-local",
        "providerExecutable": "/absolute/path/to/codex",
        "fixedArgs": ["managed", "runtime", "serve"],
        "readinessPortBase": 18080
      }
    }
  ]
}
```

Every key shown is required and unknown or duplicate keys are rejected.
Capacity IDs must be sorted and must correspond one-for-one with the capacity
plan; the launchers must also match. `image` is an exact SHA-256-pinned identity
that the cluster activation must repeat, even for a native process. Executable
paths and `providerHome` must be absolute normalized non-root paths.
Provider-home roots must not overlap one another or any managed capacity root,
and executables must remain outside every agent-writable capacity and provider
boundary. `stopTimeoutSeconds` is between 1 and 300. For production native
binding, `fixedArgs` must be exactly
`["managed", "runtime", "serve"]`; `--listen` and the derived loopback address
are appended by the binder. `readinessPortBase + slot ordinal` must stay within
the TCP port range and must not collide with another capacity.

The v1 parser also defines an exact Docker variant, replacing `native` with:

```json
{
  "docker": {
    "dockerExecutable": "/usr/local/bin/docker",
    "network": "bridge"
  }
}
```

That schema reserves owner authority without making Docker available through
production `managed connect`; the native-only binder rejects it until the
release blockers below are resolved.

`providerHome` is a base directory, not a shared login directory. Binding and
the explicit prepare command append the deterministic slot ID, so the example
derives `/absolute/private/path/provider-homes/codex/codex-native-0000`, then
`codex-native-0001`, and so on. After prepare succeeds, authenticate every
native slot before allowing it to run:

```bash
client-local managed provider login \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json \
  --slot codex-native-0000
```

For Codex, the command starts the exact owner-pinned executable as `codex login`,
sets `CODEX_HOME` to only that derived per-slot directory, and forces
`cli_auth_credentials_store="file"`. Every later managed Codex new or resumed
turn repeats the same override, while bundled model-catalog discovery remains
credential-free. This prevents the CLI's `auto` setting from selecting a shared
OS keyring and keeps the slot credential in `CODEX_HOME/auth.json`. The normal
browser callback flow and the file/keyring behavior are documented by
[OpenAI](https://learn.chatgpt.com/docs/auth). On a headless device, the owner
may explicitly append `--device-auth`; it invokes `codex login --device-auth`,
which OpenAI documents as a beta flow. The command does not infer headless mode
or enable device auth automatically.

The login child receives the operator's terminal streams directly. It permits
only validated `CODEX_CA_CERTIFICATE`, `SSL_CERT_FILE`, and `SSL_CERT_DIR` paths,
plus a small terminal, locale, and network allowlist. It never inherits
`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `CODEX_ACCESS_TOKEN`, Claude OAuth
variables, Agent Host tokens, `KAGENT_*`, or managed activation values.

For a Claude capacity, select its exact slot through the same command:

```bash
client-local managed provider login \
  --config /absolute/private/path/managed.json \
  --runtime-policy /absolute/private/path/runtime-policy.json \
  --slot claude-native-0000
```

That starts the owner-pinned executable as `claude auth login` with the exact
per-slot `CLAUDE_CONFIG_DIR`; `--device-auth` is rejected for Claude. On Linux,
Claude stores `.credentials.json` below that config directory. On macOS,
however, Claude stores OAuth credentials in the current user's Keychain, so
multiple managed Claude slots under the same OS user share that Keychain
identity even though their config directories remain separate. The CLI emits
this warning before starting a macOS Claude login. Strong Claude credential
isolation on macOS therefore requires separate OS users or another Anthropic-
supported identity boundary. This local authorization flow does not claim or
grant permission to redistribute a Claude-preinstalled image; Anthropic
commercial terms remain a separate release gate. See Anthropic's
[CLI reference](https://code.claude.com/docs/en/cli-usage) and
[team authentication guidance](https://code.claude.com/docs/en/team).

Provider stdout and stderr remain attached to the terminal and are never
captured, parsed, or included in returned errors. The host validates only
prepared directory and executable metadata and never enumerates or opens the
provider-home contents. `CODEX_HOME/auth.json` contains access tokens and must
remain a password-equivalent mode-`0600` secret: never inspect, commit, copy,
log, paste into a ticket, or share it. The controller later exposes only the
selected provider home to its provider process; it never performs OAuth, copies
a login, or shares a file-backed provider home between replicas. Missing,
symlinked, foreign-owned, or writable-by-other homes and executables fail
closed.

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
There is no insecure mode and no Cloudflare dependency: this is a
cluster-neutral TLS transport contract, not a tunnel-vendor integration. Both
the cluster profile and capacity config must be owner-only, stable, regular
non-symlink files below safe parent directories.

The managed Broker transport derives `host:port`, the verified TLS server name,
and a fresh TLS configuration directly from that normalized profile. It always
requires server-authenticated TLS 1.2 or newer. `system-roots` delegates only
to the operating-system root store; `inline-ca` constructs a private root pool
from the validated bundle. Returned TLS values do not alias the trusted profile,
and transport formatting/JSON paths redact the endpoint, SNI, and trust
material. The connection value itself carries no credential; the Broker
adapter adds short-lived credentials only as gRPC authorization metadata.

`client-local` connects only to the Substrate Broker described by that profile;
it does not expose a Temporal endpoint or accept a direct Temporal connection.
Where Temporal participates in cluster orchestration, Temporal communicates
with kagent. Kagent and the cluster-side provider path then use Substrate to
reach the client's outbound Broker session. No client-side Cloudflare component
is required by that flow.

Durable registration state is v3 and atomically binds the cluster profile ID,
its exact revision, the refresh credential, and the immutable server-issued
slot-policy projection. State v2 and earlier is rejected rather than migrated;
changing the trusted endpoint, SNI, CA, or enrollment policy requires an
explicit re-enrollment/recovery decision. Minted sessions must repeat the exact
persisted policy or the client destroys the session grant and fails closed.

`client-local managed connect` sends a sorted protocol-v2 `ConnectHello`,
consumes one short-lived session grant, and serves broker-opened
`EXECUTION_GRPC` and `ACTOR_INGRESS` channels through bounded,
generation-fenced byte transports. The local Herder accepts only digest-pinned,
command-free Codex/Claude workload specs with the two declarative kagent JSON
values; snapshot operations are explicitly unsupported. After Broker `Ready`,
the production binding uses its exact `session_generation` to construct every
advertised native slot controller and installs both acceptors. Stream shutdown
cancels active channels and drains those controllers before `connect` returns.
There is deliberately no automatic reconnect or generation rollover inside one
invocation.

The internal managed runtime controller now provides the launcher boundary
behind that Herder. It is bound to one advertised slot and one provider-session
generation. Exact concurrent starts/stops join the in-flight operation, while a
different Actor or activation cannot affect the active runtime. An exact Run
retry rechecks native liveness or the exact Docker state, nonce, and readiness;
an exited container is never reported as running. A start is not
accepted until the fixed loopback `/readyz` endpoint succeeds within 30
seconds and echoes the random per-launch nonce in
`X-YourOwn-Chat-Readiness-Token`; an unrelated or stale loopback service cannot
commit readiness. Every readiness TCP connection writes the mandatory managed
transport preamble before HTTP bytes, so an unauthenticated caller cannot reach
the readiness handler. The generation value is the Broker Ready
`session_generation`, never a local process counter. Production
`managed connect` constructs the controllers only after Ready supplies that
generation, and its session-owned shutdown callback calls `Drain` before the
registration lease is released. An owner-only advisory lock serializes the slot
across client-local processes for the entire controller lifetime; ordinary Stop
does not release it, while Drain permanently fences new starts and releases it.
Docker controller code also removes exactly labelled older generations before a
new launch, although the production connection binding currently rejects
Docker capacities.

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
selected provider identity must already be authorized by the owner; the
controller neither performs OAuth nor copies credentials. Codex uses its
file-backed private home, Linux Claude uses its config-home credential file,
and macOS Claude uses the current user's shared Keychain identity. Only the
selected provider home is exposed to the child. A host-process crash
can still leave a native child group without a durable, safely verifiable
owner lease; managed native launch is therefore not restart-safe until that
lease/supervisor contract is implemented. The loopback nonce prevents a new
controller from falsely accepting the orphan as its own, but does not terminate
it.

For `docker`, the activation image must exactly equal the owner's single
digest-pinned image mapping, and that exact digest must already exist in the
selected Docker daemon.
The controller uses `docker container create` directly with a deterministic
slot/generation name, ownership, activation, and readiness labels, the explicit
`bridge` network, a random host-loopback-published readiness port, and exact
CPU/memory flags. Only an effective local Unix-socket Docker daemon is accepted;
ambient remote hosts and contexts fail before lifecycle mutation. Containers
run as the non-root local owner UID/GID, are read-only, capability-free,
no-new-privileges, PID-bounded, and get only bounded tmpfs scratch paths. A
root-run controller is rejected rather than launching a root container.
Workload volumes, host mounts, host networking, mutable tags, and cluster
commands remain unsupported. The exact config, Agent Card, and activation
digest are written into one generation-scoped owner-only directory and mounted
read-only at `/run/yourown-chat`. The transport nonce is written separately and
mounted read-write at `/run/yourown-chat-secret`; the runtime consumes and
unlinks it before readiness or provider startup. No managed value is supplied
through `--env`, `--env-file`, Docker CLI environment, or container
`Config.Env`. Recovery rejects legacy env-based containers and any extra,
swapped, or wrong-read/write mount. Stop verifies labels, image, mounts, and
tmpfs policy before it stops or removes a container. The transient input
directories are removed only after definitive container removal and retained
with the lease while an issued create remains uncertain. Before create, the
controller durably records an owner-only,
canonical launch lease containing the exact slot, Broker generation,
activation, local policy digest, and unpredictable readiness nonce. A fresh
controller never adopts an existing same-generation container from
self-declared labels alone; recovery additionally requires that durable lease,
the exact container identity, and the nonce held by the runtime. Generation
replacement drains an exactly labelled stale container and its lease before
creating the new one.

`/run/yourown-chat-secret` is read-write so the runtime can consume and unlink
the one-shot token, but Docker cannot revoke that bind after startup. The
provider process shares the container UID and could therefore write unbounded
data into the host-backed directory after consume. Post-removal cleanup
quarantines the exact direct-child directories and recursively removes
untrusted entries without following symlinks, which prevents cleanup self-DoS
and external-target deletion, but it cannot prevent host-filesystem exhaustion
while the container is running. This is a known P1 release blocker: managed
Docker is trusted-runtime-only until the file contract is replaced by a bounded
one-shot bootstrap channel that leaves no long-lived host-write capability.

The cached owner-mapped image is also rejected if its Dockerfile declares any
`VOLUME`, because that would create writable anonymous storage outside the
bounded tmpfs policy. It must declare the exact image ABI label
`dev.yourown-chat.managed-runtime-contract=v1`. The controller ignores the
image's default command: it fixes `/usr/bin/tini` as the entrypoint and invokes
`/usr/local/bin/client-local managed runtime serve --listen 0.0.0.0:8081
--container` as a direct argv with no shell. Both the effective entrypoint and
command are rechecked from container inspection before adoption or removal.

The currently published Agent Host image is BYD-only: it builds
`local-agent-host`, defaults to that binary, and does not contain the certified
`client-local` managed-runtime ABI. It therefore lacks the contract label and
is rejected before input, lease, or container mutation. Managed Docker remains
release-blocked until a separate digest-pinned image is built, tested, labelled,
and selected by the owner's exact `DockerConfig.Image` mapping. Neither the
cluster nor `WorkloadSpec` can select or override this command contract.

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

The fixed input mounts are controller-owned implementation details; no path or
mount option can arrive through `WorkloadSpec`. The published 8081 listener is
protected before HTTP/h2c parsing by the same per-activation transport preamble
used by readiness and A2A dials. Direct unauthenticated HTTP and gRPC traffic is
rejected before a handler can observe it.

Skills, MCP grants, memory references, plugins, and shared-agent declarations
still fail closed in the local controller. They will be accepted only after
their immutable artifact, memory, and authenticated relay materializers are
connected; no placeholder files, implicit local MCP endpoints, or fake
capabilities are produced.

The controller implements `ActorRuntimeDialer` using the activation's exact
loopback A2A endpoint: the owner-configured native host/port or Docker's resolved
host mapping for container port 8081. Admission and post-dial checks fence slot,
Broker generation, activation digest, endpoint, and nonce. It performs one TCP
dial, writes the preamble, returns the original half-close-capable TCP
connection, and never reconnects to a replacement runtime. Empty, starting,
stopping, unhealthy, or draining slots fail without a network dial. After
Broker Ready, `managed connect` installs this dialer as the `ACTOR_INGRESS`
acceptor for every advertised native slot.

## What doctor proves

`managed doctor` proves only that:

- the owner config is syntactically strict and owner-only;
- the cluster profile has a strict HTTPS endpoint and explicit TLS trust;
- every advertised runtime and local launcher policy is supported;
- the single-registration advertised-slot bound is respected;
- slot expansion and private local slot/workspace paths are deterministic.

It does **not** load or bind runtime-policy v1, create the configured capacity
root, receive or materialize cluster desired state, select or probe an
executable, check Codex/Claude login, start native or Docker launchers, contact
the Broker or kagent, or claim cluster/runtime readiness. Explicit `managed
prepare` performs only the owner-bound directory operation described above, and
`managed connect` separately performs native session operations; there is no
managed `run` or `scale` command. None of these commands by itself proves a
cluster end-to-end deployment.

Doctor prints only the cluster profile ID and revision plus capacity and slot
counts. It never prints the endpoint, SNI, CA bundle, local paths, or
credentials.

The managed authentication package safely reads a single-use
enrollment credential from an explicitly selected absolute owner-only file.
It accepts one canonical credential with an optional terminal LF or CRLF, does
not accept credentials through argv or environment variables, and never
deletes the source file implicitly. `client-local managed enroll` is the only
CLI path that consumes that value and passes it to the real Substrate Broker.
