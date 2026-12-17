#!/usr/bin/env bash
# Stop hook, autopilot box only: when the git repos behind ~/.claude/skills hold edits the owner was not asked
# about yet, send the notification that the Mac's agterm hook (autopilot scripts/sync-skills.sh --event) acts
# on. The question to the owner is a dialog of the Mac's own agterm: anything in the box can send this
# notification, so a yes from the box is never trusted.
set -uo pipefail

command -v autopilot-disk >/dev/null 2>&1 || exit 0
input="$(cat)"
[ "$(jq -r '.stop_hook_active // false' <<<"$input")" = true ] && exit 0
case "$(jq -r '.cwd // empty' <<<"$input")" in */.autopilot-runs/*) exit 0 ;; esac

tops=()
# Claude Code links each skill; Antigravity reads the namespace links in ~/.agents/skills and GEMINI.md
for e in "$HOME"/.claude/skills/* "$HOME"/.claude/commands/*.md "$HOME/.claude/agents" "$HOME/.claude/CLAUDE.md" \
         "$HOME"/.agents/skills/* "$HOME/.gemini/GEMINI.md"; do
  [ -L "$e" ] || continue
  rp="$(realpath "$e" 2>/dev/null)" || continue
  [ -d "$rp" ] || rp="$(dirname "$rp")"
  top="$(git -C "$rp" rev-parse --show-toplevel 2>/dev/null)" || continue
  case " ${tops[*]-} " in *" $top "*) ;; *) tops+=("$top") ;; esac
done

changed=() fp=""
for top in ${tops[@]+"${tops[@]}"}; do
  idx="$(mktemp)"
  cp "$(git -C "$top" rev-parse --absolute-git-dir)/index" "$idx" 2>/dev/null || true
  GIT_INDEX_FILE="$idx" git -C "$top" add -A 2>/dev/null
  cur="$(GIT_INDEX_FILE="$idx" git -C "$top" write-tree 2>/dev/null)"
  rm -f "$idx"
  [ -n "$cur" ] || continue
  head="$(git -C "$top" rev-parse HEAD)" base="$(git -C "$top" rev-parse 'HEAD^{tree}')"
  [ "$(git -C "$top" rev-parse -q --verify refs/autopilot/synced-base)" != "$head" ] \
    || base="$(git -C "$top" rev-parse refs/autopilot/synced-tree)"
  [ "$cur" = "$base" ] && continue
  changed+=("$(basename "$top")")
  fp+="$top $cur;"
done
[ "${#changed[@]}" -gt 0 ] || exit 0

state="$HOME/.claude/.autopilot-skill-sync-asked"
[ "$(cat "$state" 2>/dev/null)" = "$fp" ] && exit 0
[ -n "${AGTERM_SESSION_ID:-}" ] || exit 0
"$HOME/.local/bin/agtermctl" notify "${changed[*]}" --title "autopilot sync-skills" --target "$AGTERM_SESSION_ID" \
  >/dev/null 2>&1 || exit 0
mkdir -p "$(dirname "$state")" && printf '%s' "$fp" > "$state"
