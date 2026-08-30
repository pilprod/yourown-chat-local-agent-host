# Node-local runnerProfile v1

`materialize` is an authority-neutral internal boundary. It consumes one
explicitly selected, already trusted local profile and prepares an isolated
slot. It is not an A2A extension, a kagent runtime-profile wire format, or a
control-plane transport.

The strict JSON shape is:

```json
{
  "version": "v1",
  "profileId": "local-review",
  "revision": "sha256:<canonical-profile-digest>",
  "executables": [
    {
      "provider": "claude",
      "path": "/absolute/canonical/claude",
      "sha256": "sha256:<executable-digest>",
      "version": "exact trimmed --version stdout"
    },
    {
      "provider": "codex",
      "path": "/absolute/canonical/codex",
      "sha256": "sha256:<executable-digest>",
      "version": "exact trimmed --version stdout"
    }
  ],
  "instruction": {
    "content": "Trusted local instruction",
    "sha256": "sha256:<content-digest>"
  },
  "skills": [
    {
      "name": "review",
      "files": [
        {
          "path": "SKILL.md",
          "content": "# Review",
          "sha256": "sha256:<content-digest>"
        }
      ]
    }
  ],
  "mcpServers": []
}
```

Every field is required. Arrays and their contents are sorted and unique.
`revision` is SHA-256 of Go's compact JSON encoding of this typed document with
the `revision` value set to the empty string. Unknown and duplicate JSON fields
are rejected.

The v1 materializer creates owner-only paths under one private slot:

```text
<slot>/
  .runtime-profile.json
  home/
    .agents/skills/<skill>/...
  codex/
  claude/
    skills/<skill>/...
  runtime-profiles/<revision-hex>/
    profile.json
    instruction.md
    skills/<skill>/...
```

It does not discover, read, or copy the launching user's `~/.codex` or
`~/.claude`, and it has no profile fields for credentials, environment
variables, raw MCP headers, local MCP commands, or cluster Secret values.
Existing credential files inside dedicated slot auth homes are left untouched.
Executable version probes use a bounded timeout, a private working directory,
temporary empty homes, and a minimal sanitized environment inside the slot.
This is leakage reduction, not a filesystem sandbox: the executable is an
already locally approved, digest-pinned binary running under the user's OS
identity and can technically access the same files, Keychain, and sockets.
Docker or a dedicated OS identity is a stronger optional launcher boundary.
`client-local managed` v2 does not load this node-local document from its owner
capacity config; doing so would let the device owner replace cluster-owned
agent desired state.

`mcpServers` must be empty in v1. A future managed worker must map logical MCP
capabilities through a trusted local mapper or relay before this field can be
inhabited.

The immutable revision tree stores the trusted instruction, but this slice does
not inject it into a provider invocation or mutable auth home. Any future
managed-worker use must start from desired state received through the
authenticated cluster assignment channel, bind `Result.InstructionFile` with
an official invocation-scoped mechanism, and bind private homes and verified
executables to either a native or Docker launcher. BYD and managed control
authority remain mutually exclusive. Launcher choice (`native` or `docker`) is
orthogonal to that authority choice.
