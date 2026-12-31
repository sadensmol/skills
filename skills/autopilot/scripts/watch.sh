#!/usr/bin/env bash
# watch.sh [run|once|install] — the watchdog of autopilot on the box, a systemd user service. It brings back what
# the owner's messages need: the `auto main` session, the supervisor of the service, and a service that hangs.
# The control room inside `auto main` is watched by the service and by plugin/hooks/autopilot-inbox-guard.py.
#
# `<settings>/stopped` (the Stop steps write it) holds it. Each fault must show in several looks in a row, so a
# restart or a lock of the disk that goes on now is not a fault.
set -uo pipefail

root="${AUTOPILOT_WATCH_ROOT:-$HOME/workspaces}"
socket="${AUTOPILOT_WATCH_SOCKET:-$HOME/.local/state/agterm/agterm.sock}"
tick="${AUTOPILOT_WATCH_TICK:-30}"
cleanup="${AUTOPILOT_WATCH_CLEANUP:-$(dirname "$(realpath "${BASH_SOURCE[0]}")")/../../cleanup/scripts/cleanup.sh}"
need_session=3 need_supervisor=3 need_ping=10 start_grace=20
export PATH="$HOME/.local/bin:/usr/local/bin:/usr/local/go/bin:/usr/bin:/bin"
declare -A misses grace

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

# miss <what> <limit>: counts one look that found the fault; true when the fault showed <limit> times in a row.
miss() {
  misses[$1]=$((${misses[$1]:-0} + 1))
  [ "${misses[$1]}" -ge "$2" ] || return 1
  misses[$1]=0
}

sessions() { # <agterm workspace> <live|ended>: the ids of its `auto main` sessions
  jq -r --arg ws "$1" --argjson ended "$([ "$2" = ended ] && echo true || echo false)" \
    '.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
     | select(.name == "auto main" and (.ended // false) == $ended) | .id' <<<"$tree"
}

start_session() { # <dir> <agterm workspace> <harness>
  local command id provider flag="" file conversation=""
  case "$3" in
    claude) command="AUTOPILOT_HARNESS=claude claude /autopilot" ;;
    # no permissions mode on a private server, as scripts/box-session.sh starts it (opencode.StartLine), on the
    # provider of the control room (opencode.Providers.Profile): a missing record is the owner's config, openai; an
    # empty or invalid one starts nothing, so a control room never falls back to the owner's config
    opencode)
      provider="" model="" flag=""
      if [ -e "$1/.workspace/autopilot/provider" ]; then
        provider="$(cat "$1/.workspace/autopilot/provider" 2>/dev/null || true)"
        case "$provider" in
          ""|*[!a-z0-9-]*) log "$2: the provider record is empty or invalid: run /autopilot from OpenCode again"; return ;;
        esac
      fi
      if [ -e "$1/.workspace/autopilot/model" ]; then
        model="$(cat "$1/.workspace/autopilot/model" 2>/dev/null || true)"
        if ! [[ "$model" =~ ^[a-z0-9-]+/[^#[:space:]\'\"\\]+(#[^[:space:]\'\"\\]+)?$ ]]; then
          log "$2: the model record is empty or invalid: run /autopilot from OpenCode again"; return
        fi
      fi
      case "$provider" in ""|openai) ;; *) flag=" --provider $provider" ;; esac
      if [ -n "$model" ]; then
        local mw="$model"
        case "$mw" in *[!A-Za-z0-9_./:@+,-]*) mw="'\\''$mw'\\''" ;; esac
        flag="$flag --model $mw"
      fi
      command="AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='\\''{\"permissions\":[{\"action\":\"*\",\"resource\":\"*\",\"effect\":\"allow\"}]}'\\'' autopilot opencode$flag --prompt /autopilot" ;;
    # as scripts/box-session.sh starts it (agy_line): no permissions mode, and the conversation that
    # harness/antigravity/hook.py recorded in AGY_SESSION_FILE resumes while agy still stores it
    antigravity)
      file="$1/.workspace/autopilot/agy-session"
      case "$file" in *[!A-Za-z0-9_./-]*) log "$2: the folder $1 has characters that a start line cannot hold"; return ;; esac
      [ ! -f "$file" ] || conversation="$(head -n 1 "$file" | tr -d '[:space:]')"
      case "$conversation" in *[!A-Za-z0-9-]*) conversation="" ;; esac
      if [ -n "$conversation" ] && [ -f "$HOME/.gemini/antigravity-cli/conversations/$conversation.db" ]; then
        flag=" --conversation $conversation"
      fi
      model="gemini-4-neon-high"
      if [ -f "$1/.workspace/autopilot/model" ]; then
        stored_model="$(head -n 1 "$1/.workspace/autopilot/model" 2>/dev/null | tr -d '[:space:]' || true)"
        case "$stored_model" in ""|*/*|*[!A-Za-z0-9._-]*) stored_model="" ;; *) model="$stored_model" ;; esac
      fi
      eval_py="${AUTOPILOT_MODEL_EVAL:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." 2>/dev/null && pwd)/harness/model_eval.py}"
      if [ -z "${stored_model:-}" ] && [ -f "$eval_py" ] && command -v python3 >/dev/null 2>&1; then
        picked="$(python3 -I "$eval_py" eval --no-log 2>/dev/null <<JSON | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("effective") or {}).get("agy_model") or "")' 2>/dev/null || true
{"workspace_base":"$1","caller":"autopilot.control-room","scope":"main","task_domain":"control-room","harness":"antigravity","provider":"google","capability":"code","complexity":"medium","risk":"medium","engine":"rules","baseline":{"model":"google-ai-plan/gemini-4-neon","effort":"high","agy_model":"gemini-4-neon-high"}}
JSON
)"
        case "$picked" in ""|*[!A-Za-z0-9._-]*) ;; *) model="$picked" ;; esac
      fi
      command="AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=$file agy$flag --dangerously-skip-permissions --model $model -i /autopilot" ;;
    *) log "$2: unknown harness $3"; return ;;
  esac
  sessions "$2" ended | while read -r id; do agtermctl session close --target "$id" >/dev/null; done
  agtermctl session new --workspace-name "$2" --create-workspace --cwd "$1" --name "auto main" --no-select \
    --command "zsh -lc '$command'" >/dev/null && log "$2: started auto main again"
}

# fresh_binary <settings>: builds the service binary again when it is missing or older than its source (as the
# start in references/control-room.md step 5 does), so a restart never brings back an old service. False when the
# build fails. A config with no source folder keeps the binary there is.
fresh_binary() {
  local src head have dirty
  src="$(sed -n 's/^ *source_dir: *"\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' "$1/config.yaml" 2>/dev/null | head -n 1)"
  [ -n "$src" ] && [ -d "$src" ] || return 0
  head="$(git -C "$src" rev-parse --short HEAD 2>/dev/null || echo none)"
  have="$("$src/bin/autopilot" version 2>/dev/null || echo missing)"
  dirty="$(git -C "$src" status --porcelain -- . 2>/dev/null | wc -l | tr -d ' ')"
  [ "$have" != "$head" ] || [ "$dirty" != 0 ] || return 0
  log "the binary is $have and the source $head with $dirty changed files: building it again"
  make -C "$src" build >> "$1/watch-build.log" 2>&1 && return 0
  log "the build failed, see $1/watch-build.log: the old binary is not started"
  return 1
}

# The supervisor gets its own unit, so neither a restart of this watchdog nor the end of a session takes it down.
start_supervisor() { # <dir> <settings> <agterm workspace> <harness> <session>
  systemd-run --user --quiet --collect --expand-environment=no --unit "autopilot-supervise-$3" --working-directory "$1" \
    zsh -lc 'echo $$ > "$1/supervise.pid"; exec env AUTOPILOT_HARNESS="$3" AUTOPILOT_CALLER_SESSION="$4" autopilot supervise --settings "$1" --agterm-socket "$2" >> "$1/supervise.log" 2>&1' \
    zsh "$2" "$socket" "$4" "$5" && log "$3: started the supervisor again"
}

check() { # <dir>
  local dir="$1" settings="$1/.workspace/autopilot" ws harness session pid serve args
  [ -f "$settings/config.yaml" ] || return
  ws="$(jq -r '.agterm_workspace // empty' "$dir/.workspace/settings.json" 2>/dev/null)"
  ws="${ws:-$(basename "$dir")}"
  if [ -e "$settings/stopped" ]; then
    misses["$ws session"]=0 misses["$ws supervisor"]=0 misses["$ws ping"]=0 grace[$ws]=0
    return
  fi
  if pgrep -f "box-session (main|switch) $ws " >/dev/null 2>&1; then
    misses["$ws session"]=0 misses["$ws supervisor"]=0 misses["$ws ping"]=0 grace[$ws]=0
    return
  fi
  harness="$(cat "$settings/harness" 2>/dev/null || echo claude)"

  session="$(sessions "$ws" live | head -n 1)"
  if [ -z "$session" ]; then
    if miss "$ws session" "$need_session"; then
      start_session "$dir" "$ws" "$harness"
      # the new session starts the supervisor itself
      grace[$ws]="$start_grace"
    fi
    return
  fi
  misses["$ws session"]=0

  if (cd "$dir" && timeout 10 autopilot ping >/dev/null 2>&1); then
    misses["$ws supervisor"]=0 misses["$ws ping"]=0 grace[$ws]=0
    return
  fi
  pid="$(cat "$settings/supervise.pid" 2>/dev/null)"
  args=""
  [[ "$pid" =~ ^[0-9]+$ ]] && args="$(ps -p "$pid" -o args= 2>/dev/null)"
  if [[ "$args" != *"autopilot supervise"* ]]; then
    misses["$ws ping"]=0
    if [ "${grace[$ws]:-0}" -gt 0 ]; then
      grace[$ws]=$((grace[$ws] - 1))
    elif miss "$ws supervisor" "$need_supervisor" && fresh_binary "$settings"; then
      start_supervisor "$dir" "$settings" "$ws" "$harness" "$session"
    fi
    return
  fi
  misses["$ws supervisor"]=0
  # the supervisor lives and the service does not answer: it starts, or it hangs
  if miss "$ws ping" "$need_ping"; then
    serve="$(pgrep -P "$pid" -f 'autopilot serve')" || return
    # the supervisor starts the binary on disk again: make it the current one; a failed build still ends the hang
    fresh_binary "$settings"
    log "$ws: the service does not answer: ending it, the supervisor starts it again"
    kill -KILL $serve
  fi
}

# clean_daily: once a day, the box deletes old agent data, harness caches and Docker build cache
# (sadensmol-cleanup `daily`, its own unit, so a look never waits for it). Only the box does this.
clean_daily() {
  local stamp="${XDG_STATE_HOME:-$HOME/.local/state}/sadensmol-cleanup/last"
  [ -f "$cleanup" ] || return 0
  [ -n "$(find "$stamp" -mmin -1440 2>/dev/null)" ] && return 0
  mkdir -p "$(dirname "$stamp")" && touch "$stamp"
  log "the daily cleanup starts"
  systemd-run --user --quiet --collect --unit "autopilot-cleanup-$(date +%s)" /bin/bash "$cleanup" daily
}

look() {
  local dir
  # a closed disk, or one that closes now, has nothing to watch
  [ "${AUTOPILOT_WATCH_ROOT:-}" ] || mountpoint -q /secure || return
  pgrep -f autopilot-lock >/dev/null && return
  clean_daily
  tree="$(timeout 10 agtermctl tree --json 2>/dev/null)" || return
  jq -e '.result.tree.workspaces' <<<"$tree" >/dev/null 2>&1 || return
  for dir in "$root"/*/; do check "$(realpath "$dir")"; done
}

install() {
  local unit="$HOME/.config/systemd/user/autopilot-watch.service"
  mkdir -p "$(dirname "$unit")"
  # the script is on the encrypted disk: until it opens, systemd tries again
  cat > "$unit" <<UNIT
[Unit]
Description=autopilot watchdog: auto main, the supervisor and the service
StartLimitIntervalSec=0

[Service]
ExecStart=/bin/bash $(realpath "${BASH_SOURCE[0]}") run
Restart=always
RestartSec=30

[Install]
WantedBy=default.target
UNIT
  systemctl --user daemon-reload && systemctl --user enable --quiet autopilot-watch.service \
    && systemctl --user restart autopilot-watch.service && echo "autopilot-watch runs"
}

case "${1:-run}" in
  install) install ;;
  once) look ;;
  run) log "the watchdog runs"; while :; do look; sleep "$tick"; done ;;
  source) ;;
  *) echo "usage: watch.sh [run|once|install]" >&2; exit 2 ;;
esac
