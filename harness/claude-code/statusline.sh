#!/bin/bash
# Claude Code status line: task mode, model, context fill, effort and plan usage, like OpenCode's prompt bar.
# Mode: Review (pair reviewer), Planning (task PLAN stage), Main (IMPL stage or no task).
# On a remote device (Linux, or a session over ssh) it adds the device's use: cpu (1-minute load over the
# cores), gpu, memory and the disk of the working folder. CLAUDE_STATUSLINE_DEVICE=1 or 0 forces it on or off.

# device prints " · cpu N% gpu N% mem N% disk N%"; a part it cannot read is left out. The paths below
# CLAUDE_STATUSLINE_ROOT stand in for /proc and /sys in tests.
device() {
  local root="${CLAUDE_STATUSLINE_ROOT:-}" dir="$1" out="" load cores pct total avail gpu f
  { read -r load _ < "$root/proc/loadavg"; } 2>/dev/null
  cores=$(grep -c '^processor' "$root/proc/cpuinfo" 2>/dev/null)
  [[ "${cores:-0}" -gt 0 ]] || cores=$(getconf _NPROCESSORS_ONLN 2>/dev/null)
  if [[ -n "$load" && "${cores:-0}" -gt 0 ]]; then
    out+=" cpu $(level "$(awk -v l="$load" -v c="$cores" 'BEGIN { printf "%d", l * 100 / c + 0.5 }')")"
  fi
  # a Jetson reports its gpu load in per mille in sysfs; another nvidia gpu through nvidia-smi
  for f in "$root"/sys/devices/platform/gpu.0/load "$root"/sys/devices/gpu.0/load "$root"/sys/devices/platform/*.gpu/load; do
    [[ -r "$f" ]] && { gpu=$(( $(cat "$f") / 10 )); break; }
  done
  if [[ -z "$gpu" && -z "$root" ]] && command -v nvidia-smi >/dev/null 2>&1; then
    gpu=$(timeout 1 nvidia-smi --query-gpu=utilization.gpu --format=csv,noheader,nounits 2>/dev/null | head -1 | tr -dc 0-9)
  fi
  [[ -n "$gpu" ]] && out+=" gpu $(level "$gpu")"
  total=$(awk '/^MemTotal:/ { print $2 }' "$root/proc/meminfo" 2>/dev/null)
  avail=$(awk '/^MemAvailable:/ { print $2 }' "$root/proc/meminfo" 2>/dev/null)
  if [[ "${total:-0}" -gt 0 && -n "$avail" ]]; then
    out+=" mem $(level $(( (total - avail) * 100 / total )))"
  fi
  pct=$(df -P "${dir:-/}" 2>/dev/null | awk 'NR == 2 { sub("%", "", $5); print $5 }')
  [[ -n "$pct" ]] && out+=" disk $(level "$pct")"
  [[ -n "$out" ]] && printf ' ·%s' "$out"
}

# clock formats an epoch: BSD date takes -r, GNU date takes -d @
clock() {
  date -r "$1" "$2" 2>/dev/null || date -d "@$1" "$2"
}

# level prints a percent, yellow from 70 and red from 90
level() {
  if (( $1 >= 90 )); then printf '\033[31m%s%%\033[0m' "$1"
  elif (( $1 >= 70 )); then printf '\033[33m%s%%\033[0m' "$1"
  else printf '%s%%' "$1"; fi
}

input=$(cat)
sid=$(jq -r '.session_id // empty' <<<"$input")
cwd=$(jq -r '.cwd // .workspace.current_dir // empty' <<<"$input")
model=$(jq -r '.model.display_name // .model.id // "?"' <<<"$input")
effort=$(jq -r '.effort.level // empty' <<<"$input")
ctx=$(jq -r '.context_window.used_percentage // empty | round' <<<"$input" 2>/dev/null)
# remaining percent and reset epoch per plan limit window; absent for API-key sessions
session=$(jq -r '.rate_limits.five_hour // empty | "\(100 - .used_percentage | round) \(.resets_at)"' <<<"$input" 2>/dev/null)
weekly=$(jq -r '.rate_limits.seven_day // empty | "\(100 - .used_percentage | round) \(.resets_at)"' <<<"$input" 2>/dev/null)
# keep the last plan limits for sadensmol-status scripts/status.py
if [[ -n "$session$weekly" ]]; then
  limits="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/rate-limits.json"
  jq -c --argjson now "$(date +%s)" '.rate_limits + {updated: $now}' <<<"$input" > "$limits.$$" 2>/dev/null \
    && mv -f "$limits.$$" "$limits" || rm -f "$limits.$$"
fi

mode=Main
case "$cwd" in
  */.worktrees/*)
    root="${cwd%%/.worktrees/*}"; b="${cwd#*/.worktrees/}"; b="${b%%/*}"
    base="$root/.worktrees/$b"
    cfg="$base/.pair/config.json"
    role=""; stage=""
    # a pair session is the one whose id the pair config records; else a single session
    if [[ -f "$cfg" ]]; then
      role=$(jq -r --arg s "$sid" '(.claude_session // {}) | to_entries[] | select(.value == $s) | .key' "$cfg" 2>/dev/null)
    fi
    if [[ -n "$role" || ( -f "$cfg" && ! -f "$base/.task-stage" ) ]]; then
      stage=$(jq -r '.stage // empty' "$cfg" 2>/dev/null)
    elif [[ -f "$base/.task-stage" ]]; then
      stage=$(jq -r '.stage // empty' "$base/.task-stage" 2>/dev/null)
    fi
    if [[ "$role" == reviewer ]]; then
      mode=Review
    elif [[ -f "$cfg" || -f "$base/.task-stage" ]]; then
      # a stage older than the record counts as plan (pair.py record_stage)
      [[ "$stage" == impl ]] || mode=Planning
    fi
    ;;
esac

case "$mode" in
  Planning) color='\033[35m' ;;
  Review) color='\033[32m' ;;
  *) color='\033[34m' ;;
esac

printf "${color}%s\033[0m · %s" "$mode" "$model"
[[ -n "$ctx" ]] && printf ' · %s%%' "$ctx"
[[ -n "$effort" ]] && printf ' · \033[2m%s\033[0m' "$effort"
if [[ -n "$session" ]]; then
  read -r left at <<<"$session"
  printf ' · 5h %s%% left \033[2m↻ %s\033[0m' "$left" "$(clock "$at" +%H:%M)"
fi
if [[ -n "$weekly" ]]; then
  read -r left at <<<"$weekly"
  printf ' · wk %s%% left \033[2m↻ %s\033[0m' "$left" "$(clock "$at" '+%a %H:%M')"
fi
show="${CLAUDE_STATUSLINE_DEVICE:-}"
if [[ -z "$show" ]]; then
  show=0
  [[ "$(uname -s)" == Linux || -n "${SSH_CONNECTION:-}" ]] && show=1
fi
[[ "$show" == 1 ]] && device "$cwd"
printf '\n'
