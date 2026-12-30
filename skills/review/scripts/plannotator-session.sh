#!/usr/bin/env bash
# Run plannotator in its own agterm session "review <task id>", a companion of the
# calling session, opened through child-session.sh. Blocks until
# plannotator exits, then prints its output and exits with its status, so an
# agent running this in a background shell gets the annotations back.
#
# Usage: bash plannotator-session.sh <plannotator args...>
#   e.g. bash plannotator-session.sh review
#        bash plannotator-session.sh annotate PLAN.md --gate
#        PLANNOTATOR_GUIDE=<guide.json> bash plannotator-session.sh review   # opens on that guide
#        PLANNOTATOR_PROMOTE=code bash plannotator-session.sh review   # moves the code baseline on open
#        PLANNOTATOR_PROMOTE=plan bash plannotator-session.sh annotate PLAN.md --gate
#        bash plannotator-session.sh --status   # RUNNING: <args> (session <id>) | NONE
#        bash plannotator-session.sh --close    # close this base's live instance
#
# Run it from the worktree (any depth): plannotator runs at the worktree base.
# Outside agterm it runs plannotator directly in the calling shell.
#
# One live instance per base (worktree): review and annotate share the slot, held by
# the lock dir <base>/.scratch/plannotator.lock. A launch while it is held prints
# PLANNOTATOR_ALREADY_RUNNING and exits 4. Other worktrees run their own in parallel.
#
# `annotate PLAN.md` runs only in the PLAN stage: on IMPL `pair.py plan-open` refuses it.
set -u

[ $# -gt 0 ] || { echo "usage: $0 <plannotator args...> | --status | --close" >&2; exit 2; }

PLANNOTATOR="${PLANNOTATOR:-$(command -v plannotator || echo "$HOME/.local/bin/plannotator")}"
[ -x "$PLANNOTATOR" ] || { echo "PLANNOTATOR_NOT_FOUND"; exit 127; }

cwd="$(pwd)"
case "$cwd" in
  */.worktrees/*)
    root="${cwd%%/.worktrees/*}"
    branch="${cwd#*/.worktrees/}"; branch="${branch%%/*}"
    base="$root/.worktrees/$branch"
    ;;
  *) base="$cwd"; branch="$(basename "$cwd")" ;;
esac
name="review"

lock="$base/.scratch/plannotator.lock"

# lock_held: 0 when a live instance owns the lock. The owner is alive while its helper
# pid runs or its review session is still in the agterm tree. A lock with no pid file
# yet is being taken right now, so it counts as held.
lock_held() {
  [ -d "$lock" ] || return 1
  [ -f "$lock/pid" ] || return 0
  kill -0 "$(cat "$lock/pid")" 2>/dev/null && return 0
  lsid="$(cat "$lock/sid" 2>/dev/null)"
  [ -n "$lsid" ] && agtermctl tree --json 2>/dev/null | grep -qi "\"$lsid\"" && return 0
  return 1
}

lock_info() {
  printf '%s (session %s)' "$(cat "$lock/args" 2>/dev/null)" "$(cat "$lock/sid" 2>/dev/null || echo none)"
}

case "$1" in
  --status)
    if lock_held; then echo "RUNNING: $(lock_info)"; else echo "NONE"; fi
    exit 0
    ;;
  --close)
    lock_held || { echo "NONE"; exit 0; }
    lsid="$(cat "$lock/sid" 2>/dev/null)"
    if [ -n "$lsid" ]; then
      agtermctl session close --target "$lsid" >/dev/null 2>&1
    else
      kill "$(cat "$lock/pid" 2>/dev/null)" 2>/dev/null   # outside agterm the pid is plannotator itself
    fi
    for _ in $(seq 20); do lock_held || break; sleep 0.5; done
    if lock_held; then echo "CLOSE_FAILED: $(lock_info)"; exit 1; fi
    rm -rf "$lock"
    echo "CLOSED"
    exit 0
    ;;
esac

mkdir -p "$base/.scratch"

# guide-open.sh always wraps the opener. PLANNOTATOR_GUIDE=<guide.json>: the page opens
# on that Guided Review; guide-open.sh loads it into the server first. PLANNOTATOR_PROMOTE
# =code|plan: the matching baseline is staged under the lock (review-snapshot.sh save |
# plan-save) and promoted only when the page opens; empty promotes nothing. Results land
# in <base>/.scratch/review-guide.status.
self_dir="$(cd "$(dirname "$0")" && pwd -P)"
task_dir="$(cd "$self_dir/../../task/scripts" && pwd -P)"   # sadensmol-task: pair.py, child-session.sh
if [ "$1" = annotate ]; then
  base_real="$(cd "$base" && pwd -P)"
  for arg in "$@"; do
    [ "$(basename -- "$arg")" = PLAN.md ] || continue
    [ "$(cd "$base" && cd "$(dirname -- "$arg")" 2>/dev/null && pwd -P)" = "$base_real" ] || continue
    python3 "$task_dir/pair.py" plan-open --base "$base" || exit 1
  done
fi
guide="${PLANNOTATOR_GUIDE:-}"
guide_status="$base/.scratch/review-guide.status"
promote="${PLANNOTATOR_PROMOTE:-}"
case "$promote" in
  code) stage=save ;;
  plan) stage=plan-save ;;
  "") stage="" ;;
  *) echo "PLANNOTATOR_PROMOTE must be code, plan or empty: $promote" >&2; exit 2 ;;
esac
if [ -n "$guide" ]; then
  [ -f "$guide" ] || { echo "PLANNOTATOR_GUIDE_NOT_FOUND: $guide"; exit 2; }
  guide="$(cd "$(dirname "$guide")" && pwd)/$(basename "$guide")"
fi

if ! mkdir "$lock" 2>/dev/null; then
  if lock_held; then echo "PLANNOTATOR_ALREADY_RUNNING: $(lock_info)"; exit 4; fi
  rm -rf "$lock"   # stale: its owner is gone
  mkdir "$lock" 2>/dev/null || { echo "PLANNOTATOR_ALREADY_RUNNING: $(lock_info)"; exit 4; }
fi
printf '%s\n' "$*" > "$lock/args"
echo "$$" > "$lock/pid"
release_lock() { [ "$(cat "$lock/pid" 2>/dev/null)" = "$$" ] && rm -rf "$lock"; }
trap release_lock EXIT
rm -f "$guide_status"

if [ -n "$stage" ]; then
  out="$(cd "$base" && bash "$self_dir/review-snapshot.sh" "$stage" 2>&1)" || { printf '%s\n' "$out"; exit 1; }
fi

if [ -z "${AGTERM_ENABLED:-}" ] || [ -z "${AGTERM_SESSION_ID:-}" ] || ! command -v agtermctl >/dev/null 2>&1; then
  export PLANNOTATOR_GUIDE="$guide" PLANNOTATOR_GUIDE_STATUS="$guide_status" PLANNOTATOR_PROMOTE="$promote" \
    PLANNOTATOR_GUIDE_OPENER="${PLANNOTATOR_BROWSER:-open}" PLANNOTATOR_BROWSER="$self_dir/guide-open.sh"
  # exec keeps this pid, so the lock follows plannotator and goes stale when it exits
  cd "$base" && exec "$PLANNOTATOR" "$@"
fi

# The review session does not inherit the caller's env, so plannotator would fall
# back to the default browser. Pass the overlay opener explicitly: the page opens as
# an agterm overlay inside the review session itself.
opener="${PLANNOTATOR_BROWSER:-$HOME/.local/bin/plannotator-agterm-open}"
[ -x "$opener" ] || { echo "PLANNOTATOR_OVERLAY_OPENER_NOT_FOUND: $opener"; exit 127; }

run="$(mktemp -d "${TMPDIR:-/tmp}/plannotator-session.XXXXXX")"
trap 'rm -rf "$run"; release_lock' EXIT

# The session runs this file; tee keeps the output visible there and gives the
# agent a copy. pipestatus[1] is plannotator's own exit status.
{
  printf 'export PLANNOTATOR_GUIDE=%q PLANNOTATOR_GUIDE_STATUS=%q PLANNOTATOR_GUIDE_OPENER=%q\n' \
    "$guide" "$guide_status" "$opener"
  printf 'export PLANNOTATOR_PROMOTE=%q PLANNOTATOR_BROWSER=%q\n' "$promote" "$self_dir/guide-open.sh"
  printf 'cd %q || exit 1\n' "$base"
  printf '%q' "$PLANNOTATOR"; printf ' %q' "$@"; printf ' 2>&1 | tee %q\n' "$run/out"
  printf 'echo "${pipestatus[1]}" > %q\n' "$run/rc"
} > "$run/run.zsh"

sid="$(bash "$task_dir/child-session.sh" "$name" --cwd "$base" --no-select \
  --command "zsh -l $run/run.zsh")" || { echo "AGTERM_SESSION_FAILED" >&2; exit 1; }
echo "$sid" > "$lock/sid"
echo "plannotator is running in agterm session '$name' ($sid)"
# The gate instance: the agent reports a decision with these times, and accepts one only
# from the run it started for the current gate (references/plannotator.md → gate results).
gate_id="$(date +%Y%m%dT%H%M%S)-$$"
echo "$gate_id" > "$lock/instance"
echo "PLANNOTATOR_GATE_INSTANCE: $gate_id opened $(date +%H:%M:%S)"

while [ ! -f "$run/rc" ]; do
  if tree="$(agtermctl tree --json 2>/dev/null)" && ! printf '%s' "$tree" | grep -qi "\"$sid\""; then
    sleep 1
    [ -f "$run/rc" ] && break
    cat "$run/out" 2>/dev/null
    echo "REVIEW_SESSION_CLOSED: the session closed before plannotator finished"
    exit 3
  fi
  sleep 2
done

cat "$run/out"
rc="$(cat "$run/rc")"
echo "PLANNOTATOR_GATE_DECIDED: $gate_id at $(date +%H:%M:%S)"
# In a Live-sessions restore mode the session keeps a shell after the command
# exits, so close it explicitly; otherwise it is already gone.
agtermctl session close --target "$sid" >/dev/null 2>&1 || true
exit "${rc:-1}"
