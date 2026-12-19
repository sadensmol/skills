#!/usr/bin/env bash
# sync-skills.sh [--mark-synced | --to-box | --confirm-in SESSION | --event] — `/autopilot remote sync-skills`
# on the Mac: sync the git skill repos both ways, box -> this Mac first, then this Mac -> the box.
#   Box -> Mac: per repo, the box sends `git diff --binary` from the last synced state (else its HEAD) to its
#   working tree, new files included, without touching its index. This Mac applies it file by file to the
#   working tree only, uncommitted; a file that does not apply stays as it is, and the patch is kept. When no
#   file conflicts, the box records that state as synced. A conflict stops the run before Mac -> box.
#   Mac -> box: per repo, this Mac sends the files whose content, mode or kind differ from the box's working
#   tree (uncommitted and unpushed work included) and the paths it removed; the box takes them into its working
#   tree only and records the result as synced, so its Stop hook does not offer them back. A repo with box
#   edits that are not synced yet, or with box commits this Mac lacks, is skipped. Then the box links the Mac's git-backed skills and commands,
#   runs this skills repo's settings installer of the box's harness, and refreshes the plugins of every directory marketplace
#   that got files. The owner commits and pushes on this Mac.
# --mark-synced: record the box's state as synced and apply nothing to this Mac (the owner merged a conflict by
# hand and keeps this Mac's version), then send this Mac's files to the box.
# --to-box: Mac -> box only (`/autopilot remote` runs it after the box reset its mirrors to origin).
# --confirm-in SESSION: box -> Mac only. Before anything changes, ask the owner in a dialog of THIS Mac's agterm
# over that session row, listing the files and every new executable, symlink or mode change. Skip or no answer:
# nothing.
# --event: run as an agterm hook (`on notify`, hooks.conf). It acts only on the title "autopilot sync-skills",
# which the box's Stop hook sends after skill edits. Anything in the box can send that, so it never applies by
# itself: it runs with --confirm-in in the base directory of the event's agterm workspace and reports with a
# notification.
set -euo pipefail

die() { echo "sync-skills: $*" >&2; exit 1; }
title="autopilot sync-skills"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"

if [ "${1:-}" = --event ]; then
  [ "$(jq -r '.payload.title // empty')" = "$title" ] || exit 0
  C() { agtermctl "$@" --socket "$AGT_SOCKET"; }
  ws="$(C tree --json --window "$AGT_WINDOW_ID" | jq -r --arg w "$AGT_WORKSPACE_ID" \
    '.result.tree.workspaces[]? | select(.id == $w) | .name')"
  base="$(jq -r --arg n "$ws" '.[$n] // empty' "$HOME/.agents/sadensmol-workspaces.json" 2>/dev/null || true)"
  if [ -z "$base" ] || [ ! -d "$base" ]; then
    C notify "no base directory for the agterm workspace \"$ws\"" --title "skills NOT synced from the box" \
      --target "$AGT_SESSION_ID" >/dev/null
    exit 1
  fi
  log="$base/.workspace/autopilot/sync-skills.log"
  if (cd "$base" && bash "$here/sync-skills.sh" --confirm-in "$AGT_SESSION_ID") > "$log" 2>&1; then
    head="skills synced from the box"
  else
    head="skills NOT synced from the box"
  fi
  C notify "$(grep -E '^   ' "$log" | tr -s ' ' | head -c 300)" --title "$head" --target "$AGT_SESSION_ID" >/dev/null
  # the box asked for this Mac: make sure the follower shows its sessions here (follow.sh keeps one per workspace)
  if [ -f "$base/.workspace/autopilot/remote-session.json" ] && [ -f "$here/follow.sh" ]; then
    nohup bash "$here/follow.sh" "$base" >> "$base/.workspace/autopilot/follow.log" 2>&1 < /dev/null &
  fi
  exit 0
fi
mark=0 confirm="" from_box=1 to_box=1
case "${1:-}" in
  "") ;;
  --mark-synced) mark=1 ;;
  --to-box) from_box=0 ;;
  --confirm-in) confirm="${2:?--confirm-in needs a session id}" to_box=0 ;;
  *) die "unknown argument $1" ;;
esac

W="$PWD"
while [ "$W" != / ] && [ ! -d "$W/.workspace/autopilot" ]; do W="$(dirname "$W")"; done
[ -d "$W/.workspace/autopilot" ] || die "no folder above $PWD holds .workspace/autopilot/"
remote_file="$W/.workspace/autopilot/remote.yaml"
[ -f "$remote_file" ] || die "missing $remote_file: run /autopilot remote first"
yaml_value() { sed -n "s/^$1: *\"\{0,1\}\([^\"]*\)\"\{0,1\} *$/\1/p" "$remote_file"; }
alias="$(yaml_value box_alias)" dest="$(yaml_value box_folder)"
harness="${AUTOPILOT_HARNESS:-$(yaml_value harness)}"
harness="${harness:-claude}"
case "$harness" in claude|opencode|antigravity) ;; *) die "harness must be claude, opencode or antigravity" ;; esac
agent_home="$HOME/.claude" skills_source="$HOME/.claude/skills" installer_kind=claude-code
case "$harness" in
  opencode) agent_home="$HOME/.config/opencode" skills_source="$HOME/.agents/skills" installer_kind=opencode ;;
  # its installer writes the commands, agents and GEMINI.md from the skills repo: only the skill links go to the box
  antigravity) agent_home="$HOME/.gemini" skills_source="$HOME/.agents/skills" installer_kind=antigravity ;;
esac
[ -n "$alias" ] || die "key box_alias is missing in $remote_file"
[ -n "$dest" ] || die "key box_folder is missing in $remote_file"
B() { ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=3 "$alias" "$@"; }
box_home="$(B 'printf %s "$HOME"')" || die "the box $alias does not answer"

# the git repos behind this Mac's skills, commands, agents and CLAUDE.md, as remote.sh mirrors them
realpath_of() { python3 -I -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$1"; }
tops=()
add_top() {
  local top
  top="$(git -C "$1" rev-parse --show-toplevel 2>/dev/null)" || return 0
  git -C "$top" remote get-url origin 2>/dev/null | grep -q 'github\.com' || return 0
  case " ${tops[*]-} " in *" $top "*) ;; *) tops+=("$top") ;; esac
}
for e in "$skills_source"/*; do
  rp="$(realpath_of "$e")"
  [ -d "$rp" ] || continue
  [ -f "$rp/SKILL.md" ] || { [ "$harness" != claude ] && [ -n "$(find "$rp" -name SKILL.md -print -quit)" ]; } || continue
  add_top "$rp"
done
for e in "$agent_home"/commands/*.md "$agent_home"/command/*.md "$agent_home/agents" "$agent_home/agent" \
    "$agent_home/CLAUDE.md" "$agent_home/AGENTS.md" "$agent_home/skills" "$agent_home/plugins" "$agent_home/plugin"; do
  [ -L "$e" ] || continue
  rp="$(realpath_of "$e")"; [ -d "$rp" ] || rp="$(dirname "$rp")"; add_top "$rp"
done

keep="$W/.workspace/autopilot/sync-skills"
data="$(mktemp -d)"; trap 'rm -rf "$data"' EXIT
# box -> this Mac (body not indented: it holds a heredoc)
from_box_sync() {
echo "== skills: box $alias -> this Mac"

# 1. fetch: $data/<i>.patch, $data/<i>.meta (repo, box path, box HEAD, box tree) for each repo with box edits
n=0 summary="" risky=""
for top in ${tops[@]+"${tops[@]}"}; do
  case "$top" in "$W"/*) bp="$dest/${top#"$W"/}" ;; *) bp="$box_home/skill-repos/$(basename "$top")" ;; esac
  name="$(basename "$top")"
  # shellcheck disable=SC2016
  B "bash -s -- $(printf '%q' "$bp")" > "$data/out" <<'EOS' || { echo "   $name: the box has no clone at $bp"; continue; }
cd "$1" 2>/dev/null || exit 3
idx="$(mktemp)"; trap 'rm -f "$idx"' EXIT
cp "$(git rev-parse --absolute-git-dir)/index" "$idx" 2>/dev/null || true
GIT_INDEX_FILE="$idx" git add -A
cur="$(GIT_INDEX_FILE="$idx" git write-tree)"
head="$(git rev-parse HEAD)" base="$(git rev-parse 'HEAD^{tree}')"
[ "$(git rev-parse -q --verify refs/autopilot/synced-base || true)" != "$head" ] || base="$(git rev-parse refs/autopilot/synced-tree)"
printf '%s %s\n' "$head" "$cur"
git diff --binary --no-renames "$base" "$cur"
EOS
  tail -n +2 "$data/out" > "$data/$n.patch"
  if [ ! -s "$data/$n.patch" ]; then echo "   $name: no new box edits"; continue; fi
  read -r head cur < "$data/out"
  printf '%s\n' "$top" "$bp" "$head" "$cur" > "$data/$n.meta"
  summary+="$name: $(git apply --numstat "$data/$n.patch" | cut -f3 | tr '\n' ' '); "
  # new executables, symlinks and mode changes: `create mode 100755|120000`, `mode change`
  risky+="$(git apply --summary "$data/$n.patch" | grep -E 'create mode 1(00755|20000)|mode change' | sed 's/^ *//' | tr '\n' ';' || true)"
  n=$((n + 1))
done
[ "$n" -gt 0 ] || { echo "   nothing new from the box"; return 0; }

# 2. the owner's yes, on this Mac
if [ -n "$confirm" ]; then
  sock=()
  [ -z "${AGT_SOCKET:-}" ] || sock=(--socket "$AGT_SOCKET")
  msg="${summary:0:900}"
  [ -z "$risky" ] || msg+=" | ATTENTION, executables, links or mode changes: ${risky:0:400}"
  agtermctl notify "answer the question in this session" --title "skill edits from the box" \
    --target "$confirm" "${sock[@]}" >/dev/null 2>&1 || true
  ans="$(agtermctl ask open "Apply the box's skill edits to this Mac?" --message "$msg" \
    --button apply=Apply --button skip=Skip --default skip --target "$confirm" --timeout 1800 \
    "${sock[@]}" 2>/dev/null || true)"
  [ "$(jq -r '.id // empty' <<<"$ans" 2>/dev/null)" = apply ] || { echo "   not applied: the owner did not choose Apply"; exit 1; }
fi
[ -z "$risky" ] || echo "   ATTENTION, executables, links or mode changes: $risky"

# 3. apply file by file, so a file merged by hand counts as synced once it matches the box
failed=0
for ((i = 0; i < n; i++)); do
  { read -r top; read -r bp; read -r head; read -r cur; } < "$data/$i.meta"
  name="$(basename "$top")" patch="$data/$i.patch"
  applied="" here_already="" conflicts=""
  while IFS= read -r p; do
    if [ "$mark" = 1 ] || git -C "$top" apply -R --check --include="$p" "$patch" 2>/dev/null; then
      here_already+="$p "
    elif git -C "$top" apply --check --include="$p" "$patch" 2>/dev/null; then
      git -C "$top" apply --include="$p" "$patch"
      applied+="$p "
    else
      conflicts+="$p "
    fi
  done < <(git apply --numstat "$patch" | cut -f3)
  [ -z "$applied" ] || echo "   $name: applied, uncommitted: $applied"
  if [ -n "$here_already" ] && [ "$mark" = 1 ]; then echo "   $name: marked synced, not applied: $here_already"
  elif [ -n "$here_already" ]; then echo "   $name: already here: $here_already"; fi
  if [ -n "$conflicts" ]; then
    mkdir -p "$keep" && chmod 700 "$keep" && cp "$patch" "$keep/$name.patch"
    echo "   $name: CONFLICT, not changed here: $conflicts; the box's edits are in $keep/$name.patch"
    failed=1
    continue
  fi
  B "git -C $(printf '%q' "$bp") update-ref refs/autopilot/synced-base $head && git -C $(printf '%q' "$bp") update-ref refs/autopilot/synced-tree $cur" \
    || echo "   $name: the box did not record the synced state: the next sync sends these edits again"
done
[ "$failed" = 0 ] || die "a file has edits on both sides: merge the box's edits from the patch by hand, then run sync-skills again, or run sync-skills --mark-synced to keep this Mac's version"
}

# this Mac -> the box
# tree_of <repo>: the tree of the working tree (new files too, ignored ones not); the real index stays untouched
tree_of() {
  local idx t
  idx="$(mktemp)"
  cp "$(git -C "$1" rev-parse --absolute-git-dir)/index" "$idx" 2>/dev/null || true
  GIT_INDEX_FILE="$idx" git -C "$1" add -A
  t="$(GIT_INDEX_FILE="$idx" git -C "$1" write-tree)"
  rm -f "$idx"
  printf '%s' "$t"
}
# box listing: `<box HEAD> <box tree> <last synced tree, else HEAD's tree>`, then `git ls-tree -r -z` of the tree
box_list='cd "$1" 2>/dev/null || exit 3
idx="$(mktemp)"; trap "rm -f $idx" EXIT
cp "$(git rev-parse --absolute-git-dir)/index" "$idx" 2>/dev/null || true
GIT_INDEX_FILE="$idx" git add -A
cur="$(GIT_INDEX_FILE="$idx" git write-tree)"
head="$(git rev-parse HEAD)" base="$(git rev-parse "HEAD^{tree}")"
[ "$(git rev-parse -q --verify refs/autopilot/synced-base || true)" != "$head" ] || base="$(git rev-parse refs/autopilot/synced-tree)"
printf "%s %s %s\n" "$head" "$cur" "$base"
git ls-tree -r -z --full-tree "$cur"'
# box apply: stdin is a tar of `changed` and `deleted` (NUL-separated paths) and `files.tar`; the working tree
# must then be exactly the tree $2, which becomes the synced state
box_apply='cd "$1" 2>/dev/null || exit 3
t="$(mktemp -d)"; trap "rm -rf $t" EXIT
tar -C "$t" -xf - || exit 5
[ ! -s "$t/changed" ] || xargs -0 rm -f -- < "$t/changed"
[ ! -s "$t/deleted" ] || xargs -0 rm -f -- < "$t/deleted"
while IFS= read -r -d "" f; do rmdir -p "$(dirname "$f")" 2>/dev/null || true; done < "$t/deleted"
[ ! -f "$t/files.tar" ] || tar -xf "$t/files.tar" --no-same-owner || exit 5
idx="$(mktemp)"
cp "$(git rev-parse --absolute-git-dir)/index" "$idx" 2>/dev/null || true
GIT_INDEX_FILE="$idx" git add -A
cur="$(GIT_INDEX_FILE="$idx" git write-tree)"; rm -f "$idx"
[ "$cur" = "$2" ] || exit 4
git update-ref refs/autopilot/synced-base "$(git rev-parse HEAD)" && git update-ref refs/autopilot/synced-tree "$cur"'
# box finish: stdin lines `skill|command <TAB> name <TAB> box target` and `repo <TAB> box path that got files`;
# $1 is this skills repo's settings installer of the harness $2 in the box (may be absent)
box_finish='problems=0
agent_home="$HOME/.claude" skills="$HOME/.claude/skills"
if [ "$2" = opencode ]; then agent_home="$HOME/.config/opencode"; skills="$HOME/.agents/skills"; fi
if [ "$2" = antigravity ]; then agent_home="$HOME/.gemini"; skills="$HOME/.agents/skills"; fi
links="$(cat)"
for kind in skill command link; do
  case "$kind" in skill) dir="$skills" ;; command) dir="$agent_home/commands" ;; link) dir="$agent_home" ;; esac
  mkdir -p "$dir"
  while IFS="	" read -r k name target; do
    [ "$k" = "$kind" ] || continue
    [ -e "$target" ] || { echo "   NOT READY: $kind $name: $target is not in the box"; problems=1; continue; }
    [ "$(readlink "$dir/$name" 2>/dev/null)" = "$target" ] && continue
    rm -rf "${dir:?}/$name"; ln -s "$target" "$dir/$name"; echo "   linked the $kind $name"
  done <<<"$links"
  # a link into a synced repo that this Mac no longer has goes; copies and other links stay
  [ "$kind" = link ] && continue
  for e in "$dir"/*; do
    [ -L "$e" ] || continue
    n="$(basename "$e")" to="$(readlink "$e")"
    printf "%s\n" "$links" | awk -F"\t" -v k="$kind" -v n="$n" "\$1 == k && \$2 == n { f = 1 } END { exit !f }" && continue
    while IFS="	" read -r k p _; do
      [ "$k" = root ] && case "$to" in "$p"/*) rm -f "$e"; echo "   removed the $kind $n (not on the Mac)"; break ;; esac
    done <<<"$links"
  done
done
if [ -n "$1" ]; then
  if [ -x "$1" ]; then "$1" >/dev/null && echo "   $2 settings set" || { echo "   NOT READY: $1 failed"; problems=1; }
  else echo "   NOT READY: the $2 settings installer $1 is not in the box"; problems=1; fi
fi
if [ "$2" != claude ]; then exit "$problems"; fi
markets="$(claude plugin marketplace list --json 2>/dev/null || echo "[]")"
installed="$(claude plugin list --json 2>/dev/null || echo "[]")"
while IFS="	" read -r k p _; do
  [ "$k" = repo ] || continue
  for m in $(jq -r --arg p "$p" ".[] | select(.source == \"directory\" and .path == \$p) | .name" <<<"$markets"); do
    claude plugin marketplace update "$m" >/dev/null 2>&1 || { echo "   NOT READY: cannot update the marketplace $m"; problems=1; continue; }
    for id in $(jq -r --arg m "$m" ".[].id | select(endswith(\"@\" + \$m))" <<<"$installed"); do
      claude plugin update "$id" >/dev/null 2>&1 && echo "   plugin $id refreshed" || { echo "   NOT READY: cannot update the plugin $id"; problems=1; }
    done
  done
done <<<"$links"
exit "$problems"'
# tree_diff <repo> <tree> <box listing> <out dir>: writes changed, deleted and files.tar for the box; prints
# `+ path` for each changed path and `- path` for each removed one
tree_diff() {
  python3 -I - "$@" <<'PY'
import subprocess, sys
top, tree, box_ls, out = sys.argv[1:5]
def blobs(raw):
    d = {}
    for rec in raw.split(b"\0"):
        if not rec:
            continue
        meta, path = rec.split(b"\t", 1)
        mode, kind, sha = meta.split(b" ")
        if kind == b"blob":
            d[path] = (mode, sha)
    return d
mac = blobs(subprocess.run(["git", "-C", top, "ls-tree", "-r", "-z", "--full-tree", tree],
                           check=True, capture_output=True).stdout)
with open(box_ls, "rb") as f:
    box = blobs(f.read())
changed = sorted(p for p, e in mac.items() if box.get(p) != e)
deleted = sorted(p for p in box if p not in mac)
for name, paths in (("changed", changed), ("deleted", deleted)):
    with open(f"{out}/{name}", "wb") as f:
        f.write(b"".join(p + b"\0" for p in paths))
if changed:
    subprocess.run(["git", "-C", top, "archive", "--format=tar", "-o", f"{out}/files.tar", tree, "--",
                    *[b":(literal)" + p for p in changed]], check=True)
for sign, paths in (("+", changed), ("-", deleted)):
    for p in paths:
        print(sign, p.decode(errors="replace"))
PY
}
# b64 <script>: the script as one safe word for the box's shell
b64() { printf '%s' "$1" | base64 | tr -d '\n'; }
to_box_sync() {
  echo "== skills: this Mac -> box $alias"
  local top bp name mac_tree head cur base out links="" failed=0
  local skills_top
  skills_top="$(git -C "$here" rev-parse --show-toplevel 2>/dev/null || true)"
  local installer=""
  for top in ${tops[@]+"${tops[@]}"}; do
    case "$top" in "$W"/*) bp="$dest/${top#"$W"/}" ;; *) bp="$box_home/skill-repos/$(basename "$top")" ;; esac
    name="$(basename "$top")"
    links+="root	$bp"$'\n'
    [ "$top" != "$skills_top" ] || [ ! -x "$top/harness/$installer_kind/install.sh" ] || installer="$bp/harness/$installer_kind/install.sh"
    B "bash -c \"\$(printf %s $(b64 "$box_list") | base64 -d)\" list $(printf '%q' "$bp")" > "$data/box.ls" \
      || { echo "   $name: the box has no clone at $bp"; failed=1; continue; }
    read -r head cur base < <(head -n 1 "$data/box.ls")
    if [ "$cur" != "$base" ]; then
      echo "   $name: the box has edits that are not synced yet, not sent: run /autopilot remote sync-skills"
      failed=1; continue
    fi
    # a box with commits this Mac lacks has newer files: sending this Mac's would put the older ones back
    if ! git -C "$top" merge-base --is-ancestor "$head" HEAD 2>/dev/null; then
      echo "   $name: the box has commits this Mac lacks (box HEAD ${head:0:7}), not sent: pull on this Mac, then sync again"
      failed=1; continue
    fi
    mac_tree="$(tree_of "$top")"
    out="$data/send-$name"; mkdir -p "$out"
    tail -n +2 "$data/box.ls" > "$data/box.tree"
    tree_diff "$top" "$mac_tree" "$data/box.tree" "$out" > "$data/diff.txt" || { echo "   $name: cannot compare"; failed=1; continue; }
    if [ ! -s "$data/diff.txt" ]; then echo "   $name: the box has this Mac's files"; continue; fi
    if (cd "$out" && COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata -cf - changed deleted $( [ -f files.tar ] && echo files.tar )) \
        | B "bash -c \"\$(printf %s $(b64 "$box_apply") | base64 -d)\" apply $(printf '%q' "$bp") $mac_tree"; then
      echo "   $name: sent $(grep -c '^+ ' "$data/diff.txt") changed, $(grep -c '^- ' "$data/diff.txt") removed:" \
        "$(cut -c3- "$data/diff.txt" | head -n 20 | tr '\n' ' ')"
      links+="repo	$bp"$'\n'
    else
      echo "   $name: NOT sent: the box's files did not end up equal to this Mac's"; failed=1
    fi
  done
  # the Mac's git-backed skills and commands, as links into the box's clones
  local e rp t
  for e in "$skills_source"/* "$agent_home"/commands/*.md "$agent_home"/command/*.md \
      "$agent_home/agents" "$agent_home/agent" "$agent_home/AGENTS.md" "$agent_home/CLAUDE.md" \
      "$agent_home/skills" "$agent_home/plugins" "$agent_home/plugin"; do
    [ -e "$e" ] || continue
    rp="$(realpath_of "$e")"
    case "$e" in "$skills_source"/*) [ -d "$rp" ] || continue ;; esac
    for top in ${tops[@]+"${tops[@]}"}; do
      case "$rp" in "$top"/*) ;; *) continue ;; esac
      case "$top" in "$W"/*) bp="$dest/${top#"$W"/}" ;; *) bp="$box_home/skill-repos/$(basename "$top")" ;; esac
      case "$e" in "$skills_source"/*) t=skill ;; */command/*.md|*/commands/*.md) t=command ;; *) t=link ;; esac
      links+="$t	$(basename "$e")	$bp${rp#"$top"}"$'\n'
      break
    done
  done
  printf '%s' "$links" | B "bash -c \"\$(printf %s $(b64 "$box_finish") | base64 -d)\" finish $(printf '%q ' "$installer" "$harness")" || failed=1
  [ "$failed" = 0 ] || die "the box did not take everything: see the lines above"
}

[ "$from_box" = 0 ] || from_box_sync
[ "$to_box" = 0 ] || to_box_sync
if [ "$to_box" = 1 ]; then echo "== done: both sides hold the same skill files; commit and push on this Mac"
else echo "== done: commit and push the applied changes here; the box updates on its next start"; fi
