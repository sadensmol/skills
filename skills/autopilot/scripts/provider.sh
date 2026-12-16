#!/usr/bin/env bash
# Print the OpenCode provider of the calling session: the provider of the model it runs on. OpenCode sets
# OPENCODE_SESSION_ID in the shell of each session, and a model switch in the session changes the stored model.
# A session with no stored model (one made through the API without a model, such as an OpenAI control room of
# `autopilot opencode`) runs on the model of its agent, else on the default model of the config (OpenCode 2.5.1,
# session/runner/model.ts): the provider comes from that chain, read at the session's own location. The agent is
# the session's, else the config's default_agent, else build. A cold location lists its agents some seconds after
# its config, so the agent read waits for the agent; the default model of the location is not read, since before
# its catalog settles it answers the model of the latest session anywhere.
# The background service reads every session, also one of a private server; where no service answers (a box), a
# standalone server reads the same store. The password of a private server is not theirs, so it does not go along.
# It prints nothing and fails when it cannot tell: the caller never records a guess. A failed read of the config or
# of the agent fails the detection; only an agent that has no model goes on to the config's default model.
# --record FILE writes the provider to FILE instead, only after the detection succeeded, and replaces FILE at once:
# a failed detection leaves the previous record as it was.
set -euo pipefail
record=""
if [ "${1:-}" = --record ]; then record="${2:?--record needs a file}"; fi
id="${OPENCODE_SESSION_ID:-}"
[ -n "$id" ] || { echo "autopilot: the calling session is no OpenCode session (OPENCODE_SESSION_ID is empty)" >&2; exit 1; }
[[ "$id" =~ ^[A-Za-z0-9_]+$ ]] || { echo "autopilot: OPENCODE_SESSION_ID is no session id" >&2; exit 1; }
api() { # [--standalone] [-H header] METHOD PATH
  env -u OPENCODE_PASSWORD -u OPENCODE_SERVER_PASSWORD opencode api "$@" 2>/dev/null
}
# config_model READER... : the providerID of the config's default model, from the last config document that sets one
config_model() {
  jq -r '[.[]? | .info.model? // empty] | last // empty
    | if type == "string" then split("/")[0] elif type == "object" then (.providerID // empty) else empty end' 2>/dev/null
}
# detect [--standalone]: the provider, or nothing when a read fails
detect() {
  local session provider dir header agent config reply i polls="${PROVIDER_AGENT_POLLS:-20}"
  session="$(api "$@" GET "/api/session/$id")" || return 0
  provider="$(jq -r '.data.model.providerID // empty' <<<"$session" 2>/dev/null)" || return 0
  if [ -n "$provider" ]; then printf '%s' "$provider"; return 0; fi
  dir="$(jq -r '.data.location.directory // empty' <<<"$session" 2>/dev/null)" || return 0
  [ -n "$dir" ] || return 0
  header="x-opencode-directory:$(jq -rn --arg d "$dir" '$d | @uri')"
  config="$(api "$@" -H "$header" GET /api/config)" || return 0
  agent="$(jq -r '.data.agent // empty' <<<"$session" 2>/dev/null)" || return 0
  [ -n "$agent" ] || agent="$(jq -r '[.[]? | .info.default_agent? // empty] | last // "build"' <<<"$config" 2>/dev/null)" || return 0
  [[ "$agent" =~ ^[A-Za-z0-9._-]+$ ]] || return 0
  for i in $(seq "$polls"); do
    if reply="$(api "$@" -H "$header" GET "/api/agent/$agent")"; then break; fi
    # only a missing agent waits: the location may still load its agents
    [ "$(jq -r '._tag? // empty' <<<"$reply" 2>/dev/null)" = AgentNotFoundError ] || return 0
    [ "$i" = "$polls" ] && return 0
    sleep "${PROVIDER_AGENT_WAIT:-0.5}"
  done
  provider="$(jq -er '.data | objects | .model.providerID // ""' <<<"$reply" 2>/dev/null)" || return 0
  [ -n "$provider" ] || provider="$(config_model <<<"$config")"
  printf '%s' "$provider"
}
provider="$(detect)"
[ -n "$provider" ] || provider="$(detect --standalone)"
[[ "$provider" =~ ^[a-z0-9-]+$ ]] || { echo "autopilot: cannot read the provider of OpenCode session $id" >&2; exit 1; }
if [ -z "$record" ]; then printf '%s\n' "$provider"; exit 0; fi
tmp="$(mktemp "$record.XXXXXX")"
printf '%s\n' "$provider" > "$tmp" && mv -f "$tmp" "$record" || { rm -f "$tmp"; echo "autopilot: cannot write $record" >&2; exit 1; }
