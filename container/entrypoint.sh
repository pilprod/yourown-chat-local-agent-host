#!/bin/sh

set -eu
umask 077

if [ "$#" -eq 0 ]; then
  set -- /usr/local/bin/local-agent-host
fi

case "$1" in
  local-agent-host | /usr/local/bin/local-agent-host)
    if [ -n "${AGENT_HOST_BEARER_TOKEN:-}" ] && [ -n "${AGENT_HOST_BEARER_TOKEN_FILE:-}" ]; then
      echo "set only one of AGENT_HOST_BEARER_TOKEN or AGENT_HOST_BEARER_TOKEN_FILE" >&2
      exit 2
    fi

    bearer_token=${AGENT_HOST_BEARER_TOKEN:-}
    if [ -n "${AGENT_HOST_BEARER_TOKEN_FILE:-}" ]; then
      if [ ! -r "$AGENT_HOST_BEARER_TOKEN_FILE" ]; then
        echo "AGENT_HOST_BEARER_TOKEN_FILE is not readable" >&2
        exit 2
      fi
      bearer_token=$(cat "$AGENT_HOST_BEARER_TOKEN_FILE")
    fi

    if [ -z "$bearer_token" ]; then
      echo "AGENT_HOST_BEARER_TOKEN or AGENT_HOST_BEARER_TOKEN_FILE is required" >&2
      exit 2
    fi
    if [ "${#bearer_token}" -lt 32 ]; then
      echo "the agent host Bearer token must contain at least 32 printable characters" >&2
      exit 2
    fi
    unset bearer_token

    if [ -z "${AGENT_HOST_INSTANCE_ID:-}" ]; then
      echo "AGENT_HOST_INSTANCE_ID is required" >&2
      exit 2
    fi
    if [ "${#AGENT_HOST_INSTANCE_ID}" -gt 63 ]; then
      echo "AGENT_HOST_INSTANCE_ID must not exceed 63 characters" >&2
      exit 2
    fi
    case "$AGENT_HOST_INSTANCE_ID" in
      -* | *- | *[!a-z0-9-]*)
        echo "AGENT_HOST_INSTANCE_ID must be a lowercase DNS label" >&2
        exit 2
        ;;
    esac

    if [ -n "${AGENT_HOST_CONNECTOR_TOKEN_FILE:-}" ]; then
      if [ ! -r "$AGENT_HOST_CONNECTOR_TOKEN_FILE" ]; then
        echo "AGENT_HOST_CONNECTOR_TOKEN_FILE is not readable" >&2
        exit 2
      fi
      connector_token_copy=$(mktemp /tmp/agent-host-connector-token.XXXXXX)
      cp "$AGENT_HOST_CONNECTOR_TOKEN_FILE" "$connector_token_copy"
      chmod 600 "$connector_token_copy"
      AGENT_HOST_CONNECTOR_TOKEN_FILE=$connector_token_copy
      export AGENT_HOST_CONNECTOR_TOKEN_FILE
      unset connector_token_copy
    fi

    state_directory=$(dirname "${AGENT_HOST_STATE_FILE:-/var/lib/local-agent-host/sessions.json}")
    for writable_directory in \
      "${CODEX_HOME:-/home/agent/.codex}" \
      "${CLAUDE_CONFIG_DIR:-/home/agent/.claude}" \
      "$state_directory"
    do
      if [ ! -d "$writable_directory" ] || [ ! -w "$writable_directory" ]; then
        echo "required runtime volume is missing or not writable: $writable_directory" >&2
        exit 2
      fi
    done
    ;;
esac

exec "$@"
