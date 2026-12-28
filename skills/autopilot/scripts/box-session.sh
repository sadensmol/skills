#!/bin/bash
# box-session.sh MODE WORKSPACE TOKEN [SIZE] [HARNESS] [OLD_MAIN] [PROVIDER] [MODEL] — the box side of `/autopilot remote`. remote.sh sends this file
# as the command of a new agterm-server session in the box, so it is never stored there, and the owner
# watches and answers it in that session.
#   1. Open the encrypted disk (the owner types the passphrase; SIZE for a new disk) and link the logins
#      and the workspaces into it; sign in to the selected harness and GitHub when signed out.
#   2. Wait for the Mac's data in the selected harness's incoming folder (manifest, .workspace/, skills).
#   3. Move the workspace in when the box lacks it, mirror the repos, install the Mac's skills and plugins,
#      run the skills repo's harness settings installer,
#      rewrite Mac paths, check the settings and the secret keys (names only), trust the folder.
#   4. MODE main: run the harness in the workspace folder, in this session. MODE sync: end. MODE switch: stop
#      the control room OLD_MAIN, which runs the other harness, provider or model, then go on as MODE main.
# HARNESS is claude, opencode or antigravity (the `agy` CLI).
# PROVIDER and MODEL are the OpenCode provider and model of the caller; the box keeps them for the control room and
# every new run, and keeps its stored ones when empty.
# ~/.autopilot-remote-TOKEN (outside the disk, so it works before the disk opens) tells the Mac the stage:
# connected, done or failed. On a failure the session keeps a shell open, so the owner reads what is NOT READY.
set -uo pipefail

mode="${1:?mode}" ws="${2:?workspace}" token="${3:?token}" size="${4:-}" harness="${5:-claude}" old_main="${6:-}"  # pragma: allowlist secret
run_provider="${7:-}" run_model="${8:-}"
case "$harness" in claude|opencode|antigravity) ;; *) echo "box: invalid harness" >&2; exit 1 ;; esac
case "$run_provider" in *[!a-z0-9-]*) echo "box: invalid provider" >&2; exit 1 ;; esac
if [ -n "$run_model" ] && ! [[ "$run_model" =~ ^[a-z0-9-]+/[^#[:space:]\'\"\\]+(#[^[:space:]\'\"\\]+)?$ ]]; then
  echo "box: invalid model" >&2; exit 1
fi
export AUTOPILOT_HARNESS="$harness"
dest="$HOME/workspaces/$ws"
status="$HOME/.autopilot-remote-$token"
problems=0
bad() { echo "   NOT READY: $*"; problems=$((problems + 1)); }
hold() {
  echo failed > "$status"
  printf '\n== /autopilot remote stopped here: fix what is above, then run /autopilot remote again\n'
  exec zsh -l
}
die() { echo "box: $*"; hold; }

# The Mac's first attach of a new session does not show what was printed before it attached, so the
# passphrase prompt would stay invisible there: print nothing until a client is attached (at most 2 minutes).
# `zmx list` marks the calling session's own row with a prefix (`→ `), so the match drops all before `name=`.
zmx="$HOME/.local/lib/agterm-server/zmx"
if [ -n "${ZMX_SESSION:-}" ] && [ -x "$zmx" ]; then
  for _ in $(seq 600); do
    "$zmx" list 2>/dev/null | awk -F'\t' -v n="name=$ZMX_SESSION" '{ sub(/^.*name=/, "name=", $1) }
      $1 == n && $3 ~ /^clients=[1-9]/ { f = 1 } END { exit !f }' && break
    sleep 0.2
  done
fi

# --- OpenCode 2 helpers (box-session.test.sh sources this block) ---
opencode_major() { opencode --version 2>/dev/null | sed -n 's/^[^0-9]*\([0-9][0-9]*\)\..*/\1/p' | head -n 1; }
# a run is active when the service of any workspace in the box lists one; a service that cannot answer counts as
# active, since the upgrade it would allow is one-way. A box without the autopilot program runs nothing.
runs_active() {
  local d out
  command -v autopilot >/dev/null 2>&1 || return 1
  for d in "$HOME"/workspaces/*/; do
    [ -f "$d/.workspace/autopilot/config.yaml" ] || continue
    out="$(cd "$d" && autopilot runs 2>/dev/null)" || return 0
    [ -z "$out" ] || return 0
  done
  return 1
}
ensure_opencode() {
  [ "$(opencode_major || true)" -ge 2 ] 2>/dev/null && return 0
  if runs_active; then
    die "OpenCode 2 is not installed and a run is active: wait until no run is active, then run /autopilot remote again"
  fi
  echo "== OpenCode 2 is missing or older: installing it"
  npm uninstall -g --silent --prefix "$HOME/.local" opencode-ai >/dev/null 2>&1 || true
  npm install -g --silent --prefix "$HOME/.local" @opencode/cli >/dev/null || die "cannot install OpenCode"
  export PATH="$HOME/.local/bin:$PATH"
  [ "$(opencode_major || true)" -ge 2 ] 2>/dev/null || die "the installed OpenCode is not version 2"
}
# opencode_signed_in [PROVIDER]: the stored logins name the provider (any provider when none is given)
opencode_signed_in() {
  opencode auth list --format json 2>/dev/null \
    | jq -e --arg p "${1:-}" 'any(.[]; ($p == "" or .id == $p) and ((.connections // []) | length > 0))' >/dev/null 2>&1
}
# plugin_ready ID DIR CONFIG...: a config names the plugin directory ID and the server lists the plugin ID as active
# at the location DIR (the header names it: the service's own folder is another location). The config watcher of
# the location loads a changed config in about a second; no reload call, since a reload rebuilds every location of
# the shared server and cancels its pending permissions and forms.
plugin_ready() {
  local id="$1" dir="$2" i polls="${PLUGIN_POLLS:-10}" f configs=(); shift 2
  # only the configs that exist: a missing one fails jq as a whole
  for f in "$@"; do [ ! -f "$f" ] || configs+=("$f"); done
  [ "${#configs[@]}" -gt 0 ] || return 1
  jq -e --arg id "/$id" '((.plugins // []) + (.plugin // [])) | any(.[]; type == "string" and endswith($id))' "${configs[@]}" \
    >/dev/null 2>&1 || return 1
  for i in $(seq "$polls"); do
    opencode api -H "x-opencode-directory:$(jq -rn --arg d "$dir" '$d | @uri')" GET /api/plugin 2>/dev/null \
      | jq -e --arg id "$id" 'any(.data[]?; .id == $id and .state.status == "active")' >/dev/null 2>&1 && return 0
    [ "$i" = "$polls" ] || sleep 0.5
  done
  return 1
}
quote_question_ready() { plugin_ready quote-question "$@"; }
# provider_follow_needed PROVIDER: a control room and its runs on PROVIDER need the provider-follow plugin, which
# keeps every subagent on its parent session's provider; the owner's config (none, openai) does not
provider_follow_needed() {
  case "${1:-}" in ""|openai) return 1 ;; *) return 0 ;; esac
}
# control_room_line [PROVIDER] [MODEL]: the shell line of the OpenCode control room, as opencode.StartLine builds it:
# no permissions mode on a private server, on PROVIDER and MODEL; openai keeps the owner's config when MODEL is empty.
control_room_line() {
  local pflag="" mflag="" w
  case "${1:-}" in
    ""|openai) ;;
    *[!a-z0-9-]*) echo "box: invalid provider" >&2; return 1 ;;
    *) pflag=" --provider $1" ;;
  esac
  if [ -n "${2:-}" ]; then
    [[ "$2" =~ ^[a-z0-9-]+/[^#[:space:]\'\"\\]+(#[^[:space:]\'\"\\]+)?$ ]] || { echo "box: invalid model" >&2; return 1; }
    w="$2"
    case "$w" in *[!A-Za-z0-9_./:@+,-]*) w="'$w'" ;; esac
    mflag=" --model $w"
  fi
  printf '%s' "AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='{\"permissions\":[{\"action\":\"*\",\"resource\":\"*\",\"effect\":\"allow\"}]}' autopilot opencode$pflag$mflag --prompt /autopilot"
}
# provider_record FILE: the provider of the control room; nothing when FILE is missing (a control room from before
# the record, on the owner's config). An empty or invalid record fails: it never falls back to the owner's config.
provider_record() {
  [ -e "$1" ] || return 0
  local p
  p="$(cat "$1")" || return 1
  case "$p" in
    ""|*[!a-z0-9-]*) echo "the provider record $1 is empty or invalid: run /autopilot remote from OpenCode again" >&2; return 1 ;;
  esac
  printf '%s\n' "$p"
}
# model_record FILE: the model of the control room; nothing when FILE is missing.
model_record() {
  [ -e "$1" ] || return 0
  local m
  m="$(cat "$1")" || return 1
  [[ "$m" =~ ^[a-z0-9-]+/[^#[:space:]\'\"\\]+(#[^[:space:]\'\"\\]+)?$ ]] || {
    echo "the model record $1 is empty or invalid: run /autopilot remote from OpenCode again" >&2
    return 1
  }
  printf '%s\n' "$m"
}
# write_provider_record FILE VALUE: replaces the record at once, so no reader sees it half written
write_provider_record() {
  printf '%s\n' "$2" > "$1.tmp.$$" && mv -f "$1.tmp.$$" "$1"
}
# provider_switches OLD NEW: whether the control room moves to another provider; none is the owner's config, openai
provider_switches() {
  [ "${1:-openai}" != "${2:-openai}" ]
}
# signin_provider CONFIG ROOM: the provider that must be signed in, the default of the owner's config, or the
# provider of the control room when it runs on another one
signin_provider() {
  case "${2:-}" in ""|openai) printf '%s' "${1:-}" ;; *) printf '%s' "$2" ;; esac
}
# --- end of the OpenCode 2 helpers ---

# --- Antigravity helpers (box-session.test.sh sources this block) ---
# the model of an Antigravity control room (`agy models`), resolved via harness/model_eval.py
# with gemini-4-neon-high as the baseline and fallback
agy_control_model=gemini-4-neon-high
agy_resolve_control_model() {
  local dir="$1" eval_py="${AUTOPILOT_MODEL_EVAL:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." 2>/dev/null && pwd)/harness/model_eval.py}" picked="" stored=""
  if [ -f "$dir/.workspace/autopilot/model" ]; then
    stored="$(head -n 1 "$dir/.workspace/autopilot/model" 2>/dev/null | tr -d '[:space:]' || true)"
    case "$stored" in ""|*/*|*[!A-Za-z0-9._-]*) stored="" ;; esac
  fi
  if [ -n "$stored" ]; then
    printf '%s' "$stored"
    return 0
  fi
  if [ -f "$eval_py" ] && command -v python3 >/dev/null 2>&1; then
    picked="$(python3 -I "$eval_py" eval --no-log 2>/dev/null <<JSON | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("effective") or {}).get("agy_model") or "")' 2>/dev/null || true
{"workspace_base":"$dir","caller":"autopilot.control-room","scope":"main","task_domain":"control-room","harness":"antigravity","provider":"google","capability":"code","complexity":"medium","risk":"medium","engine":"rules","baseline":{"model":"google-ai-plan/gemini-4-neon","effort":"high","agy_model":"$agy_control_model"}}
JSON
)"
  fi
  case "$picked" in
    ""|*[!A-Za-z0-9._-]*) printf '%s' "$agy_control_model" ;;
    *) printf '%s' "$picked" ;;
  esac
}
# ready_harnesses: prints installed and signed-in harnesses available on this box, one per line.
ready_harnesses() {
  if command -v claude >/dev/null 2>&1 && claude auth status --json 2>/dev/null | jq -e '.loggedIn == true' >/dev/null 2>&1; then
    echo claude-code
  fi
  if command -v opencode >/dev/null 2>&1 && opencode_signed_in ""; then
    echo opencode
  fi
  local agy_cmd
  agy_cmd="$(agy_bin)"
  if [ -x "$agy_cmd" ] && "$agy_cmd" usage --json >/dev/null 2>&1; then
    echo antigravity
  fi
}
# agy_bin: the agy binary; Google's installer puts it in ~/.local/bin
agy_bin() { command -v agy 2>/dev/null || printf '%s' "$HOME/.local/bin/agy"; }
# ensure_agy SCRIPT: SCRIPT (skills/antigravity/scripts/ensure-agy.sh of the skills repo) installs agy when it is
# missing and updates it once a day. Not signed in (exit 3): the owner signs in here with a code, since a browser on
# the Mac cannot reach the box.
ensure_agy() {
  local rc=0
  [ -f "$1" ] || die "the Antigravity CLI script $1 is not in the box (is it pushed?)"
  sh "$1" --require-login >/dev/null || rc=$?
  case "$rc" in
    0) ;;
    3)
      echo "   Antigravity: agy login --no-browser below: open the link it prints on your Mac, then paste the code here"
      "$(agy_bin)" login --no-browser || die "the Antigravity sign-in did not finish"
      sh "$1" --no-update --require-login >/dev/null || die "agy is still not signed in: run agy login --no-browser" ;;
    *) die "the Antigravity CLI is missing and its install failed (exit $rc)" ;;
  esac
}
# agy_trust SETTINGS DIR...: agy asks before it works in a folder that is not in trustedWorkspaces of its settings
# (an exact path; agy names the folder by $PWD, so the caller gives the link and its target)
agy_trust() {
  local f="$1" tmp; shift
  mkdir -p "$(dirname "$f")"
  [ -s "$f" ] || echo '{}' > "$f"
  tmp="$(mktemp "$f.XXXXXX")"
  jq '.trustedWorkspaces = ((.trustedWorkspaces // []) as $t | $t + ($ARGS.positional - $t))' --args "$@" < "$f" > "$tmp" \
    && chmod 600 "$tmp" && mv "$tmp" "$f" || { rm -f "$tmp"; return 1; }
}
# agy_line DIR: the shell line of the Antigravity control room of the workspace folder DIR, in no permissions mode.
# harness/antigravity/hook.py writes the conversation id to AGY_SESSION_FILE; a later start resumes that conversation
# while agy still stores it.
agy_line() {
  local file="$1/.workspace/autopilot/agy-session" id="" resume=""
  case "$file" in *[!A-Za-z0-9_./-]*) echo "box: invalid folder $1" >&2; return 1 ;; esac
  [ ! -f "$file" ] || id="$(head -n 1 "$file" | tr -d '[:space:]')"
  case "$id" in *[!A-Za-z0-9-]*) id="" ;; esac
  if [ -n "$id" ] && [ -f "$HOME/.gemini/antigravity-cli/conversations/$id.db" ]; then resume=" --conversation $id"; fi
  local model
  model="$(agy_resolve_control_model "$1")"
  printf '%s' "AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=$file agy$resume --dangerously-skip-permissions --model $model -i /autopilot"
}
# --- end of the Antigravity helpers ---

echo "== disk"
if [ "$(sudo -n /usr/local/sbin/autopilot-disk status 2>/dev/null)" != open ]; then
  sudo -n /usr/local/sbin/autopilot-disk open "$size" || die "the disk did not open"
fi
# a plain folder at a link's place (an installer that ran while the disk was closed) moves onto the disk
# first; what the disk already has wins
link_into_disk() {
  if [ -d "$1" ] && [ ! -L "$1" ]; then cp -a --update=none "$1"/. "$2"/; rm -rf "$1"; fi
  ln -sfn "$2" "$1"
}
mkdir -p "$HOME/.config" "$HOME/.local/share" /secure/home/.claude /secure/home/.config/gh /secure/home/workspaces \
  /secure/home/.config/opencode /secure/home/.local/share/opencode /secure/home/.agents/skills /secure/home/.gemini  # pragma: allowlist secret
link_into_disk "$HOME/.claude" /secure/home/.claude
link_into_disk "$HOME/.config/gh" /secure/home/.config/gh  # pragma: allowlist secret
link_into_disk "$HOME/.config/opencode" /secure/home/.config/opencode
link_into_disk "$HOME/.local/share/opencode" /secure/home/.local/share/opencode
# agy keeps its settings and conversations in ~/.gemini
link_into_disk "$HOME/.gemini" /secure/home/.gemini
link_into_disk "$HOME/.agents" /secure/home/.agents
link_into_disk "$HOME/workspaces" /secure/home/workspaces
# the box's own ssh keys and known hosts live on its disk; the Mac never sends any
mkdir -p /secure/home/.ssh && chmod 700 /secure/home/.ssh
link_into_disk "$HOME/.ssh" /secure/home/.ssh
echo "   open"

if [ "$harness" = opencode ]; then ensure_opencode; fi
[ "$harness" != opencode ] || opencode --version >/dev/null 2>&1 || die "OpenCode does not run in the box"

echo "== sign-ins"
if [ "$harness" = claude ]; then
  if ! claude auth status --json 2>/dev/null | jq -e '.loggedIn == true' >/dev/null; then
    claude auth login || die "the Claude sign-in did not finish"
  fi
fi
if ! gh auth status >/dev/null 2>&1; then
  echo "   GitHub: open https://github.com/login/device on your Mac and type the code below"
  gh auth login --hostname github.com --git-protocol https --web </dev/null || die "the GitHub sign-in did not finish"
fi
gh auth setup-git >/dev/null
if [ "$harness" = claude ]; then echo "   Claude and GitHub signed in"; else echo "   GitHub signed in"; fi
# agy signs in after the repos: its CLI script comes with the skills repo

agent_home="$HOME/.claude"
[ "$harness" != opencode ] || agent_home="$HOME/.config/opencode"
[ "$harness" != antigravity ] || agent_home="$HOME/.gemini"
inc="$agent_home/.autopilot-incoming/$token"
mkdir -p "$inc" && chmod 700 "$agent_home/.autopilot-incoming" "$inc"
echo connected > "$status"

echo "== waiting for the Mac's data"
for _ in $(seq 7200); do [ -f "$inc/ready" ] && break; sleep 1; done
[ -f "$inc/ready" ] || die "no data from the Mac within 2 hours"
manifest="$(cat "$inc/manifest")"
field() { awk -F'\t' -v k="$1" '$1 == k { print $2; exit }' <<<"$manifest"; }

echo "== git identity"
if [ -n "$(field git_name)" ] && [ -n "$(field git_email)" ]; then
  git config --global user.name "$(field git_name)"
  git config --global user.email "$(field git_email)"
  echo "   commits use the Mac's git user.name and user.email"
elif git config --global --get user.email >/dev/null; then
  echo "   kept the box's git identity: the Mac sent none"
else
  bad "git has no user.name and user.email: set them globally on the Mac, then run /autopilot remote again"
fi

echo "== workspace $ws"
if [ ! -f "$dest/.workspace/autopilot/config.yaml" ] || [ "$(field force)" = 1 ]; then
  mkdir -p "$dest" && chmod 700 "$dest"
  if [ -d "$dest/.workspace" ]; then
    mv "$dest/.workspace" "$dest/.workspace.bak-$(date +%Y%m%d-%H%M%S)"
    echo "   kept the old .workspace/ as a .workspace.bak-* folder"
  fi
  tar -C "$dest" -xf "$inc/workspace.tar" --warning=no-unknown-keyword --no-same-owner \
    && chmod -R go-rwx "$dest/.workspace" && echo "   moved in from the Mac" || die "cannot unpack .workspace/"
else
  echo "   already in the box"
fi
rm -f "$inc/workspace.tar"

echo "== repos"
# update_loses_nothing <repo>: true when a forced checkout of FETCH_HEAD loses no box edit: every path the box
# changed (new files too) has the same content in FETCH_HEAD, or the Mac took all of them (sync-skills
# recorded this exact state); the box's real index stays untouched. It sets mac_has_all=1 when the Mac took
# every box edit, so the update may also drop the untracked files the last sync left.
update_loses_nothing() {
  local idx cur both
  idx="$(mktemp)"
  cp "$(git -C "$1" rev-parse --absolute-git-dir)/index" "$idx" 2>/dev/null || true
  GIT_INDEX_FILE="$idx" git -C "$1" add -A
  cur="$(GIT_INDEX_FILE="$idx" git -C "$1" write-tree)"
  both="$(comm -12 <(GIT_INDEX_FILE="$idx" git -C "$1" diff --cached --name-only HEAD | sort) \
    <(GIT_INDEX_FILE="$idx" git -C "$1" diff --cached --name-only FETCH_HEAD | sort))"
  rm -f "$idx"
  mac_has_all=0
  [ "$(git -C "$1" rev-parse -q --verify refs/autopilot/synced-base || true)" = "$(git -C "$1" rev-parse HEAD)" ] \
    && [ "$(git -C "$1" rev-parse -q --verify refs/autopilot/synced-tree || true)" = "$cur" ] && mac_has_all=1
  [ -z "$both" ] || [ "$mac_has_all" = 1 ]
}
while IFS=$'\t' read -r kind a b c; do
  case "$kind" in
    mirror|project)
      if [ ! -d "$a/.git" ]; then
        mkdir -p "$(dirname "$a")"
        gh repo clone "$b" "$a" -- -q >/dev/null 2>&1 || { bad "cannot clone $b"; continue; }
        echo "   $b: cloned"
      fi
      git -C "$a" remote set-url origin "https://github.com/$b.git"
      if [ "$kind" = mirror ]; then
        if ! git -C "$a" fetch -q origin "$c"; then
          bad "cannot update $b to origin/$c"
        elif ! update_loses_nothing "$a"; then
          echo "   $b: box edits that are not on origin/$c: kept them, not updated;" \
            "run /autopilot remote sync-skills on the Mac, then commit and push there"
        elif git -C "$a" checkout -q -f -B "$c" FETCH_HEAD; then
          git -C "$a" branch -q --set-upstream-to "origin/$c" >/dev/null 2>&1 || true
          # the box now starts from origin: the old synced state would read the reset as box edits, and
          # sync them back over the Mac's work; `remote` then sends the Mac's work again (sync-skills --to-box)
          [ "$mac_has_all" = 0 ] || git -C "$a" clean -fdq
          git -C "$a" update-ref -d refs/autopilot/synced-base 2>/dev/null || true
          git -C "$a" update-ref -d refs/autopilot/synced-tree 2>/dev/null || true
        else
          bad "cannot update $b to origin/$c"
        fi
      fi ;;
  esac
done <<<"$manifest"

# agy installs and updates itself from the skills repo's CLI script, which the mirrors now hold
if [ "$harness" = antigravity ]; then
  echo "== Antigravity CLI"
  [ -n "$(field ensure_agy)" ] || die "the Mac sent no path of skills/antigravity/scripts/ensure-agy.sh: is the skills repo mirrored?"
  ensure_agy "$(field ensure_agy)"
  echo "   $("$(agy_bin)" --version 2>/dev/null | head -n 1) signed in"
fi

# file by file: ~/.claude is a link onto the disk, which a recursive copy would not enter
if [ -d "$inc/home" ]; then
  (cd "$inc/home" && find . -type f) | while read -r f; do
    mkdir -p "$(dirname "$HOME/$f")" && cp "$inc/home/$f" "$HOME/$f"
  done
fi
mac_home="$(field mac_home)" mac_ws="$(field mac_workspace)"
# before any installer runs, which else adds the box's paths beside the Mac's; the installer writes real paths
if [ "$harness" = opencode ]; then
  for f in "$agent_home"/*.json "$agent_home"/*.jsonc; do
    [ -f "$f" ] || continue
    while IFS=$'\t' read -r _ from to; do
      sed -i "s|$from|$to|g" "$f"
    done < <(awk -F'\t' '$1 == "path" { print length($2) "\t" $2 "\t" $3 }' <<<"$manifest" | sort -rn)
    sed -i -e "s|$mac_home/|$HOME/|g" -e "s|$dest/|$(readlink -f "$dest")/|g" "$f"
  done
  # the Mac's MCP servers drive its browser and its sign-ins; here they only tempt a session away from the autopilot CLI
  for f in "$agent_home"/opencode.json "$agent_home"/opencode.jsonc; do
    [ -f "$f" ] || continue
    tmp="$(mktemp "$f.XXXXXX")"
    jq 'if .mcp then .mcp |= map_values(.enabled = false) else . end' "$f" > "$tmp" && chmod 600 "$tmp" && mv "$tmp" "$f" \
      || bad "cannot turn the MCP servers off in $f"
  done
fi

# the mirrors now hold origin only: the Mac sends its uncommitted and unpushed skill work (sync-skills --to-box)
# before the skills are checked, so a skill that exists only on the Mac is not reported missing
echo mirrors > "$status"
echo "== waiting for the Mac's skill edits"
# the Mac's question about the box's edits can wait 30 minutes for the owner
for _ in $(seq 2400); do [ -f "$inc/skills-sent" ] && break; sleep 1; done
[ -f "$inc/skills-sent" ] || echo "   the Mac sent none within 40 minutes: the check below shows only what is pushed"

echo "== skills"
skills="$HOME/.claude/skills"
[ "$harness" = claude ] || skills="$HOME/.agents/skills"
mkdir -p "$skills" "$inc/copies"
[ ! -f "$inc/copies.tar" ] || tar -C "$inc/copies" -xf "$inc/copies.tar" --warning=no-unknown-keyword --no-same-owner
want=" " want_commands=" "
while IFS=$'\t' read -r kind a b c; do
  case "$kind" in
    skill)
      want+="$a "
      # an OpenCode or Antigravity entry can be a namespace folder: its skills are one level down
      [ -f "$b/SKILL.md" ] || { [ "$harness" != claude ] && ls "$b"/*/SKILL.md >/dev/null 2>&1; } \
        || { bad "skill $a: $b/SKILL.md is not in the box (is it pushed?)"; continue; }
      if [ "$(readlink "$skills/$a" 2>/dev/null)" != "$b" ]; then rm -rf "${skills:?}/$a"; ln -s "$b" "$skills/$a"; fi ;;
    copy)
      want+="$a "
      rm -rf "${skills:?}/$a"; mv "$inc/copies/$a" "$skills/$a" ;;
    command)
      want_commands+="$a "
      [ -n "$b" ] || continue
      [ -f "$b" ] || { bad "command $a: $b is not in the box (is it pushed?)"; continue; }
      mkdir -p "$agent_home/commands"
      if [ "$(readlink "$agent_home/commands/$a" 2>/dev/null)" != "$b" ]; then rm -f "$agent_home/commands/$a"; ln -s "$b" "$agent_home/commands/$a"; fi ;;
    link)
      [ -e "$b" ] || { bad "$agent_home/$a: $b is not in the box (is it pushed?)"; continue; }
      if [ "$(readlink "$agent_home/$a" 2>/dev/null)" != "$b" ]; then rm -rf "${agent_home:?}/$a"; ln -s "$b" "$agent_home/$a"; fi ;;
  esac
done <<<"$manifest"
for e in "$skills"/*; do
  n="$(basename "$e")"
  [ -f "$e/SKILL.md" ] || continue
  case "$want" in *" $n "*) ;; *) rm -rf "$e"; echo "   removed $n (not on the Mac)" ;; esac
done
for e in "$agent_home"/commands/*.md; do
  [ -e "$e" ] || [ -L "$e" ] || continue
  n="$(basename "$e")"
  case "$want_commands" in *" $n "*) ;; *) rm -f "$e"; echo "   removed the command $n (not on the Mac)" ;; esac
done
echo "   $(wc -w <<<"$want" | tr -d ' ') skills and $(wc -w <<<"$want_commands" | tr -d ' ') commands, the same as the Mac"

echo "== plugins"
if [ "$harness" = claude ]; then
markets="$(claude plugin marketplace list --json 2>/dev/null || echo '[]')"
while IFS=$'\t' read -r kind a b c; do
  [ "$kind" = market ] || continue
  have="$(jq -r --arg n "$a" '.[] | select(.name == $n) | (.repo // .path // "")' <<<"$markets")"
  if [ -n "$have" ] && [ "$have" != "$c" ]; then claude plugin marketplace remove "$a" >/dev/null 2>&1; have=""; fi
  if [ -z "$have" ]; then
    claude plugin marketplace add "$c" >/dev/null 2>&1 && echo "   marketplace $a: added" || bad "cannot add the marketplace $a ($c)"
  elif [ "$b" = directory ]; then
    claude plugin marketplace update "$a" >/dev/null 2>&1 || bad "cannot update the marketplace $a"
  fi
done <<<"$manifest"
installed="$(claude plugin list --json 2>/dev/null || echo '[]')"
while IFS=$'\t' read -r kind a b c; do
  [ "$kind" = plugin ] || continue
  if jq -e --arg id "$a" 'any(.[]; .id == $id)' <<<"$installed" >/dev/null; then
    claude plugin update "$a" >/dev/null 2>&1 || true
  else
    claude plugin install "$a" >/dev/null 2>&1 && echo "   $a: installed" || bad "cannot install the plugin $a"
  fi
done <<<"$manifest"
for id in $(jq -r '.[].id' <<<"$installed"); do
  awk -F'\t' -v id="$id" '$1 == "plugin" && $2 == id { f = 1 } END { exit !f }' <<<"$manifest" \
    || echo "   note: the plugin $id is in the box but not on the Mac"
done
fi

echo "== $harness settings"
# the skills repo's own installer sets the harness settings it owns, from the updated mirror; the Antigravity one also
# registers the skill folders and writes the commands, the agents and GEMINI.md
while IFS=$'\t' read -r kind a b c; do
  [ "$kind" = harness ] || continue
  [ -x "$a" ] || { bad "the settings installer $a is not in the box (is it pushed?)"; continue; }
  "$a" >/dev/null && echo "   set by $a" || bad "the settings installer $a failed"
done <<<"$manifest"

if [ "$harness" = opencode ]; then
  quote_question_ready "$dest" "$agent_home"/opencode.jsonc "$agent_home"/opencode.json \
    || bad "the OpenCode quote-question plugin is not loaded in the box: the skill edits of this Mac did not reach it"
fi

echo "== settings"
files="$(cd "$dest/.workspace" && grep -rlIF --exclude='*.bak*' "$mac_home/" . || true)"
for f in $files; do
  # the longest Mac path first, then the workspace folder, then the Mac home (tools such as ~/.local/bin)
  while IFS=$'\t' read -r _ from to; do
    sed -i "s|$from|$to|g" "$dest/.workspace/$f"
  done < <(awk -F'\t' '$1 == "path" { print length($2) "\t" $2 "\t" $3 }' <<<"$manifest" | sort -rn)
  sed -i -e "s|\"$mac_ws\"|\"$dest\"|g" -e "s|$mac_ws/|$dest/|g" -e "s|$mac_home/|$HOME/|g" "$dest/.workspace/$f"
  echo "   rewrote Mac paths in .workspace/${f#./}"
done
left="$(cd "$dest/.workspace" && grep -rlIF --exclude='*.bak*' "$mac_home/" . || true)"
[ -z "$left" ] || bad "Mac paths remain in .workspace/: $(tr '\n' ' ' <<<"$left")"
[ "$(jq -r '.agterm_workspace // empty' "$dest/.workspace/settings.json" 2>/dev/null)" = "$ws" ] \
  || bad "agterm_workspace of .workspace/settings.json is not $ws"
ls "$dest"/.workspace/projects/*.json >/dev/null 2>&1 || bad ".workspace/projects/ holds no .json file"
cfg="$dest/.workspace/autopilot/config.yaml"
[ -f "$cfg" ] || bad "there is no .workspace/autopilot/config.yaml"
for key in SLACK_APP_TOKEN SLACK_BOT_TOKEN LINEAR_API_KEY; do
  grep -qE "^$key=.+" "$dest/.workspace/autopilot/secrets.env" 2>/dev/null || bad "secrets.env has no value for $key"
done
src="$(sed -n 's/^ *source_dir: *"\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' "$cfg" 2>/dev/null | head -n 1)"
[ -d "$src" ] || bad "service.source_dir of config.yaml is not a folder in the box: $src"
if [ "$harness" = opencode ]; then
  config="$agent_home/opencode.jsonc"
  [ -f "$config" ] || config="$agent_home/opencode.json"
  # the provider of the default model; one that the config itself defines brings its own key
  provider="$(jq -r '(.model // "" | split("/")[0]) as $p | if .provider[$p]? then "" else $p // "" end' "$config" 2>/dev/null || true)"
  # a control room on another provider than the owner's config runs every role there: that provider signs in
  room_provider="$run_provider"
  if [ -z "$room_provider" ]; then
    room_provider="$(provider_record "$dest/.workspace/autopilot/provider")" || die "cannot read the provider of the control room"
  fi
  provider="$(signin_provider "$provider" "$room_provider")"
  if ! opencode_signed_in "$provider"; then
    echo "   OpenCode: pick a headless (device code) sign-in, a browser on your Mac cannot reach the box"
    opencode auth login ${provider:+"$provider"} \
      || die "the OpenCode sign-in did not finish"
  fi
  echo "   OpenCode signed in${provider:+ to $provider}"
fi

echo "== base directory"
# the box's base directory of this workspace: settings.json base_dir and the local index
st="$dest/.workspace/settings.json"
if ! jq -e --arg d "$dest" '.base_dir == $d' "$st" >/dev/null 2>&1; then
  tmp="$(mktemp "$st.XXXXXX")"
  jq --arg d "$dest" '.base_dir = $d' "$st" > "$tmp" && chmod 600 "$tmp" && mv "$tmp" "$st" \
    || bad "cannot set base_dir in .workspace/settings.json"
fi
index="$HOME/.agents/sadensmol-workspaces.json"
mkdir -p "$(dirname "$index")"
[ -f "$index" ] || echo '{}' > "$index"
tmp="$(mktemp "$index.XXXXXX")"
jq --arg n "$ws" --arg d "$dest" '.[$n] = $d' "$index" > "$tmp" && chmod 600 "$tmp" && mv "$tmp" "$index" \
  || bad "cannot record $dest in $index"
echo "   $dest"

echo "== folder trust"
dir="$(readlink -f "$dest")"
conf="${CLAUDE_CONFIG_DIR:-$HOME}/.claude.json"
[ -f "$conf" ] || echo '{}' > "$conf"
if [ "$(jq -r --arg d "$dir" '.projects[$d].hasTrustDialogAccepted // false' "$conf")" != true ]; then
  tmp="$(mktemp "$conf.XXXXXX")"
  jq --arg d "$dir" '.projects[$d].hasTrustDialogAccepted = true' "$conf" > "$tmp" && chmod 600 "$tmp" && mv "$tmp" "$conf" \
    || bad "cannot record the folder trust of $dir"
fi
if [ -d "$HOME/.gemini" ] || [ "$harness" = antigravity ]; then
  agy_trust "$HOME/.gemini/antigravity-cli/settings.json" "$dest" "$(readlink -f "$dest")" \
    && echo "   $dest is trusted" || bad "cannot record the folder trust of $dest for agy"
fi

rm -rf "$inc/copies" "$inc/copies.tar" "$inc/home"
[ "$problems" = 0 ] || hold
harness_file="$dest/.workspace/autopilot/harness"
old_harness="$(cat "$harness_file" 2>/dev/null || echo claude)"
provider_file="$dest/.workspace/autopilot/provider"
model_file="$dest/.workspace/autopilot/model"
# a caller that gives its provider repairs a broken record; without one, a broken record stops an OpenCode control
# room. Claude Code does not read the record.
old_provider=""
if [ "$harness" = opencode ] && ! old_provider="$(provider_record "$provider_file")"; then
  [ -n "$run_provider" ] || die "cannot read the provider of the control room"
  old_provider=broken
fi
old_model=""
if [ "$harness" = opencode ] && ! old_model="$(model_record "$model_file")"; then
  [ -n "$run_model" ] || old_model=""
fi
new_provider="${run_provider:-$old_provider}"
if [ -n "$run_model" ]; then
  new_model="$run_model"
elif [ "$harness" = opencode ] && provider_switches "$old_provider" "$new_provider"; then
  new_model=""
else
  new_model="$old_model"
fi
if [ "$harness" = opencode ] && provider_follow_needed "$new_provider" \
  && ! plugin_ready provider-follow "$dest" "$agent_home"/opencode.jsonc "$agent_home"/opencode.json; then
  die "the OpenCode plugin provider-follow is not loaded in the box, so the subagents of a $new_provider control room would run on another provider: the skill edits of this Mac did not reach it"
fi
provider_changed=0
if [ "$harness" = opencode ] && provider_switches "$old_provider" "$new_provider"; then provider_changed=1; fi
rm -f "$provider_file.before" "$model_file.before"
[ ! -e "$provider_file" ] || cp -p "$provider_file" "$provider_file.before"
[ ! -e "$model_file" ] || cp -p "$model_file" "$model_file.before"
if [ "$harness" = opencode ] && [ -n "$run_provider" ]; then
  write_provider_record "$provider_file" "$run_provider" || die "cannot write the provider of the control room"
fi
if [ "$harness" = opencode ] && [ -n "$new_model" ]; then
  write_provider_record "$model_file" "$new_model" || die "cannot write the model of the control room"
elif [ "$harness" = opencode ] && [ "$provider_changed" = 1 ]; then
  rm -f "$model_file"
fi
if [ "$mode" != sync ] && { [ "$old_harness" != "$harness" ] || [ "$provider_changed" = 1 ]; }; then
  # keep autopilot serve and supervise running so queued inbox items and active runs on other harnesses survive
  printf '%s\n' "$harness" > "$harness_file"
fi
rm -f "$provider_file.before" "$model_file.before"
if [ "$mode" = switch ]; then
  ctl="$HOME/.local/bin/agtermctl"
  "$ctl" session close --target "$old_main" >/dev/null || die "cannot close the old control room $old_main"
  "$ctl" session rename "auto main" --target "${AGTERM_SESSION_ID:?}" >/dev/null || die "cannot name this session auto main"
  mode=main
fi
echo done > "$status"
echo "== the workspace is ready"
if [ "$mode" = main ]; then
  printf '%s\n' "$harness" > "$harness_file"
  # the watchdog brings auto main and its service back when they die
  watch="$(dirname "$src")/scripts/watch.sh"
  if [ -f "$watch" ]; then bash "$watch" install || echo "   the watchdog did not start: $watch"; fi
  if [ "$harness" = opencode ]; then
    # `autopilot opencode` starts the control room, before the control room builds the binary: rebuild when
    # the box lacks one, or its commit/dirty state differs from the synced source
    zsh -lc '
      src="$1"
      head="$(git -C "$src" rev-parse --short HEAD 2>/dev/null || echo none)"
      have="$(autopilot version 2>/dev/null || echo missing)"
      dirty="$(git -C "$src" status --porcelain -- . 2>/dev/null | wc -l | tr -d " ")"
      if [ "$have" = missing ] || [ "$have" = dev ] || [ "$have" != "$head" ] || [ "$dirty" != 0 ]; then
        make -C "$src" build >/dev/null \
          && mkdir -p "$HOME/.local/bin" && ln -sf "$src/bin/autopilot" "$HOME/.local/bin/autopilot"
      fi
    ' zsh "$src" \
      || die "cannot build the autopilot binary in $src"
    # no permissions mode, by the owner's decision: autopilot runs unattended, on a private server with its overlay
    line="$(control_room_line "$new_provider" "$new_model")" || die "cannot start the control room on $new_provider"
    cd "$dest" && exec zsh -lc "$line"
  fi
  if [ "$harness" = antigravity ]; then
    # a control room that ran another harness leaves no agy conversation to resume
    [ "$old_harness" = antigravity ] || rm -f "$dest/.workspace/autopilot/agy-session"
    line="$(agy_line "$dest")" || die "cannot start the Antigravity control room"
    cd "$dest" && exec zsh -lc "$line"
  fi
  cd "$dest" && exec zsh -lc 'claude /autopilot'
fi
