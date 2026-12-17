#!/usr/bin/env bash
# Print the OpenCode provider (or full model with --model) of the calling session. OpenCode sets
# OPENCODE_SESSION_ID in the shell of each session, and a model switch in the session changes the stored model.
# A session with no stored model (one made through the API without a model, such as an OpenAI control room of
# `autopilot opencode`) runs on the model of its agent, else on the default model of the config (OpenCode 2.5.1,
# session/runner/model.ts): the model comes from that chain, read at the session's own location. The agent is
# the session's, else the config's default_agent, else build. A cold location lists its agents some seconds after
# its config, so the agent read waits for the agent; the default model of the location is not read, since before
# its catalog settles it answers the model of the latest session anywhere.
# The background service reads every session, also one of a private server; where no service answers (a box), a
# standalone server reads the same store. The password of a private server is not theirs, so it does not go along.
# It prints nothing and fails when it cannot tell: the caller never records a guess. A failed read of the config or
# of the agent fails the detection; only an agent that has no model goes on to the config's default model.
# --record FILE writes the provider to FILE, --record-model FILE writes provider/model[#variant] to FILE, and
# --record-session FILE writes OPENCODE_SESSION_ID to FILE, only after detection succeeded, replacing atomically.
set -euo pipefail
print_model=0 record="" record_model="" record_session=""
while [ $# -gt 0 ]; do
  case "$1" in
    --model) print_model=1; shift ;;
    --record) record="${2:?--record needs a file}"; shift 2 ;;
    --record-model) record_model="${2:?--record-model needs a file}"; shift 2 ;;
    --record-session) record_session="${2:?--record-session needs a file}"; shift 2 ;;
    *) echo "usage: provider.sh [--model] [--record FILE] [--record-model FILE] [--record-session FILE]" >&2; exit 2 ;;
  esac
done
id="${OPENCODE_SESSION_ID:-}"
[ -n "$id" ] || { echo "autopilot: the calling session is no OpenCode session (OPENCODE_SESSION_ID is empty)" >&2; exit 1; }
[[ "$id" =~ ^[A-Za-z0-9_]+$ ]] || { echo "autopilot: OPENCODE_SESSION_ID is no session id" >&2; exit 1; }
api() { # [--standalone] [-H header] METHOD PATH
  env -u OPENCODE_PASSWORD -u OPENCODE_SERVER_PASSWORD opencode api "$@" 2>/dev/null
}
# format_model: reads a model object ({providerID, id|model, variant?}) or string ("p/m[#v]") from stdin and emits
# provider/model[#variant] (omitting variant when empty or "default").
format_model() {
  jq -r 'if type == "string" then .
    elif type == "object" and (.providerID // "") != "" and ((.id // .model // "") != "") then
      "\(.providerID)/\(.id // .model)\(if (.variant // "") != "" and .variant != "default" then "#\(.variant)" else "" end)"
    else empty end' 2>/dev/null
}
# config_model READER... : the default model of the config, from the last config document that sets one
config_model() {
  jq -c '[.[]? | .info.model? // empty] | last // empty' 2>/dev/null | format_model
}
# detect [--standalone]: prints provider<TAB>model, or nothing when a read fails
detect() {
  local session model provider dir header agent config reply i polls="${PROVIDER_AGENT_POLLS:-20}"
  session="$(api "$@" GET "/api/session/$id")" || return 0
  model="$(jq -c '.data.model? // empty' <<<"$session" 2>/dev/null | format_model)" || return 0
  if [ -n "$model" ]; then printf '%s\t%s' "${model%%/*}" "$model"; return 0; fi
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
  model="$(jq -ce '.data | objects | .model? // empty' <<<"$reply" 2>/dev/null | format_model)" || true
  # an agent read that errored or lacked .data already failed above via `jq -e` on `.data | objects`
  jq -e '.data | objects' <<<"$reply" >/dev/null 2>&1 || return 0
  [ -n "$model" ] || model="$(config_model <<<"$config")"
  [ -n "$model" ] || return 0
  printf '%s\t%s' "${model%%/*}" "$model"
}
detected="$(detect)"
[ -n "$detected" ] || detected="$(detect --standalone)"
provider="${detected%%$'\t'*}"
model="${detected#*$'\t'}"
[[ "$provider" =~ ^[a-z0-9-]+$ ]] || { echo "autopilot: cannot read the provider of OpenCode session $id" >&2; exit 1; }
[[ "$model" =~ ^[a-z0-9-]+/[^#[:space:]]+(#[^[:space:]]+)?$ ]] || { echo "autopilot: cannot read the model of OpenCode session $id" >&2; exit 1; }
write_atomic() {
  local path="$1" val="$2" tmp
  mkdir -p "$(dirname "$path")"
  tmp="$(mktemp "$path.XXXXXX")"
  printf '%s\n' "$val" > "$tmp" && mv -f "$tmp" "$path" || { rm -f "$tmp"; echo "autopilot: cannot write $path" >&2; exit 1; }
}
if [ -n "$record" ]; then write_atomic "$record" "$provider"; fi
if [ -n "$record_model" ]; then write_atomic "$record_model" "$model"; fi
if [ -n "$record_session" ]; then write_atomic "$record_session" "$id"; fi
if [ -n "$record" ] || [ -n "$record_model" ] || [ -n "$record_session" ]; then exit 0; fi
if [ "$print_model" = 1 ]; then printf '%s\n' "$model"; else printf '%s\n' "$provider"; fi
