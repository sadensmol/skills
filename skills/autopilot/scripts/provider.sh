#!/usr/bin/env bash
# Print the OpenCode provider of the calling session: the provider of its model, from the session store. OpenCode
# sets OPENCODE_SESSION_ID in the shell of each session, and a model switch in the session changes the stored model.
# The background service reads every session, also one of a private server; where no service answers (a box), a
# standalone server reads the same store. The password of a private server is not theirs, so it does not go along.
# It prints nothing and fails when it cannot tell: the caller never records a guess.
# --record FILE writes the provider to FILE instead, only after the detection succeeded, and replaces FILE at once:
# a failed detection leaves the previous record as it was.
set -euo pipefail
record=""
if [ "${1:-}" = --record ]; then record="${2:?--record needs a file}"; fi
id="${OPENCODE_SESSION_ID:-}"
[ -n "$id" ] || { echo "autopilot: the calling session is no OpenCode session (OPENCODE_SESSION_ID is empty)" >&2; exit 1; }
[[ "$id" =~ ^[A-Za-z0-9_]+$ ]] || { echo "autopilot: OPENCODE_SESSION_ID is no session id" >&2; exit 1; }
read_provider() { # [--standalone]
  env -u OPENCODE_PASSWORD -u OPENCODE_SERVER_PASSWORD opencode api "$@" GET "/api/session/$id" 2>/dev/null \
    | jq -r '.data.model.providerID // empty' 2>/dev/null || true
}
provider="$(read_provider)"
[ -n "$provider" ] || provider="$(read_provider --standalone)"
[[ "$provider" =~ ^[a-z0-9-]+$ ]] || { echo "autopilot: cannot read the provider of OpenCode session $id" >&2; exit 1; }
if [ -z "$record" ]; then printf '%s\n' "$provider"; exit 0; fi
tmp="$(mktemp "$record.XXXXXX")"
printf '%s\n' "$provider" > "$tmp" && mv -f "$tmp" "$record" || { rm -f "$tmp"; echo "autopilot: cannot write $record" >&2; exit 1; }
