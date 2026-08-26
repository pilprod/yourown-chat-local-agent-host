# Repository guidance

This repository contains the YourOwn.Chat Local Agent Host: a small Go service
that translates A2A requests into authenticated local Codex and Claude Code CLI
sessions. These instructions apply to the entire repository.

## Design invariants

- Keep `127.0.0.1:8787` as the default listener.
- Require a Bearer token for every non-loopback listener or public URL, and
  require HTTPS for non-loopback public URLs.
- Keep the workspace fixed at process startup. Do not accept a workspace path
  from an A2A request.
- Never read, copy, log, or persist OpenAI, ChatGPT, Anthropic, Codex, or Claude
  credentials. Authentication belongs to the installed local clients.
- Never log Bearer tokens, prompts, agent responses, session identifiers, or
  process output unless an explicit, security-reviewed diagnostic mode is
  introduced.
- Preserve durable idempotency and process-group cancellation semantics.
- Include normalized request execution options in the idempotency identity.
- Pin model and effort to an A2A `contextId`; keep speed as a per-turn option.
- Advertise only validated model/effort/speed combinations in Agent Cards.
- Protect persistent state and temporary files with owner-only permissions.
- Never pass Agent Host Bearer-token variables to Codex or Claude processes.
- Scale with isolated stateful slots. Never share a workspace, state file, or
  CLI-auth home between running replicas.
- Treat A2A v1 as the primary interface. Keep v0.3 behavior isolated as a
  compatibility surface.

## Configuration compatibility

- New host configuration uses canonical `AGENT_HOST_*` variables.
- Existing `BRIDGE_*` variables are compatibility aliases and must remain lower
  precedence than their corresponding canonical variables.
- `CODEX_*` and `CLAUDE_*` variables configure their respective local clients.
- `AGENT_HOST_INSTANCE_ID` identifies one stateful slot and must remain stable
  for the lifetime of its state and CLI-auth volumes.
- Update README configuration and endpoint tables whenever the public
  configuration or A2A surface changes.

## Change workflow

1. Keep changes focused and avoid unrelated refactors.
2. Add or update tests for behavior changes. Tests must use fake executables or
   adapters and must not require an authenticated Codex or Claude installation.
3. Run the required checks:

   ```bash
   go test ./...
   go vet ./...
   go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...
   ```

4. Do not commit binaries, local state, worktrees, credentials, tokens, or
   generated tunnel configuration.

Use the Go version declared in `go.mod`. Keep dependencies minimal and justify
new runtime dependencies in the pull request. Do not weaken listener, URL,
token-length, filesystem-permission, workspace, timeout, or cancellation checks
to make a test pass.

## Security-sensitive changes

Changes to authentication, network exposure, command construction, process
termination, filesystem boundaries, session persistence, or Agent Card URLs are
security-sensitive. Document their threat-model impact and include negative
tests. Follow the private reporting process in `SECURITY.md` for suspected
vulnerabilities; do not open a public issue containing exploit details.
