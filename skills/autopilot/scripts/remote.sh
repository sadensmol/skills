#!/usr/bin/env bash
# remote.sh [--harness claude|opencode|antigravity] [--size SIZE] [--force] [--alias NAME] — `/autopilot remote` on the Mac: bring this workspace's
# autopilot up in its remote box, in ONE agterm-server session of the box that is attached here, right
# after the calling session. The calling session is never touched and no window opens.
#   1. The box answers over ssh, else remote-setup.sh installs it; agterm-server runs in it.
#   2. A new box session (in the box workspace named like this one) runs box-session.sh from this skill as
#      its command: disk passphrase and sign-ins typed by the owner there, then the workspace, repos,
#      skills, plugins and checks, then the caller's harness in that same session (`auto main`).
#      When `auto main` already runs, a short `autopilot sync` session does the same without starting an agent, and
#      `auto main` is attached instead. When it runs the other harness or provider, an `autopilot switch` session
#      prepares everything first, then stops that control room and becomes `auto main` on the new harness.
#   3. This script sends the data the box cannot read from the Mac (manifest, .workspace/, skills and
#      commands that are not in a git repo, the router routes files) once the session reports `connected`.
# A workspace has one remote, so it takes no host: the box comes from .workspace/autopilot/remote.yaml, else
# from --alias, else from the one `# autopilot-remote` block of ~/.ssh/config, which remote setup writes.
# The harness is --harness, else the caller's own (harness.sh: claude, opencode or antigravity).
# An OpenCode caller of an OpenCode box gives the box its provider (provider.sh); another caller keeps the box's.
# --force moves .workspace/ in again (the box keeps a backup). Last line: `AUTO_MAIN=<local session id>`.
set -euo pipefail

die() { echo "remote: $*" >&2; exit 1; }

alias="" size="" force=0 harness=""
while [ $# -gt 0 ]; do
  case "$1" in
    --alias) alias="${2:?--alias needs a value}"; shift 2 ;;
    --size) size="${2:?--size needs a value}"; shift 2 ;;
    --force) force=1; shift ;;
    --harness) harness="${2:?--harness needs a value}"; shift 2 ;;
    -*) die "unknown option $1" ;;
    *) die "it takes no ssh host: a workspace has one remote (remote.yaml, else the box of remote setup)" ;;
  esac
done
[ -z "$size" ] || [[ "$size" =~ ^[0-9]+[MGT]$ ]] || die "the size must look like 100G"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
case "$harness" in ""|claude|opencode|antigravity) ;; *) die "--harness must be claude, opencode or antigravity" ;; esac
ctl="${AGTERMCTL:-agtermctl}"
command -v "$ctl" >/dev/null || die "agtermctl is not on PATH"
[ -n "${AGTERM_SESSION_ID:-}" ] && [ -n "${AGTERM_WINDOW_ID:-}" ] || die "run it in an agterm session"
socket=()
[ -n "${AGTERM_SOCKET:-}" ] && socket=(--socket "$AGTERM_SOCKET")
L() { "$ctl" "$@" "${socket[@]}"; }

W="$PWD"
while [ "$W" != / ] && [ ! -d "$W/.workspace/autopilot" ]; do W="$(dirname "$W")"; done
[ -d "$W/.workspace/autopilot" ] || die "no folder above $PWD holds .workspace/autopilot/"
for f in settings.json autopilot/config.yaml autopilot/secrets.env; do
  [ -f "$W/.workspace/$f" ] || die "missing $W/.workspace/$f"
done
ws="$(jq -r '.agterm_workspace // empty' "$W/.workspace/settings.json")"
[ -n "$ws" ] || die "key agterm_workspace is missing in $W/.workspace/settings.json"
[[ "$ws" =~ ^[A-Za-z0-9._-]+$ ]] || die "agterm_workspace may hold letters, digits, dot, dash and underscore only"
cfg="$W/.workspace/autopilot/config.yaml"
remote_file="$W/.workspace/autopilot/remote.yaml"

# --- the box: remote.yaml, else the one block of ~/.ssh/config ---
host=""
yaml_value() { sed -n "s/^$1: *\"\{0,1\}\([^\"]*\)\"\{0,1\} *$/\1/p" "$remote_file"; }
if [ -f "$remote_file" ]; then
  had="$(yaml_value box_alias)"
  [ -z "$alias" ] || [ "$alias" = "$had" ] || die "this workspace already has the remote $had: remove $remote_file to move it"
  alias="$had"
  host="$(yaml_value ssh_host)"
fi
caller_harness=""
explicit_harness="$harness"
if [ -z "$harness" ]; then
  caller_harness="$(bash "$here/harness.sh")" || exit 1
  harness="$caller_harness"
  eval_py="${AUTOPILOT_MODEL_EVAL:-$(cd "$here/../../.." 2>/dev/null && pwd)/harness/model_eval.py}"
  if [ -f "$eval_py" ] && command -v python3 >/dev/null 2>&1; then
    eval_out="$(python3 -I "$eval_py" eval 2>/dev/null <<JSON || true
{"workspace_base":"$W","caller":"autopilot.remote","scope":"main","harness":"auto","provider":"auto","task_domain":"control-room","capability":"execute","complexity":"medium","risk":"medium","baseline":{"harness":"$caller_harness"}}
JSON
)"
    if [ -n "$eval_out" ]; then
      eval_h="$(jq -r '.effective_harness // empty' <<<"$eval_out" 2>/dev/null || true)"
      eval_mode="$(jq -r '.mode // empty' <<<"$eval_out" 2>/dev/null || true)"
      [ "$eval_h" != claude-code ] || eval_h=claude
      case "$eval_h" in claude|opencode|antigravity) harness="$eval_h" ;; esac
      if [ "$eval_mode" = enforce ]; then
        eval_p="$(jq -r '.effective_provider // empty' <<<"$eval_out" 2>/dev/null || true)"
        eval_m="$(jq -r '(.effective.agy_model // (if .effective.model then (.effective.model + (if .effective.effort then "#" + .effective.effort else "" end)) else "" end)) // empty' <<<"$eval_out" 2>/dev/null || true)"
        [ -z "$eval_p" ] || [ "$harness" != opencode ] || provider="$eval_p"
        [ -z "$eval_m" ] || model="$eval_m"
      fi
    fi
  fi
fi
provider="${provider:-}" model="${model:-}"
if [ -z "$provider" ] && [ "$harness" = opencode ] && [ -n "${OPENCODE_SESSION_ID:-}" ]; then
  provider="$(bash "$here/provider.sh")" || exit 1
  model="${model:-$(bash "$here/provider.sh" --model)}" || exit 1
fi
agent_home="$HOME/.claude" skills_source="$HOME/.claude/skills"
case "$harness" in
  opencode) agent_home="$HOME/.config/opencode" skills_source="$HOME/.agents/skills" ;;
  # harness/antigravity/install.sh registers the namespace folders of ~/.agents/skills and writes the commands,
  # agents and GEMINI.md itself, so the box needs only the skill links and that installer
  antigravity) agent_home="$HOME/.gemini" skills_source="$HOME/.agents/skills" ;;
esac
[ -d "$skills_source" ] || die "there are no skills for $harness on this Mac: $skills_source is missing"
if [ -z "$alias" ]; then
  blocks="$(sed -n 's/^# autopilot-remote \(.*\) begin$/\1/p' "$HOME/.ssh/config" 2>/dev/null || true)"
  [ -n "$blocks" ] || die "no box yet: run /autopilot remote setup <ssh-host> first"
  [ "$(wc -l <<<"$blocks")" -eq 1 ] || die "several boxes in ~/.ssh/config ($(tr '\n' ' ' <<<"$blocks")): pass --alias NAME"
  alias="$blocks"
fi
[[ "$alias" =~ ^[A-Za-z0-9._-]+$ ]] || die "the alias may hold letters, digits, dot, dash and underscore only"
block_value() {
  awk -v a="$alias" -v k="$1" '$0 == "# autopilot-remote " a " begin" {f=1; next}
    $0 == "# autopilot-remote " a " end" {f=0} f && $1 == k {print $2}' "$HOME/.ssh/config" 2>/dev/null
}
[ -n "$host" ] || host="$(block_value ProxyJump)"
[ -n "$host" ] || die "no ~/.ssh/config block names the host of $alias: run /autopilot remote setup <ssh-host>"
port="$(block_value Port)"

B() { ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=3 "$alias" "$@"; }
bctl="\$HOME/.local/bin/agtermctl"

echo "== box $alias (through $host)"
if B true 2>/dev/null; then
  echo "   answers"
else
  echo "   does not answer: installing it"
  args=("$host" --alias "$alias")
  [ -z "$port" ] || args+=(--port "$port")
  bash "$here/remote-setup.sh" "${args[@]}" || die "remote-setup failed"
fi
if ! B "test -x $bctl"; then
  set +e; "$ctl" server install "$alias"; rc=$?; set -e
  case "$rc" in 0|3) ;; *) die "agtermctl server install failed (exit $rc)" ;; esac
fi
B "test -x $bctl" || die "agterm-server is missing in the box"
echo "   agterm-server runs"

# The box's skill edits come to this Mac first (the owner confirms them in a dialog here), so the image
# check below and the mirrors use them. Then a box whose image is older than remote/ is rebuilt.
echo "== skill edits of the box"
(cd "$W" && AUTOPILOT_HARNESS="$harness" AGT_SOCKET="${AGTERM_SOCKET:-}" bash "$here/sync-skills.sh" --confirm-in "$AGTERM_SESSION_ID") \
  || echo "   note: the box's skill edits are not on this Mac: run /autopilot remote sync-skills"
# shellcheck source=box-image.sh
. "$here/box-image.sh"
want_image="$(box_image_hash)"
have_image="$(B "cat $box_image_file 2>/dev/null" || true)"
if [ "$have_image" != "$want_image" ]; then
  echo "== the box image is older than this skill's remote/: rebuilding it (the box restarts, its disk closes)"
  args=("$host" --alias "$alias")
  [ -z "$port" ] || args+=(--port "$port")
  bash "$here/remote-setup.sh" "${args[@]}" || die "remote-setup failed"
  [ "$(B "cat $box_image_file 2>/dev/null" || true)" = "$want_image" ] || die "the rebuilt box does not run the new image"
  echo "   the box runs the new image"
fi
# agterm hooks: a box session's skill edits and its requests to the host arrive as mirrored notifications
# (sync-skills, host-request); a start of agterm,
# which never saves an attached box session, starts the follower that attaches every box session again (reattach)
hooks_conf="$(L hooks list --json | jq -r '.result.hooks.path // empty')"
for hook_line in "on notify bash $(printf '%q' "$here/sync-skills.sh") --event" \
    "on notify bash $(printf '%q' "$here/host-request.sh") --event" \
    "on app.launched bash $(printf '%q' "$here/reattach.sh")"; do
  if [ -n "$hooks_conf" ] && ! grep -qxF "$hook_line" "$hooks_conf" 2>/dev/null; then
    mkdir -p "$(dirname "$hooks_conf")" && printf '%s\n' "$hook_line" >> "$hooks_conf"
    L hooks reload >/dev/null && echo "   agterm hook added: ${hook_line%% bash *}"
  fi
done

if [ ! -f "$remote_file" ] && (cd "$W" && autopilot ping >/dev/null 2>&1); then
  die "autopilot runs for this workspace on this Mac: stop it first (/autopilot stop), one service per workspace"
fi

# --- the data the box cannot read from the Mac ---
echo "== skills, plugins and repos of this Mac"
data="$(mktemp -d)"
chmod 700 "$data"
trap 'rm -rf "$data"' EXIT
box_home="$(B 'printf %s "$HOME"')"
dest="$box_home/workspaces/$ws"
realpath_of() { python3 -I -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$1"; }
git_top() { git -C "$1" rev-parse --show-toplevel 2>/dev/null; }
github_slug() {
  local rest
  rest="$(sed -nE 's#^(git@github\.com:|ssh://git@github\.com/|https://github\.com/)##p' <<<"$1")"
  rest="${rest%/}"; rest="${rest%.git}"
  if [[ "$rest" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]]; then printf '%s' "$rest"; fi
}
slug_of() { github_slug "$(git -C "$1" remote get-url origin 2>/dev/null || true)"; }
box_path() {
  case "$1" in
    "$W"/*) printf '%s/%s' "$dest" "${1#"$W"/}" ;;
    *) printf '%s/skill-repos/%s' "$box_home" "$(basename "$1")" ;;
  esac
}
mirrors=()
add_mirror() {
  [ -n "$(slug_of "$1")" ] || return 1
  case " ${mirrors[*]-} " in *" $1 "*) return 0 ;; esac
  mirrors+=("$1")
}
warn() { echo "   NOT READY: $*"; }
m="$data/manifest"
put() { local IFS=$'\t'; printf '%s\n' "$*" >> "$m"; }
put mac_home "$HOME"
put mac_workspace "$W"
put force "$force"
# the box commits as the owner: run sessions need an author identity
git_name="$(git config --global --get user.name || true)"
git_email="$(git config --global --get user.email || true)"
if [ -n "$git_name" ] && [ -n "$git_email" ]; then put git_name "$git_name"; put git_email "$git_email"
else warn "git user.name or user.email is not set globally on this Mac: run sessions in the box cannot commit"; fi

copies=()
for entry in "$skills_source"/*; do
  name="$(basename "$entry")"
  rp="$(realpath_of "$entry")"
  [ -d "$rp" ] || continue
  [ -f "$rp/SKILL.md" ] || { [ "$harness" != claude ] && [ -n "$(find "$rp" -name SKILL.md -print -quit)" ]; } || continue
  top="$(git_top "$rp" || true)"
  if [ -n "$top" ] && add_mirror "$top"; then put skill "$name" "$(box_path "$top")${rp#"$top"}"
  else copies+=("$name"); put copy "$name"; fi
done
for entry in "$agent_home"/commands/*.md "$agent_home"/command/*.md; do
  [ -e "$entry" ] || continue
  [ "$harness" != antigravity ] || break
  name="$(basename "$entry")"
  rp="$(realpath_of "$entry")"
  top="$(git_top "$(dirname "$rp")" || true)"
  if [ -n "$top" ] && add_mirror "$top"; then put command "$name" "$(box_path "$top")${rp#"$top"}"
  else
    rel="${agent_home#"$HOME"/}/commands"
    mkdir -p "$data/home/$rel" && cp "$rp" "$data/home/$rel/$name"
    put command "$name" ""
  fi
done
links=(agents CLAUDE.md)
[ "$harness" != opencode ] || links=(agents agent AGENTS.md skills plugins plugin)
[ "$harness" != antigravity ] || links=()
for rel in ${links[@]+"${links[@]}"}; do
  p="$agent_home/$rel"
  [ -L "$p" ] || continue
  rp="$(realpath_of "$p")"; d="$rp"; [ -d "$d" ] || d="$(dirname "$rp")"
  top="$(git_top "$d" || true)"
  if [ -n "$top" ] && add_mirror "$top"; then put link "$rel" "$(box_path "$top")${rp#"$top"}"
  else warn "$p is not in a github.com repo: the box cannot get it"; fi
done
if [ "$harness" = opencode ]; then
  for entry in "$agent_home"/*.json "$agent_home"/*.jsonc; do
    [ -f "$entry" ] || continue
    [ "$(basename "$entry")" != tui.json ] || continue
    mkdir -p "$data/home/.config/opencode"
    cp "$entry" "$data/home/.config/opencode/$(basename "$entry")"
  done
  for rel in agents agent AGENTS.md skills plugins plugin; do
    p="$agent_home/$rel"
    [ -e "$p" ] && [ ! -L "$p" ] || continue
    mkdir -p "$data/home/.config/opencode"
    cp -RL "$p" "$data/home/.config/opencode/$rel"
  done
fi
if [ "$harness" = claude ]; then
km="$HOME/.claude/plugins/known_marketplaces.json"
if [ -f "$km" ]; then
  while IFS=$'\t' read -r mname mkind msrc; do
    case "$mkind" in
      github) put market "$mname" github "$msrc" ;;
      directory)
        top="$(git_top "$(realpath_of "$msrc")" || true)"
        if [ -n "$top" ] && add_mirror "$top"; then put market "$mname" directory "$(box_path "$top")"
        else warn "marketplace $mname is not in a github.com repo: the box cannot get it"; fi ;;
      *) warn "marketplace $mname has the source type $mkind, which the box does not mirror" ;;
    esac
  done < <(jq -r 'to_entries[] | [.key, (.value.source.source // ""), (.value.source.repo // .value.source.path // "")] | @tsv' "$km")
fi
ip="$HOME/.claude/plugins/installed_plugins.json"
if [ -f "$ip" ]; then
  while read -r id; do put plugin "$id"; done < <(jq -r '.plugins | keys[]' "$ip")
fi
fi
src_dir="$(sed -n 's/^ *source_dir: *"\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' "$cfg" | head -n 1)"
[ -d "$src_dir" ] || die "service.source_dir of config.yaml is not a folder on this Mac: $src_dir"
src_top="$(git_top "$src_dir")" || die "service.source_dir is not in a git repo: $src_dir"
add_mirror "$src_top" || warn "the autopilot source $src_top has no github.com origin"
# each harness installs its own wiring from the same mirrored skills repo
skills_top="$(git_top "$here" || true)"
installer=claude-code
[ "$harness" = claude ] || installer="$harness"
if [ -n "$skills_top" ] && [ -x "$skills_top/harness/$installer/install.sh" ]; then
  if add_mirror "$skills_top"; then
    put harness "$(box_path "$skills_top")/harness/$installer/install.sh"
    if [ -f "$skills_top/skills/antigravity/scripts/ensure-agy.sh" ]; then
      put ensure_agy "$(box_path "$skills_top")/skills/antigravity/scripts/ensure-agy.sh"
    fi
  else warn "the skills repo $skills_top has no github.com origin: the box cannot set its $harness settings"; fi
fi
projects=0 project_rels=" "
for pf in "$W"/.workspace/projects/*.json; do
  [ -f "$pf" ] || continue
  for name in $(jq -r '.repos[]?.name' "$pf"); do
    mac="$(sed -n "s/^ *$name: *\"\{0,1\}\([^\"#]*\)\"\{0,1\} *$/\1/p" "$cfg" | head -n 1)"
    [ -n "$mac" ] || mac="$W/$name"
    [ -d "$mac/.git" ] || { warn "project repo $name has no clone at $mac"; continue; }
    slug="$(slug_of "$mac")"
    [ -n "$slug" ] || { warn "project repo $name has no github.com origin"; continue; }
    [ -z "$(git -C "$mac" status --porcelain)" ] || echo "   note: $mac has uncommitted changes; they stay on this Mac"
    projects=$((projects + 1))
    # every project repo lives in the workspace folder; in the picker it is checked by default
    case "$mac" in
      "$W"/*) project_rels+="${mac#"$W"/} " ;;
      *) die "project repo $name is at $mac, outside the workspace folder $W: every project lives inside it" ;;
    esac
  done
done
for top in ${mirrors[@]+"${mirrors[@]}"}; do
  branch="$(git -C "$top" symbolic-ref --short HEAD 2>/dev/null || true)"
  [ -n "$branch" ] || { warn "$top is on a detached HEAD: check out a branch"; continue; }
  put mirror "$(box_path "$top")" "$(slug_of "$top")" "$branch"
  put path "$top" "$(box_path "$top")"
  dirty="$(git -C "$top" status --porcelain | wc -l | tr -d ' ')"
  ahead="$(git -C "$top" rev-list --count '@{u}..HEAD' 2>/dev/null || echo '?')"
  if [ "$dirty" != 0 ] || [ "$ahead" != 0 ]; then
    echo "   COMMIT AND PUSH: $top ($dirty uncommitted, $ahead unpushed on $branch): the box gets only what is pushed"
  fi
done
# the repos at the top of the workspace folder (project repos too, checked by default): the owner picks
# which ones the box checks out; each answer is kept in remote-repos.json, so a later run asks only about a
# repo that is new in the folder
choices="$W/.workspace/autopilot/remote-repos.json"
[ -f "$choices" ] || (umask 077; echo '{"chosen":[],"skipped":[]}' > "$choices")
add_repo() { local mac="$W/$1"; put project "$(box_path "$mac")" "$(slug_of "$mac")"; put path "$mac" "$(box_path "$mac")"; }
listed() { awk -F'\t' -v p="$1" '$1 == "project" && $2 == p { f = 1 } END { exit !f }' "$m"; }
new_repos=() chosen=0
for g in "$W"/*/.git; do
  [ -e "$g" ] || continue
  mac="${g%/.git}"; rel="${mac#"$W"/}"
  [ -n "$(slug_of "$mac")" ] || continue
  case " ${mirrors[*]-} " in *" $mac "*) continue ;; esac
  listed "$(box_path "$mac")" && continue
  if jq -e --arg r "$rel" '.skipped | index($r)' "$choices" >/dev/null && [[ "$project_rels" == *" $rel "* ]]; then
    echo "   NOT READY: the project repo $rel is unchecked in remote-repos.json: autopilot cannot work on it in the box"
  fi
  if jq -e --arg r "$rel" '.chosen | index($r)' "$choices" >/dev/null; then add_repo "$rel"; chosen=$((chosen + 1))
  elif ! jq -e --arg r "$rel" '.skipped | index($r)' "$choices" >/dev/null; then new_repos+=("$rel"); fi
done
echo "   ${#mirrors[@]} mirrored repos, $projects project repos, $chosen chosen repos, ${#copies[@]} copied skills"
[ "${#new_repos[@]}" = 0 ] || echo "   ${#new_repos[@]} repos of the workspace folder are new: the box session asks which to check out"
tar_flags=()
[ "$(uname -s)" != Darwin ] || tar_flags=(--no-xattrs --no-mac-metadata)
if [ "${#copies[@]}" -gt 0 ]; then
  COPYFILE_DISABLE=1 tar -C "$skills_source" -chf "$data/copies.tar" ${tar_flags[@]+"${tar_flags[@]}"} "${copies[@]}"
fi
COPYFILE_DISABLE=1 tar -cf "$data/workspace.tar" -C "$W" ${tar_flags[@]+"${tar_flags[@]}"} \
  --exclude '*.bak' --exclude '*.bak-*' --exclude '.workspace/autopilot/autopilot.db*' \
  --exclude '.workspace/autopilot/*.sock*' --exclude '.workspace/autopilot/supervise.*' \
  --exclude '.workspace/autopilot/remote.yaml' --exclude '.workspace/autopilot/remote-session.json' \
  --exclude '.workspace/autopilot/sync-skills*' --exclude '.workspace/autopilot/follow*' .workspace
for f in "$agent_home"/*-routes.json "$HOME"/.agents/*-routes.json; do
  [ -f "$f" ] || continue
  rel="${f#"$HOME"/}"
  mkdir -p "$data/home/$(dirname "$rel")" && cp "$f" "$data/home/$rel"
done

# --- the box session ---
# box_session_id <name>: the live session of that name in the box workspace, empty when none
box_session_id() {
  B "$bctl tree --json" | jq -r --arg ws "$ws" --arg n "$1" '[.result.tree.workspaces[]? | select(.name == $ws)
    | .sessions[]? | select(.name == $n and ((.ended // false) | not)) | .id] | first // empty'
}
# attach <box session id>: show it as a new session right after the calling one (or select the row already
# showing it); prints the local session id
attach() {
  local local_id
  local_id="$(L tree --json --window "$AGTERM_WINDOW_ID" | jq -r --arg r "$1" --arg h "$alias" \
    '[.. | objects | select(.remoteSessionID? == $r and (.remoteHost // $h) == $h) | .id] | first // empty')"
  if [ -z "$local_id" ]; then
    local_id="$(L zmx attach "$alias" "$1" --window "$AGTERM_WINDOW_ID" --json | jq -r '.result.id')"
    [ -n "$local_id" ] && [ "$local_id" != null ] || die "cannot attach the box session $1"
    L session move --after "$AGTERM_SESSION_ID" --target "$local_id" --window "$AGTERM_WINDOW_ID" >/dev/null
  fi
  L session select --target "$local_id" --window "$AGTERM_WINDOW_ID" >/dev/null
  printf '%s' "$local_id"
}

# a box session that stopped NOT READY is renamed; a new run replaces it
failed_name="autopilot remote: not ready"
for old in $(B "$bctl tree --json" | jq -r --arg ws "$ws" --arg n "$failed_name" \
    '.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]? | select(.name == $n) | .id'); do
  for row in $(L tree --json --window "$AGTERM_WINDOW_ID" | jq -r --arg r "$old" '.. | objects | select(.remoteSessionID? == $r) | .id'); do
    L session close --target "$row" --window "$AGTERM_WINDOW_ID" >/dev/null 2>&1 || true
  done
  B "$bctl session close --target $old" >/dev/null 2>&1 || true
done
main_id="$(box_session_id "auto main")"
# the box keeps its provider when this caller gives none; a box from before the provider record runs on openai. An
# empty record is a failed detection: a caller with a provider replaces it, and box-session.sh refuses it otherwise.
box_provider="$(B "cat '$dest/.workspace/autopilot/provider' 2>/dev/null || echo missing")"
case "$box_provider" in missing) box_provider=openai ;; "") box_provider=broken ;; esac
box_model="$(B "cat '$dest/.workspace/autopilot/model' 2>/dev/null || echo missing")"
case "$box_model" in missing) box_model="" ;; "") box_model=broken ;; esac
same_provider=1
[ "$harness" != opencode ] || [ -z "$provider" ] || [ "$box_provider" = "$provider" ] || same_provider=0
same_model=1
[ "$harness" != opencode ] || [ -z "$model" ] || [ "$box_model" = "$model" ] || same_model=0
if [ -z "$main_id" ]; then
  mode=main name="auto main"
elif [ "$(B "cat '$dest/.workspace/autopilot/harness' 2>/dev/null || echo claude")" = "$harness" ] && [ "$same_provider" = 1 ] && [ "$same_model" = 1 ]; then
  mode=sync name="autopilot sync"
else
  mode=switch name="autopilot switch"
  dest_label="${model:-$provider}"
  echo "   auto main moves to $harness${dest_label:+ on $dest_label}"
fi
token="$(openssl rand -hex 8)"  # pragma: allowlist secret
b64="$(base64 < "$here/box-session.sh" | tr -d '\n')"
echo "== box session \"$name\": the owner answers its prompts (disk passphrase, sign-ins) there"
# shellcheck disable=SC2016
rid="$(B "bash -s -- $(printf '%q ' "$b64" "$ws" "$name" "$mode" "$token" "$size" "$harness" "$main_id" "$provider" "$model")" <<'EOS' | jq -r '.result.id'
b64="$1" ws="$2" name="$3" mode="$4" token="$5" size="${6:-}" harness="$7" old_main="${8:-}" provider="${9:-}" model="${10:-}"
cmd="bash -c \"\$(printf %s $b64 | base64 -d)\" box-session $(printf '%q ' "$mode" "$ws" "$token" "$size" "$harness" "$old_main" "$provider" "$model")"
"$HOME/.local/bin/agtermctl" session new --workspace-name "$ws" --create-workspace --cwd "$HOME" --name "$name" \
  --no-select --json --command "zsh -lc $(printf %q "$cmd")"
EOS
)"
[ -n "$rid" ] && [ "$rid" != null ] || die "cannot start the box session"
local_id="$(attach "$rid")"
echo "   shown here as agterm://session/$local_id"
# follow.sh closes every row of the box workspace when the session of remote-session.json ends
session_file="$W/.workspace/autopilot/remote-session.json"
record_main() {
  (umask 077; jq -n --arg a "$alias" --arg r "$1" --arg after "$AGTERM_SESSION_ID" --arg w "$AGTERM_WINDOW_ID" \
    '{box_alias: $a, box_session_id: $r, after: $after, window_id: $w}' > "$session_file.tmp") \
    && mv "$session_file.tmp" "$session_file"
}
[ "$mode" != switch ] || record_main "$rid"

box_agent_home="\$HOME/.claude"
[ "$harness" != opencode ] || box_agent_home="\$HOME/.config/opencode"
[ "$harness" != antigravity ] || box_agent_home="\$HOME/.gemini"
inc="$box_agent_home/.autopilot-incoming/$token"
if [ ! -f "$remote_file" ]; then
  (umask 077; printf 'ssh_host: "%s"\nbox_alias: "%s"\nbox_folder: "%s"\nharness: "%s"\n' "$host" "$alias" "$dest" "$harness" > "$remote_file")
fi
# stage: the box session's status; `gone` when the session ended without one
stage() {
  B "cat \$HOME/.autopilot-remote-$token 2>/dev/null || { $bctl tree --json | jq -e --arg r '$rid' 'any(.. | objects; .id? == \$r)' >/dev/null || echo gone; }" \
    2>/dev/null | tail -n 1
}
sent=0 skills_sent=0 s=""
for _ in $(seq 1440); do
  s="$(stage || true)"
  case "$s" in
    connected)
      if [ "$sent" = 0 ]; then
        if [ "${#new_repos[@]}" -gt 0 ]; then
          # at most 50 choices per question
          picked=() answered=1 i=0
          while [ "$i" -lt "${#new_repos[@]}" ]; do
            qargs=()
            for r in "${new_repos[@]:$i:50}"; do
              qargs+=(--choice "$r")
              if [[ "$project_rels" == *" $r "* ]]; then qargs+=(--choice-subtitle "$r=a project repo of this workspace" --checked "$r"); fi
            done
            ans="$(L ask open "Check out in the remote workspace $ws?" --multiple "${qargs[@]}" \
              --message "Checked repos are cloned in the box. Unchecked ones are not asked again." \
              --target "$local_id" --timeout 1800 2>/dev/null || true)"
            if [ "$(jq -r '.result // empty' <<<"$ans" 2>/dev/null)" = answered ]; then
              while read -r r; do [ -n "$r" ] && picked+=("$r"); done < <(jq -r '.selected[]?' <<<"$ans")
            else
              answered=0
            fi
            i=$((i + 50))
          done
          if [ "$answered" = 1 ]; then
            tmp="$(mktemp "$choices.XXXXXX")"
            jq --argjson all "$(printf '%s\n' "${new_repos[@]}" | jq -R . | jq -s .)" \
               --argjson sel "$(printf '%s\n' ${picked[@]+"${picked[@]}"} | jq -R 'select(length > 0)' | jq -s .)" \
               '.chosen = (.chosen + $sel | unique) | .skipped = (.skipped + ($all - $sel) | unique)' "$choices" > "$tmp" \
              && chmod 600 "$tmp" && mv "$tmp" "$choices"
          else
            echo "   the repo question was not answered: the next run asks again"
          fi
          for r in ${picked[@]+"${picked[@]}"}; do add_repo "$r"; echo "   will check out $r"; done
        fi
        # agterm-server's agent hooks go into ~/.claude, which is on the open disk now
        "$ctl" server install "$alias" >/dev/null 2>&1 || echo "   note: agterm-server's agent hooks are still incomplete"
        COPYFILE_DISABLE=1 tar -C "$data" ${tar_flags[@]+"${tar_flags[@]}"} -cf - . | B "tar -C $inc -xf - --warning=no-unknown-keyword --no-same-owner && touch $inc/ready" \
          || die "cannot send the data to the box"
        echo "   data sent"
        sent=1
      fi ;;
    mirrors)
      # the box reset its skill mirrors to origin: this Mac's uncommitted and unpushed skill work goes in
      # again before the box checks the skills
      if [ "$skills_sent" = 0 ]; then
        # a box whose disk was closed could not send its edits before: they come to this Mac first, or they block
        # the way to the box
        (cd "$W" && AUTOPILOT_HARNESS="$harness" AGT_SOCKET="${AGTERM_SOCKET:-}" bash "$here/sync-skills.sh" --confirm-in "$AGTERM_SESSION_ID") \
          || echo "   note: the box's skill edits are not on this Mac"
        (cd "$W" && AUTOPILOT_HARNESS="$harness" bash "$here/sync-skills.sh" --to-box) \
          || echo "   note: this Mac's skill edits are not all in the box: run /autopilot remote sync-skills"
        B "touch $inc/skills-sent" || die "cannot tell the box that the skill edits are sent"
        skills_sent=1
      fi ;;
    done|failed|gone) break ;;
  esac
  sleep 5
done
[ "$mode" != switch ] || [ "$s" = done ] || record_main "$main_id"
case "$s" in
  done) ;;
  failed)
    B "$bctl session rename '$failed_name' --target $rid" >/dev/null 2>&1 || true
    L session rename "$failed_name" --target "$local_id" --window "$AGTERM_WINDOW_ID" >/dev/null 2>&1 || true
    die "the box session \"$failed_name\" shows what is NOT READY: fix it, then run /autopilot remote again" ;;
  gone) die "the box session \"$name\" ended before it finished" ;;
  *) die "the box session \"$name\" did not finish within 2 hours" ;;
esac
B "rm -rf $inc \$HOME/.autopilot-remote-*" || true
if grep -q '^harness:' "$remote_file"; then
  tmp="$(mktemp "$remote_file.XXXXXX")"
  sed "s/^harness:.*/harness: \"$harness\"/" "$remote_file" > "$tmp" && chmod 600 "$tmp" && mv "$tmp" "$remote_file"
else
  printf 'harness: "%s"\n' "$harness" >> "$remote_file"
fi
if [ "$mode" = sync ]; then
  L session close --target "$local_id" --window "$AGTERM_WINDOW_ID" >/dev/null 2>&1 || true
  local_id="$(attach "$main_id")"
else
  main_id="$rid"
  [ "$mode" != switch ] || L session rename "auto main" --target "$local_id" --window "$AGTERM_WINDOW_ID" >/dev/null 2>&1 || true
fi
# stop any stale follower before updating remote-session.json and attaching live sessions
bash "$here/follow.sh" --stop "$W"
record_main "$main_id"
# attach already-live terminal sessions (top-level runs first, then companions) immediately in this window
attach_live_sessions() {
   local box mac live shown wid rid parent lid attach_out attach_rc err clients parent_lid attached=0 missing=""
  local err_file="$data/attach.err"
  local ws_args=()
  box="$(B "$bctl tree --json" 2>/dev/null || true)"
   [ -n "$box" ] || die "cannot read the box sessions for attachment"
  mac="$(L tree --json --window "$AGTERM_WINDOW_ID" 2>/dev/null || true)"
   [ -n "$mac" ] || die "cannot read the Mac window for attachment"
  wid="$(jq -r --arg n "$ws" '[.result.tree.workspaces[]? | select(.name == $n) | .id] | first // empty' <<<"$mac")"
  shown="$(jq -r --arg h "$alias" '.. | objects | select(.remoteSessionID? != null and (.remoteHost // $h) == $h)
    | "\(.id) \(.remoteSessionID)"' <<<"$mac")"
  if ! awk -v r="$main_id" '$2 == r {f=1; exit} END {exit !f}' <<<"$shown"; then
    shown="${shown:+$shown$'\n'}$local_id $main_id"
  fi
  live="$(jq -r --arg ws "$ws" '[.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
    | select(.content != "page") | select((.ended // false) | not)] | sort_by(.parent != null) | .[] | "\(.id) \(.parent // "-")"' <<<"$box")"
   while read -r rid parent; do
     [ -n "$rid" ] || continue
     [ "$rid" = "$main_id" ] && continue
     if [ "$parent" != - ]; then
       mac="$(L tree --json --window "$AGTERM_WINDOW_ID")" || die "cannot read restored companion rows"
       shown="$(jq -r --arg h "$alias" '.. | objects | select(.remoteSessionID? != null and (.remoteHost // $h) == $h)
         | "\(.id) \(.remoteSessionID)"' <<<"$mac")"
     fi
     awk -v r="$rid" '$2 == r {f=1; exit} END {exit !f}' <<<"$shown" && continue
    [ "$parent" != - ] && ! awk -v r="$parent" '$2 == r {f=1; exit} END {exit !f}' <<<"$shown" && continue
    ws_args=()
    [ "$parent" = - ] && [ -n "$wid" ] && ws_args=(--workspace "$wid")
     attach_rc=0
     attach_out="$(L zmx attach "$alias" "$rid" --window "$AGTERM_WINDOW_ID" ${ws_args[@]+"${ws_args[@]}"} --json 2>"$err_file")" || attach_rc=$?
     err="$(jq -r '.error // empty' <<<"$attach_out" 2>/dev/null || true)"
     if [ "$attach_rc" -ne 0 ] && [ "${#ws_args[@]}" -gt 0 ] \
       && { [ "$err" = 'zmx.attach --workspace is not supported on this platform' ] \
         || grep -qxF 'zmx.attach --workspace is not supported on this platform' "$err_file"; }; then
       attach_rc=0
       attach_out="$(L zmx attach "$alias" "$rid" --window "$AGTERM_WINDOW_ID" --json 2>"$err_file")" || attach_rc=$?
       lid="$(jq -r '.result.id // empty' <<<"$attach_out" 2>/dev/null || true)"
       if [ "$attach_rc" = 0 ] && [ -n "$lid" ]; then
         L session move "$wid" --target "$lid" --window "$AGTERM_WINDOW_ID" > /dev/null 2>"$err_file" || attach_rc=$?
       fi
     fi
    lid="$(jq -r '.result.id // empty' <<<"$attach_out" 2>/dev/null || true)"
    if [ "$attach_rc" -ne 0 ] || [ -z "$lid" ] || [ "$lid" = null ]; then
      err="$(tr '\n' ' ' < "$err_file" | sed 's/ *$//')"
      [ -n "$err" ] || err="$(jq -r '.error // empty' <<<"$attach_out" 2>/dev/null || true)"
      echo "   note: cannot attach box session $rid${err:+: $err}" >&2
      continue
    fi
    shown="${shown:+$shown$'\n'}$lid $rid"
    attached=1
    echo "   attached live box session $rid as agterm://session/$lid"
   done <<<"$live"
   [ "$attached" = 0 ] || L session select --target "$local_id" --window "$AGTERM_WINDOW_ID" >/dev/null 2>&1 || true
   mac="$(L tree --json --window "$AGTERM_WINDOW_ID")" || die "cannot verify the restored Mac rows"
   shown="$(jq -r --arg h "$alias" --arg ws "$ws" \
     '.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
      | select(.remoteSessionID? != null and (.remoteHost // $h) == $h)
      | "\(.id) \(.remoteSessionID)"' <<<"$mac")"
   while read -r rid parent; do
     [ -n "$rid" ] || continue
     if ! awk -v r="$rid" '$2 == r {f=1; exit} END {exit !f}' <<<"$shown"; then
       missing="${missing:+$missing }$rid"
     elif [ "$parent" != - ]; then
       parent_lid="$(awk -v r="$parent" '$2 == r {print $1; exit}' <<<"$shown")"
       jq -e --arg rid "$rid" --arg parent "$parent_lid" \
         'any(.result.tree.workspaces[]?.sessions[]?; .remoteSessionID == $rid and .parent == $parent)' \
         <<<"$mac" >/dev/null || die "restored companion $rid has the wrong parent on this Mac"
     fi
   done <<<"$live"
   [ -z "$missing" ] || die "live box sessions remain unattached in workspace $ws: $missing"
   for _ in $(seq 10); do
     clients="$(B "$bctl zmx list --json")" || die "cannot verify the restored box clients"
     missing=""
     while read -r rid parent; do
       [ -n "$rid" ] || continue
       jq -e --arg rid "$rid" \
         '.result.zmx.inventoryComplete == true and any(.result.zmx.entries[]?; .sessionID == $rid and .clients > 0)' \
         <<<"$clients" >/dev/null || missing="${missing:+$missing }$rid"
     done <<<"$live"
     [ -n "$missing" ] || break
     sleep 1
   done
   [ -z "$missing" ] || die "restored box sessions still have no connected client: $missing"
   echo "   verified every live terminal session has a Mac row and connected client in workspace $ws"
 }
attach_live_sessions
# follow.sh shows terminal sessions of the box workspace here, now and after each start of agterm (reattach.sh)
nohup bash "$here/follow.sh" "$W" >> "$W/.workspace/autopilot/follow.log" 2>&1 < /dev/null &
echo "   terminal sessions of the box workspace are shown here as they start (follow.sh, pid $!)"
echo "== auto main runs in the box"
echo "AUTO_MAIN=$local_id"
