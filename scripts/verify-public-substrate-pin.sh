#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "${repo_root}"

# The checker imports only the Go standard library. GOWORK=off prevents a
# developer workspace from satisfying the release gate, while -mod=readonly
# prevents the check itself from changing dependency state.
exec env GOWORK=off GOFLAGS=-mod=readonly \
  go run ./scripts/verify_public_substrate_pin.go "$@"
