#!/usr/bin/env bash
# remote-migrate.sh <ssh-host> [--alias NAME] [--force] — move the workspace of the current folder into the
# autopilot remote box of <ssh-host>. Run it from a folder inside the workspace folder on the Mac.
#
# Copied over ssh, straight onto the box's encrypted disk (never written on the host):
# - .workspace/ without backups, the service state (db, socket, logs) and remote.yaml;
# - the repository autopilot runs from (the git top level of service.source_dir) as its working tree
#   with .git, so the box runs exactly this Mac's autopilot, committed or not.
# Cloned in the box with its own gh login: every project repo of the registry, and every private
# repository behind a `<workspace>-*` skill link of this Mac.
# Mac paths in the copied settings are rewritten to box paths. The Mac's remote.yaml records the box.
set -euo pipefail

die() { echo "remote-migrate: $*" >&2; exit 1; }

host="" alias="" force=0
while [ $# -gt 0 ]; do
  case "$1" in
    --alias) alias="${2:?--alias needs a value}"; shift 2 ;;
    --force) force=1; shift ;;
    -*) die "unknown option $1" ;;
    *) [ -z "$host" ] || die "one ssh host only"; host="$1"; shift ;;
  esac
done
[ -n "$host" ] || die "usage: remote-migrate.sh <ssh-host> [--alias NAME] [--force]"
if [ -z "$alias" ]; then
  short="${host#*@}"; short="${short%%.*}"
  alias="autopilot-$short"
fi

W="$PWD"
while [ "$W" != / ] && [ ! -d "$W/.workspace/autopilot" ]; do W="$(dirname "$W")"; done
[ -d "$W/.workspace/autopilot" ] || die "no folder above $PWD holds .workspace/autopilot/"
for f in settings.json autopilot/config.yaml autopilot/secrets.env; do
  [ -f "$W/.workspace/$f" ] || die "missing $W/.workspace/$f"
done
ws="$(jq -r '.agterm_workspace // empty' "$W/.workspace/settings.json")"
[ -n "$ws" ] || die "key agterm_workspace is missing in $W/.workspace/settings.json"
[[ "$ws" =~ ^[A-Za-z0-9._-]+$ ]] || die "agterm_workspace may hold letters, digits, dot, dash and underscore only"

remote_file="$W/.workspace/autopilot/remote.yaml"
if [ -f "$remote_file" ]; then
  had="$(sed -n 's/^ssh_host: *"\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' "$remote_file")"
  [ "$had" = "$host" ] || die "this workspace already has the remote $had: remove $remote_file to move it"
fi

if (cd "$W" && autopilot ping >/dev/null 2>&1); then
  die "autopilot runs for this workspace on this Mac: stop it first (/autopilot stop), one service per workspace"
fi

B() { ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=3 "$alias" "$@"; }
B true 2>/dev/null || die "cannot ssh into the box as $alias: run /autopilot remote setup $host"
[ "$(B 'sudo -n /usr/local/sbin/autopilot-disk status')" = open ] \
  || die "the box's disk is closed: run /autopilot remote"
B 'zsh -lc "gh auth status" >/dev/null 2>&1' || die "gh is signed out in the box: run /autopilot remote"

box_home="$(B 'printf %s "$HOME"')"
dest="$box_home/workspaces/$ws"
if B "test -d '$dest/.workspace'"; then
  [ "$force" = 1 ] || die "the box already holds $ws: pass --force to replace its .workspace/ (a backup is kept)"
  stamp="$(date +%Y%m%d-%H%M%S)"
  B "mv '$dest/.workspace' '$dest/.workspace.bak-$stamp'"
  echo "== kept the box's old .workspace/ as .workspace.bak-$stamp"
fi
B "mkdir -p '$dest' && chmod 700 '$dest'"

# box_path <mac path>: where a Mac path lands in the box
src_dir="$(sed -n 's/^ *source_dir: *"\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' "$W/.workspace/autopilot/config.yaml" | head -n 1)"
[ -d "$src_dir" ] || die "service.source_dir of config.yaml is not a folder on this Mac: $src_dir"
src_repo="$(git -C "$src_dir" rev-parse --show-toplevel)"
box_path() {
  case "$1" in
    "$W"/*) printf '%s/%s' "$dest" "${1#"$W"/}" ;;
    "$src_repo"|"$src_repo"/*) printf '%s/%s%s' "$dest" "$(basename "$src_repo")" "${1#"$src_repo"}" ;;
    *) printf '%s/%s' "$dest" "$(basename "$1")" ;;
  esac
}

untar() { B "mkdir -p '$1' && tar -C '$1' -xf - --warning=no-unknown-keyword --no-same-owner"; }

echo "== copying .workspace/ onto the box's encrypted disk"
COPYFILE_DISABLE=1 tar -cf - -C "$W" --no-xattrs --no-mac-metadata \
  --exclude '*.bak' --exclude '*.bak-*' --exclude '.workspace/autopilot/autopilot.db*' \
  --exclude '.workspace/autopilot/*.sock*' --exclude '.workspace/autopilot/supervise.*' \
  --exclude '.workspace/autopilot/remote.yaml' .workspace | untar "$dest"
B "chmod -R go-rwx '$dest/.workspace'"

echo "== copying the autopilot repository $(basename "$src_repo") (working tree and .git)"
box_src_repo="$(box_path "$src_repo")"
# tracked and untracked files that git does not ignore, and still exist, plus .git
(cd "$src_repo" && { git ls-files -co --exclude-standard -z | perl -0ne 'chomp; print "$_\0" if -e $_ || -l $_'
  printf '.git\0'; } | COPYFILE_DISABLE=1 tar -cf - --no-xattrs --no-mac-metadata --null -T -) | untar "$box_src_repo"

echo "== rewriting Mac paths in the copied settings"
for f in autopilot/config.yaml task/settings.local.json; do
  B "test -f '$dest/.workspace/$f'" || continue
  B "sed -i -e 's|$src_repo|$box_src_repo|g' -e 's|$W/|$dest/|g' '$dest/.workspace/$f'"
done

# github_slug <git remote url>: owner/name of a github.com remote, empty for another host
github_slug() {
  local rest
  rest="$(sed -nE 's#^(git@github\.com:|ssh://git@github\.com/|https://github\.com/)##p' <<<"$1")"
  rest="${rest%/}"; rest="${rest%.git}"
  [[ "$rest" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] && printf '%s' "$rest"
}
clone() {
  local mac="$1" box="$2" url slug
  url="$(git -C "$mac" remote get-url origin 2>/dev/null)" || { echo "   skip $mac: no origin"; return; }
  slug="$(github_slug "$url")"
  [ -n "$slug" ] || { echo "   skip $mac: origin is not on github.com"; return; }
  if B "test -d '$box/.git'"; then echo "   $slug: already in the box"; return; fi
  [ -z "$(git -C "$mac" status --porcelain)" ] || echo "   note: $mac has uncommitted changes; they stay on this Mac"
  B "mkdir -p '$(dirname "$box")' && zsh -lc 'gh repo clone $slug \"$box\" -- -q'" >/dev/null
  echo "   $slug: cloned"
}

echo "== cloning the project repos"
cfg="$W/.workspace/autopilot/config.yaml"
for pf in "$W"/.workspace/projects/*.json; do
  for name in $(jq -r '.repos[]?.name' "$pf"); do
    mac="$(sed -n "s/^ *$name: *\"\{0,1\}\([^\"#]*\)\"\{0,1\} *$/\1/p" "$cfg" | head -n 1)"
    [ -n "$mac" ] || mac="$W/$name"
    [ -d "$mac/.git" ] || { echo "   skip $name: no clone at $mac"; continue; }
    clone "$mac" "$(box_path "$mac")"
  done
done

echo "== cloning the private skill repos of $ws"
private=()
for link in "$HOME"/.claude/skills/"$ws"-*; do
  [ -L "$link" ] || continue
  top="$(git -C "$(readlink "$link")" rev-parse --show-toplevel 2>/dev/null)" || continue
  [ "$top" = "$src_repo" ] && continue
  case " ${private[*]-} " in *" $top "*) continue ;; esac
  private+=("$top")
  clone "$top" "$(box_path "$top")"
done

echo "== installing the skills in the box"
repos=("$box_src_repo")
for top in ${private[@]+"${private[@]}"}; do repos+=("$(box_path "$top")"); done
B 'bash -s' -- "${repos[@]}" <<'EOS'
set -euo pipefail
main="$1"
mkdir -p ~/.claude/skills
for repo in "$@"; do
  for d in "$repo"/skills/*/; do
    [ -f "$d/SKILL.md" ] || continue
    name="$(sed -n 's/^name: *//p' "$d/SKILL.md" | head -n 1 | tr -d "\"'")"
    [ -n "$name" ] || continue
    rm -rf ~/.claude/skills/"$name"
    ln -s "${d%/}" ~/.claude/skills/"$name"
  done
done
if [ -d "$main/agents" ]; then rm -rf ~/.claude/agents; ln -s "$main/agents" ~/.claude/agents; fi
if [ -f "$main/instructions/AGENTS.md" ]; then rm -f ~/.claude/CLAUDE.md; ln -s "$main/instructions/AGENTS.md" ~/.claude/CLAUDE.md; fi
market="$main/.claude-plugin/marketplace.json"
if [ -f "$market" ]; then
  m="$(jq -r .name "$market")"
  zsh -lc "claude plugin marketplace add '$main'" >/dev/null 2>&1 || true
  for p in $(jq -r '.plugins[].name' "$market"); do
    zsh -lc "claude plugin install '$p@$m'" >/dev/null 2>&1 || echo "   could not install the plugin $p@$m"
  done
fi
EOS
if [ -f "$HOME/.claude/sadensmol-router-routes.json" ]; then
  B 'cat > ~/.claude/sadensmol-router-routes.json' < "$HOME/.claude/sadensmol-router-routes.json"
fi

echo "== recording the remote on this Mac"
umask 077
printf 'ssh_host: "%s"\nbox_alias: "%s"\nbox_folder: "%s"\n' "$host" "$alias" "$dest" > "$remote_file"
chmod 600 "$remote_file"

echo "== starting the control room in the box"
B 'zsh -lc autopilot-start-workspaces'
echo "WORKSPACE=$ws BOX_FOLDER=$dest"
